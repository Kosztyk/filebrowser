package fbhttp

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/users"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/spf13/afero"
)

type storageAmounts struct {
	Files      int64 `json:"files"`
	History    int64 `json:"history"`
	Trash      int64 `json:"trash"`
	Quarantine int64 `json:"quarantine"`
	Staging    int64 `json:"staging"`
	Other      int64 `json:"other"`
}

func (a storageAmounts) total() int64 {
	return a.Files + a.History + a.Trash + a.Quarantine + a.Staging + a.Other
}
func storageCategory(path string) string {
	// The outermost private container owns all of its descendants. A trashed
	// folder may itself contain a staging directory and history files.
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i, part := range parts {
		if !strings.EqualFold(part, files.StagingDirectory) {
			continue
		}
		if i+1 < len(parts) {
			switch parts[i+1] {
			case "artifacts":
				return "other"
			case "history", "trash", "quarantine":
				return parts[i+1]
			}
		}
		return "staging"
	}
	return "files"
}
func (a *storageAmounts) add(category string, n int64) {
	switch category {
	case "files":
		a.Files = max(0, a.Files+n)
	case "history":
		a.History = max(0, a.History+n)
	case "trash":
		a.Trash = max(0, a.Trash+n)
	case "quarantine":
		a.Quarantine = max(0, a.Quarantine+n)
	case "staging":
		a.Staging = max(0, a.Staging+n)
	default:
		a.Other = max(0, a.Other+n)
	}
}

type quotaTracker struct {
	Owner      uint
	Scope      string
	Amounts    storageAmounts
	Updated    time.Time
	Reconciled time.Time
	Entries    int64
}
type quotaUpload struct {
	Owner        uint
	Scope, Stage string
	Remaining    int64
	Quarantined  int64
}

