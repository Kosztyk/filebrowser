package objectstore

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/shirou/gopsutil/v4/disk"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/settings"
	minio "github.com/minio/minio-go/v7"
	bolt "go.etcd.io/bbolt"
)

type backupEntry struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}
type backupManifest struct {
	Format    int           `json:"format"`
	Namespace string        `json:"namespace"`
	Prefix    string        `json:"prefix"`
	Created   time.Time     `json:"created"`
	Metadata  backupEntry   `json:"metadata"`
	Blobs     []backupEntry `json:"blobs"`
}

func (f *FS) SealMultipartForBackup() error {
	list := []multipart{}
	if e := f.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("multipart")).ForEach(func(_, v []byte) error {
			var m multipart
			if e := json.Unmarshal(v, &m); e != nil {
				return e
			}
			list = append(list, m)
			return nil
		})
	}); e != nil {
		return e
	}
	for _, m := range list {
		n, e := f.get(m.Path)
		if e != nil {
			return e
		}
		if e = f.ReconcileUpload(f.physical(n.Path), n.Size); e != nil {
			return e
		}
		n, e = f.get(n.Path)
		if e != nil {
			return e
		}
		if e = f.completeNode(&n); e != nil {
			return e
		}
	}
	return nil
}

// Export is called only after the native service has stopped. Incomplete upload
// prefixes are sealed without publication, so they too have portable payloads.
func (f *FS) Export(ctx context.Context, output string) error {
	if e := f.SealMultipartForBackup(); e != nil {
		return e
	}
	if _, e := os.Lstat(output); !os.IsNotExist(e) {
		if e == nil {
			return os.ErrExist
		}
		return e
	}
	snapshot, e := os.CreateTemp(filepath.Dir(output), ".namespace-snapshot-")
	if e != nil {
		return e
	}
	snapshotName := snapshot.Name()
	defer os.Remove(snapshotName)
	defer snapshot.Close()
	_ = snapshot.Chmod(0600)
	if e = f.db.View(func(tx *bolt.Tx) error { _, e := tx.WriteTo(snapshot); return e }); e != nil {
		return e
	}
	if e = snapshot.Sync(); e != nil {
		return e
	}
	stat, e := snapshot.Stat()
	if e != nil {
		return e
	}
	_, _ = snapshot.Seek(0, io.SeekStart)
	manifest := backupManifest{Format: 1, Namespace: f.namespace, Prefix: f.cfg.Prefix, Created: time.Now().UTC(), Metadata: backupEntry{Name: "namespace.db", Size: stat.Size()}, Blobs: []backupEntry{}}
	refs := map[string]node{}
	if e = f.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("nodes")).ForEach(func(_, v []byte) error {
			var n node
			if e := json.Unmarshal(v, &n); e != nil {
				return e
			}
			if n.Blob != "" {
				refs[n.Blob] = n
			}
			return nil
		})
	}); e != nil {
		return e
	}
	estimate := uint64(stat.Size()) + 64<<20
	for _, n := range refs {
		if n.Size < 0 || uint64(n.Size) > math.MaxUint64-estimate-1024 {
			return ErrCache
		}
		estimate += uint64(n.Size) + 1024
	}
	usage, err := disk.Usage(filepath.Dir(output))
	if err != nil {
		return err
	}
	if estimate > usage.Free {
		return errors.New("insufficient local space for portable object export")
	}
	temporary := output + ".partial"
	out, e := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	ok := false
	defer func() {
		_ = out.Close()
		if !ok {
			_ = os.Remove(temporary)
		}
	}()
	archive := tar.NewWriter(out)
	write := func(entry backupEntry, reader io.Reader) (backupEntry, error) {
		if e := archive.WriteHeader(&tar.Header{Name: entry.Name, Mode: 0600, Size: entry.Size, ModTime: manifest.Created}); e != nil {
			return entry, e
		}
		hash := sha256.New()
		n, e := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(reader, entry.Size+1))
		if e != nil {
			return entry, e
		}
		if n != entry.Size {
			return entry, io.ErrUnexpectedEOF
		}
		entry.SHA256 = hex.EncodeToString(hash.Sum(nil))
		return entry, nil
	}
	manifest.Metadata, e = write(manifest.Metadata, snapshot)
	if e != nil {
		return e
	}
	for key, n := range refs {
		if e = ctx.Err(); e != nil {
			return e
		}
		sum := sha256.Sum256([]byte(key))
		entry := backupEntry{Key: key, Name: "objects/" + hex.EncodeToString(sum[:]) + ".bin", Size: n.Size}
		opts := minio.GetObjectOptions{}
		if n.ETag != "" {
			_ = opts.SetMatchETag(n.ETag)
		}
		reader, info, _, e := f.core.GetObject(ctx, f.cfg.Bucket, key, opts)
		if e != nil {
			return e
		}
		if info.Size != n.Size {
			_ = reader.Close()
			return errors.New("immutable payload size changed during export")
		}
		entry, e = write(entry, reader)
		_ = reader.Close()
		if e != nil {
			return e
		}
		manifest.Blobs = append(manifest.Blobs, entry)
	}
	raw, e := json.Marshal(manifest)
	if e != nil {
		return e
	}
	if len(raw) > 512<<20 {
		return errors.New("object backup manifest capacity exceeded")
	}
	if e = archive.WriteHeader(&tar.Header{Name: "OBJECTS_MANIFEST.json", Mode: 0600, Size: int64(len(raw)), ModTime: manifest.Created}); e != nil {
		return e
	}
	if _, e = archive.Write(raw); e != nil {
		return e
	}
	if e = archive.Close(); e != nil {
		return e
	}
	if e = out.Sync(); e != nil {
		return e
	}
	if e = out.Close(); e != nil {
		return e
	}
	if e = os.Rename(temporary, output); e != nil {
		return e
	}
	ok = true
	return nil
}
func validBackupBlob(key, prefix, namespace string) bool {
	base := prefix + "/blobs/" + namespace + "/"
	if !strings.HasPrefix(key, base) {
		return false
	}
	id := strings.TrimPrefix(key, base)
	if len(id) != 32 {
		return false
	}
	_, e := hex.DecodeString(id)
	return e == nil
}
func copyNamespace(source, destination string) error {
	in, e := os.Open(source)
	if e != nil {
		return e
	}
	defer in.Close()
	out, e := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = io.Copy(out, in)
	if e == nil {
		e = out.Sync()
	}
	closed := out.Close()
	if e != nil {
		return e
	}
	return closed
}

