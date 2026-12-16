// Package objectstore provides a single-writer S3 filesystem. Namespace changes
// are atomic bbolt transactions; immutable payload keys preserve open readers
// and make rename, office locks and history independent of S3 copy/delete races.
package objectstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/filebrowser/filebrowser/v2/settings"
	minio "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/shirou/gopsutil/v4/disk"
	bolt "go.etcd.io/bbolt"
)

var ErrLease = errors.New("object namespace lease is unavailable; mutations are blocked")
var ErrCache = errors.New("object multipart cache capacity reached")
var buckets = []string{"metadata", "nodes", "multipart", "blobs", "retired"}

type node struct {
	PartSize         int64
	ID               uint64
	Path, Blob, ETag string
	Size             int64
	Mode             uint32
	UID, GID         int
	Modified         time.Time
	Persistent       bool
}
type blobRecord struct {
	Size    int64
	Created time.Time
}
type FS struct {
	cacheMu                          sync.Mutex
	mu                               sync.Mutex
	cfg                              settings.ObjectStorage
	core                             minio.Core
	db                               *bolt.DB
	root, cache, namespace, instance string
	device                           uint64
	ctx                              context.Context
	cancel                           context.CancelFunc
	workers                          sync.WaitGroup
	leaseMu                          sync.Mutex
	leaseETag                        string
	leaseUntil                       time.Time
	closed                           bool
}

