package fbhttp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/runner"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/spf13/afero"
	bolt "go.etcd.io/bbolt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type UploadInfo struct {
	ID        string     `json:"id"`
	Path      string     `json:"path"`
	Name      string     `json:"name"`
	Length    int64      `json:"length"`
	Offset    int64      `json:"offset"`
	Status    string     `json:"status"`
	Scan      ScanResult `json:"scan"`
	Message   string     `json:"message,omitempty"`
	SHA256    string     `json:"sha256,omitempty"`
	PrefixSHA string     `json:"prefixSha256,omitempty"`
	Modified  string     `json:"modified,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
	ExpiresAt time.Time  `json:"expiresAt"`
	CanRetry  bool       `json:"canRetry"`
}
type UploadOptions struct {
	RequestID, PublicSealHash string
	RequestGeneration         int
	KeepBoth                  bool
	ExpectedVersion           *files.FileVersion
}
type uploadRecord struct {
	RequestID, PublicSealHash  string
	RequestGeneration          int
	ClientKey, ClientPath      string
	APIID                      string
	Boundary, BoundaryIdentity string
	RequireScan                bool
	FollowExternal             bool
	UploadInfo
	OwnerID                             uint
	Scope, Stage, Token, ExpectedSHA256 string
	Before                              files.FileVersion
	HashState                           []byte
	FileMode                            os.FileMode
}
type uploadEntry struct {
	// Admission and listing see only committed offsets. Neither operation should
	// have to wait for the slowest streaming request on the server.
	checkpoint atomic.Pointer[uploadRecord]
	mu         sync.Mutex
	record     uploadRecord
	cancel     context.CancelFunc
}

func (e *uploadEntry) checkpointRecord() uploadRecord {
	if r := e.checkpoint.Load(); r != nil {
		return *r
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.record
}

type UploadManager struct {
	patching             map[uint]int
	requestGate          sync.RWMutex
	product              *featureRuntime
	mu, admit            sync.Mutex
	entries              map[string]*uploadEntry
	journal              *bolt.DB
	instance             string
	store                *storage.Storage
	server               *settings.Server
	ctx                  context.Context
	cancel               context.CancelFunc
	workers              sync.WaitGroup
	wake                 chan struct{}
	closeOnce, startOnce sync.Once
}

var uploadBucket = []byte("uploads-v1")
var ErrUploadBusy = errors.New("owner upload concurrency limit reached")
var ErrUploadExpired = errors.New("upload has expired")
var ErrUploadState = errors.New("upload is not accepting this operation")
var ErrUploadLength = errors.New("upload exceeds its declared length")
var ErrUploadStorage = errors.New("insufficient space or unfinished-upload quota exceeded")

func randomUploadID() (string, error) {
	b := make([]byte, 16)
	_, e := rand.Read(b)
	return hex.EncodeToString(b), e
}
func validUploadID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, e := hex.DecodeString(id)
	return e == nil && id == strings.ToLower(id)
}
func sessionHasStaging(status string) bool {
	return status != "ready" && status != "cancelled" && status != "expired" && status != "rejected"
}
func safeStagingRecord(r uploadRecord) bool {
	return !files.IsPrivatePath(r.Path) && r.Path == filepath.Clean(r.Path) && strings.HasPrefix(r.Path, "/") && r.Stage == filepath.Join(filepath.Dir(r.Path), files.StagingDirectory, r.Token+".part") && !strings.ContainsAny(r.Token, "/\\.")
}
func recoveryFs(r uploadRecord) afero.Fs {
	return files.InternalFs(files.NewFs(afero.NewOsFs(), r.Scope, r.FollowExternal && r.APIID == "" && r.RequestID == ""))
}

// Retired credentials can be purged while private stages still need cleanup.
// Preserve the original boundary even when the credential ceases to exist.
func loadUploadBoundary(tx *bolt.Tx, r *uploadRecord) {
	if r.RequestID != "" {
		if v, err := loadRequest(tx, r.RequestID); err == nil && v.Owner == r.OwnerID && v.Scope == r.Scope {
			r.Boundary, r.BoundaryIdentity = v.Destination, v.Identity
		}
	} else if r.APIID != "" {
		if c, err := loadCredential(tx, r.APIID); err == nil && c.Owner == r.OwnerID && c.Root == r.Scope {
			r.Boundary, r.BoundaryIdentity = c.Path, c.Identity
		}
	}
}

func (m *UploadManager) recordFs(r uploadRecord) afero.Fs {
	if m.product != nil {
		if d, e := m.dataFor(r); e == nil {
			return files.InternalFs(d.user.Fs)
		}
	}
	fs := recoveryFs(r)
	if r.RequestID == "" && r.APIID == "" {
		return fs
	}
	// Recovery starts before feature policies are attached. A revoked token or
	// request still constrains cleanup to its original directory.
	if r.Boundary != "" && insidePath(r.Boundary, r.Path) {
		if info, err := fs.Stat(r.Boundary); err == nil && info.IsDir() && (r.BoundaryIdentity == "" || r.BoundaryIdentity == files.StableIdentity(info)) {
			if m.product != nil {
				if owner, err := m.product.ownerData(r.OwnerID, r.Scope); err == nil {
					fs = files.InternalFs(owner.user.Fs)
				}
			}
			return files.WithBoundary(fs, r.Boundary)
		}
	}
	// An unidentifiable destination must never be truncated or unlinked.
	return afero.NewReadOnlyFs(fs)
}
func (m *UploadManager) staged(r uploadRecord, fs afero.Fs) *files.StagedFile {
	return &files.StagedFile{Fs: files.InternalFs(fs), Path: r.Stage, Destination: r.Path, Token: r.Token, Before: r.Before, FileMode: r.FileMode}
}
func NewUploadManager(path string, store *storage.Storage, server *settings.Server, start bool) (*UploadManager, error) {
	db, e := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if e != nil {
		return nil, e
	}
	if e = os.Chmod(path, 0600); e != nil {
		db.Close()
		return nil, e
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &UploadManager{entries: map[string]*uploadEntry{}, journal: db, store: store, server: server, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 8)}
	e = db.Update(func(tx *bolt.Tx) error {
		b, e := tx.CreateBucketIfNotExists([]byte("metadata"))
		if e != nil {
			return e
		}
		m.instance = string(b.Get([]byte("instance")))
		if m.instance == "" {
			m.instance, e = randomUploadID()
			if e != nil {
				return e
			}
			if e = b.Put([]byte("instance"), []byte(m.instance)); e != nil {
				return e
			}
		}
		_, e = tx.CreateBucketIfNotExists(uploadBucket)
		if e != nil {
			return e
		}
		return productInit(tx)
	})
	if e == nil {
		e = db.View(func(tx *bolt.Tx) error {
			return tx.Bucket(uploadBucket).ForEach(func(k, v []byte) error {
				var r uploadRecord
				if e := json.Unmarshal(v, &r); e != nil {
					return e
				}
				if !validUploadID(r.ID) || r.ID != string(k) || r.Token != m.instance+"-"+r.ID || !filepath.IsAbs(r.Scope) || !safeStagingRecord(r) || r.Offset < 0 || r.Length < 0 || r.Offset > r.Length {
					return fmt.Errorf("invalid upload journal record")
				}
				if r.Boundary == "" {
					loadUploadBoundary(tx, &r)
				}
				entry := &uploadEntry{record: r}
				entry.checkpoint.Store(&r)
				m.entries[r.ID] = entry
				return nil
			})
		})
	}
	if e != nil {
		cancel()
		db.Close()
		return nil, e
	}
	for _, entry := range m.snapshot() {
		entry.mu.Lock()
		if e = m.recoverEntry(entry); e != nil {
			r := entry.record
			r.Status = "failed"
			r.CanRetry = false
			r.Message = "Upload recovery needs attention; existing destination was preserved"
			log.Printf("upload recovery %s: %v", r.ID, e)
			e = m.save(entry, r)
		}
		entry.mu.Unlock()
		if e != nil {
			m.Close()
			return nil, e
		}
	}
	if start {
		m.Start()
	}
	return m, nil
}
func (m *UploadManager) snapshot() []*uploadEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*uploadEntry, 0, len(m.entries))
	for _, e := range m.entries {
		out = append(out, e)
	}
	return out
}
func (m *UploadManager) entry(id string) (*uploadEntry, error) {
	if !validUploadID(id) {
		return nil, os.ErrNotExist
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[id]
	if e == nil {
		return nil, os.ErrNotExist
	}
	return e, nil
}
func (m *UploadManager) save(entry *uploadEntry, r uploadRecord) error {
	hash := sha256.New()
	if hash.(encoding.BinaryUnmarshaler).UnmarshalBinary(r.HashState) == nil {
		r.PrefixSHA = hex.EncodeToString(hash.Sum(nil))
	}
	v, e := json.Marshal(r)
	if e != nil {
		return e
	}
	if e = m.journal.Update(func(tx *bolt.Tx) error {
		if r.RequestID != "" && entry.record.ID != "" && (entry.record.Offset != r.Offset || (entry.record.Status != r.Status && (r.Status == "uploading" || r.Status == "paused"))) {
			if _, err := validRequestSession(tx, r); err != nil {
				return err
			}
		}
		if e := updateRequestAccounting(tx, r); e != nil {
			return e
		}
		return tx.Bucket(uploadBucket).Put([]byte(r.ID), v)
	}); e != nil {
		return e
	}
	entry.record = r
	entry.checkpoint.Store(&r)
	if m.product != nil {
		m.product.uploadAccounting(r)
	}
	return nil
}
func (m *UploadManager) remove(entry *uploadEntry) error {
	r := entry.record
	r.Status = "expired"
	if e := m.journal.Update(func(tx *bolt.Tx) error {
		if e := updateRequestAccounting(tx, r); e != nil {
			return e
		}
		return tx.Bucket(uploadBucket).Delete([]byte(r.ID))
	}); e != nil {
		return e
	}
	m.mu.Lock()
	delete(m.entries, entry.record.ID)
	m.mu.Unlock()
	entry.record = r
	entry.checkpoint.Store(&r)
	if m.product != nil {
		m.product.uploadAccounting(entry.record)
		if d, e := m.dataFor(entry.record); e == nil {
			if err := m.product.recordUploadScan(d, entry.record); err != nil {
				log.Printf("expired upload quarantine update failed (%T)", err)
			}
		}
	}
	return nil
}
func (m *UploadManager) notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *UploadManager) Close() {
	m.closeOnce.Do(func() {
		m.cancel()
		m.workers.Wait()
		for _, e := range m.snapshot() {
			e.mu.Lock()
			files.ReleaseWrite(recoveryFs(e.record), e.record.Path, e.record.Token)
			e.mu.Unlock()
		}
		_ = m.journal.Close()
	})
}
func (m *UploadManager) dataFor(r uploadRecord) (*data, error) {
	set, e := m.store.Settings.Get()
	if e != nil {
		return nil, e
	}
	u, e := m.store.Users.Get(m.server.Root, m.server.FollowExternalSymlinks, r.OwnerID)
	if e != nil {
		return nil, e
	}
	base := files.BasePath(u.Fs)
	if base == nil || filepath.Clean(afero.FullBaseFsPath(base, "/")) != r.Scope {
		return nil, fmt.Errorf("upload owner's scope changed")
	}
	d := &data{Runner: &runner.Runner{Enabled: m.server.EnableExec, Settings: set}, settings: set, server: m.server, store: m.store, user: u, features: m.product}
	if r.APIID != "" {
		if e = bindStoredCredential(d, m.journal, r.APIID); e != nil {
			return nil, e
		}
	}
	if m.product != nil {
		m.product.attach(d)
	}
	if e = m.requestStillValid(r, d); e != nil {
		return nil, e
	}
	return d, nil
}
func (m *UploadManager) access(e *uploadEntry, d *data, write bool) error {
	return uploadAccess(e.record, d, write)
}
func uploadAccess(r uploadRecord, d *data, write bool) error {
	if r.Status == "expired" || (d.apiCredential != nil && (d.apiCredential.ID == "" || r.APIID != d.apiCredential.ID)) {
		return os.ErrNotExist
	}
	if r.OwnerID != d.user.ID && (write || !d.user.Perm.Admin) {
		return os.ErrNotExist
	}
	if !sameScope(d, r.Scope) || !d.CheckRules(r.Path) {
		return os.ErrPermission
	}
	if !write {
		return nil
	}
	base := files.BasePath(d.user.Fs)
	if !d.user.Perm.Create || !d.Check(r.Path) || base == nil || filepath.Clean(afero.FullBaseFsPath(base, "/")) != r.Scope || (r.Before.Exists && !d.user.Perm.Modify) {
		return os.ErrPermission
	}
	return nil
}
func (m *UploadManager) recoverCommit(e *uploadEntry, fs afero.Fs) (bool, error) {
	r := e.record
	if _, err := fs.Stat(r.Stage); !os.IsNotExist(err) {
		return false, err
	}
	f, err := fs.Open(r.Path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil {
		return false, err
	}
	if i.Size() != r.Length {
		return false, nil
	}
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return false, err
	}
	if hex.EncodeToString(hash.Sum(nil)) != r.SHA256 {
		return false, nil
	}
	r.Status = "ready"
	r.CanRetry = false
	r.Message = "Publication recovered after restart"
	r.UpdatedAt = time.Now()
	if err = m.save(e, r); err != nil {
		return false, err
	}
	files.ReleaseWrite(fs, r.Path, r.Token)
	return true, nil
}
func (m *UploadManager) recoverEntry(e *uploadEntry) (err error) {
	r := e.record
	fs := m.recordFs(r)
	if r.Status == "cancelled" {
		err := fs.Remove(r.Stage)
		if os.IsNotExist(err) {
			err = nil
		}
		return err
	}
	if !sessionHasStaging(r.Status) {
		return nil
	}
	if err := files.ReserveWrite(fs, r.Path, r.Token); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			files.ReleaseWrite(fs, r.Path, r.Token)
		}
	}()
	if r.Status == "committing" {
		if ok, err := m.recoverCommit(e, fs); ok || err != nil {
			return err
		}
		r = e.record
	}
	if version, err := files.Version(fs, r.Stage); err != nil || !version.Exists {
		if err != nil {
			return err
		}
		return os.ErrNotExist
	}
	if err := files.ReconcileUpload(fs, r.Stage, r.Offset); err != nil {
		return err
	}
	f, err := fs.OpenFile(r.Stage, os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil {
		return err
	}
	if i.Size() < r.Offset {
		return fmt.Errorf("stage is shorter than acknowledged offset")
	}
	if i.Size() > r.Offset {
		if err = f.Truncate(r.Offset); err != nil {
			return err
		}
		if err = f.Sync(); err != nil {
			return err
		}
	}
	hash := sha256.New()
	if err = hash.(encoding.BinaryUnmarshaler).UnmarshalBinary(r.HashState); err != nil {
		return err
	}
	if r.Status == "scanning" || r.Status == "committing" {
		r.Status = "received"
		r.Scan = ScanResult{Status: "pending", Message: "Processing resumes after restart"}
		return m.save(e, r)
	}
	// 3.3.1 recorded the SHA-256 state but no prefix digest. Backfill it
	// before clients can reselect a file, without rereading the staged bytes.
	if r.PrefixSHA == "" {
		return m.save(e, r)
	}
	return nil
}
func (m *UploadManager) capacity(fs afero.Fs, parent string, required int64, reserve uint64) error {
	if required < 0 {
		return ErrUploadStorage
	}
	if files.IsVirtual(fs) {
		return files.BackendCapacity(fs, required, reserve)
	}
	base := files.BasePath(fs)
	if base == nil {
		return nil
	}
	usage, e := disk.Usage(afero.FullBaseFsPath(base, parent))
	if e != nil {
		return e
	}
	if uint64(required) > usage.Free || reserve > usage.Free-uint64(required) {
		return ErrUploadStorage
	}
	return nil
}
func (m *UploadManager) Create(d *data, path string, length int64, overwrite bool, modified, expectedSHA string, options ...UploadOptions) (UploadInfo, error) {
	var option UploadOptions
	if len(options) > 0 {
		option = options[0]
	}
	apiID, boundary, identity := "", "", ""
	if d.apiCredential != nil {
		apiID = d.apiCredential.ID
		boundary, identity = d.apiCredential.Path, d.apiCredential.Identity
		if d.apiCredential.MaxUploadBytes > 0 && length > d.apiCredential.MaxUploadBytes {
			return UploadInfo{}, files.ErrCapacity
		}
	}
	if !utf8.ValidString(path) || strings.ContainsRune(path, 0) || !utf8.ValidString(modified) {
		return UploadInfo{}, os.ErrInvalid
	}
	if length < 0 || length > math.MaxInt64-1 {
		return UploadInfo{}, ErrUploadLength
	}
	expectedSHA = strings.ToLower(expectedSHA)
	if expectedSHA != "" {
		b, e := hex.DecodeString(expectedSHA)
		if e != nil || len(b) != 32 {
			return UploadInfo{}, fmt.Errorf("invalid expected SHA-256: %w", os.ErrInvalid)
		}
		if length == 0 && expectedSHA != hex.EncodeToString(sha256.New().Sum(nil)) {
			return UploadInfo{}, fmt.Errorf("upload SHA-256 mismatch: %w", os.ErrInvalid)
		}
	}
	path = filepath.Clean("/" + path)
	if path == "/" || !d.user.Perm.Create || !d.Check(path) {
		return UploadInfo{}, os.ErrPermission
	}
	m.admit.Lock()
	defer m.admit.Unlock()
	requestedPath := path
	if d.idempotency != "" {
		for _, entry := range m.snapshot() {
			old := entry.checkpointRecord()
			if old.OwnerID != d.user.ID || old.APIID != apiID || old.Scope != scopeOf(d) || old.ClientKey != d.idempotency || old.RequestID != option.RequestID || old.Status == "cancelled" || old.Status == "expired" {
				continue
			}
			if old.ClientPath != path || old.Length != length || old.ExpectedSHA256 != expectedSHA || old.Modified != modified {
				return UploadInfo{}, files.ErrWriteConflict
			}
			if time.Now().After(old.ExpiresAt) {
				return UploadInfo{}, ErrUploadExpired
			}
			if err := uploadAccess(old, d, true); err != nil {
				return UploadInfo{}, err
			}
			return old.UploadInfo, nil
		}
	}
	if option.RequestID != "" {
		m.requestGate.RLock()
		defer m.requestGate.RUnlock()
		if err := m.journal.View(func(tx *bolt.Tx) error {
			v, err := loadRequest(tx, option.RequestID)
			if err != nil {
				return err
			}
			boundary, identity = v.Destination, v.Identity
			return v.checkAdmission(d.user.ID, scopeOf(d), path, option.RequestGeneration, length)
		}); err != nil {
			return UploadInfo{}, err
		}
	}
	before, e := files.Version(d.user.Fs, path)
	if e != nil {
		return UploadInfo{}, e
	}
	if before.Exists && !option.KeepBoth && (!overwrite || !d.user.Perm.Modify) {
		return UploadInfo{}, files.ErrWriteConflict
	}
	base := files.BasePath(d.user.Fs)
	if base == nil {
		return UploadInfo{}, fmt.Errorf("durable upload requires filesystem scope")
	}
	if option.KeepBoth {
		if before.Exists || files.WriteReserved(d.user.Fs, path) {
			path, e = keepBothPath(d.user.Fs, path)
			if e != nil {
				return UploadInfo{}, e
			}
		}
		if !d.Check(path) {
			return UploadInfo{}, os.ErrPermission
		}
		before, e = files.Version(d.user.Fs, path)
		if e != nil {
			return UploadInfo{}, e
		}
		if before.Exists {
			return UploadInfo{}, files.ErrWriteConflict
		}
	}
	if option.ExpectedVersion != nil && !option.KeepBoth && before != *option.ExpectedVersion {
		return UploadInfo{}, files.ErrWriteConflict
	}
	if m.product != nil {
		if err := m.product.admitQuota(d, path, length); err != nil {
			return UploadInfo{}, err
		}
	}
	tus, clam := d.settings.Tus, d.settings.ClamAV
	settings.NormalizeTransfers(&tus, &clam)
	count := 0
	var pending, volumeRemaining int64
	parent := filepath.Dir(path)
	target, err := d.user.Fs.Stat(parent)
	for os.IsNotExist(err) && parent != "/" {
		parent = filepath.Dir(parent)
		target, err = d.user.Fs.Stat(parent)
	}
	entries := m.snapshot()
	if len(entries) >= 10000 {
		return UploadInfo{}, fmt.Errorf("clear completed upload history before creating more sessions: %w", ErrUploadStorage)
	}
	for _, entry := range entries {
		r := entry.checkpointRecord()
		if sessionHasStaging(r.Status) {
			count++
			if r.Length > math.MaxInt64-pending {
				return UploadInfo{}, ErrUploadStorage
			}
			pending += r.Length
			if i, err := recoveryFs(r).Stat(filepath.Dir(r.Stage)); err != nil || target == nil || files.DeviceID(i) == files.DeviceID(target) {
				if r.Length-r.Offset > math.MaxInt64-volumeRemaining {
					return UploadInfo{}, ErrUploadStorage
				}
				volumeRemaining += r.Length - r.Offset
			}
		}
	}
	if count >= tus.MaxActiveUploads || (tus.MaxPendingBytes > 0 && (length > tus.MaxPendingBytes || pending > tus.MaxPendingBytes-length)) || volumeRemaining > math.MaxInt64-length {
		return UploadInfo{}, ErrUploadStorage
	}
	if err != nil {
		return UploadInfo{}, err
	}
	if e = m.capacity(d.user.Fs, parent, length+volumeRemaining, tus.ReserveBytes); e != nil {
		return UploadInfo{}, e
	}
	id, e := randomUploadID()
	if e != nil {
		return UploadInfo{}, e
	}
	token := m.instance + "-" + id
	s, f, e := files.NewStagedFile(d.user.Fs, path, token, d.settings.FileMode, d.settings.DirMode)
	if e != nil {
		return UploadInfo{}, e
	}
	abort := func(err error) (UploadInfo, error) { _ = f.Close(); _ = s.Abort(); return UploadInfo{}, err }
	if e = files.PrepareUpload(d.user.Fs, s.Path, length); e != nil {
		return abort(e)
	}
	if s.Before != before {
		return abort(files.ErrWriteConflict)
	}

	if e = f.Sync(); e != nil {
		return abort(e)
	}
	if e = f.Close(); e != nil {
		return abort(e)
	}
	now := time.Now()
	r := uploadRecord{UploadInfo: UploadInfo{ID: id, Path: path, Name: filepath.Base(path), Length: length, Status: "uploading", Scan: ScanResult{Status: "pending"}, Modified: modified, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Duration(tus.RetentionHours) * time.Hour)}, FollowExternal: d.server.FollowExternalSymlinks, OwnerID: d.user.ID, Scope: filepath.Clean(afero.FullBaseFsPath(base, "/")), Stage: s.Path, Token: token, Before: before, FileMode: d.settings.FileMode, ExpectedSHA256: expectedSHA}
	r.APIID, r.Boundary, r.BoundaryIdentity = apiID, boundary, identity
	r.ClientKey = d.idempotency
	r.ClientPath = requestedPath
	r.RequestID = option.RequestID
	r.RequestGeneration = option.RequestGeneration
	r.PublicSealHash = option.PublicSealHash
	hash := sha256.New()
	r.HashState, _ = hash.(encoding.BinaryMarshaler).MarshalBinary()
	if length == 0 {
		r.Status = "received"
		r.SHA256 = hex.EncodeToString(hash.Sum(nil))
	}
	entry := &uploadEntry{}
	if e = m.save(entry, r); e != nil {
		return abort(e)
	}
	m.mu.Lock()
	m.entries[id] = entry
	m.mu.Unlock()
	m.notify()
	return entry.checkpointRecord().UploadInfo, nil
}
func (m *UploadManager) Info(id string, d *data) (UploadInfo, error) {
	e, err := m.entry(id)
	if err != nil {
		return UploadInfo{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err = m.access(e, d, false); err != nil {
		return UploadInfo{}, err
	}
	if e.record.Status == "committing" {
		_, _ = m.recoverCommit(e, m.recordFs(e.record))
	}
	return e.record.UploadInfo, nil
}
func (m *UploadManager) List(d *data) []UploadInfo {
	out := []UploadInfo{}
	for _, e := range m.snapshot() {
		r := e.checkpointRecord()
		if r.OwnerID == d.user.ID && uploadAccess(r, d, false) == nil {
			out = append(out, r.UploadInfo)
		}
	}
	return out
}

// Limit live streams per owner across browser tabs, API credentials and inbox
// links. Paused and disconnected sessions occupy no stream slots.
func (m *UploadManager) startPatch(owner uint, limit int) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.patching == nil {
		m.patching = make(map[uint]int)
	}
	if m.patching[owner] >= limit {
		return nil, ErrUploadBusy
	}
	m.patching[owner]++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.patching[owner]--
		if m.patching[owner] == 0 {
			delete(m.patching, owner)
		}
	}, nil
}
func (m *UploadManager) Patch(id string, d *data, offset int64, body io.Reader, bodyLength int64) (UploadInfo, error) {
	e, err := m.entry(id)
	if err != nil {
		return UploadInfo{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err = m.access(e, d, true); err != nil {
		return UploadInfo{}, err
	}
	r := e.record
	if time.Now().After(r.ExpiresAt) {
		return r.UploadInfo, ErrUploadExpired
	}
	if r.Status != "uploading" && r.Status != "paused" {
		return r.UploadInfo, ErrUploadState
	}
	if offset != r.Offset {
		return r.UploadInfo, files.ErrWriteConflict
	}
	remaining := r.Length - offset
	if remaining < 0 || bodyLength > remaining {
		return r.UploadInfo, ErrUploadLength
	}
	tus, clam := d.settings.Tus, d.settings.ClamAV
	settings.NormalizeTransfers(&tus, &clam)
	release, err := m.startPatch(r.OwnerID, tus.ConcurrentUploads)
	if err != nil {
		return r.UploadInfo, err
	}
	defer release()
	needed := remaining
	if bodyLength >= 0 {
		needed = bodyLength
	}
	if err = m.capacity(d.user.Fs, filepath.Dir(r.Path), needed, tus.ReserveBytes); err != nil {
		return r.UploadInfo, err
	}
	if err = files.ReconcileUpload(d.user.Fs, r.Stage, r.Offset); err != nil {
		return r.UploadInfo, err
	}
	f, err := files.InternalFs(d.user.Fs).OpenFile(r.Stage, os.O_RDWR, 0600)
	if err != nil {
		return r.UploadInfo, err
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil {
		return r.UploadInfo, err
	}
	if i.Size() < offset {
		return r.UploadInfo, io.ErrUnexpectedEOF
	}
	if i.Size() > offset {
		if err = f.Truncate(offset); err != nil {
			return r.UploadInfo, err
		}
	}
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return r.UploadInfo, err
	}
	hash := sha256.New()
	if err = hash.(encoding.BinaryUnmarshaler).UnmarshalBinary(r.HashState); err != nil {
		return r.UploadInfo, err
	}
	rollback := func(err error) (UploadInfo, error) { _ = f.Truncate(offset); _ = f.Sync(); return r.UploadInfo, err }
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(body, remaining+1))
	if err != nil {
		return rollback(err)
	}
	if n > remaining {
		return rollback(ErrUploadLength)
	}
	if bodyLength >= 0 && n != bodyLength {
		return rollback(io.ErrUnexpectedEOF)
	}
	if err = f.Sync(); err != nil {
		return rollback(err)
	}
	if err = f.Close(); err != nil {
		return r.UploadInfo, err
	}
	r.Offset += n
	r.UpdatedAt = time.Now()
	r.ExpiresAt = r.UpdatedAt.Add(time.Duration(tus.RetentionHours) * time.Hour)
	r.HashState, err = hash.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return e.record.UploadInfo, err
	}
	r.Status = "uploading"
	if r.Offset == r.Length {
		r.SHA256 = hex.EncodeToString(hash.Sum(nil))
		r.Status = "received"
		r.Scan = ScanResult{Status: "pending"}
		if r.ExpectedSHA256 != "" && r.SHA256 != r.ExpectedSHA256 {
			r.Status = "failed"
			r.CanRetry = false
			r.Message = "SHA-256 mismatch; destination was preserved"
		}
	}
	if err = m.save(e, r); err != nil {
		return e.record.UploadInfo, err
	}
	if err = files.AcknowledgeUpload(d.user.Fs, r.Stage, r.Offset); err != nil {
		log.Printf("object upload acknowledgement cleanup: %v", err)
	}
	m.notify()
	if r.Status == "failed" {
		return e.record.UploadInfo, fmt.Errorf("upload SHA-256 mismatch: %w", os.ErrInvalid)
	}
	return e.record.UploadInfo, nil
}
func (m *UploadManager) Pause(id string, d *data, resume bool) (UploadInfo, error) {
	e, err := m.entry(id)
	if err != nil {
		return UploadInfo{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err = m.access(e, d, true); err != nil {
		return UploadInfo{}, err
	}
	r := e.record
	if time.Now().After(r.ExpiresAt) {
		return r.UploadInfo, ErrUploadExpired
	}
	if r.Status != "uploading" && r.Status != "paused" {
		return r.UploadInfo, ErrUploadState
	}
	r.Status = "paused"
	if resume {
		r.Status = "uploading"
	}
	r.UpdatedAt = time.Now()
	tus, clam := d.settings.Tus, d.settings.ClamAV
	settings.NormalizeTransfers(&tus, &clam)
	r.ExpiresAt = r.UpdatedAt.Add(time.Duration(tus.RetentionHours) * time.Hour)
	return r.UploadInfo, m.save(e, r)
}
func (m *UploadManager) Retry(id string, d *data) (UploadInfo, error) {
	e, err := m.entry(id)
	if err != nil {
		return UploadInfo{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err = m.access(e, d, true); err != nil {
		return UploadInfo{}, err
	}
	r := e.record
	if !r.CanRetry || r.Status != "failed" || r.Offset != r.Length {
		return r.UploadInfo, ErrUploadState
	}
	if time.Now().After(r.ExpiresAt) {
		return r.UploadInfo, ErrUploadExpired
	}
	r.Status = "received"
	r.Scan = ScanResult{Status: "pending"}
	r.CanRetry = false
	r.Message = ""
	r.UpdatedAt = time.Now()
	err = m.save(e, r)
	m.notify()
	return r.UploadInfo, err
}
func (m *UploadManager) Cancel(id string, d *data) error {
	e, err := m.entry(id)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err = m.access(e, d, false); err != nil {
		return err
	}
	if e.record.Status == "committing" {
		_, err = m.recoverCommit(e, m.recordFs(e.record))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	r := e.record
	if r.Status == "ready" {
		return ErrUploadState
	}
	if !safeStagingRecord(r) {
		return os.ErrPermission
	}
	if e.cancel != nil {
		e.cancel()
	}
	r.Status = "cancelled"
	r.CanRetry = false
	r.Message = "Upload cancelled; existing destination was preserved"
	if err = m.save(e, r); err != nil {
		return err
	}
	fs := m.recordFs(r)
	defer files.ReleaseWrite(fs, r.Path, r.Token)
	if m.product != nil {
		if scanErr := m.product.recordUploadScan(d, r); scanErr != nil {
			log.Printf("cancelled upload quarantine update failed (%T)", scanErr)
		}
	}
	err = fs.Remove(r.Stage)
	if os.IsNotExist(err) {
		err = nil
	}
	return err
}
func (m *UploadManager) Dismiss(id string, d *data) error {
	e, err := m.entry(id)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err = m.access(e, d, false); err != nil {
		return err
	}
	if sessionHasStaging(e.record.Status) {
		return ErrUploadState
	}
	if e.record.Status == "cancelled" {
		if err = m.recordFs(e.record).Remove(e.record.Stage); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return m.remove(e)
}

// PrepareObjectBackup is used by the offline native export command. It seals
// acknowledged prefixes only; destinations and upload completion states stay put.
func (m *UploadManager) PrepareObjectBackup() error {
	for _, entry := range m.snapshot() {
		entry.mu.Lock()
		r := entry.record
		if sessionHasStaging(r.Status) && safeStagingRecord(r) {
			fs := m.recordFs(r)
			if files.IsVirtual(fs) {
				if e := files.ReconcileUpload(fs, r.Stage, r.Offset); e != nil {
					entry.mu.Unlock()
					return e
				}
				if e := files.CompleteUpload(fs, r.Stage, r.Offset); e != nil {
					entry.mu.Unlock()
					return e
				}
			}
		}
		entry.mu.Unlock()
	}
	return nil
}
