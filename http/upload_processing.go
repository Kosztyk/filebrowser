package fbhttp

import (
	"context"
	"fmt"
	"github.com/filebrowser/filebrowser/v2/files"
	bolt "go.etcd.io/bbolt"
	"log"
	"os"
	"time"
)

func (m *UploadManager) Start() {
	m.startOnce.Do(func() {
		for worker := 0; worker < 8; worker++ {
			m.workers.Add(1)
			go func(index int) {
				defer m.workers.Done()
				for {
					if m.ctx.Err() != nil {
						return
					}
					set, e := m.store.Settings.Get()
					if e == nil && index < set.ClamAV.ScanWorkers && m.processOne() {
						continue
					}
					select {
					case <-m.ctx.Done():
						return
					case <-m.wake:
					case <-time.After(time.Second):
					}
				}
			}(worker)
		}
		m.workers.Add(1)
		go func() {
			defer m.workers.Done()
			m.expire()
			timer := time.NewTicker(time.Minute)
			defer timer.Stop()
			for {
				select {
				case <-m.ctx.Done():
					return
				case <-timer.C:
					m.expire()
				}
			}
		}()
	})
}
func (m *UploadManager) processOne() bool {
	for _, e := range m.snapshot() {
		if !e.mu.TryLock() {
			continue
		}
		r := e.record
		if r.Status != "received" || time.Now().After(r.ExpiresAt) {
			e.mu.Unlock()
			continue
		}
		ctx, cancel := context.WithCancel(m.ctx)
		r.Status = "scanning"
		r.Scan = ScanResult{Status: "pending", Message: "Checking upload before publication"}
		r.UpdatedAt = time.Now()
		if err := m.save(e, r); err != nil {
			cancel()
			e.mu.Unlock()
			log.Printf("upload processing checkpoint: %v", err)
			return false
		}
		e.cancel = cancel
		e.mu.Unlock()
		m.process(ctx, e, r)
		cancel()
		return true
	}
	return false
}
func (m *UploadManager) process(ctx context.Context, e *uploadEntry, r uploadRecord) {
	d, err := m.dataFor(r)
	scan := ScanResult{Status: "error"}
	if err == nil {
		err = files.CompleteUploadContext(ctx, d.user.Fs, r.Stage, r.Offset)
	}
	var scanned files.FileVersion
	if err == nil {
		scanned, err = files.Version(files.InternalFs(d.user.Fs), r.Stage)
		if err == nil && (!scanned.Exists || scanned.Size != r.Length || r.Offset != r.Length) {
			err = files.ErrWriteConflict
		}
	}
	if err == nil {
		scanCfg := d.settings.ClamAV
		if r.RequireScan {
			scanCfg.Enabled = true
			scanCfg.OversizePolicy = "scan"
		}
		scan, err = scanUpload(ctx, files.InternalFs(d.user.Fs), r.Stage, scanCfg, r.Path)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancel = nil
	if e.record.Status != "scanning" {
		return
	}
	r = e.record
	if m.ctx.Err() != nil {
		r.Status = "received"
		r.Scan = ScanResult{Status: "pending", Message: "Processing resumes after restart"}
		_ = m.save(e, r)
		return
	}
	if err != nil {
		r.Status = "failed"
		r.CanRetry = scan.Status != "infected" && err != files.ErrWriteConflict
		if scan.Status == "infected" {
			r.Status = "infected"
		}
		r.Scan = scan
		r.Message = err.Error()
		r.UpdatedAt = time.Now()
		if r.Status == "infected" && m.product != nil && d != nil {
			r.ExpiresAt = r.UpdatedAt.Add(time.Duration(policyConfig(d).QuarantineDays) * 24 * time.Hour)
		}
		if err = m.save(e, r); err != nil {
			log.Printf("upload result checkpoint: %v", err)
		}
		if m.product != nil && d != nil {
			if scanErr := m.product.recordUploadScan(d, r); scanErr != nil && r.Status == "infected" {
				r.Status = "rejected"
				r.ExpiresAt = r.UpdatedAt.Add(time.Duration(d.settings.Tus.RetentionHours) * time.Hour)
				r.CanRetry = false
				r.Message = "Infected upload rejected because quarantine could not retain it"
				_ = m.save(e, r)
				fs := m.recordFs(r)
				if removeErr := fs.Remove(r.Stage); removeErr != nil && !os.IsNotExist(removeErr) {
					log.Printf("rejected upload cleanup: %v", removeErr)
				}
				files.ReleaseWrite(fs, r.Path, r.Token)
			}
		}
		return
	}
	latest, err := m.dataFor(r)
	if err == nil {
		err = m.access(e, latest, true)
	}
	if err != nil {
		r.Status = "failed"
		r.CanRetry = true
		r.Message = "Upload permission or scope changed; destination was preserved"
		_ = m.save(e, r)
		return
	}
	if latest.settings.ClamAV != d.settings.ClamAV {
		r.Status = "received"
		r.Scan = ScanResult{Status: "pending", Message: "Scan policy changed; checking again"}
		_ = m.save(e, r)
		m.notify()
		return
	}
	if m.product != nil {
		if err = m.product.cacheStageScan(latest, r.Stage, scan, scanned); err != nil {
			r.Status = "failed"
			r.CanRetry = true
			r.Message = "Could not persist scan status"
			if err == files.ErrWriteConflict {
				r.CanRetry = false
				r.Message = "Staged file changed while scanning. Start a new upload."
			}
			_ = m.save(e, r)
			return
		}
	}
	r.Scan = scan
	r.Status = "committing"
	r.UpdatedAt = time.Now()
	if err = m.save(e, r); err != nil {
		log.Printf("upload commit checkpoint: %v", err)
		return
	}
	err = runPublicationHook(latest, "upload", r.Path, func() error {
		if r.RequestID != "" {
			m.requestGate.RLock()
			defer m.requestGate.RUnlock()
		}
		// A command hook may have run after the previous permission check.
		current, err := m.dataFor(r)
		if err != nil {
			return err
		}
		if err = m.access(e, current, true); err != nil {
			return err
		}
		if current.settings.ClamAV != latest.settings.ClamAV {
			return fmt.Errorf("scan policy changed before publication")
		}
		version, err := files.Version(files.InternalFs(current.user.Fs), r.Stage)
		if err != nil {
			return err
		}
		if version != scanned {
			return files.ErrWriteConflict
		}
		_, err = m.staged(r, current.user.Fs).Commit()
		return err
	})
	if err != nil {
		if ok, recoveryErr := m.recoverCommit(e, files.InternalFs(latest.user.Fs)); ok {
			return
		} else if recoveryErr != nil && !os.IsNotExist(recoveryErr) {
			log.Printf("upload reconciliation: %v", recoveryErr)
		}
		r.Status = "failed"
		r.CanRetry = uploadErrorState(err) != "conflict"
		r.Message = fmt.Sprintf("Upload %s: %v", uploadErrorState(err), err)
		_ = m.save(e, r)
		return
	}
	r.Status = "ready"
	r.CanRetry = false
	r.Message = "File published"
	r.UpdatedAt = time.Now()
	r.ExpiresAt = r.UpdatedAt.Add(time.Duration(latest.settings.Tus.RetentionHours) * time.Hour)
	if err = m.save(e, r); err != nil {
		log.Printf("upload published; final checkpoint will be reconciled: %v", err)
	}
	if m.product != nil {
		if scanErr := m.product.recordUploadScan(latest, r); scanErr != nil {
			log.Printf("published upload quarantine update failed (%T)", scanErr)
		}
	}
}
func (m *UploadManager) expire() { m.expireUploads("") }

// Release reservations and private stages of revoked or rotated links. Active
// writers are rechecked on the next pass. Quarantine has its own retention.
func (m *UploadManager) expireUploads(requestID string) {
	for _, e := range m.snapshot() {
		if !e.mu.TryLock() {
			continue
		}
		r := e.record
		if (requestID != "" && r.RequestID != requestID) || e.cancel != nil {
			e.mu.Unlock()
			continue
		}
		stale := false
		if r.RequestID != "" && (r.Status == "uploading" || r.Status == "paused" || r.Status == "received" || (r.Status == "failed" && !r.RequireScan)) {
			err := m.journal.View(func(tx *bolt.Tx) error {
				_, err := validRequestSession(tx, r)
				return err
			})
			stale = os.IsPermission(err)
		}
		if !stale && (requestID != "" || time.Now().Before(r.ExpiresAt)) {
			e.mu.Unlock()
			continue
		}
		if r.Status == "committing" {
			if _, err := m.recoverCommit(e, m.recordFs(r)); err != nil && !os.IsNotExist(err) {
				e.mu.Unlock()
				continue
			}
			r = e.record
		}
		if (sessionHasStaging(r.Status) || r.Status == "cancelled" || r.Status == "rejected") && safeStagingRecord(r) {
			fs := m.recordFs(r)
			if err := fs.Remove(r.Stage); err != nil && !os.IsNotExist(err) {
				e.mu.Unlock()
				continue
			}
			files.ReleaseWrite(fs, r.Path, r.Token)
		}
		if err := m.remove(e); err != nil {
			log.Printf("upload expiration: %v", err)
		}
		e.mu.Unlock()
	}
}
