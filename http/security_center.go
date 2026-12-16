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
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

type FileSecurity struct {
	Path         string            `json:"path"`
	Owner        uint              `json:"owner"`
	Scope        string            `json:"-"`
	Version      files.FileVersion `json:"version"`
	Scan         ScanResult        `json:"scan"`
	Checked      time.Time         `json:"checked"`
	JobID        string            `json:"jobId,omitempty"`
	Policy       string            `json:"-"`
	Current      bool              `json:"current"`
	QuarantineID string            `json:"quarantineId,omitempty"`
}
type diskSecurity struct {
	FileSecurity
	Scope, Policy string
}

func scanPolicy(d *data) string {
	b, _ := json.Marshal(d.settings.ClamAV)
	return credentialHash(string(b))
}
func securityKey(owner uint, scope, path string) string {
	return fmt.Sprintf("%d:%s:%s", owner, credentialHash(scope), filepath.ToSlash(filepath.Clean(path)))
}
func securityBlockKey(scope, path string, v files.FileVersion) string {
	if v.Identity != "" {
		return credentialHash("file-identity:" + v.Identity)
	}
	return credentialHash(filepath.Join(scope, path))
}
func sameScannedContents(a, b files.FileVersion) bool {
	return a.SameContents(b)
}
func (f *featureRuntime) saveSecurity(v FileSecurity) error {
	return f.m.journal.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("security-v1"))
		if v.Scan.Status != "infected" && b.Get([]byte(securityKey(v.Owner, v.Scope, v.Path))) == nil && b.Stats().KeyN >= 1000000 {
			return files.ErrCapacity
		}
		if e := putJSON(tx, "security-v1", securityKey(v.Owner, v.Scope, v.Path), diskSecurity{v, v.Scope, v.Policy}); e != nil {
			return e
		}
		key := securityBlockKey(v.Scope, v.Path, v.Version)
		b = tx.Bucket([]byte("security-blocks-v1"))
		if v.Scan.Status == "infected" {
			return putJSON(tx, "security-blocks-v1", key, diskSecurity{v, v.Scope, v.Policy})
		}
		if v.Scan.Status == "clean" {
			for _, candidate := range []string{key, credentialHash(filepath.Join(v.Scope, v.Path))} {
				var old diskSecurity
				if getJSON(tx, "security-blocks-v1", candidate, &old) == nil && sameScannedContents(old.Version, v.Version) {
					if e := b.Delete([]byte(candidate)); e != nil {
						return e
					}
				}
			}
		}
		return nil
	})
}
func (f *featureRuntime) security(d *data, path string) (FileSecurity, error) {
	var raw diskSecurity
	e := f.m.journal.View(func(tx *bolt.Tx) error {
		return getJSON(tx, "security-v1", securityKey(d.user.ID, scopeOf(d), path), &raw)
	})
	v := raw.FileSecurity
	v.Scope = raw.Scope
	v.Policy = raw.Policy
	if e == nil {
		current, err := files.Version(files.InternalFs(d.user.Fs), path)
		v.Current = err == nil && current.Exists && current == v.Version && v.Policy == scanPolicy(d)
	}
	return v, e
}
func (f *featureRuntime) recordUploadScan(d *data, r uploadRecord) error {
	// fileChanged records the verdict against the exact published version
	// while the write reservation is still held. A second stat here could
	// incorrectly label a subsequent replacement with this upload's verdict.
	if r.Status == "infected" {
		version, e := files.Version(files.InternalFs(d.user.Fs), r.Stage)
		if e != nil {
			return e
		}
		created := r.UpdatedAt.UTC()
		if created.IsZero() {
			created = time.Now().UTC()
		}
		v := Retained{ID: r.ID, Owner: r.OwnerID, Scope: r.Scope, Path: r.Path, Name: r.Name, Stage: r.Stage, Kind: "quarantine", State: "retained", Size: r.Length, Files: 1, Created: created, Expires: created.Add(time.Duration(policyConfig(d).QuarantineDays) * 24 * time.Hour), Version: version, UploadID: r.ID, Scan: r.Scan, ScanPolicy: scanPolicy(d)}
		if e := f.retainedAdmission(v, policyConfig(d).QuarantineBytes); e != nil {
			return e
		}
	}
	if r.Status == "ready" || r.Status == "cancelled" || r.Status == "expired" {
		v, err := f.getRetained("quarantine", r.ID)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if r.Status == "ready" {
			v.State = "restored"
			v.RestoredPath = r.Path
		} else {
			v.State = "purged"
		}
		return f.saveRetained(v)
	}
	return nil
}
func (f *featureRuntime) scanTree(ctx context.Context, j *Job, d *data, path string) (any, error) {
	if !d.user.Perm.Download || !d.CheckRules(path) {
		return nil, os.ErrPermission
	}
	if d.settings.ClamAV.URL == "" {
		return nil, errors.New("no ClamAV URL is configured")
	}
	raw := files.InternalFs(d.user.Fs)
	manualConfig := d.settings.ClamAV
	manualConfig.Enabled = true
	manualConfig.OversizePolicy = "scan"
	count, infected, skipped, failed := 0, 0, 0, 0
	result := cleanClamAVPathScanResponse(path, 0)
	result.JobID = j.ID
	e := files.WalkStream(ctx, raw, path, policyConfig(d).CatalogEntries, 256, func(p string, i os.FileInfo) error {
		if files.IsPrivatePath(p) || !d.CheckRules(p) {
			if i.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !i.Mode().IsRegular() {
			return nil
		}
		before, e := files.Version(raw, p)
		if e != nil {
			return e
		}
		scan, scanErr := scanUpload(ctx, raw, p, manualConfig, p)
		after, e := files.Version(raw, p)
		if e != nil {
			return e
		}
		if after != before {
			scan = ScanResult{Status: "stale", Reason: "changed", Message: "File changed during scanning; rescan is required"}
			scanErr = nil
		}
		record := FileSecurity{Path: filepath.ToSlash(p), Owner: d.user.ID, Scope: scopeOf(d), Version: before, Scan: scan, Checked: time.Now().UTC(), JobID: j.ID, Policy: scanPolicy(d), Current: before == after}
		switch {
		case scan.Status == "infected":
			infected++
			// Block reads as soon as the scanner reports a threat, including
			// while a potentially slow automatic quarantine is attempted.
			if e = f.saveSecurity(record); e != nil {
				return e
			}
			if policyConfig(d).AutoQuarantine && d.user.Perm.Delete {
				var retained Retained
				e = files.GuardMutation(d.user.Fs, []string{p}, func() error {
					version, e := files.Version(raw, p)
					if e != nil {
						return e
					}
					if version != before {
						return files.ErrWriteConflict
					}
					retained, e = f.retain(ctx, d, p, "quarantine", scan)
					return e
				})
				if e == nil {
					retained.ScanPolicy = scanPolicy(d)
					_ = f.saveRetained(retained)
					record.QuarantineID = retained.ID
				} else {
					record.Scan.Message += "; automatic quarantine could not move this version"
				}
			}
		case scanErr != nil || scan.Status == "error" || scan.Status == "unknown":
			failed++
		case scan.Status != "clean":
			skipped++
		}
		if e = f.saveSecurity(record); e != nil {
			return e
		}
		count++
		f.progress(j.ID, int64(count), 0)
		f.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: "scan", Path: p, JobID: j.ID, Message: scan.Status})
		if scanErr != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	})
	result.Scanned = count
	if infected > 0 {
		result.Infected = true
		result.Status = "infected"
		result.Message = fmt.Sprintf("%d infected, %d skipped, %d errors among %d files", infected, skipped, failed, count)
	} else {
		if failed > 0 || skipped > 0 || count == 0 {
			result.Status = "error"
		}
		result.Message = fmt.Sprintf("%d scanned; %d skipped; %d errors", count, skipped, failed)
	}
	if e != nil {
		return result, e
	}
	return result, nil
}

var securityHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	if !d.user.Perm.Download {
		return http.StatusForbidden, nil
	}
	if r.Method == http.MethodPost {
		var body struct {
			Path    string            `json:"path"`
			Action  string            `json:"action"`
			Version files.FileVersion `json:"version"`
		}
		if e := decodeBody(w, r, &body); e != nil {
			return http.StatusBadRequest, e
		}
		path := filepath.Clean("/" + body.Path)
		if !d.CheckRules(path) {
			return http.StatusForbidden, nil
		}
		if body.Action == "quarantine" {
			if !d.user.Perm.Delete {
				return http.StatusForbidden, nil
			}
			record, e := d.features.security(d, path)
			if e != nil || !record.Current || record.Scan.Status != "infected" || record.Version != body.Version {
				return http.StatusConflict, files.ErrWriteConflict
			}
			var retained Retained
			e = files.GuardMutation(d.user.Fs, []string{path}, func() error {
				current, e := files.Version(d.user.Fs, path)
				if e != nil {
					return e
				}
				if current != body.Version {
					return files.ErrWriteConflict
				}
				retained, e = d.features.retain(r.Context(), d, path, "quarantine", record.Scan)
				return e
			})
			if e != nil {
				return errToStatus(e), e
			}
			record.QuarantineID = retained.ID
			_ = d.features.saveSecurity(record)
			return renderJSON(w, r, retained)
		}
		j, e := d.features.submit(d, "scan", struct{ Path string }{path}, nil)
		if e != nil {
			return errToStatus(e), e
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		return renderJSON(w, r, j)
	}
	out := []FileSecurity{}
	e := d.features.m.journal.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("security-v1")).ForEach(func(_, b []byte) error {
			var raw diskSecurity
			if e := json.Unmarshal(b, &raw); e != nil {
				return e
			}
			v := raw.FileSecurity
			v.Scope = raw.Scope
			v.Policy = raw.Policy
			if v.Owner != d.user.ID || !sameScope(d, v.Scope) || !d.CheckRules(v.Path) {
				return nil
			}
			out = append(out, v)
			return nil
		})
	})
	if e != nil {
		return errToStatus(e), e
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Checked.After(out[j].Checked) })
	offset, _ := parseOffset(r)
	limit := pageSize(r, 100)
	total := len(out)
	offset = min(offset, total)
	page := out[offset:min(offset+limit, total)]
	// Keep the journal read transaction short. Only stat entries on this page.
	policy := scanPolicy(d)
	for i := range page {
		current, e := files.Version(files.InternalFs(d.user.Fs), page[i].Path)
		page[i].Current = e == nil && current.Exists && current == page[i].Version && page[i].Policy == policy
	}
	return renderJSON(w, r, map[string]any{"items": page, "total": total, "scannerEnabled": d.settings.ClamAV.Enabled, "automaticMaxBytes": d.settings.ClamAV.AutomaticMaxBytes, "policy": policyConfig(d)})
})