func (f *featureRuntime) uploadAccounting(r uploadRecord) {
	f.quotaMu.Lock()
	defer f.quotaMu.Unlock()
	if !sessionHasStaging(r.Status) {
		delete(f.quotaUploads, r.ID)
		return
	}
	upload := quotaUpload{Owner: r.OwnerID, Scope: r.Scope, Stage: filepath.Join(r.Scope, r.Stage), Remaining: max(0, r.Length-r.Offset)}
	if r.Status == "infected" {
		upload.Quarantined = r.Offset
	}
	f.quotaUploads[r.ID] = upload
}
func measureStorage(ctx context.Context, fs afero.Fs) (storageAmounts, int64, error) {
	var amounts storageAmounts
	var count int64
	e := files.WalkStream(ctx, files.WithoutPolicy(files.InternalFs(fs)), "/", 2000000, 256, func(path string, i os.FileInfo) error {
		count++
		if i.Mode().IsRegular() {
			if i.Size() > math.MaxInt64-amounts.total() {
				return files.ErrCapacity
			}
			amounts.add(storageCategory(path), i.Size())
		}
		return nil
	})
	return amounts, count, e
}
func (f *featureRuntime) quotaState(u *users.User, force bool) (*quotaTracker, error) {
	scope := filepath.Clean(u.FullPath("/"))
	old := f.quotaTrack[u.ID]
	if old != nil && old.Scope == scope && !force {
		return old, nil
	}
	ctx, cancel := productContext(f.m.ctx)
	defer cancel()
	// Quotas cover the owner's entire scope, including private recovery data.
	// A token's narrower filesystem is only for its operations, never accounting.
	accountingUser, e := f.m.store.Users.Get(f.m.server.Root, f.m.server.FollowExternalSymlinks, u.ID)
	if e != nil {
		return nil, e
	}
	if filepath.Clean(accountingUser.FullPath("/")) != scope {
		return nil, os.ErrPermission
	}
	a, n, e := measureStorage(ctx, accountingUser.Fs)
	if e != nil {
		return nil, e
	}
	archives := f.artifactConsumption(scope)
	if archives < 0 || archives > math.MaxInt64-a.total() {
		return nil, files.ErrCapacity
	}
	a.Other += archives
	now := time.Now().UTC()
	q := &quotaTracker{Owner: u.ID, Scope: scope, Amounts: a, Updated: now, Reconciled: now, Entries: n}
	f.quotaTrack[u.ID] = q
	return q, nil
}
func (f *featureRuntime) accountGrowth(d *data, path string, n int64) (func(int64), error) {
	f.quotaMu.Lock()
	absolute := filepath.Clean(d.user.FullPath(path))
	all, e := f.m.store.Users.Gets(f.m.server.Root, f.m.server.FollowExternalSymlinks)
	if e != nil {
		f.quotaMu.Unlock()
		return nil, e
	}
	affected := []*quotaTracker{}
	for _, u := range all {
		root := filepath.Clean(u.FullPath("/"))
		if !insidePath(root, absolute) {
			continue
		}
		q := f.quotaTrack[u.ID]
		if q != nil && q.Scope != root {
			q = nil
		}
		if u.QuotaBytes > 0 {
			q, e = f.quotaState(u, false)
			if e != nil {
				f.quotaMu.Unlock()
				return nil, e
			}
		}
		if q == nil {
			continue
		}
		affected = append(affected, q)
		if n <= 0 || u.QuotaBytes == 0 {
			continue
		}
		pending, credit := int64(0), int64(0)
		for _, r := range f.quotaUploads {
			if insidePath(root, r.Stage) {
				if r.Remaining > math.MaxInt64-pending {
					f.quotaMu.Unlock()
					return nil, files.ErrCapacity
				}
				pending += r.Remaining
				if r.Stage == absolute {
					credit = min(n, r.Remaining)
				}
			}
		}
		used := q.Amounts.total()
		if n-credit > u.QuotaBytes || used > u.QuotaBytes-(n-credit) || pending > u.QuotaBytes-used-(n-credit) {
			f.quotaMu.Unlock()
			return nil, fmt.Errorf("scope storage quota exceeded: %w", files.ErrCapacity)
		}
	}
	return func(actual int64) {
		for _, q := range affected {
			relative, _ := filepath.Rel(q.Scope, absolute)
			q.Amounts.add(storageCategory("/"+relative), actual)
			q.Updated = time.Now().UTC()
		}
		for id, r := range f.quotaUploads {
			if r.Stage == absolute {
				r.Remaining = max(0, r.Remaining-actual)
				f.quotaUploads[id] = r
			}
		}
		f.quotaMu.Unlock()
	}, nil
}
func (f *featureRuntime) admitQuota(d *data, path string, length int64) error {
	done, e := f.accountGrowth(d, path, length)
	if e != nil {
		return e
	}
	done(0)
	return nil
}
func (f *featureRuntime) storageView(d *data, u *users.User, force bool) (map[string]any, error) {
	f.quotaMu.Lock()
	defer f.quotaMu.Unlock()
	q, e := f.quotaState(u, force)
	if e != nil {
		return nil, e
	}
	pending := int64(0)
	amounts := q.Amounts
	for _, r := range f.quotaUploads {
		if insidePath(q.Scope, r.Stage) {
			// Infected uploads stay at their private staging path for guarded
			// release. Show these bytes once, in the quarantine category.
			blocked := min(r.Quarantined, amounts.Staging)
			amounts.Staging -= blocked
			amounts.Quarantine += blocked
			if r.Remaining > math.MaxInt64-pending {
				return nil, files.ErrCapacity
			}
			pending += r.Remaining
		}
	}
	result := map[string]any{"owner": u.ID, "username": u.Username, "quotaBytes": u.QuotaBytes, "amounts": amounts, "usedBytes": q.Amounts.total(), "reservedBytes": pending, "updated": q.Reconciled, "lastMutation": q.Updated, "entries": q.Entries, "basis": "logical scope footprint, including retained and incomplete files"}
	if u.QuotaBytes > 0 {
		result["remainingBytes"] = max(0, max(0, u.QuotaBytes-q.Amounts.total())-pending)
	}
	if backend := files.Backend(u.Fs); backend != nil {
		if d.user.Perm.Admin {
			result["objectStorage"] = backend.Metrics()
		} else {
			result["objectStorage"] = map[string]any{"backend": "s3", "providerCapacityUnknown": true}
		}
	} else if v, e := disk.UsageWithContext(f.m.ctx, q.Scope); e == nil {
		result["volume"] = map[string]any{"total": v.Total, "free": v.Free, "used": v.Used, "reserve": d.settings.Work.Effective().ReserveBytes}
	}
	return result, nil
}

var storageDashboardHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	if r.Method == http.MethodPost {
		j, e := d.features.submit(d, "storage", struct{}{}, nil)
		if e != nil {
			return errToStatus(e), e
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		return renderJSON(w, r, j)
	}
	items := []map[string]any{}
	row, e := d.features.storageView(d, d.user, false)
	if e != nil {
		return errToStatus(e), e
	}
	items = append(items, row)
	if d.user.Perm.Admin && r.URL.Query().Get("all") == "true" {
		all, e := d.store.Users.Gets(d.server.Root, d.server.FollowExternalSymlinks)
		if e != nil {
			return errToStatus(e), e
		}
		for _, u := range all {
			if u.ID == d.user.ID {
				continue
			}
			row, e := d.features.storageView(d, u, false)
			if e != nil {
				items = append(items, map[string]any{"owner": u.ID, "username": u.Username, "error": "Storage could not be read"})
				continue
			}
			items = append(items, row)
		}
	}
	archiveScope := scopeOf(d)
	result := map[string]any{"items": items, "policy": policyConfig(d), "metadataNote": "Prepared archives count against their creator and ancestor scopes."}
	if d.user.Perm.Admin {
		archiveScope = "/"
		if info, err := os.Stat(d.features.m.journal.Path()); err == nil {
			result["serverMetadataBytes"] = info.Size()
		}
	}
	result["preparedDownloadsBytes"] = d.features.artifactConsumption(archiveScope)
	return renderJSON(w, r, result)
})

