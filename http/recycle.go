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
	"github.com/gorilla/mux"
	"github.com/spf13/afero"
	bolt "go.etcd.io/bbolt"
)

type Retained struct {
	ID           string            `json:"id"`
	Owner        uint              `json:"owner"`
	Scope        string            `json:"-"`
	Path         string            `json:"path"`
	Name         string            `json:"name"`
	Stage        string            `json:"-"`
	Kind         string            `json:"kind"`
	State        string            `json:"state"`
	Size         int64             `json:"size"`
	Files        int64             `json:"files"`
	IsDir        bool              `json:"isDir"`
	Created      time.Time         `json:"created"`
	Expires      time.Time         `json:"expires"`
	Version      files.FileVersion `json:"version"`
	RestoredPath string            `json:"restoredPath,omitempty"`
	Message      string            `json:"message,omitempty"`
	UploadID     string            `json:"uploadId,omitempty"`
	Scan         ScanResult        `json:"scan"`
	RequireScan  bool              `json:"requireScan,omitempty"`
	ScanPolicy   string            `json:"-"`
}
type storedRetained struct {
	Retained
	Scope, Stage, ScanPolicy string
}

// A transition may take minutes (for instance during a rescan). Do not
// let a second request or a maintenance pass reconcile it as a crash.
func (f *featureRuntime) beginRetention(id string) (func(), error) {
	if _, busy := f.retention.LoadOrStore(id, struct{}{}); busy {
		return nil, ErrUploadState
	}
	return func() { f.retention.Delete(id) }, nil
}

func (f *featureRuntime) currentRetained(d *data, requested Retained) (Retained, string, string, error) {
	v, e := f.getRetained(requested.Kind, requested.ID)
	if e != nil {
		return v, "", "", e
	}
	original, stage, e := retainedAccess(d, v)
	return v, original, stage, e
}

func retainedBucket(kind string) string {
	if kind == "quarantine" {
		return "quarantine-v1"
	}
	return "trash-v1"
}
func (f *featureRuntime) saveRetained(v Retained) error {
	return f.m.journal.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, retainedBucket(v.Kind), v.ID, storedRetained{v, v.Scope, v.Stage, v.ScanPolicy})
	})
}
func (f *featureRuntime) getRetained(kind, id string) (Retained, error) {
	var raw storedRetained
	e := f.m.journal.View(func(tx *bolt.Tx) error { return getJSON(tx, retainedBucket(kind), id, &raw) })
	v := raw.Retained
	v.Scope = raw.Scope
	v.Stage = raw.Stage
	v.ScanPolicy = raw.ScanPolicy
	return v, e
}
func validRetained(v Retained) bool {
	if (v.Kind != "trash" && v.Kind != "quarantine") || !filepath.IsAbs(v.Path) || filepath.Clean(v.Path) != v.Path || !filepath.IsAbs(v.Stage) || !validUploadID(v.ID) || !filepath.IsAbs(v.Scope) || v.Path == "/" || files.IsPrivatePath(v.Path) || !files.IsPrivatePath(v.Stage) || filepath.Clean(v.Stage) != v.Stage {
		return false
	}
	if v.UploadID != "" {
		if v.Kind != "quarantine" || v.ID != v.UploadID {
			return false
		}
		return validUploadID(v.UploadID) && filepath.Dir(v.Stage) == filepath.Join(filepath.Dir(v.Path), files.StagingDirectory) && strings.HasSuffix(filepath.Base(v.Stage), "-"+v.UploadID+".part")
	}
	return filepath.Base(v.Stage) == "data" && filepath.Base(filepath.Dir(v.Stage)) == v.ID && filepath.Base(filepath.Dir(filepath.Dir(v.Stage))) == v.Kind
}

