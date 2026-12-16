package files

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"
)

func TestHistoryFailureKeepsLastVersion(t *testing.T) {
	root := t.TempDir()
	fs := NewFs(afero.NewOsFs(), root, false)
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := AtomicWrite(fs, "/file", strings.NewReader("replacement"), 0600, 0700); err != nil {
		t.Fatal(err)
	}
	fs = WithPolicy(fs, &Policy{History: HistoryPolicy{Versions: 1, Bytes: 1}})
	if err := Snapshot(fs, "/file"); err == nil {
		t.Fatal("expected capacity rejection")
	}
	versions, err := ListVersions(fs, "/file")
	if err != nil || len(versions) != 1 {
		t.Fatal(err, versions)
	}
	b, err := afero.ReadFile(InternalFs(fs), versions[0].Path)
	if err != nil || string(b) != "original" {
		t.Fatal(err, string(b))
	}
}

func TestHistoryRejectsUnpairedOrLinkedPrivateFiles(t *testing.T) {
	root := t.TempDir()
	fs := NewFs(afero.NewOsFs(), root, true)
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Snapshot(fs, "/file"); err != nil {
		t.Fatal(err)
	}
	versions, err := ListVersions(fs, "/file")
	if err != nil || len(versions) != 1 {
		t.Fatal(err, versions)
	}
	data := filepath.Join(root, versions[0].Path)
	if err = os.WriteFile(data, []byte("modified-length"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = ListVersions(fs, "/file"); !errors.Is(err, ErrWriteConflict) {
		t.Fatal(err)
	}
	if err = os.Remove(data); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.Join(root, "file"), data); err != nil {
		t.Skip(err)
	}
	if _, err = ListVersions(fs, "/file"); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	if _, err = InternalFs(fs).Open(versions[0].Path); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
}

func TestHistoryRejectsSymlinkedPrivateParent(t *testing.T) {
	root := t.TempDir()
	fs := NewFs(afero.NewOsFs(), root, true)
	if err := os.Mkdir(filepath.Join(root, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "folder"), filepath.Join(root, StagingDirectory)); err != nil {
		t.Skip(err)
	}
	if err := InternalFs(fs).MkdirAll("/"+StagingDirectory+"/history", 0700); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "folder", "history")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestAtomicCommitChecksStageAfterPublicationPolicy(t *testing.T) {
	root := t.TempDir()
	fs := NewFs(afero.NewOsFs(), root, false)
	fs = WithPolicy(fs, &Policy{Publish: func(_ afero.Fs, stage, dest string, before FileVersion) error {
		return os.WriteFile(filepath.Join(root, stage), []byte("updated while publishing"), 0600)
	}})
	if _, err := AtomicWrite(fs, "/file", strings.NewReader("original"), 0600, 0700); !errors.Is(err, ErrWriteConflict) {
		t.Fatal(err)
	}
	if _, err := fs.Stat("/file"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestAtomicCommitDoesNotGrantSpecialBits(t *testing.T) {
	root := t.TempDir()
	fs := NewFs(afero.NewOsFs(), root, false)
	mode := os.FileMode(0750) | os.ModeSetuid | os.ModeSetgid
	if _, err := AtomicWrite(fs, "/file", strings.NewReader("example"), mode, 0700); err != nil {
		t.Fatal(err)
	}
	got, err := fs.Stat("/file")
	if err != nil {
		t.Fatal(err)
	}
	if got.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 || got.Mode().Perm() != 0750 {
		t.Fatal(got.Mode())
	}
}