func (f *featureRuntime) reconcileStorage(ctx context.Context, j *Job, d *data) (any, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	view, e := f.storageView(d, d.user, true)
	if e == nil {
		f.progress(j.ID, 1, 1)
	}
	return view, e
}
func (f *featureRuntime) accountMove(d *data, source, destination string, history ...[2]string) (func(bool), error) {
	f.quotaMu.Lock()
	all, e := f.m.store.Users.Gets(f.m.server.Root, f.m.server.FollowExternalSymlinks)
	if e != nil {
		f.quotaMu.Unlock()
		return nil, e
	}
	src, dst := d.user.FullPath(source), d.user.FullPath(destination)
	type delta struct {
		q       *quotaTracker
		limit   int64
		amounts storageAmounts
	}
	changed := map[uint]*delta{}
	for _, u := range all {
		root := u.FullPath("/")
		if !insidePath(root, src) && !insidePath(root, dst) && !insidePath(src, root) && !insidePath(dst, root) {
			continue
		}
		q := f.quotaTrack[u.ID]
		if q != nil && q.Scope != root {
			q = nil
		}
		if u.QuotaBytes > 0 {
			q, e = f.quotaState(u, false)
			if e != nil {
				f.quotaMu.Unlock()
				return nil, e
			}
		}
		if q != nil {
			changed[u.ID] = &delta{q: q, limit: u.QuotaBytes}
		}
	}
	// Signed category deltas may be negative, unlike the public nonnegative counters.
	add := func(a *storageAmounts, category string, n int64) {
		switch category {
		case "files":
			a.Files += n
		case "history":
			a.History += n
		case "trash":
			a.Trash += n
		case "quarantine":
			a.Quarantine += n
		case "staging":
			a.Staging += n
		default:
			a.Other += n
		}
	}
	ctx, cancel := productContext(f.m.ctx)
	defer cancel()
	fs := files.WithoutPolicy(files.InternalFs(d.user.Fs))
	walk := func(root, destination string, incoming bool) error {
		return files.WalkStream(ctx, fs, root, 2000000, 256, func(path string, i os.FileInfo) error {
			if !i.Mode().IsRegular() {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			old := d.user.FullPath(path)
			to := d.user.FullPath(destination)
			if rel != "." {
				to = filepath.Join(to, rel)
			}
			for _, v := range changed {
				if insidePath(v.q.Scope, old) {
					relative, _ := filepath.Rel(v.q.Scope, old)
					add(&v.amounts, storageCategory("/"+relative), -i.Size())
				}
				if incoming && insidePath(v.q.Scope, to) {
					relative, _ := filepath.Rel(v.q.Scope, to)
					add(&v.amounts, storageCategory("/"+relative), i.Size())
				}
			}
			return nil
		})
	}
	if e = walk(source, destination, true); e == nil {
		e = walk(destination, destination, false)
		if os.IsNotExist(e) {
			e = nil
		}
	}
	if e == nil {
		for _, pair := range history {
			if e = walk(pair[0], pair[1], true); e != nil {
				break
			}
		}
	}
	if e != nil {
		f.quotaMu.Unlock()
		return nil, e
	}
	for _, v := range changed {
		growth := v.amounts.total()
		if growth > 0 && v.limit > 0 {
			pending := int64(0)
			for _, r := range f.quotaUploads {
				if insidePath(v.q.Scope, r.Stage) {
					if r.Remaining > math.MaxInt64-pending {
						f.quotaMu.Unlock()
						return nil, files.ErrCapacity
					}
					pending += r.Remaining
				}
			}
			if growth > v.limit || v.q.Amounts.total() > v.limit-growth || pending > v.limit-growth-v.q.Amounts.total() {
				f.quotaMu.Unlock()
				return nil, files.ErrCapacity
			}
		}
	}
	return func(success bool) {
		if success {
			for _, v := range changed {
				a := v.amounts
				v.q.Amounts.add("files", a.Files)
				v.q.Amounts.add("history", a.History)
				v.q.Amounts.add("trash", a.Trash)
				v.q.Amounts.add("quarantine", a.Quarantine)
				v.q.Amounts.add("staging", a.Staging)
				v.q.Amounts.add("other", a.Other)
				v.q.Updated = time.Now().UTC()
			}
		}
		f.quotaMu.Unlock()
	}, nil
}