func retainedAccess(d *data, v Retained) (string, string, error) {
	if !validRetained(v) {
		return "", "", os.ErrPermission
	}
	if d.user.ID != v.Owner && !d.user.Perm.Admin {
		return "", "", os.ErrNotExist
	}
	root := scopeOf(d)
	absolute := filepath.Join(v.Scope, v.Path)
	stage := filepath.Join(v.Scope, v.Stage)
	if !insidePath(root, absolute) || !insidePath(root, stage) {
		return "", "", os.ErrPermission
	}
	if d.user.ID == v.Owner && !sameScope(d, v.Scope) {
		return "", "", os.ErrPermission
	}
	original, _ := filepath.Rel(root, absolute)
	private, _ := filepath.Rel(root, stage)
	original = filepath.Join("/", original)
	private = filepath.Join("/", private)
	if !d.CheckRules(original) {
		return "", "", os.ErrPermission
	}
	return original, private, nil
}
func (f *featureRuntime) retainedList(kind string) ([]Retained, error) {
	out := []Retained{}
	e := f.m.journal.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(retainedBucket(kind))).ForEach(func(_, b []byte) error {
			var raw storedRetained
			if e := json.Unmarshal(b, &raw); e != nil {
				return e
			}
			v := raw.Retained
			v.Scope = raw.Scope
			v.Stage = raw.Stage
			v.ScanPolicy = raw.ScanPolicy
			out = append(out, v)
			return nil
		})
	})
	return out, e
}
func retainedMeta(fs afero.Fs, v Retained) error {
	path := filepath.Join(filepath.Dir(v.Stage), "meta.json")
	b, e := json.Marshal(storedRetained{v, v.Scope, v.Stage, v.ScanPolicy})
	if e != nil {
		return e
	}
	f, e := fs.OpenFile(path+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	c := f.Close()
	if e != nil {
		return e
	}
	if c != nil {
		return c
	}
	return fs.Rename(path+".tmp", path)
}
func (f *featureRuntime) retain(ctx context.Context, d *data, path, kind string, scan ScanResult) (Retained, error) {
	path = filepath.Clean("/" + path)
	if path == "/" || !d.CheckRules(path) {
		return Retained{}, os.ErrPermission
	}
	raw := files.WithoutPolicy(files.InternalFs(d.user.Fs))
	info, _, e := files.Lstat(raw, path)
	if e != nil {
		return Retained{}, e
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return Retained{}, errors.New("recycling a symbolic link is not supported; remove the link explicitly without following it")
	}
	id, e := randomUploadID()
	if e != nil {
		return Retained{}, e
	}
	cfg := policyConfig(d)
	days, budget := cfg.TrashDays, cfg.TrashBytes
	if kind == "quarantine" {
		days, budget = cfg.QuarantineDays, cfg.QuarantineBytes
	}
	var size, count int64
	requireScan := false
	e = files.WalkStream(ctx, raw, path, cfg.CatalogEntries, 256, func(p string, i os.FileInfo) error {
		if !files.IsPrivatePath(p) && !d.CheckRules(p) {
			return os.ErrPermission
		}
		if !i.IsDir() && !i.Mode().IsRegular() {
			return errors.New("a retained tree may contain only folders and regular files")
		}
		if i.Mode().IsRegular() {
			if blocked, err := f.blockedVersion(d, p); err != nil {
				return err
			} else if blocked {
				requireScan = true
			}
			if i.Size() < 0 || i.Size() > budget-size {
				return files.ErrCapacity
			}
			size += i.Size()
			count++
		}
		return nil
	})
	if e != nil {
		return Retained{}, e
	}
	if known, e := f.security(d, path); e == nil && known.Current && known.Scan.Status == "infected" {
		scan = known.Scan
	}
	v := Retained{ID: id, Owner: d.user.ID, Scope: scopeOf(d), Path: path, Name: filepath.Base(path), Kind: kind, State: "moving", Size: size, Files: count, IsDir: info.IsDir(), RequireScan: requireScan, Created: time.Now().UTC(), Expires: time.Now().Add(time.Duration(days) * 24 * time.Hour), Scan: scan}
	if !info.IsDir() {
		v.Version, e = files.Version(raw, path)
		if e != nil {
			return v, e
		}
	}
	v.Stage = filepath.Join(filepath.Dir(path), files.StagingDirectory, kind, id, "data")
	// Retention admission and the intent are one journal transaction. Moving bytes
	// does not free a scope's quota; only an explicit/expired purge does that.
	done, e := f.beginRetention(id)
	if e != nil {
		return v, e
	}
	defer done()
	e = f.retainedAdmission(v, budget)
	if e != nil {
		return v, e
	}
	internal := files.InternalFs(d.user.Fs)
	if e = internal.MkdirAll(filepath.Dir(v.Stage), 0700); e == nil {
		e = retainedMeta(internal, v)
	}
	if e == nil {
		e = internal.Rename(path, v.Stage)
		if e != nil {
			// A move callback can fail after the filesystem rename committed.
			// Keep the journal intent and private bytes for recovery in that case.
			_, _, stageErr := files.Lstat(raw, v.Stage)
			_, _, sourceErr := files.Lstat(raw, path)
			if !os.IsNotExist(stageErr) || sourceErr != nil {
				return v, e
			}
		}
	}
	if e != nil {
		v.State = "failed"
		v.Message = "The source was preserved; it could not be moved to retained storage"
		_ = f.saveRetained(v)
		_ = internal.RemoveAll(filepath.Dir(v.Stage))
		return v, e
	}
	v.State = "retained"
	if e = f.saveRetained(v); e != nil {
		return v, e
	}
	_ = retainedMeta(internal, v)
	f.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: kind, Path: path, Bytes: size, Message: "Moved to recoverable private storage"})
	return v, nil
}
func (f *featureRuntime) trash(ctx context.Context, d *data, path string) (Retained, error) {
	if !d.user.Perm.Delete {
		return Retained{}, os.ErrPermission
	}
	var v Retained
	e := d.RunHook(func() error {
		return files.GuardMutation(d.user.Fs, []string{path}, func() error { var e error; v, e = f.retain(ctx, d, path, "trash", ScanResult{}); return e })
	}, "delete", path, "", d.user)
	if e == nil {
		_ = d.store.Share.DeleteWithPathPrefix(path, d.user.ID)
	}
	return v, e
}
func (f *featureRuntime) reconcileRetained(d *data, v Retained) (Retained, error) {
	if v.State != "moving" && v.State != "restoring" {
		return v, nil
	}
	done, e := f.beginRetention(v.ID)
	if e != nil {
		return v, e
	}
	defer done()
	v, _, _, e = f.currentRetained(d, v)
	if e != nil {
		return v, e
	}
	return f.recoverRetained(d, v)
}

