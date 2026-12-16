package fbhttp

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	bolt "go.etcd.io/bbolt"
)

func (f *featureRuntime) expireRetained(d *data, requested Retained) {
	done, err := f.beginRetention(requested.ID)
	if err != nil {
		return
	}
	defer done()
	v, err := f.getRetained(requested.Kind, requested.ID)
	if err != nil || v.State != "retained" || !validRetained(v) || v.Owner != d.user.ID || !sameScope(d, v.Scope) || v.Expires.IsZero() || time.Now().Before(v.Expires) {
		return
	}
	if v.UploadID != "" {
		entry, e := f.m.entry(v.UploadID)
		if e == nil {
			entry.mu.Lock()
			defer entry.mu.Unlock()
			r := entry.record
			if r.Status == "infected" && r.Stage == v.Stage && r.Scope == v.Scope && r.OwnerID == v.Owner {
				r.ExpiresAt = time.Now().Add(-time.Second)
				_ = f.m.save(entry, r)
			}
			return
		}
	}
	fs := files.InternalFs(d.user.Fs)
	if v.UploadID == "" {
		err = fs.RemoveAll(filepath.Dir(v.Stage))
	} else {
		err = fs.Remove(v.Stage)
	}
	if err == nil || os.IsNotExist(err) {
		v.State = "purged"
		v.Message = "Retention expired"
		_ = f.saveRetained(v)
	}
}

func (f *featureRuntime) maintain() {
	if e := f.recoverMoves(); e != nil {
		log.Printf("move recovery: %v", e)
	}
	set, e := f.m.store.Settings.Get()
	if e != nil {
		return
	}
	cfg := set.Product.Effective()
	for _, kind := range []string{"trash", "quarantine"} {
		list, e := f.retainedList(kind)
		if e != nil {
			continue
		}
		for _, v := range list {
			if f.m.ctx.Err() != nil {
				return
			}
			if !validRetained(v) {
				continue
			}
			d, e := f.ownerData(v.Owner, v.Scope)
			if e != nil { // Never reinterpret a retained path under a changed user scope.
				continue
			}
			if v.State == "moving" || v.State == "restoring" {
				v, _ = f.reconcileRetained(d, v)
			}
			if v.State == "retained" && time.Now().After(v.Expires) {
				f.expireRetained(d, v)
			}
			if (v.State == "purged" || v.State == "restored" || v.State == "failed") && time.Since(v.Created) > time.Duration(cfg.TrashDays+cfg.QuarantineDays)*24*time.Hour {
				_ = f.m.journal.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte(retainedBucket(kind))).Delete([]byte(v.ID)) })
			}
		}
	}
	f.cleanupArtifacts()
	all, e := f.m.store.Users.Gets(f.m.server.Root, f.m.server.FollowExternalSymlinks)
	if e != nil {
		return
	}
	for _, u := range all {
		if f.m.ctx.Err() != nil {
			return
		}
		d, e := f.ownerData(u.ID, filepath.Clean(u.FullPath("/")))
		if e != nil {
			continue
		}
		f.quotaMu.Lock()
		q := f.quotaTrack[u.ID]
		stale := q == nil || time.Since(q.Reconciled) > time.Duration(cfg.ReconcileMinutes)*time.Minute
		f.quotaMu.Unlock()
		if stale {
			ctx, cancel := context.WithTimeout(f.m.ctx, 2*time.Minute)
			// Expiry is enforced independently of viewing a file's history panel.
			_ = files.WalkStream(ctx, files.InternalFs(d.user.Fs), "/", cfg.CatalogEntries, 256, func(path string, i os.FileInfo) error {
				if files.IsPrivatePath(path) {
					if i.IsDir() && !strings.HasSuffix(filepath.ToSlash(path), "/"+files.StagingDirectory) && !strings.Contains(filepath.ToSlash(path), "/"+files.StagingDirectory+"/history") {
						return filepath.SkipDir
					}
					if i.Mode().IsRegular() && strings.Contains(filepath.ToSlash(path), "/"+files.StagingDirectory+"/history/") && strings.HasSuffix(path, ".json") {
						raw := files.InternalFs(d.user.Fs)
						v, err := files.ReadVersionMetadata(raw, path)
						if err == nil && time.Since(v.Created) > time.Duration(cfg.HistoryDays)*24*time.Hour {
							if err := raw.Remove(v.Path); err == nil || os.IsNotExist(err) {
								_ = raw.Remove(path)
							}
						}
					}
				}
				return nil
			})
			cancel()
			_, _ = f.submit(d, "storage", struct{}{}, nil)
		}
		var meta catalogMeta
		_ = f.m.journal.View(func(tx *bolt.Tx) error { var e error; meta, e = loadCatalog(tx, d); return e })
		if meta.Bucket != "" && time.Since(meta.Indexed) > time.Duration(cfg.ReconcileMinutes)*time.Minute {
			_, _ = f.submit(d, "catalog", struct{ Policy string }{directoryPolicy(d)}, nil)
		}
	}
}
func (f *featureRuntime) startMaintenance() {
	f.m.workers.Add(1)
	go func() {
		defer f.m.workers.Done()
		timer := time.NewTicker(time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-f.m.ctx.Done():
				return
			case <-timer.C:
				f.maintain()
			}
		}
	}()
}