func randomID() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func encode(tx *bolt.Tx, bucket, key string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	return tx.Bucket([]byte(bucket)).Put([]byte(key), b)
}
func decode(tx *bolt.Tx, bucket, key string, v any) error {
	b := tx.Bucket([]byte(bucket)).Get([]byte(key))
	if b == nil {
		return os.ErrNotExist
	}
	return json.Unmarshal(b, v)
}
func (f *FS) key(name string) (string, error) {
	name = filepath.Clean(name)
	root := f.root
	if name == root {
		return "/", nil
	}
	if !strings.HasPrefix(name, root+string(filepath.Separator)) {
		return "", os.ErrPermission
	}
	p := filepath.ToSlash(strings.TrimPrefix(name, root))
	if strings.ContainsRune(p, 0) {
		return "", os.ErrInvalid
	}
	return p, nil
}
func (f *FS) physical(key string) string { return filepath.Join(f.root, filepath.FromSlash(key)) }
func (f *FS) requestContext() (context.Context, context.CancelFunc) {
	timeout, _ := time.ParseDuration(f.cfg.RequestTimeout)
	return context.WithTimeout(f.ctx, timeout)
}
func Open(ctx context.Context, cfg settings.ObjectStorage, dbPath, root string) (*FS, error) {
	cfg = cfg.Effective()
	if e := cfg.Validate(); e != nil {
		return nil, e
	}
	if !cfg.Enabled {
		return nil, os.ErrInvalid
	}
	core, e := newCore(cfg)
	if e != nil {
		return nil, e
	}
	if e = os.MkdirAll(filepath.Dir(dbPath), 0700); e != nil {
		return nil, e
	}
	db, e := bolt.Open(dbPath, 0600, &bolt.Options{Timeout: time.Second})
	if e != nil {
		return nil, e
	}
	_ = os.Chmod(dbPath, 0600)
	local, cancel := context.WithCancel(ctx)
	f := &FS{cfg: cfg, core: *core, db: db, root: filepath.Clean(root), cache: dbPath + ".tails", instance: randomID(), ctx: local, cancel: cancel}
	fail := func(e error) (*FS, error) { cancel(); _ = db.Close(); return nil, e }
	if e = os.MkdirAll(f.cache, 0700); e != nil {
		return fail(e)
	}
	if i, e := os.Lstat(f.cache); e != nil || !i.IsDir() || i.Mode()&os.ModeSymlink != 0 {
		return fail(os.ErrPermission)
	}
	_ = os.Chmod(f.cache, 0700)
	e = db.Update(func(tx *bolt.Tx) error {
		for _, b := range buckets {
			if _, e := tx.CreateBucketIfNotExists([]byte(b)); e != nil {
				return e
			}
		}
		meta := tx.Bucket([]byte("metadata"))
		f.namespace = string(meta.Get([]byte("namespace")))
		if f.namespace == "" {
			f.namespace = randomID()
			if e := meta.Put([]byte("namespace"), []byte(f.namespace)); e != nil {
				return e
			}
		}
		old := string(meta.Get([]byte("provider")))
		provider := cfg.Endpoint + "/" + cfg.Bucket + "/" + cfg.Prefix
		if old != "" && old != provider {
			return errors.New("object database belongs to a different endpoint, bucket or prefix")
		}
		if e := meta.Put([]byte("provider"), []byte(provider)); e != nil {
			return e
		}
		var n node
		if errors.Is(decode(tx, "nodes", "/", &n), os.ErrNotExist) {
			id, e := tx.Bucket([]byte("nodes")).NextSequence()
			if e != nil {
				return e
			}
			return encode(tx, "nodes", "/", node{ID: id, Path: "/", Mode: uint32(os.ModeDir | 0750), UID: os.Getuid(), GID: os.Getgid(), Modified: time.Now().UTC()})
		}
		return nil
	})
	if e != nil {
		return fail(e)
	}
	sum := sha256.Sum256([]byte(f.namespace))
	f.device = binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff
	probe, cancelProbe := context.WithTimeout(local, 30*time.Second)
	exists, e := core.BucketExists(probe, cfg.Bucket)
	cancelProbe()
	if e != nil {
		return fail(e)
	}
	if !exists {
		return fail(errors.New("S3 bucket does not exist; create a dedicated private bucket first"))
	}
	if e = f.claimLease(); e != nil {
		return fail(e)
	}
	if e = f.recoverMultipart(); e != nil {
		_ = f.releaseLease()
		return fail(e)
	}
	f.workers.Add(1)
	go f.heartbeat()
	return f, nil
}
func (f *FS) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	f.mu.Unlock()
	_ = f.releaseLease()
	f.cancel()
	f.workers.Wait()
	return f.db.Close()
}
func (f *FS) CheckCapacity(required int64, reserve uint64) error {
	return f.checkCacheCapacity(min(required, 2*f.cfg.PartMiB*(1<<20)), reserve)
}
func (f *FS) checkCacheCapacity(required int64, reserve uint64) error {
	if required < 0 {
		return os.ErrInvalid
	}
	entries, e := os.ReadDir(f.cache)
	if e != nil {
		return e
	}
	var used int64
	for _, entry := range entries {
		if i, e := entry.Info(); e == nil {
			used += i.Size()
		}
	}
	need := required
	if used > f.cfg.CacheBytes-need {
		return ErrCache
	}
	usage, e := disk.Usage(f.cache)
	if e != nil {
		return e
	}
	if uint64(need) > usage.Free || reserve > usage.Free-uint64(need) {
		return ErrCache
	}
	return nil
}
func (f *FS) Metrics() map[string]any {
	rawConfig, _ := json.Marshal(f.cfg)
	hash := sha256.Sum256(rawConfig)
	result := map[string]any{"configHash": hex.EncodeToString(hash[:]), "backend": "s3", "bucket": f.cfg.Bucket, "prefix": f.cfg.Prefix, "namespace": f.namespace, "partMiB": f.cfg.PartMiB, "cacheLimit": f.cfg.CacheBytes, "retiredDays": f.cfg.RetiredDays, "providerCapacityUnknown": true}
	var live, retired, incomplete int64
	_ = f.db.View(func(tx *bolt.Tx) error {
		for _, b := range []string{"blobs", "retired"} {
			_ = tx.Bucket([]byte(b)).ForEach(func(_, v []byte) error {
				var x blobRecord
				if json.Unmarshal(v, &x) == nil {
					if b == "blobs" {
						live += x.Size
					} else {
						retired += x.Size
					}
				}
				return nil
			})
		}
		incomplete = int64(tx.Bucket([]byte("multipart")).Stats().KeyN)
		return nil
	})
	var tailBytes int64
	if entries, e := os.ReadDir(f.cache); e == nil {
		for _, entry := range entries {
			if info, e := entry.Info(); e == nil {
				tailBytes += info.Size()
			}
		}
	}
	result["payloadBytes"] = live
	result["retiredPayloadBytes"] = retired
	result["multipartSessions"] = incomplete
	result["tailBytes"] = tailBytes
	return result
}
func (f *FS) retire(tx *bolt.Tx, key string, size int64) error {
	if key == "" {
		return nil
	}
	var previous blobRecord
	if decode(tx, "blobs", key, &previous) == nil {
		size = previous.Size
	}
	if e := tx.Bucket([]byte("blobs")).Delete([]byte(key)); e != nil {
		return e
	}
	return encode(tx, "retired", key, blobRecord{Size: size, Created: time.Now().UTC()})
}
func (f *FS) readObject(ctx context.Context, key string, offset, end int64) (io.ReadCloser, error) {
	opts := minio.GetObjectOptions{}
	if offset > 0 || end >= 0 {
		if end < 0 {
			end = 0
		}
		if e := opts.SetRange(offset, end); e != nil {
			return nil, e
		}
	}
	r, _, _, e := f.core.GetObject(ctx, f.cfg.Bucket, key, opts)
	return r, e
}
func (f *FS) ensureWrite() error {
	f.leaseMu.Lock()
	defer f.leaseMu.Unlock()
	if f.ctx.Err() != nil || time.Now().After(f.leaseUntil) {
		return ErrLease
	}
	return nil
}
func (f *FS) objectName(id string) string { return f.cfg.Prefix + "/blobs/" + f.namespace + "/" + id }
func pathError(op, path string, e error) error {
	if e == nil {
		return nil
	}
	return &os.PathError{Op: op, Path: path, Err: e}
}