func (f *featureRuntime) recoverRetained(d *data, v Retained) (Retained, error) {
	_, stage, e := retainedAccess(d, v)
	if e != nil {
		return v, e
	}
	fs := files.InternalFs(d.user.Fs)
	if v.State == "moving" {
		if _, e = fs.Stat(stage); e == nil {
			if !v.IsDir && !v.Version.Exists {
				v.Version, e = files.Version(fs, stage)
				if e != nil {
					return v, e
				}
			}
			v.State = "retained"
			v.Message = "Recovered after restart"
			e = f.saveRetained(v)
		} else if os.IsNotExist(e) {
			v.State = "failed"
			v.Message = "Move did not complete; the source was preserved"
			e = f.saveRetained(v)
		}
	}
	if v.State == "restoring" {
		dest := v.RestoredPath
		if dest == "" {
			dest = v.Path
		}
		root := scopeOf(d)
		absolute := filepath.Join(v.Scope, dest)
		rel, e := filepath.Rel(root, absolute)
		if e != nil {
			return v, e
		}
		_, sourceErr := fs.Stat(stage)
		_, targetErr := d.user.Fs.Stat(filepath.Join("/", rel))
		if os.IsNotExist(sourceErr) && targetErr == nil {
			v.State = "restored"
			e = f.saveRetained(v)
		} else if sourceErr == nil {
			v.State = "retained"
			e = f.saveRetained(v)
		}
		return v, e
	}
	return v, e
}
func keepBothPath(fs afero.Fs, path string) (string, error) {
	dir, base := filepath.Split(path)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 1; i <= 10000; i++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if _, _, e := files.Lstat(fs, candidate); os.IsNotExist(e) {
			if files.WriteReserved(fs, candidate) {
				continue
			}
			return candidate, nil
		} else if e != nil {
			return "", e
		}
	}
	return "", errors.New("no available keep-both name")
}

