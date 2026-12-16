package fbhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/spf13/afero"
	bolt "go.etcd.io/bbolt"
)

type catalogMeta struct {
	Owner     uint      `json:"owner"`
	Scope     string    `json:"-"`
	Bucket    string    `json:"generation"`
	Policy    string    `json:"-"`
	Count     int64     `json:"count"`
	Bytes     int64     `json:"bytes"`
	Indexed   time.Time `json:"indexed"`
	LastEvent string    `json:"lastEvent"`
	Updated   time.Time `json:"updated"`
}
type diskCatalog struct {
	catalogMeta
	Scope, Policy string
}
type CatalogItem struct {
	Path     string            `json:"path"`
	Name     string            `json:"name"`
	IsDir    bool              `json:"isDir"`
	Size     int64             `json:"size"`
	Modified time.Time         `json:"modified"`
	Type     string            `json:"type"`
	Version  files.FileVersion `json:"version"`
}

func catalogPolicy(d *data) string {
	policyData := *d
	policyData.apiCredential = nil
	policyData.capabilityPath = ""
	return directoryPolicy(&policyData)
}
func catalogKey(d *data) string { return fmt.Sprintf("%d:%s", d.user.ID, credentialHash(scopeOf(d))) }
func loadCatalog(tx *bolt.Tx, d *data) (catalogMeta, error) {
	var disk diskCatalog
	e := getJSON(tx, "catalog-meta-v1", catalogKey(d), &disk)
	m := disk.catalogMeta
	m.Scope = disk.Scope
	m.Policy = disk.Policy
	return m, e
}
func saveCatalog(tx *bolt.Tx, key string, m catalogMeta) error {
	return putJSON(tx, "catalog-meta-v1", key, diskCatalog{m, m.Scope, m.Policy})
}
func latestEvent(tx *bolt.Tx) string {
	k, _ := tx.Bucket([]byte("activity-v1")).Cursor().Last()
	return string(k)
}
func catalogItem(fs afero.Fs, path string, i os.FileInfo) CatalogItem {
	item := CatalogItem{Path: filepath.ToSlash(path), Name: i.Name(), IsDir: i.IsDir(), Size: i.Size(), Modified: i.ModTime()}
	info := &files.FileInfo{Name: i.Name(), IsDir: i.IsDir(), Size: i.Size(), ModTime: i.ModTime(), Extension: strings.ToLower(filepath.Ext(i.Name()))}
	item.Type = listingType(info)
	if i.IsDir() {
		item.Type = "folder"
		item.Size = 0
	} else {
		item.Version, _ = files.Version(fs, path)
	}
	return item
}
func (f *featureRuntime) buildCatalog(ctx context.Context, j *Job, d *data) (any, error) {
	f.catalogMu.Lock()
	defer f.catalogMu.Unlock()
	cfg := policyConfig(d)
	bucket := "catalog-" + j.ID
	m := catalogMeta{Owner: d.user.ID, Scope: scopeOf(d), Bucket: bucket, Policy: catalogPolicy(d), Indexed: time.Now().UTC()}
	if e := f.m.journal.Update(func(tx *bolt.Tx) error {
		m.LastEvent = latestEvent(tx)
		_ = tx.DeleteBucket([]byte(bucket))
		_, e := tx.CreateBucket([]byte(bucket))
		return e
	}); e != nil {
		return nil, e
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.m.journal.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte(bucket)) })
		}
	}()
	batch := map[string][]byte{}
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		e := f.m.journal.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket([]byte(bucket))
			for k, v := range batch {
				if e := b.Put([]byte(k), v); e != nil {
					return e
				}
			}
			return nil
		})
		batch = map[string][]byte{}
		f.progress(j.ID, m.Count, 0)
		return e
	}
	e := files.WalkStream(ctx, d.user.Fs, "/", cfg.CatalogEntries+1, 256, func(path string, i os.FileInfo) error {
		if path == "/" {
			return nil
		}
		if !d.Check(path) {
			if i.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if i.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		item := catalogItem(d.user.Fs, path, i)
		v, e := json.Marshal(item)
		if e != nil {
			return e
		}
		m.Count++
		m.Bytes += int64(len(v) + len(path))
		if m.Bytes > cfg.CatalogBytes || m.Count > int64(cfg.CatalogEntries) {
			return fmt.Errorf("catalog capacity reached; narrow the user scope: %w", files.ErrCapacity)
		}
		batch[item.Path] = v
		if len(batch) >= 256 {
			return flush()
		}
		return nil
	})
	if e != nil {
		return nil, e
	}
	if e = flush(); e != nil {
		return nil, e
	}
	if e = f.m.journal.Update(func(tx *bolt.Tx) error {
		old, err := loadCatalog(tx, d)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		m.Updated = time.Now().UTC()
		if e := saveCatalog(tx, catalogKey(d), m); e != nil {
			return e
		}
		if old.Bucket != "" && old.Bucket != bucket {
			_ = tx.DeleteBucket([]byte(old.Bucket))
		}
		return nil
	}); e != nil {
		return nil, e
	}
	ok = true
	if e = f.updateCatalog(ctx, d); e != nil {
		return nil, e
	}
	return m, nil
}

