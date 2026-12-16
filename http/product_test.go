package fbhttp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/spf13/afero"
)

func TestRecycleFileAndFolderRestartRestore(t *testing.T) {
	f, d, root, journal := featureFixture(t)
	f.attach(d)
	fixtureFile(t, root, "recover.txt", "original")
	v, e := f.trash(context.Background(), d, "/recover.txt")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(root, "recover.txt")); !os.IsNotExist(e) {
		t.Fatal("source still exists", e)
	}
	if _, e = d.user.Fs.Open(v.Stage); !os.IsPermission(e) {
		t.Fatal("private retained bytes exposed", e)
	}
	f = restartFeatures(t, f, d, journal)
	f.attach(d)
	v, e = f.getRetained("trash", v.ID)
	if e != nil {
		t.Fatal(e)
	}
	v, e = f.restoreRetained(context.Background(), d, v, "", "")
	if e != nil {
		t.Fatal(e)
	}
	if b, e := os.ReadFile(filepath.Join(root, "recover.txt")); e != nil || string(b) != "original" {
		t.Fatal(string(b), e)
	}
	if v.State != "restored" {
		t.Fatal(v.State)
	}
	if e = os.Mkdir(filepath.Join(root, "folder"), 0700); e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "folder/one.txt", "one")
	v, e = f.trash(context.Background(), d, "/folder")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.restoreRetained(context.Background(), d, v, "/restored-folder", ""); e != nil {
		t.Fatal(e)
	}
	if b, e := os.ReadFile(filepath.Join(root, "restored-folder/one.txt")); e != nil || string(b) != "one" {
		t.Fatal(string(b), e)
	}
}
func TestRecycleConflictPurgeAndCapacity(t *testing.T) {
	f, d, root, _ := featureFixture(t)
	f.attach(d)
	fixtureFile(t, root, "same.txt", "first")
	v, e := f.trash(context.Background(), d, "/same.txt")
	if e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "same.txt", "second")
	if _, e = f.restoreRetained(context.Background(), d, v, "", ""); !errors.Is(e, files.ErrWriteConflict) {
		t.Fatal("must preserve destination", e)
	}
	if _, e = f.restoreRetained(context.Background(), d, v, "", "keep-both"); e != nil {
		t.Fatal(e)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "same.txt")); string(b) != "second" {
		t.Fatal(string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(root, "same (1).txt")); string(b) != "first" {
		t.Fatal(string(b))
	}
	v, e = f.trash(context.Background(), d, "/same (1).txt")
	if e != nil {
		t.Fatal(e)
	}
	if e = f.purgeRetained(d, v); e != nil {
		t.Fatal(e)
	}
	v, e = f.getRetained("trash", v.ID)
	if e != nil || v.State != "purged" {
		t.Fatal(v.State, e)
	}
	d.settings.Product.TrashBytes = 2
	if _, e = f.trash(context.Background(), d, "/same.txt"); !errors.Is(e, files.ErrCapacity) {
		t.Fatal(e)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "same.txt")); string(b) != "second" {
		t.Fatal("capacity failure lost original")
	}
}
func TestQuotaReservationCreditsAndSafeFailure(t *testing.T) {
	f, d, root, _ := featureFixture(t)
	d.server.Root = root
	d.user.QuotaBytes = 10 << 10
	if e := d.store.Users.Save(d.user); e != nil {
		t.Fatal(e)
	}
	f.attach(d)
	info, e := f.m.Create(d, "/first.bin", 8<<10, false, "", "")
	if e != nil {
		t.Fatal(e)
	}
	first := strings.Repeat("a", 4<<10)
	if _, e = f.m.Patch(info.ID, d, 0, strings.NewReader(first), int64(len(first))); e != nil {
		t.Fatal(e)
	}
	if _, e = f.m.Create(d, "/second.bin", 4<<10, false, "", ""); !errors.Is(e, files.ErrCapacity) {
		t.Fatal("reservation double counted or missing", e)
	}
	if _, e = f.m.Patch(info.ID, d, 4<<10, strings.NewReader(first), int64(len(first))); e != nil {
		t.Fatal(e)
	}
	if _, e = files.AtomicWrite(d.user.Fs, "/too-big.bin", strings.NewReader(strings.Repeat("x", 4<<10)), 0600, 0700); !errors.Is(e, files.ErrCapacity) {
		t.Fatal("ordinary write bypassed quota", e)
	}
	if _, e = os.Stat(filepath.Join(root, "too-big.bin")); !os.IsNotExist(e) {
		t.Fatal("failed write published", e)
	}
	view, e := f.storageView(d, d.user, false)
	if e != nil {
		t.Fatal(e)
	}
	if view["usedBytes"].(int64) != 8<<10 {
		t.Fatal(view)
	}
	if _, e = afero.ReadDir(d.user.Fs, "/"); e != nil {
		t.Fatal(e)
	}
}
