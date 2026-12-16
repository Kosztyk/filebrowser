package fbhttp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/filebrowser/filebrowser/v2/files"
	bolt "go.etcd.io/bbolt"
)

// Write the 3.3.1 wire format, including its numeric nanosecond timestamp.
// Going through UploadManager.save here would add the missing prefix digest.
func writeLegacyUpload331(t *testing.T, m *UploadManager, r uploadRecord) {
	t.Helper()
	type numericVersion files.FileVersion
	r.PrefixSHA = ""
	legacy := struct {
		FollowExternal bool
		UploadInfo
		OwnerID                             uint
		Scope, Stage, Token, ExpectedSHA256 string
		Before                              numericVersion
		HashState                           []byte
		FileMode                            os.FileMode
	}{r.FollowExternal, r.UploadInfo, r.OwnerID, r.Scope, r.Stage, r.Token, r.ExpectedSHA256, numericVersion(r.Before), r.HashState, r.FileMode}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.journal.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(uploadBucket).Put([]byte(r.ID), b)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyUpload331Recovery(t *testing.T) {
	for _, status := range []string{"uploading", "paused", "received", "scanning", "committing", "failed", "infected", "ready", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			m, d, root, journal := uploadFixture(t)
			fixtureFile(t, root, "file", "old")
			i := startUpload(t, m, d, "/file", 11, true)
			body := "hello "
			if status != "uploading" && status != "paused" && status != "cancelled" {
				body += "world"
			}
			patchUpload(t, m, d, i, 0, body)
			if status == "ready" {
				m.processOne()
			}
			entry, err := m.entry(i.ID)
			if err != nil {
				t.Fatal(err)
			}
			legacy := entry.record
			// A cancelled record can still have a stage after a crash between
			// saving the cancellation and unlinking the private file.
			legacy.Status = status
			legacy.CanRetry = status == "failed"
			if status == "infected" {
				legacy.Scan = ScanResult{Status: "infected"}
			}
			writeLegacyUpload331(t, m, legacy)
			m.Close()
			next, err := NewUploadManager(journal, d.store, d.server, false)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			got, err := next.Info(i.ID, d)
			wantStatus := status
			if status == "scanning" || status == "committing" {
				wantStatus = "received"
			}
			if err != nil || got.Status != wantStatus || got.Offset != int64(len(body)) || !got.ExpiresAt.Equal(legacy.ExpiresAt) {
				t.Fatal("incorrect recovery state", got, err)
			}
			if status == "ready" || status == "cancelled" {
				if _, err := files.InternalFs(d.user.Fs).Stat(legacy.Stage); !os.IsNotExist(err) || files.WriteReserved(d.user.Fs, i.Path) {
					t.Fatal("terminal upload retained staging or a write reservation", err)
				}
				if status == "ready" {
					expectContent(t, root, "file", "hello world")
				} else {
					expectContent(t, root, "file", "old")
				}
				return
			}
			expectContent(t, root, "file", "old")
			sum := sha256.Sum256([]byte(body))
			var saved uploadRecord
			if err := next.journal.View(func(tx *bolt.Tx) error {
				return json.Unmarshal(tx.Bucket(uploadBucket).Get([]byte(i.ID)), &saved)
			}); err != nil {
				t.Fatal(err)
			}
			if got.PrefixSHA != hex.EncodeToString(sum[:]) || saved.PrefixSHA != got.PrefixSHA || saved.Before != legacy.Before {
				t.Fatal("missing durable digest or changed destination guard", got.PrefixSHA, saved.PrefixSHA, saved.Before)
			}
			if status == "infected" {
				if got.CanRetry || got.Scan.Status != "infected" || next.processOne() {
					t.Fatal("infected upload became eligible for publication")
				}
				expectContent(t, root, "file", "old")
				return
			}
			if status == "failed" {
				if _, err := next.Retry(i.ID, d); err != nil {
					t.Fatal(err)
				}
			} else if got.Offset < got.Length {
				patchUpload(t, next, d, got, got.Offset, "world")
			}
			next.processOne()
			got, err = next.Info(i.ID, d)
			full := sha256.Sum256([]byte("hello world"))
			if err != nil || got.Status != "ready" || got.SHA256 != hex.EncodeToString(full[:]) {
				t.Fatal("legacy upload failed to publish", got, err)
			}
			expectContent(t, root, "file", "hello world")
		})
	}
}