// Replay app mutations into the metadata catalog. Search never walks the entire
// filesystem; only a changed subtree is enumerated, and periodic reconciliation
// handles writes made outside File Browser.
func (f *featureRuntime) updateCatalog(ctx context.Context, d *data) error {
	cfg := policyConfig(d)
	var m catalogMeta
	events := []storedActivity{}
	last := ""
	e := f.m.journal.View(func(tx *bolt.Tx) error {
		var e error
		m, e = loadCatalog(tx, d)
		if e != nil {
			return e
		}
		if m.Policy != catalogPolicy(d) {
			return files.ErrWriteConflict
		}
		first, _ := tx.Bucket([]byte("activity-v1")).Cursor().First()
		if m.LastEvent != "" && len(first) > 0 && m.LastEvent < string(first) {
			return files.ErrWriteConflict
		}
		last = latestEvent(tx)
		c := tx.Bucket([]byte("activity-v1")).Cursor()
		k, v := c.Seek([]byte(m.LastEvent))
		if string(k) == m.LastEvent {
			k, v = c.Next()
		}
		for ; k != nil; k, v = c.Next() {
			var a storedActivity
			if e := json.Unmarshal(v, &a); e != nil {
				return e
			}
			a.Activity.Scope = a.Scope
			absolute := filepath.Join(a.Scope, a.Path)
			previous := filepath.Join(a.Scope, a.Previous)
			if a.Path != "" && (insidePath(m.Scope, absolute) || insidePath(absolute, m.Scope) || a.Previous != "" && (insidePath(m.Scope, previous) || insidePath(previous, m.Scope))) {
				events = append(events, a)
			}
			if len(events) > 10000 {
				return errors.New("catalog is stale; rebuild required")
			}
		}
		return nil
	})
	if e != nil {
		return e
	}
	if last == m.LastEvent {
		return nil
	}
	for _, a := range events {
		if e = ctx.Err(); e != nil {
			return e
		}
		switch a.Kind {
		case "write", "publish", "mkdir", "rename", "delete", "trash", "restore", "quarantine", "purge":
			// Only filesystem mutations affect the catalog.
		default:
			continue
		}
		absolute := filepath.Join(a.Scope, a.Path)
		rel, e := filepath.Rel(m.Scope, absolute)
		if e != nil {
			return e
		}
		path := filepath.ToSlash(filepath.Join("/", rel))
		if !insidePath(m.Scope, absolute) {
			path = "/"
		}
		previous := ""
		if a.Previous != "" {
			old := filepath.Join(a.Scope, a.Previous)
			if insidePath(m.Scope, old) {
				p, _ := filepath.Rel(m.Scope, old)
				previous = filepath.ToSlash(filepath.Join("/", p))
			}
		}
		// Delete stale records first. If replay is interrupted, LastEvent remains old
		// so the idempotent replacement is repeated on the next query/restart.
		e = f.m.journal.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket([]byte(m.Bucket))
			if b == nil {
				return os.ErrNotExist
			}
			for _, root := range []string{path, previous} {
				if root == "" {
					continue
				}
				c := b.Cursor()
				for k, _ := c.Seek([]byte(root)); k != nil && (string(k) == root || strings.HasPrefix(string(k), strings.TrimRight(root, "/")+"/")); k, _ = c.Next() {
					if e := c.Delete(); e != nil {
						return e
					}
				}
			}
			return nil
		})
		if e != nil {
			return e
		}
		if a.Kind == "delete" || a.Kind == "trash" || a.Kind == "quarantine" || a.Kind == "purge" {
			continue
		}
		batch := map[string]CatalogItem{}
		e = files.WalkStream(ctx, d.user.Fs, path, policyConfig(d).CatalogEntries, 256, func(p string, i os.FileInfo) error {
			if !d.Check(p) {
				if i.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if i.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			if p != "/" {
				batch[filepath.ToSlash(p)] = catalogItem(d.user.Fs, p, i)
			}
			if len(batch) >= 256 {
				if e := f.catalogBatch(m.Bucket, batch, cfg); e != nil {
					return e
				}
				batch = map[string]CatalogItem{}
			}
			return nil
		})
		if os.IsNotExist(e) {
			e = nil
		}
		if e != nil {
			return e
		}
		if e = f.catalogBatch(m.Bucket, batch, cfg); e != nil {
			return e
		}
	}
	return f.m.journal.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(m.Bucket))
		m.Count = int64(b.Stats().KeyN)
		m.LastEvent = last
		m.Updated = time.Now().UTC()
		return saveCatalog(tx, catalogKey(d), m)
	})
}
func (f *featureRuntime) catalogBatch(bucket string, items map[string]CatalogItem, cfg settings.Product) error {
	return f.m.journal.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucket))
		if b == nil {
			return os.ErrNotExist
		}
		stats := b.Stats()
		if stats.KeyN+len(items) > cfg.CatalogEntries || int64(stats.LeafInuse+stats.BranchInuse) > cfg.CatalogBytes {
			return files.ErrCapacity
		}
		for path, item := range items {
			if e := putJSON(tx, bucket, path, item); e != nil {
				return e
			}
		}
		return nil
	})
}

var catalogStatusHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	if r.Method == http.MethodPost {
		j, e := d.features.submit(d, "catalog", struct{ Policy string }{catalogPolicy(d)}, nil)
		if e != nil {
			return errToStatus(e), e
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		return renderJSON(w, r, j)
	}
	var m catalogMeta
	e := d.features.m.journal.View(func(tx *bolt.Tx) error { var e error; m, e = loadCatalog(tx, d); return e })
	if os.IsNotExist(e) {
		return renderJSON(w, r, map[string]any{"state": "missing"})
	}
	if e != nil {
		return errToStatus(e), e
	}
	state := "ready"
	if m.Policy != catalogPolicy(d) || time.Since(m.Indexed) > time.Duration(policyConfig(d).ReconcileMinutes)*time.Minute {
		state = "stale"
	}
	return renderJSON(w, r, map[string]any{"state": state, "catalog": m})
})
var indexedSearchHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	ctx, cancel := productContext(r.Context())
	defer cancel()
	d.features.catalogMu.Lock()
	defer d.features.catalogMu.Unlock()
	if e := d.features.updateCatalog(ctx, d); e != nil {
		if os.IsNotExist(e) || errors.Is(e, files.ErrWriteConflict) {
			return http.StatusConflict, errors.New("build or refresh the search index first")
		}
		return errToStatus(e), e
	}
	q := r.URL.Query()
	name := strings.ToLower(q.Get("name"))
	if len(name) > 200 {
		return http.StatusBadRequest, nil
	}
	kind := q.Get("type")
	base := filepath.ToSlash(filepath.Clean("/" + q.Get("path")))
	minSize, maxSize := int64(0), int64(0)
	var e error
	if q.Get("minSize") != "" {
		minSize, e = strconv.ParseInt(q.Get("minSize"), 10, 64)
		if e != nil || minSize < 0 {
			return http.StatusBadRequest, nil
		}
	}
	if q.Get("maxSize") != "" {
		maxSize, e = strconv.ParseInt(q.Get("maxSize"), 10, 64)
		if e != nil || maxSize < 0 {
			return http.StatusBadRequest, nil
		}
	}
	var after, before time.Time
	for key, dest := range map[string]*time.Time{"after": &after, "before": &before} {
		if q.Get(key) != "" {
			*dest, e = time.Parse(time.RFC3339, q.Get(key))
			if e != nil {
				return http.StatusBadRequest, e
			}
		}
	}
	out := []CatalogItem{}
	next := ""
	limit := pageSize(r, 100)
	generation := ""
	e = d.features.m.journal.View(func(tx *bolt.Tx) error {
		m, e := loadCatalog(tx, d)
		if e != nil {
			return e
		}
		generation = m.Bucket
		if q.Get("generation") != "" && q.Get("generation") != generation {
			return files.ErrWriteConflict
		}
		b := tx.Bucket([]byte(m.Bucket))
		c := b.Cursor()
		k, v := c.First()
		if cursor := q.Get("cursor"); cursor != "" {
			k, v = c.Seek([]byte(cursor))
			if string(k) == cursor {
				k, v = c.Next()
			}
		}
		for ; k != nil; k, v = c.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			var item CatalogItem
			if e = json.Unmarshal(v, &item); e != nil {
				return e
			}
			if !insidePath(base, item.Path) || !d.Check(item.Path) || name != "" && !strings.Contains(strings.ToLower(item.Name), name) || kind != "" && item.Type != kind || item.Size < minSize || maxSize > 0 && item.Size > maxSize || !after.IsZero() && item.Modified.Before(after) || !before.IsZero() && item.Modified.After(before) {
				continue
			}
			if len(out) == limit {
				next = out[len(out)-1].Path
				break
			}
			out = append(out, item)
		}
		return nil
	})
	if e != nil {
		return errToStatus(e), e
	}
	// A current stat of returned hits suppresses externally removed or replaced
	// entries without rescanning the tree, and prevents serving stale versions.
	current := out[:0]
	for _, item := range out {
		info, _, err := files.Lstat(d.user.Fs, item.Path)
		if err == nil && info.Mode()&os.ModeSymlink == 0 {
			fresh := catalogItem(d.user.Fs, item.Path, info)
			if fresh.Size >= minSize && (maxSize == 0 || fresh.Size <= maxSize) && (after.IsZero() || !fresh.Modified.Before(after)) && (before.IsZero() || !fresh.Modified.After(before)) && (kind == "" || fresh.Type == kind) {
				current = append(current, fresh)
			}
		}
	}
	return renderJSON(w, r, map[string]any{"items": current, "nextCursor": next, "generation": generation})
})