func (f *featureRuntime) scanQuarantine(ctx context.Context, j *Job, d *data, id string) (any, error) {
	if !d.user.Perm.Download {
		return nil, os.ErrPermission
	}
	done, e := f.beginRetention(id)
	if e != nil {
		return nil, e
	}
	defer done()
	v, e := f.getRetained("quarantine", id)
	if e != nil {
		return nil, e
	}
	_, stage, e := retainedAccess(d, v)
	if e != nil {
		return nil, e
	}
	if v.State != "retained" || !time.Now().Before(v.Expires) {
		return nil, ErrUploadState
	}
	raw := files.InternalFs(d.user.Fs)
	before, e := files.Version(raw, stage)
	if e != nil {
		return nil, e
	}
	cfg := d.settings.ClamAV
	cfg.Enabled = true
	cfg.OversizePolicy = "scan"
	scan, scanErr := scanUpload(ctx, raw, stage, cfg, v.Path)
	after, e := files.Version(raw, stage)
	if e != nil {
		return nil, e
	}
	if !before.Exists || before != after || before != v.Version {
		return nil, files.ErrWriteConflict
	}
	current, err := f.getRetained(v.Kind, v.ID)
	if err != nil {
		return nil, err
	}
	if current.State != "retained" || current.Stage != v.Stage || current.Path != v.Path || !time.Now().Before(current.Expires) {
		return nil, ErrUploadState
	}
	v.Scan = scan
	v.ScanPolicy = scanPolicy(d)
	v.Version = after
	v.Message = scan.Message
	if e = f.saveRetained(v); e != nil {
		return nil, e
	}
	f.progress(j.ID, v.Size, v.Size)
	if scanErr != nil && scan.Status != "infected" {
		return v, scanErr
	}
	return v, nil
}

var quarantineRescanHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	id := mux.Vars(r)["id"]
	v, e := d.features.getRetained("quarantine", id)
	if e != nil {
		return http.StatusNotFound, nil
	}
	if _, _, e = retainedAccess(d, v); e != nil {
		return errToStatus(e), e
	}
	if !d.user.Perm.Download {
		return http.StatusForbidden, nil
	}
	if v.State != "retained" || !time.Now().Before(v.Expires) {
		return http.StatusConflict, ErrUploadState
	}
	j, e := d.features.submit(d, "quarantine_scan", struct{ ID string }{id}, nil)
	if e != nil {
		return errToStatus(e), e
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	return renderJSON(w, r, j)
})

func (m *UploadManager) releaseQuarantined(d *data, v Retained, conflict string) error {
	keepBoth := conflict == "keep-both"
	entry, e := m.entry(v.UploadID)
	if e != nil {
		return e
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if e = m.access(entry, d, true); e != nil {
		return e
	}
	r := entry.record
	if r.Status != "infected" && r.Status != "failed" {
		return ErrUploadState
	}
	if r.Scope != v.Scope || r.Stage != v.Stage {
		return os.ErrPermission
	}
	version, e := files.Version(files.InternalFs(d.user.Fs), r.Stage)
	if e != nil {
		return e
	}
	if version != v.Version {
		return files.ErrWriteConflict
	}
	old := r.Path
	if !keepBoth {
		current, err := files.Version(d.user.Fs, old)
		if err != nil {
			return err
		}
		if current != r.Before || (current.Exists && conflict != "replace") {
			return files.ErrWriteConflict
		}
	}
	if keepBoth {
		r.Path, e = keepBothPath(d.user.Fs, r.Path)
		if e != nil {
			return e
		}
		if !d.Check(r.Path) {
			return os.ErrPermission
		}
		if e = files.ReserveWrite(d.user.Fs, r.Path, r.Token); e != nil {
			return e
		}
		r.Before, e = files.Version(d.user.Fs, r.Path)
		if e != nil {
			files.ReleaseWrite(d.user.Fs, r.Path, r.Token)
			return e
		}
		if r.Before.Exists {
			files.ReleaseWrite(d.user.Fs, r.Path, r.Token)
			return files.ErrWriteConflict
		}
		r.Name = filepath.Base(r.Path)
	}
	r.Status = "received"
	if d.apiCredential == nil && d.user.ID == r.OwnerID {
		r.APIID = ""
	}
	r.RequireScan = true
	r.CanRetry = false
	r.Scan = ScanResult{Status: "pending", Message: "A fresh scan will be performed before publication"}
	r.Message = "Release queued"
	if e = m.save(entry, r); e != nil {
		if keepBoth {
			files.ReleaseWrite(d.user.Fs, r.Path, r.Token)
		}
		return e
	}
	if keepBoth {
		files.ReleaseWrite(d.user.Fs, old, r.Token)
	}
	m.notify()
	return nil
}
func (f *featureRuntime) blockedVersion(d *data, path string) (bool, error) {
	info, e := files.WithoutPolicy(files.InternalFs(d.user.Fs)).Stat(path)
	if e != nil {
		return false, e
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	current := files.VersionInfo(info)
	var row diskSecurity
	e = f.m.journal.View(func(tx *bolt.Tx) error {
		key := securityBlockKey(scopeOf(d), path, current)
		err := getJSON(tx, "security-blocks-v1", key, &row)
		if os.IsNotExist(err) {
			return getJSON(tx, "security-blocks-v1", credentialHash(filepath.Join(scopeOf(d), path)), &row)
		}
		return err
	})
	if os.IsNotExist(e) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	return sameScannedContents(current, row.Version), nil
}

func ensureReadable(d *data, path string) error {
	if d.features == nil {
		return nil
	}
	blocked, e := d.features.blockedVersion(d, path)
	if e != nil {
		return e
	}
	if blocked {
		return fmt.Errorf("this file version was reported infected; rescan or quarantine it before use: %w", os.ErrPermission)
	}
	return nil
}