func TestLegacyInfectedUploadBecomesManagedQuarantine(t *testing.T) {
	f, d, root, journal := productFixture(t)
	fixtureFile(t, root, "old.txt", "original")
	i := startUpload(t, f.m, d, "/old.txt", 5, true)
	patchUpload(t, f.m, d, i, 0, "stage")
	entry, _ := f.m.entry(i.ID)
	r := entry.record
	r.Status = "infected"
	r.Scan = ScanResult{Status: "infected"}
	writeLegacyUpload331(t, f.m, r)
	f = restartFeatures(t, f, d, journal)
	v, err := f.getRetained("quarantine", r.ID)
	if err != nil || v.State != "retained" || v.Stage != r.Stage || v.Scan.Status != "infected" || !validRetained(v) {
		t.Fatal(v, err)
	}
	info, err := f.m.Info(r.ID, d)
	if err != nil || !v.Expires.Equal(info.ExpiresAt) || !v.Expires.After(r.ExpiresAt) || info.CanRetry {
		t.Fatal(info, err)
	}
	view, err := f.storageView(d, d.user, true)
	if err != nil {
		t.Fatal(err)
	}
	amounts := view["amounts"].(storageAmounts)
	if amounts.Quarantine != 5 || amounts.Staging != 0 || amounts.Files != 8 || view["usedBytes"].(int64) != 13 {
		t.Fatal(view)
	}
	f = restartFeatures(t, f, d, journal)
	again, err := f.getRetained("quarantine", r.ID)
	if err != nil || !again.Expires.Equal(v.Expires) || !again.Created.Equal(v.Created) || f.m.processOne() {
		t.Fatal("quarantine was reset on restart", again, err)
	}
	if err = f.purgeRetained(d, again); err != nil {
		t.Fatal(err)
	}
	expectContent(t, root, "old.txt", "original")
}

func TestLegacyQuarantineReplacementRequiresExplicitChoice(t *testing.T) {
	for _, action := range []string{"keep-both", "replace"} {
		t.Run(action, func(t *testing.T) {
			f, d, root, journal := productFixture(t)
			fixtureFile(t, root, "old.txt", "original")
			i := startUpload(t, f.m, d, "/old.txt", 5, true)
			patchUpload(t, f.m, d, i, 0, "stage")
			entry, _ := f.m.entry(i.ID)
			r := entry.record
			r.Status = "infected"
			r.Scan = ScanResult{Status: "infected"}
			writeLegacyUpload331(t, f.m, r)
			f = restartFeatures(t, f, d, journal)
			v, err := f.getRetained("quarantine", r.ID)
			if err != nil {
				t.Fatal(err)
			}
			v.Scan = ScanResult{Status: "clean"}
			v.ScanPolicy = scanPolicy(d)
			if err := f.saveRetained(v); err != nil {
				t.Fatal(err)
			}
			if _, err := f.restoreRetained(t.Context(), d, v, "", ""); !errors.Is(err, files.ErrWriteConflict) {
				t.Fatal("default release should leave the existing destination untouched", err)
			}
			expectContent(t, root, "old.txt", "original")
			if _, err := f.restoreRetained(t.Context(), d, v, "", action); err != nil {
				t.Fatal(err)
			}
			info, err := f.m.Info(r.ID, d)
			if err != nil || info.Status != "received" || (info.Path == "/old.txt") != (action == "replace") {
				t.Fatal("wrong release action", info, err)
			}
			expectContent(t, root, "old.txt", "original")
		})
	}
}
