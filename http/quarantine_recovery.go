package fbhttp

import (
	"log"
	"os"
	"time"
)

// A 3.3.1 journal can hold infected, unpublished uploads without the
// quarantine record introduced later. A crash between checkpoints can
// produce the same state. Keep the existing stage and write reservation.
func (f *featureRuntime) recoverQuarantine(entry *uploadEntry) {
	r := entry.record
	if r.Status != "infected" || !safeStagingRecord(r) || r.Scan.Status != "infected" {
		return
	}
	v, err := f.getRetained("quarantine", r.ID)
	if os.IsNotExist(err) {
		if !time.Now().Before(r.ExpiresAt) {
			return
		}
		d, e := f.m.dataFor(r)
		if e != nil || !d.CheckRules(r.Path) {
			log.Printf("quarantine recovery %s: owner or scope unavailable, upload remains blocked", r.ID)
			return
		}
		if e = f.recordUploadScan(d, r); e != nil {
			// A previous installation already accepted this stage. Never discard it
			// just because a new retention budget is lower.
			log.Printf("quarantine recovery %s: %v, upload remains blocked", r.ID, e)
			return
		}
		v, err = f.getRetained("quarantine", r.ID)
	}
	if err != nil || v.State != "retained" || v.Stage != r.Stage || v.Scope != r.Scope || v.UploadID != r.ID || v.Owner != r.OwnerID || v.Expires.IsZero() {
		return
	}
	// The ordinary incomplete-upload timeout must not purge a quarantined
	// item before the retention date displayed in the Security view.
	if !r.ExpiresAt.Equal(v.Expires) {
		r.ExpiresAt = v.Expires
		if e := f.m.save(entry, r); e != nil {
			log.Printf("quarantine recovery %s: %v", r.ID, e)
		}
	}
}
