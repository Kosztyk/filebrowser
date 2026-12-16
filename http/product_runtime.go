package fbhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/runner"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/users"
	"github.com/spf13/afero"
	bolt "go.etcd.io/bbolt"
)

var productBuckets = []string{"activity-v1", "trash-v1", "security-v1", "quarantine-v1", "catalog-meta-v1", "marks-v1", "requests-v1", "request-uploads-v1", "api-tokens-v1", "storage-v1", "moves-v1", "security-blocks-v1", "staged-security-v1"}

func productInit(tx *bolt.Tx) error {
	for _, n := range productBuckets {
		if _, e := tx.CreateBucketIfNotExists([]byte(n)); e != nil {
			return e
		}
	}
	return nil
}
func scopeOf(d *data) string {
	if d.user == nil {
		return ""
	}
	return filepath.Clean(d.user.FullPath("/"))
}
func sameScope(d *data, scope string) bool { return scopeOf(d) == filepath.Clean(scope) }
func insidePath(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	return path == root || strings.HasPrefix(path, strings.TrimRight(root, string(filepath.Separator))+string(filepath.Separator))
}
func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	defer r.Body.Close()
	dec := json.NewDecoder(r.Body)
	if e := dec.Decode(v); e != nil {
		return e
	}
	return nil
}
func putJSON(tx *bolt.Tx, bucket, key string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	return tx.Bucket([]byte(bucket)).Put([]byte(key), b)
}
func getJSON(tx *bolt.Tx, bucket, key string, v any) error {
	b := tx.Bucket([]byte(bucket))
	if b == nil || b.Get([]byte(key)) == nil {
		return os.ErrNotExist
	}
	return json.Unmarshal(b.Get([]byte(key)), v)
}
func pageSize(r *http.Request, def int) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if n < 1 || n > 500 {
		return def
	}
	return n
}
func (f *featureRuntime) initializeProduct() error {
	f.quotaTrack = map[uint]*quotaTracker{}
	f.quotaUploads = map[string]quotaUpload{}
	if e := f.m.journal.Update(productInit); e != nil {
		return e
	}
	f.m.product = f
	for _, entry := range f.m.snapshot() {
		entry.mu.Lock()
		f.recoverQuarantine(entry)
		f.uploadAccounting(entry.record)
		entry.mu.Unlock()
	}
	return f.recoverMoves()
}
func (f *featureRuntime) attach(d *data) {
	if d == nil || d.user == nil {
		return
	}
	cfg := d.settings.Product.Effective()
	fs := files.WithoutPolicy(d.user.Fs)
	d.user.Fs = files.WithPolicy(fs, &files.Policy{
		History: files.HistoryPolicy{Days: cfg.HistoryDays, Versions: cfg.HistoryVersions, Bytes: cfg.HistoryBytes},
		Grow:    func(path string, n int64) (func(int64), error) { return f.accountGrowth(d, path, n) },
		Move: func(source, destination string) (func(bool) error, error) {
			return f.prepareMove(d, source, destination)
		},
		Read: func(path string) error { return ensureReadable(d, path) },
		Publish: func(fs afero.Fs, stage, dest string, before files.FileVersion) error {
			if err := f.checkPublication(d, fs, stage, dest, before); err != nil {
				return err
			}
			if d.apiCredential != nil {
				return f.recheckTokenWrite(d, dest, before.Exists)
			}
			return nil
		},
		Changed: func(c files.Change) { f.fileChanged(d, c) },
	})
}

type Activity struct {
	ID       string    `json:"id"`
	Owner    uint      `json:"owner"`
	Scope    string    `json:"-"`
	Kind     string    `json:"kind"`
	Path     string    `json:"path,omitempty"`
	Previous string    `json:"previous,omitempty"`
	Message  string    `json:"message,omitempty"`
	JobID    string    `json:"jobId,omitempty"`
	Bytes    int64     `json:"bytes,omitempty"`
	At       time.Time `json:"at"`
}
type storedActivity struct {
	Activity
	Scope string
}

