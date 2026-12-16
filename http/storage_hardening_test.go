package fbhttp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/rules"
)

func TestRetentionRechecksCurrentNamesAndExpiry(t *testing.T) {
	f, d, root, _ := productFixture(t)
	if err := os.Mkdir(filepath.Join(root, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, root, "folder/report", "one")
	original, err := f.trash(t.Context(), d, "/folder")
	if err != nil {
		t.Fatal(err)
	}
	d.user.Rules = []rules.Rule{{Path: "/folder/report"}}
	if _, err = f.restoreRetained(t.Context(), d, original, "/copy", ""); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("source policy: %v", err)
	}
	if err = f.purgeRetained(d, original); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("purge policy: %v", err)
	}
	if err = os.Mkdir(filepath.Join(root, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	d.user.Rules = []rules.Rule{{Path: "/folder (1)/report"}}
	if _, err = f.restoreRetained(t.Context(), d, original, "", "keep-both"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("destination policy: %v", err)
	}
	d.user.Rules = nil
	expired := original
	expired.Expires = time.Now().Add(-time.Hour)
	if err = f.saveRetained(expired); err != nil {
		t.Fatal(err)
	}
	if _, err = f.restoreRetained(t.Context(), d, original, "/copy", ""); !errors.Is(err, ErrUploadState) {
		t.Fatalf("stale selection: %v", err)
	}
	done, err := f.beginRetention(original.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.expireRetained(d, expired)
	if err = f.purgeRetained(d, original); !errors.Is(err, ErrUploadState) {
		t.Fatalf("concurrent purge: %v", err)
	}
	done()
	expectContent(t, root, filepath.Join(original.Stage, "report"), "one")
	f.expireRetained(d, expired)
	if _, err = os.Stat(filepath.Join(root, original.Stage)); !os.IsNotExist(err) {
		t.Fatalf("expiry: %v", err)
	}
}

func TestRetentionCleanScanRequiredAcrossPolicyChanges(t *testing.T) {
	f, d, root, _ := productFixture(t)
	fixtureFile(t, root, "pending", "fixture")
	version, err := files.Version(d.user.Fs, "/pending")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.saveSecurity(FileSecurity{Owner: d.user.ID, Scope: scopeOf(d), Path: "/pending", Version: version, Scan: ScanResult{Status: "infected"}, Policy: "old-policy"}); err != nil {
		t.Fatal(err)
	}
	if err = files.Snapshot(d.user.Fs, "/pending"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("read policy during snapshot: %v", err)
	}
	v, err := f.trash(t.Context(), d, "/pending")
	if err != nil || !v.RequireScan {
		t.Fatal(err, v.RequireScan)
	}
	d.settings.ClamAV.Enabled = false
	d.settings.ClamAV.URL = ""
	if _, err = f.restoreRetained(t.Context(), d, v, "/copy", ""); err == nil {
		t.Fatal("restore requires a fresh clean result")
	}
	if _, err = os.Stat(filepath.Join(root, "copy")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	expectContent(t, root, v.Stage, "fixture")
}

func TestRetentionMoveErrorPreservesCommittedBytes(t *testing.T) {
	f, d, root, _ := productFixture(t)
	fixtureFile(t, root, "draft", "one")
	checkpoint := errors.New("simulated post-rename checkpoint failure")
	d.user.Fs = files.WithPolicy(d.user.Fs, &files.Policy{Move: func(from, _ string) (func(bool) error, error) {
		return func(success bool) error {
			if success && from == "/draft" {
				return checkpoint
			}
			return nil
		}, nil
	}})
	v, err := f.trash(t.Context(), d, "/draft")
	if !errors.Is(err, checkpoint) || v.State != "moving" {
		t.Fatal(v, err)
	}
	expectContent(t, root, v.Stage, "one")
	f.attach(d)
	if _, err = f.restoreRetained(t.Context(), d, v, "", ""); err != nil {
		t.Fatal(err)
	}
	expectContent(t, root, "draft", "one")
	if err = f.purgeRetained(d, v); !errors.Is(err, ErrUploadState) {
		t.Fatal(err)
	}
}

func TestRetentionPrivateVersionChangeRejected(t *testing.T) {
	f, d, root, _ := productFixture(t)
	fixtureFile(t, root, "draft", "one")
	v, err := f.trash(t.Context(), d, "/draft")
	if err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, root, v.Stage, "changed contents")
	if _, err = f.restoreRetained(t.Context(), d, v, "", ""); !errors.Is(err, files.ErrWriteConflict) {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(root, "draft")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestSecurityCachedVerdictNeedsPolicyApproval(t *testing.T) {
	f, d, _, _ := productFixture(t)
	stage, fd, err := files.NewStagedFile(d.user.Fs, "/draft", "guard-test", 0600, 0700)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stage.Abort(); err != nil {
			t.Errorf("abort staged file: %v", err)
		}
	})
	if _, err = fd.WriteString("example"); err != nil {
		t.Fatal(err)
	}
	if err = fd.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = f.checkPublication(d, stage.Fs, stage.Path, "/draft", stage.Before, ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	d.settings.ClamAV.Enabled = true
	d.settings.ClamAV.URL = ""
	d.settings.ClamAV.AutomaticMaxBytes = 1
	d.settings.ClamAV.OversizePolicy = "block"
	version, err := files.Version(stage.Fs, stage.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.cacheStageScan(d, stage.Path, ScanResult{Status: "clean"}, files.FileVersion{}); !errors.Is(err, files.ErrWriteConflict) {
		t.Fatalf("stale scan accepted: %v", err)
	}
	for _, status := range []string{"unknown", "pending", "error", "disabled", "skipped", "stale", ""} {
		if err = f.cacheStageScan(d, stage.Path, ScanResult{Status: status, Reason: "size_limit"}, version); err != nil {
			t.Fatal(err)
		}
		if err = f.checkPublication(d, stage.Fs, stage.Path, "/draft", stage.Before); err == nil {
			t.Fatalf("unexpected authorization with %q", status)
		}
	}
}

func TestQuotaNestedHistoryUsesOutermostCategory(t *testing.T) {
	name := filepath.Join("/", files.StagingDirectory, "trash", "id", "data", files.StagingDirectory, "history", "a.data")
	if storageCategory(name) != "trash" {
		t.Fatal(storageCategory(name))
	}
}