type Mark struct {
	Kind   string    `json:"kind"`
	Path   string    `json:"path"`
	Name   string    `json:"name"`
	Owner  uint      `json:"-"`
	Scope  string    `json:"-"`
	At     time.Time `json:"at"`
	Exists bool      `json:"exists"`
	IsDir  bool      `json:"isDir"`
}
type storedMark struct {
	Mark
	Owner uint
	Scope string
}

func markStorageKey(owner uint, scope, kind, path string) string {
	return fmt.Sprintf("%d:%s:%s:%s", owner, credentialHash(scope), kind, path)
}
func markKey(d *data, kind, path string) string {
	return markStorageKey(d.user.ID, scopeOf(d), kind, path)
}
func (f *featureRuntime) mark(d *data, kind, path string, remove bool) error {
	if kind != "favorite" && kind != "recent" {
		return os.ErrInvalid
	}
	path = filepath.ToSlash(filepath.Clean("/" + path))
	if !d.Check(path) {
		return os.ErrPermission
	}
	if len(path) > 4096 {
		return os.ErrInvalid
	}
	return f.m.journal.Update(func(tx *bolt.Tx) error {
		key := markKey(d, kind, path)
		b := tx.Bucket([]byte("marks-v1"))
		if remove {
			return b.Delete([]byte(key))
		}
		info, e := d.user.Fs.Stat(path)
		if e != nil {
			return e
		}
		m := Mark{Kind: kind, Path: path, Name: info.Name(), Owner: d.user.ID, Scope: scopeOf(d), At: time.Now().UTC(), Exists: true, IsDir: info.IsDir()}
		prefix := markKey(d, kind, "")
		count := 0
		oldestKey := ""
		var oldest time.Time
		c := b.Cursor()
		for k, v := c.Seek([]byte(prefix)); k != nil && strings.HasPrefix(string(k), prefix); k, v = c.Next() {
			var old storedMark
			if e = json.Unmarshal(v, &old); e != nil {
				return e
			}
			count++
			if oldest.IsZero() || old.At.Before(oldest) {
				oldest = old.At
				oldestKey = string(k)
			}
		}
		maxRows := 1000
		if kind == "recent" {
			maxRows = 200
		}
		if count >= maxRows && b.Get([]byte(key)) == nil {
			if kind == "favorite" {
				return files.ErrCapacity
			}
			if e = b.Delete([]byte(oldestKey)); e != nil {
				return e
			}
		}
		return putJSON(tx, "marks-v1", key, storedMark{m, m.Owner, m.Scope})
	})
}

var marksHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	kind := r.URL.Query().Get("kind")
	if kind == "" {
		kind = "favorite"
	}
	if kind != "favorite" && kind != "recent" {
		return http.StatusBadRequest, nil
	}
	if r.Method != http.MethodGet {
		var body struct {
			Path string `json:"path"`
		}
		if e := decodeBody(w, r, &body); e != nil {
			return http.StatusBadRequest, e
		}
		e := d.features.mark(d, kind, body.Path, r.Method == http.MethodDelete)
		return errToStatus(e), e
	}
	out := []Mark{}
	e := d.features.m.journal.View(func(tx *bolt.Tx) error {
		prefix := markKey(d, kind, "")
		c := tx.Bucket([]byte("marks-v1")).Cursor()
		for k, v := c.Seek([]byte(prefix)); k != nil && strings.HasPrefix(string(k), prefix); k, v = c.Next() {
			var raw storedMark
			if e := json.Unmarshal(v, &raw); e != nil {
				return e
			}
			m := raw.Mark
			if !d.Check(m.Path) {
				continue
			}
			i, e := d.user.Fs.Stat(m.Path)
			m.Exists = e == nil
			if e == nil {
				m.Name = i.Name()
				m.IsDir = i.IsDir()
			}
			out = append(out, m)
		}
		return nil
	})
	if e != nil {
		return errToStatus(e), e
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return renderJSON(w, r, out)
})
