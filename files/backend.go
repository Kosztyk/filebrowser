package files

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/spf13/afero"
)

type StorageBackend interface {
	afero.Fs
	RenameNoReplace(string, string) error
	PrepareUpload(string, int64) error
	ReconcileUpload(string, int64) error
	AcknowledgeUpload(string, int64) error
	CompleteUpload(string, int64) error
	CheckCapacity(int64, uint64) error
	Metrics() map[string]any
}

var backends = struct {
	sync.RWMutex
	roots map[string]StorageBackend
}{roots: map[string]StorageBackend{}}

func RegisterBackend(root string, backend StorageBackend) func() {
	root = filepath.Clean(root)
	backends.Lock()
	backends.roots[root] = backend
	backends.Unlock()
	return func() { backends.Lock(); delete(backends.roots, root); backends.Unlock() }
}
func backendAt(physical string) StorageBackend {
	backends.RLock()
	defer backends.RUnlock()
	var chosen StorageBackend
	longest := 0
	for root, b := range backends.roots {
		if (physical == root || strings.HasPrefix(physical, root+string(filepath.Separator))) && len(root) > longest {
			longest = len(root)
			chosen = b
		}
	}
	return chosen
}
func Backend(fs afero.Fs) StorageBackend {
	if b := BasePath(fs); b != nil {
		return backendAt(afero.FullBaseFsPath(b, "/"))
	}
	if b, ok := fs.(StorageBackend); ok {
		return b
	}
	return nil
}
func IsVirtual(fs afero.Fs) bool { return Backend(fs) != nil }
func backendPath(fs afero.Fs, path string) string {
	if b := BasePath(fs); b != nil {
		return afero.FullBaseFsPath(b, path)
	}
	return path
}
func PrepareUpload(fs afero.Fs, path string, n int64) error {
	if b := Backend(fs); b != nil {
		return b.PrepareUpload(backendPath(fs, path), n)
	}
	return nil
}
func ReconcileUpload(fs afero.Fs, path string, n int64) error {
	if b := Backend(fs); b != nil {
		return b.ReconcileUpload(backendPath(fs, path), n)
	}
	return nil
}
func AcknowledgeUpload(fs afero.Fs, path string, n int64) error {
	if b := Backend(fs); b != nil {
		return b.AcknowledgeUpload(backendPath(fs, path), n)
	}
	return nil
}
func CompleteUpload(fs afero.Fs, path string, n int64) error {
	if b := Backend(fs); b != nil {
		return b.CompleteUpload(backendPath(fs, path), n)
	}
	return nil
}
func BackendCapacity(fs afero.Fs, n int64, reserve uint64) error {
	if b := Backend(fs); b != nil {
		return b.CheckCapacity(n, reserve)
	}
	return os.ErrInvalid
}

func CompleteUploadContext(ctx context.Context, fs afero.Fs, path string, n int64) error {
	if b := Backend(fs); b != nil {
		if bound, ok := b.(interface {
			CompleteUploadContext(context.Context, string, int64) error
		}); ok {
			return bound.CompleteUploadContext(ctx, backendPath(fs, path), n)
		}
		return b.CompleteUpload(backendPath(fs, path), n)
	}
	return nil
}

func HintFileSize(fs afero.Fs, path string, size int64) error {
	if b := Backend(fs); b != nil {
		if hinted, ok := b.(interface{ SizeHint(string, int64) error }); ok {
			return hinted.SizeHint(backendPath(fs, path), size)
		}
	}
	return nil
}