// Validate original names as well as final destinations. Rules may have
// changed since deletion and the destination can be a generated sibling.
func checkRetainedTree(ctx context.Context, d *data, v Retained, original, stage, target string) error {
	raw := files.InternalFs(d.user.Fs)
	return files.WalkStream(ctx, raw, stage, policyConfig(d).CatalogEntries, 256, func(path string, i os.FileInfo) error {
		if !i.Mode().IsRegular() && !i.IsDir() {
			return os.ErrPermission
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		if files.IsPrivatePath(rel) {
			if i.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.CheckRules(filepath.Join(original, rel)) {
			return os.ErrPermission
		}
		if target == "" { // permanent deletion
			return nil
		}
		destination := filepath.Join(target, rel)
		if !d.CheckRules(destination) {
			return os.ErrPermission
		}
		if v.IsDir && i.Mode().IsRegular() && (d.settings.ClamAV.Enabled || v.RequireScan) {
			cfg := d.settings.ClamAV
			if v.RequireScan {
				cfg.Enabled = true
				cfg.OversizePolicy = "scan"
			}
			if _, err := scanUpload(ctx, raw, path, cfg, destination); err != nil {
				return err
			}
		}
		return nil
	})
}

func (f *featureRuntime) restoreRetained(ctx context.Context, d *data, v Retained, target, conflict string) (Retained, error) {
	done, e := f.beginRetention(v.ID)
	if e != nil {
		return v, e
	}
	defer done()
	v, original, stage, e := f.currentRetained(d, v)
	if e != nil {
		return v, e
	}
	if !d.user.Perm.Create {
		return v, os.ErrPermission
	}
	v, e = f.recoverRetained(d, v)
	if e != nil {
		return v, e
	}
	if v.State != "retained" || !time.Now().Before(v.Expires) {
		return v, ErrUploadState
	}
	if target == "" {
		target = original
	}
	target = filepath.Clean("/" + target)
	if !d.CheckRules(target) || target == "/" || insidePath(target, stage) {
		return v, os.ErrPermission
	}
	raw := files.InternalFs(d.user.Fs)
	if !v.IsDir {
		current, err := files.Version(raw, stage)
		if err != nil {
			return v, err
		}
		if !current.Exists || current != v.Version {
			return v, files.ErrWriteConflict
		}
	}
	if conflict == "keep-both" && v.UploadID == "" {
		if _, _, err := files.Lstat(d.user.Fs, target); err == nil {
			target, e = keepBothPath(d.user.Fs, target)
			if e != nil {
				return v, e
			}
			conflict = ""
		} else if !os.IsNotExist(err) {
			return v, err
		}
	}
	if !d.CheckRules(target) || insidePath(target, stage) {
		return v, os.ErrPermission
	}
	requireScan := v.RequireScan || v.Scan.Status == "infected"
	if !v.IsDir && v.Kind == "trash" && (d.settings.ClamAV.Enabled || requireScan) {
		cfg := d.settings.ClamAV
		if requireScan {
			cfg.Enabled = true
			cfg.OversizePolicy = "scan"
		}
		scan, e := scanUpload(ctx, files.InternalFs(d.user.Fs), stage, cfg, target)
		if e != nil {
			return v, e
		}
		v.Scan = scan
		v.ScanPolicy = scanPolicy(d)
	}
	if v.Kind == "quarantine" && (v.Scan.Status != "clean" || v.ScanPolicy != scanPolicy(d)) {
		return v, errors.New("a fresh clean scan is required before release")
	}
	if v.UploadID != "" {
		if target != original {
			return v, os.ErrInvalid
		}
		v.State = "releasing"
		if e = f.saveRetained(v); e != nil {
			return v, e
		}
		if e = f.m.releaseQuarantined(d, v, conflict); e != nil {
			v.State = "retained"
			_ = f.saveRetained(v)
			return v, e
		}
		return v, nil
	}
	if e = checkRetainedTree(ctx, d, v, original, stage, target); e != nil {
		return v, e
	}
	e = files.GuardMutation(d.user.Fs, []string{target, stage}, func() error {
		live, err := f.getRetained(v.Kind, v.ID)
		if err != nil {
			return err
		}
		if live.State != "retained" || live.Stage != v.Stage || live.Path != v.Path || !time.Now().Before(live.Expires) {
			return ErrUploadState
		}
		if !v.IsDir {
			if current, err := files.Version(raw, stage); err != nil || current != v.Version || !current.Exists {
				return files.ErrWriteConflict
			}
		}
		if _, _, err := files.Lstat(d.user.Fs, target); err == nil {
			switch conflict {
			case "keep-both":
				return files.ErrWriteConflict
			case "replace":
				if !d.user.Perm.Modify || !d.user.Perm.Delete {
					return os.ErrPermission
				}
				if _, e := f.retain(ctx, d, target, "trash", ScanResult{}); e != nil {
					return e
				}
			default:
				return files.ErrWriteConflict
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if e := d.user.Fs.MkdirAll(filepath.Dir(target), d.settings.DirMode); e != nil {
			return e
		}
		relative, e := filepath.Rel(v.Scope, filepath.Join(scopeOf(d), target))
		if e != nil {
			return e
		}
		v.RestoredPath = filepath.Join("/", relative)
		v.State = "restoring"
		if e = f.saveRetained(v); e != nil {
			return e
		}
		if e = raw.Rename(stage, target); e != nil {
			if _, _, err := files.Lstat(raw, stage); err == nil {
				v.State = "retained"
				_ = f.saveRetained(v)
			}
			return e
		}
		v.State = "restored"
		return f.saveRetained(v)
	})
	if e != nil {
		return v, e
	}
	_ = raw.RemoveAll(filepath.Dir(stage))
	if v.Kind == "quarantine" || v.Kind == "trash" && v.Scan.Status != "" {
		if version, e := files.Version(d.user.Fs, target); e == nil && v.Version.SameContents(version) {
			if e = f.saveSecurity(FileSecurity{Path: target, Owner: d.user.ID, Scope: scopeOf(d), Version: version, Scan: v.Scan, Checked: time.Now().UTC(), Policy: v.ScanPolicy, Current: true}); e != nil {
				return v, e
			}
		}
	}
	f.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: "restore", Path: target, Bytes: v.Size})
	return v, nil
}
func (f *featureRuntime) purgeRetained(d *data, v Retained) error {
	done, e := f.beginRetention(v.ID)
	if e != nil {
		return e
	}
	defer done()
	v, original, stage, e := f.currentRetained(d, v)
	if e != nil {
		return e
	}
	if !d.user.Perm.Delete {
		return os.ErrPermission
	}
	if v.State != "retained" && v.State != "failed" {
		return ErrUploadState
	}
	if v.UploadID != "" {
		if e = f.m.Cancel(v.UploadID, d); e != nil {
			return e
		}
		v.State = "purged"
		return f.saveRetained(v)
	}
	if v.IsDir && v.State == "retained" {
		if e = checkRetainedTree(f.m.ctx, d, v, original, stage, ""); e != nil {
			return e
		}
	}
	fs := files.InternalFs(d.user.Fs)
	if e = fs.RemoveAll(filepath.Dir(stage)); e != nil {
		return e
	}
	v.State = "purged"
	v.Message = "Permanently removed"
	if e = f.saveRetained(v); e != nil {
		return e
	}
	f.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: "purge", Path: v.Path, Bytes: v.Size})
	return nil
}
func retainedHandler(kind string) handleFunc {
	return withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		if e := requireRuntime(d); e != nil {
			return http.StatusServiceUnavailable, e
		}
		id := mux.Vars(r)["id"]
		if id == "" {
			if r.Method != http.MethodGet {
				return http.StatusMethodNotAllowed, nil
			}
			all, e := d.features.retainedList(kind)
			if e != nil {
				return errToStatus(e), e
			}
			out := []Retained{}
			for _, v := range all {
				if _, _, e = retainedAccess(d, v); e != nil {
					continue
				}
				if v.State == "purged" || v.State == "restored" {
					continue
				}
				v, e = d.features.reconcileRetained(d, v)
				if e != nil {
					continue
				}
				out = append(out, v)
			}
			sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
			offset, _ := parseOffset(r)
			limit := pageSize(r, 100)
			total := len(out)
			if offset > total {
				offset = total
			}
			return renderJSON(w, r, map[string]any{"items": out[offset:min(offset+limit, total)], "total": total, "policy": policyConfig(d)})
		}
		v, e := d.features.getRetained(kind, id)
		if e != nil {
			return http.StatusNotFound, nil
		}
		if _, _, e = retainedAccess(d, v); e != nil {
			return errToStatus(e), e
		}
		if r.Method == http.MethodDelete {
			e = d.features.purgeRetained(d, v)
			return errToStatus(e), e
		}
		var body struct {
			Destination string `json:"destination"`
			Conflict    string `json:"conflict"`
		}
		if e = decodeBody(w, r, &body); e != nil {
			return http.StatusBadRequest, e
		}
		v, e = d.features.restoreRetained(r.Context(), d, v, body.Destination, body.Conflict)
		if e != nil {
			return errToStatus(e), e
		}
		return renderJSON(w, r, v)
	})
}
func parseOffset(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("offset")
	if raw == "" {
		return 0, nil
	}
	n, e := strconv.Atoi(raw)
	if n < 0 {
		return 0, os.ErrInvalid
	}
	return n, e
}