// A virtual root must be an explicitly empty native directory. Existing local
// files and mounted subtrees are never hidden or imported as a side effect.
func ValidateMountRoot(root string) error {
	if e := os.MkdirAll(root, 0700); e != nil {
		return e
	}
	info, e := os.Lstat(root)
	if e != nil {
		return e
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return os.ErrPermission
	}
	entries, e := os.ReadDir(root)
	if e != nil {
		return e
	}
	const marker = ".filebrowser-object-mount"
	const contents = "File Browser optional object namespace. Native files are not imported.\n"
	name := filepath.Join(root, marker)
	if len(entries) > 0 {
		if len(entries) != 1 || entries[0].Name() != marker {
			return errors.New("object storage root contains native data or mounted folders; configure a separate empty root before enabling this backend")
		}
		// Never truncate an existing path, even if it has the marker's name.
		i, err := os.Lstat(name)
		if err != nil || !i.Mode().IsRegular() || i.Size() != int64(len(contents)) {
			return os.ErrPermission
		}
		body, err := os.ReadFile(name)
		if err != nil || string(body) != contents {
			return os.ErrPermission
		}
		return nil
	}
	out, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = out.WriteString(contents)
	if err == nil {
		err = out.Sync()
	}
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// The SDK already disables automatic redirects. Constrain every signed
// request as well, including provider-specific retries or endpoint rewrites.
type originTransport struct {
	origin *url.URL
	base   http.RoundTripper
}

func (t originTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != t.origin.Scheme || !strings.EqualFold(req.URL.Host, t.origin.Host) || req.URL.User != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("refusing S3 request outside the configured endpoint")
	}
	return t.base.RoundTrip(req)
}

func newCore(cfg settings.ObjectStorage) (*minio.Core, error) {
	cfg = cfg.Effective()
	if !cfg.Enabled {
		return nil, os.ErrInvalid
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	access, secret := os.Getenv(cfg.AccessKeyEnv), os.Getenv(cfg.SecretKeyEnv)
	session := os.Getenv(cfg.SessionTokenEnv)
	if access == "" || secret == "" || (cfg.SessionTokenEnv != "" && session == "") {
		return nil, errors.New("configured S3 credential environment variables are empty")
	}
	u, _ := url.Parse(cfg.Endpoint)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	transport.TLSHandshakeTimeout = 30 * time.Second
	if cfg.CAFile != "" {
		if i, err := os.Lstat(cfg.CAFile); err != nil || !i.Mode().IsRegular() || i.Size() > 4<<20 {
			return nil, errors.New("approved S3 CA must be a regular file no larger than 4 MiB")
		}
		pem, e := os.ReadFile(cfg.CAFile)
		if e != nil {
			return nil, e
		}
		pool, e := x509.SystemCertPool()
		if e != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("custom object CA file has no certificates")
		}
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	}
	core, e := minio.NewCore(u.Host, &minio.Options{Creds: credentials.NewStaticV4(access, secret, session), Secure: u.Scheme == "https", Region: cfg.Region, BucketLookup: minio.BucketLookupPath, Transport: originTransport{origin: u, base: transport}})
	if e != nil {
		return nil, e
	}

	return core, nil
}
