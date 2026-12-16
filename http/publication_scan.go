package fbhttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/spf13/afero"
	bolt "go.etcd.io/bbolt"
)

type stageScan struct {
	Version files.FileVersion
	Policy  string
	Scan    ScanResult
}

func (f *featureRuntime) cacheStageScan(d *data, stage string, scan ScanResult, scanned files.FileVersion) error {
	v, e := files.Version(files.InternalFs(d.user.Fs), stage)
	if e != nil {
		return e
	}
	if !v.Exists || v != scanned {
		return files.ErrWriteConflict
	}
	return f.m.journal.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, "staged-security-v1", credentialHash(filepath.Join(scopeOf(d), stage)), stageScan{v, scanPolicy(d), scan})
	})
}
func (f *featureRuntime) checkPublication(d *data, fs afero.Fs, stage, dest string, before files.FileVersion, caller ...context.Context) error {
	parent := f.m.ctx
	if len(caller) > 0 && caller[0] != nil {
		parent = caller[0]
	}
	if err := parent.Err(); err != nil {
		return err
	}
	if before.Exists {
		if e := ensureReadable(d, dest); e != nil {
			return e
		}
		// Retained previous contents count against both the owner quota and the
		// configured history budget. Copying a replacement cannot silently evict all
		// recovery data from a different file.
		f.quotaMu.Lock()
		q, e := f.quotaState(d.user, false)
		over := e == nil && before.Size > policyConfig(d).HistoryBytes-q.Amounts.History
		f.quotaMu.Unlock()
		if e != nil {
			return e
		}
		if over {
			return files.ErrCapacity
		}
	}
	v, e := files.Version(files.InternalFs(fs), stage)
	if e != nil {
		return e
	}
	key := credentialHash(filepath.Join(scopeOf(d), stage))
	var cached stageScan
	e = f.m.journal.View(func(tx *bolt.Tx) error { return getJSON(tx, "staged-security-v1", key, &cached) })
	if !v.Exists {
		return os.ErrNotExist
	}
	if e == nil && cached.Version == v && cached.Policy == scanPolicy(d) {
		cfg := d.settings.ClamAV
		maxBytes := cfg.AutomaticMaxBytes
		if maxBytes == 0 {
			maxBytes = clamAVAutomaticScanMaxBytes
		}
		switch cached.Scan.Status {
		case "clean":
			return nil
		case "disabled":
			if !cfg.Enabled {
				return nil
			}
		case "skipped":
			if cfg.Enabled && cached.Scan.Reason == "size_limit" && maxBytes >= 0 && v.Size > maxBytes && (cfg.OversizePolicy == "skip" || cfg.OversizePolicy == "") {
				return nil
			}
		}
	}
	duration, e := time.ParseDuration(d.settings.ClamAV.ScanTimeout)
	if e != nil || duration <= 0 {
		duration = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(parent, duration)
	stop := context.AfterFunc(f.m.ctx, cancel)
	defer stop()
	defer cancel()
	scan, e := scanUpload(ctx, files.InternalFs(fs), stage, d.settings.ClamAV, dest)
	if e != nil {
		if scan.Status == "infected" {
			if _, retainErr := f.retainUnpublished(ctx, d, stage, dest, scan); retainErr != nil {
				return errors.Join(e, retainErr)
			}
		}
		return e
	}
	return f.cacheStageScan(d, stage, scan, v)
}
func (f *featureRuntime) retainedAdmission(v Retained, budget int64) error {
	return f.m.journal.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(retainedBucket(v.Kind)))
		used := int64(0)
		if budget < 0 || v.Size < 0 || v.Size > budget || (b.Get([]byte(v.ID)) == nil && b.Stats().KeyN >= 10000) {
			return files.ErrCapacity
		}
		if e := b.ForEach(func(k, data []byte) error {
			if string(k) == v.ID {
				return nil
			}
			var old storedRetained
			if e := json.Unmarshal(data, &old); e != nil {
				return e
			}
			if old.State == "moving" || old.State == "retained" || old.State == "releasing" || old.State == "restoring" {
				if old.Size < 0 || old.Size > budget-used {
					return files.ErrCapacity
				}
				used += old.Size
			}
			return nil
		}); e != nil {
			return e
		}
		if used > budget-v.Size {
			return files.ErrCapacity
		}
		return putJSON(tx, retainedBucket(v.Kind), v.ID, storedRetained{v, v.Scope, v.Stage, v.ScanPolicy})
	})
}
func (f *featureRuntime) retainUnpublished(ctx context.Context, d *data, stage, dest string, scan ScanResult) (Retained, error) {
	id, e := randomUploadID()
	if e != nil {
		return Retained{}, e
	}
	raw := files.InternalFs(d.user.Fs)
	info, e := raw.Stat(stage)
	if e != nil {
		return Retained{}, e
	}
	now := time.Now().UTC()
	v := Retained{ID: id, Owner: d.user.ID, Scope: scopeOf(d), Path: dest, Name: filepath.Base(dest), Kind: "quarantine", State: "moving", Size: info.Size(), Files: 1, Created: now, Expires: now.Add(time.Duration(policyConfig(d).QuarantineDays) * 24 * time.Hour), Scan: scan, ScanPolicy: scanPolicy(d)}
	v.Stage = filepath.Join(filepath.Dir(dest), files.StagingDirectory, "quarantine", id, "data")
	done, e := f.beginRetention(v.ID)
	if e != nil {
		return v, e
	}
	defer done()
	if e = f.retainedAdmission(v, policyConfig(d).QuarantineBytes); e != nil {
		return v, e
	}
	fail := func(e error) (Retained, error) {
		v.State = "failed"
		v.Message = "Unpublished content could not be retained"
		_ = f.saveRetained(v)
		_ = raw.RemoveAll(filepath.Dir(v.Stage))
		return v, e
	}
	if e = raw.MkdirAll(filepath.Dir(v.Stage), 0700); e != nil {
		return fail(e)
	}
	in, e := raw.Open(stage)
	if e != nil {
		return fail(e)
	}
	defer in.Close()
	out, e := raw.OpenFile(v.Stage+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return fail(e)
	}
	n, e := io.Copy(out, contextReader{ctx, in})
	if e == nil && n != v.Size {
		e = files.ErrWriteConflict
	}
	if e == nil {
		e = out.Sync()
	}
	closed := out.Close()
	if e == nil {
		e = closed
	}
	if e != nil {
		return fail(e)
	}
	if e = raw.Rename(v.Stage+".tmp", v.Stage); e != nil {
		return fail(e)
	}
	v.Version, e = files.Version(raw, v.Stage)
	if e != nil {
		return fail(e)
	}
	v.State = "retained"
	e = f.saveRetained(v)
	return v, e
}
