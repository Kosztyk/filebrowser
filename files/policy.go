package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/spf13/afero"
)

var ErrCapacity = errors.New("storage quota or capacity exceeded")

type Change struct {
	Kind, Path, Previous string
	Bytes                int64
}
type HistoryPolicy struct {
	Days, Versions int
	Bytes          int64
}
type Policy struct {
	// Grow returns a completion callback while holding an accounting reservation.
	// The callback receives actual signed growth and must always be called.
	Grow    func(path string, maximum int64) (func(actual int64), error)
	Move    func(source, destination string) (func(success bool) error, error)
	Read    func(path string) error
	Changed func(Change)
	Publish func(fs afero.Fs, stage, destination string, before FileVersion) error
	History HistoryPolicy
}

func WithPolicy(fs afero.Fs, p *Policy) afero.Fs {
	if s, ok := fs.(*ScopedFs); ok {
		c := *s
		c.policy = p
		return &c
	}
	return fs
}
func WithBoundary(fs afero.Fs, path string) afero.Fs {
	if s, ok := fs.(*ScopedFs); ok {
		c := *s
		c.boundary = filepath.Clean("/" + path)
		c.followExternal = false
		return &c
	}
	return fs
}
func StableIdentity(i os.FileInfo) string {
	if inode := statNumber(i, "Ino"); inode >= 0 {
		return fmt.Sprintf("%s:%d", DeviceID(i), inode)
	}
	return ""
}
func WithoutPolicy(fs afero.Fs) afero.Fs { return WithPolicy(fs, nil) }
func policyOf(fs afero.Fs) *Policy {
	if s, ok := fs.(*ScopedFs); ok {
		return s.policy
	}
	return nil
}
func historyPolicy(fs afero.Fs) HistoryPolicy {
	p := HistoryPolicy{7, 5, historyBudget}
	if h := policyOf(fs); h != nil {
		if h.History.Days > 0 {
			p.Days = h.History.Days
		}
		if h.History.Versions > 0 {
			p.Versions = h.History.Versions
		}
		if h.History.Bytes > 0 {
			p.Bytes = h.History.Bytes
		}
	}
	return p
}
func (s *ScopedFs) changed(c Change) {
	if s.policy != nil && s.policy.Changed != nil {
		s.policy.Changed(c)
	}
}
func (s *ScopedFs) grow(path string, n int64) (func(int64), error) {
	if s.policy != nil && s.policy.Grow != nil {
		return s.policy.Grow(path, n)
	}
	return func(int64) {}, nil
}
func (s *ScopedFs) wrapFile(f afero.File, path string, flag int) afero.File {
	if s.policy == nil || flag&(os.O_WRONLY|os.O_RDWR|os.O_APPEND|os.O_TRUNC|os.O_CREATE) == 0 {
		return f
	}
	return &policyFile{File: f, scope: s, path: path, append: flag&os.O_APPEND != 0}
}

type policyFile struct {
	afero.File
	scope  *ScopedFs
	path   string
	append bool
	mu     sync.Mutex
	dirty  bool
}

func (f *policyFile) write(p []byte, off int64, at bool) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, e := f.File.Stat()
	if e != nil {
		return 0, e
	}
	if !at {
		if f.append {
			off = info.Size()
		} else {
			off, e = f.File.Seek(0, io.SeekCurrent)
			if e != nil {
				return 0, e
			}
		}
	}
	if off < 0 || int64(len(p)) > int64(^uint64(0)>>1)-off {
		return 0, os.ErrInvalid
	}
	maximum := max(int64(0), off+int64(len(p))-info.Size())
	done, e := f.scope.grow(f.path, maximum)
	if e != nil {
		return 0, e
	}
	var n int
	if at {
		n, e = f.File.WriteAt(p, off)
	} else {
		n, e = f.File.Write(p)
	}
	done(max(int64(0), off+int64(n)-info.Size()))
	f.dirty = f.dirty || n > 0
	return n, e
}
func (f *policyFile) Write(p []byte) (int, error)              { return f.write(p, 0, false) }
func (f *policyFile) WriteAt(p []byte, off int64) (int, error) { return f.write(p, off, true) }
func (f *policyFile) WriteString(s string) (int, error)        { return f.Write([]byte(s)) }
func (f *policyFile) Truncate(n int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, e := f.File.Stat()
	if e != nil {
		return e
	}
	done, e := f.scope.grow(f.path, n-i.Size())
	if e != nil {
		return e
	}
	e = f.File.Truncate(n)
	delta := int64(0)
	if e == nil {
		delta = n - i.Size()
		f.dirty = true
	}
	done(delta)
	return e
}
func (f *policyFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.File.Close()
	if f.dirty {
		f.scope.changed(Change{Kind: "write", Path: f.path})
		f.dirty = false
	}
	return e
}

// WalkStream reads directory entries in bounded batches, never follows symbolic
// links and enforces count/depth/time limits for retained-data and index work.
func WalkStream(ctx context.Context, fs afero.Fs, root string, maxEntries, maxDepth int, visit func(string, os.FileInfo) error) error {
	count := 0
	var walk func(string, int) error
	walk = func(path string, depth int) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		if depth > maxDepth {
			return errors.New("directory depth budget exceeded")
		}
		info, _, e := Lstat(fs, path)
		if e != nil {
			return e
		}
		count++
		if count > maxEntries {
			return errors.New("directory entry budget exceeded")
		}
		if e = visit(path, info); e != nil {
			if e == filepath.SkipDir {
				return nil
			}
			return e
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		dir, e := fs.Open(path)
		if e != nil {
			return e
		}
		defer dir.Close()
		for {
			entries, readErr := dir.Readdir(256)
			for _, entry := range entries {
				if e = walk(filepath.Join(path, entry.Name()), depth+1); e != nil {
					return e
				}
			}
			if readErr == io.EOF {
				return nil
			}
			if readErr != nil {
				return readErr
			}
		}
	}
	return walk(filepath.Clean(root), 0)
}
func TreeBytes(fs afero.Fs, path string) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var n int64
	e := WalkStream(ctx, WithoutPolicy(InternalFs(fs)), path, 2000000, 256, func(_ string, i os.FileInfo) error {
		if i.Mode().IsRegular() {
			if i.Size() > int64(^uint64(0)>>1)-n {
				return ErrCapacity
			}
			n += i.Size()
		}
		return nil
	})
	if os.IsNotExist(e) {
		return 0, nil
	}
	return n, e
}