// Import validates every archived byte before connecting to the destination.
// Payload upload completes before the replacement namespace database is installed.
func Import(ctx context.Context, cfg settings.ObjectStorage, dbPath, root, archivePath string) error {
	cfg = cfg.Effective()
	if e := cfg.Validate(); e != nil {
		return e
	}
	source, e := os.Open(archivePath)
	if e != nil {
		return e
	}
	defer source.Close()
	parent := filepath.Dir(dbPath)
	if e = os.MkdirAll(parent, 0700); e != nil {
		return e
	}
	directory, e := os.MkdirTemp(parent, ".object-import-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(directory)
	metadataPath := filepath.Join(directory, "source.db")
	var manifest backupManifest
	observed := map[string]backupEntry{}
	reader := tar.NewReader(source)
	for {
		header, e := reader.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return e
		}
		// tar.Reader normalizes legacy regular-file headers to TypeReg.
		if header.Typeflag != tar.TypeReg || header.Size < 0 || header.Size > 5*(1<<40) {
			return errors.New("invalid object archive member")
		}
		name := header.Name
		if _, exists := observed[name]; exists {
			return errors.New("duplicate object archive member")
		}
		if name == "OBJECTS_MANIFEST.json" {
			if header.Size > 512<<20 {
				return errors.New("object manifest is too large")
			}
			if e = json.NewDecoder(io.LimitReader(reader, header.Size)).Decode(&manifest); e != nil {
				return e
			}
			observed[name] = backupEntry{Name: name}
			continue
		}
		isObject := strings.HasPrefix(name, "objects/") && len(name) == len("objects/")+64+len(".bin") && strings.HasSuffix(name, ".bin")
		if name != "namespace.db" && !isObject {
			return errors.New("unexpected object archive path")
		}
		hash := sha256.New()
		var sink io.Writer = hash
		var out *os.File
		if name == "namespace.db" {
			out, e = os.OpenFile(metadataPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if e != nil {
				return e
			}
			sink = io.MultiWriter(hash, out)
		}
		n, e := io.Copy(sink, reader)
		if out != nil {
			closed := out.Close()
			if e == nil {
				e = closed
			}
		}
		if e != nil {
			return e
		}
		if n != header.Size {
			return io.ErrUnexpectedEOF
		}
		observed[name] = backupEntry{Name: name, Size: n, SHA256: hex.EncodeToString(hash.Sum(nil))}
		if len(observed) > 2000002 {
			return errors.New("object archive entry budget exceeded")
		}
	}
	_, namespaceErr := hex.DecodeString(manifest.Namespace)
	if namespaceErr != nil || manifest.Format != 1 || len(manifest.Namespace) != 32 || manifest.Metadata.Name != "namespace.db" || len(observed) != len(manifest.Blobs)+2 {
		return errors.New("invalid object backup manifest")
	}
	verify := func(entry backupEntry) bool {
		actual, ok := observed[entry.Name]
		return ok && actual.Size == entry.Size && actual.SHA256 == entry.SHA256
	}
	if !verify(manifest.Metadata) {
		return errors.New("object namespace checksum mismatch")
	}
	allowed := map[string]backupEntry{}
	for _, entry := range manifest.Blobs {
		if !validBackupBlob(entry.Key, manifest.Prefix, manifest.Namespace) || !verify(entry) {
			return errors.New("object payload checksum or namespace mismatch")
		}
		if _, exists := allowed[entry.Key]; exists {
			return errors.New("duplicate immutable payload key")
		}
		allowed[entry.Key] = entry
	}
	staged := filepath.Join(directory, "restored.db")
	if e = copyNamespace(metadataPath, staged); e != nil {
		return e
	}
	db, e := bolt.Open(staged, 0600, &bolt.Options{Timeout: time.Second})
	if e != nil {
		return e
	}
	e = db.Update(func(tx *bolt.Tx) error {
		for _, name := range []string{"metadata", "nodes", "multipart", "blobs", "retired"} {
			if tx.Bucket([]byte(name)) == nil {
				return errors.New("object export is missing a required namespace bucket")
			}
		}
		if string(tx.Bucket([]byte("metadata")).Get([]byte("namespace"))) != manifest.Namespace {
			return errors.New("export namespace identity mismatch")
		}
		if tx.Bucket([]byte("multipart")).Stats().KeyN != 0 {
			return errors.New("portable object export still contains incomplete multipart parts")
		}
		references := map[string]bool{}
		var updates []node
		if e := tx.Bucket([]byte("nodes")).ForEach(func(k, v []byte) error {
			var n node
			if e := json.Unmarshal(v, &n); e != nil {
				return e
			}
			if n.Path != string(k) || !strings.HasPrefix(n.Path, "/") || filepath.ToSlash(filepath.Clean(n.Path)) != n.Path || strings.ContainsRune(n.Path, 0) {
				return errors.New("invalid namespace node path")
			}
			if n.Blob != "" {
				entry, ok := allowed[n.Blob]
				if !ok || n.Size != entry.Size {
					return errors.New("namespace references an absent or changed payload")
				}
				references[n.Blob] = true
				n.Blob = cfg.Prefix + strings.TrimPrefix(n.Blob, manifest.Prefix)
				n.ETag = ""
				updates = append(updates, n)
				return nil
			}
			return nil
		}); e != nil {
			return e
		}
		for _, n := range updates {
			if e := encode(tx, "nodes", n.Path, n); e != nil {
				return e
			}
		}
		if len(references) != len(allowed) {
			return errors.New("unreferenced payload in object export")
		}
		for _, bucket := range []string{"blobs", "retired"} {
			if e := tx.DeleteBucket([]byte(bucket)); e != nil {
				return e
			}
			if _, e := tx.CreateBucket([]byte(bucket)); e != nil {
				return e
			}
		}
		for _, entry := range manifest.Blobs {
			key := cfg.Prefix + strings.TrimPrefix(entry.Key, manifest.Prefix)
			if e := encode(tx, "blobs", key, blobRecord{Size: entry.Size, Created: time.Now().UTC()}); e != nil {
				return e
			}
		}
		return tx.Bucket([]byte("metadata")).Put([]byte("provider"), []byte(cfg.Endpoint+"/"+cfg.Bucket+"/"+cfg.Prefix))
	})
	closeErr := db.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	// Opening claims the destination prefix using the exported namespace identity.
	backend, e := Open(ctx, cfg, staged, root)
	if e != nil {
		return e
	}
	closed := false
	defer func() {
		if !closed {
			_ = backend.Close()
		}
	}()
	if _, e = source.Seek(0, io.SeekStart); e != nil {
		return e
	}
	reader = tar.NewReader(source)
	byName := map[string]backupEntry{}
	for _, entry := range manifest.Blobs {
		byName[entry.Name] = entry
	}
	for {
		header, e := reader.Next()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			return e
		}
		entry, ok := byName[header.Name]
		if !ok {
			continue
		}
		key := cfg.Prefix + strings.TrimPrefix(entry.Key, manifest.Prefix)
		hash := sha256.New()
		part := max(uint64(cfg.PartMiB)*(1<<20), uint64((entry.Size+9999)/10000+(1<<20)-1)/(1<<20)*(1<<20))
		result, e := backend.core.Client.PutObject(ctx, cfg.Bucket, key, io.TeeReader(reader, hash), entry.Size, minio.PutObjectOptions{PartSize: part, NumThreads: 1})
		if e != nil {
			return e
		}
		if hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
			return errors.New("object export changed while importing")
		}
		e = backend.db.Update(func(tx *bolt.Tx) error {
			changes := []node{}
			if e := tx.Bucket([]byte("nodes")).ForEach(func(_, v []byte) error {
				var n node
				if e := json.Unmarshal(v, &n); e != nil {
					return e
				}
				if n.Blob == key {
					n.ETag = result.ETag
					changes = append(changes, n)
				}
				return nil
			}); e != nil {
				return e
			}
			for _, n := range changes {
				if e := encode(tx, "nodes", n.Path, n); e != nil {
					return e
				}
			}
			return nil
		})
		if e != nil {
			return e
		}
	}
	if e = backend.Close(); e != nil {
		return e
	}
	closed = true
	// Verify the destination is not in use before replacing any existing metadata.
	if _, e = os.Stat(dbPath); e == nil {
		check, e := bolt.Open(dbPath, 0600, &bolt.Options{Timeout: time.Second})
		if e != nil {
			return e
		}
		_ = check.Close()
	} else if !os.IsNotExist(e) {
		return e
	}
	if e = os.Rename(staged, dbPath); e != nil {
		return e
	}
	return nil
}