func (f *featureRuntime) activity(a Activity) {
	a.At = time.Now().UTC()
	if len(a.Message) > 400 {
		a.Message = a.Message[:400]
	}
	e := f.m.journal.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("activity-v1"))
		seq, e := b.NextSequence()
		if e != nil {
			return e
		}
		a.ID = fmt.Sprintf("%020d", seq)
		if b.Stats().KeyN >= 100000 {
			c := b.Cursor()
			for n := 0; n < 1000; n++ {
				k, _ := c.First()
				if k == nil {
					break
				}
				if e = c.Delete(); e != nil {
					return e
				}
			}
		}
		return putJSON(tx, "activity-v1", a.ID, storedActivity{a, a.Scope})
	})
	if e != nil {
		log.Printf("activity checkpoint: %v", e)
	}
}
func (f *featureRuntime) fileChanged(d *data, c files.Change) {
	if files.IsPrivatePath(c.Previous) && !files.IsPrivatePath(c.Path) {
		key := credentialHash(filepath.Join(scopeOf(d), c.Previous))
		var cached stageScan
		if f.m.journal.View(func(tx *bolt.Tx) error { return getJSON(tx, "staged-security-v1", key, &cached) }) == nil && cached.Policy == scanPolicy(d) {
			if version, e := files.Version(d.user.Fs, c.Path); e == nil && sameScannedContents(cached.Version, version) {
				_ = f.saveSecurity(FileSecurity{Path: filepath.ToSlash(c.Path), Owner: d.user.ID, Scope: scopeOf(d), Version: version, Scan: cached.Scan, Checked: time.Now().UTC(), Policy: cached.Policy, Current: true})
			}
			_ = f.m.journal.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("staged-security-v1")).Delete([]byte(key)) })
		}
	}

	if files.IsPrivatePath(c.Path) {
		if c.Previous == "" || files.IsPrivatePath(c.Previous) {
			return
		}
		c.Path = c.Previous
		c.Previous = ""
		c.Kind = "delete"
	}
	if files.IsPrivatePath(c.Previous) {
		c.Previous = ""
		c.Kind = "publish"
	}
	f.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: c.Kind, Path: filepath.ToSlash(c.Path), Previous: filepath.ToSlash(c.Previous), Bytes: c.Bytes})
	// Metadata consumers reconcile these durable mutation events. No file content
	// or private staging name is placed in the activity stream.
}

var activityHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if d.features == nil {
		return http.StatusServiceUnavailable, nil
	}
	out := []Activity{}
	cursor := r.URL.Query().Get("cursor")
	kind := r.URL.Query().Get("kind")
	limit := pageSize(r, 100)
	next := ""
	e := d.features.m.journal.View(func(tx *bolt.Tx) error {
		c := tx.Bucket([]byte("activity-v1")).Cursor()
		k, v := c.Last()
		if cursor != "" {
			k, _ = c.Seek([]byte(cursor))
			if k == nil {
				k, v = c.Last()
			} else {
				k, v = c.Prev()
			}
		}
		for ; k != nil; k, v = c.Prev() {
			var a storedActivity
			if e := json.Unmarshal(v, &a); e != nil {
				return e
			}
			a.Activity.Scope = a.Scope
			if a.Owner != d.user.ID || !sameScope(d, a.Scope) || (a.Path != "" && !d.Check(a.Path)) || (kind != "" && a.Kind != kind) {
				continue
			}
			// A move into scope may have originated in a private folder.
			if a.Previous != "" && !d.Check(a.Previous) {
				a.Previous = ""
			}
			if d.apiCredential != nil && a.Path == "" {
				continue
			}
			if len(out) == limit {
				next = out[len(out)-1].ID
				break
			}
			out = append(out, a.Activity)
		}
		return nil
	})
	if e != nil {
		return errToStatus(e), e
	}
	return renderJSON(w, r, map[string]any{"items": out, "nextCursor": next})
})

// Owner data is reconstructed from the current user and current rules, never
// from permissions that were stored when a retained item or job was created.
func (f *featureRuntime) ownerData(owner uint, scope string) (*data, error) {
	set, e := f.m.store.Settings.Get()
	if e != nil {
		return nil, e
	}
	u, e := f.m.store.Users.Get(f.m.server.Root, f.m.server.FollowExternalSymlinks, owner)
	if e != nil {
		return nil, e
	}
	d := &data{Runner: &runner.Runner{Enabled: f.m.server.EnableExec, Settings: set}, features: f, settings: set, server: f.m.server, store: f.m.store, user: u}
	if !sameScope(d, scope) {
		return nil, os.ErrPermission
	}
	f.attach(d)
	return d, nil
}
func requireRuntime(d *data) error {
	if d.features == nil {
		return errors.New("persistent feature storage is unavailable")
	}
	return nil
}
func userCopy(u *users.User) *users.User { v := *u; v.Perm = u.Perm; return &v }
func productContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, 2*time.Minute)
}
func policyConfig(d *data) settings.Product { return d.settings.Product.Effective() }
