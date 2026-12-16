package files

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/afero"
)

// ScopedFs is an afero.Fs that confines every operation to a base directory and
// refuses to follow a symbolic link whose on-disk target resolves outside that
// base. It wraps an *afero.BasePathFs — which already provides the lexical
// confinement — and adds a per-operation scope check on every call that would
// dereference a symlink at the OS layer (open, stat, lstat, chmod, …).
type ScopedFs struct {
	base           *afero.BasePathFs
	private        bool
	lease          string
	followExternal bool
	policy         *Policy
	boundary       string
}

var (
	_ afero.Fs      = (*ScopedFs)(nil)
	_ afero.Lstater = (*ScopedFs)(nil)
)

// maxSymlinkHops bounds how many dangling symlinks within() will follow before
// giving up, so a pathological chain cannot loop forever. It mirrors the kernel
// MAXSYMLINKS limit; the operation is rejected once the bound is exceeded.
const maxSymlinkHops = 255

func NewScopedFs(source afero.Fs, path string) *ScopedFs {
	if s, ok := source.(*ScopedFs); ok {
		source = s.base
	}
	if source.Name() == "OsFs" {
		if backend := backendAt(filepath.Clean(path)); backend != nil {
			source = backend
		}
	}
	return &ScopedFs{base: afero.NewBasePathFs(source, path).(*afero.BasePathFs)}
}

// NewFs keeps private staging protected even when external symlinks are enabled.
func NewFs(source afero.Fs, path string, followExternal bool) afero.Fs {
	s := NewScopedFs(source, path)
	s.followExternal = followExternal
	return s
}

// BasePath returns the underlying *afero.BasePathFs of a user filesystem built
// by NewFs, whether it is a *ScopedFs or a bare *afero.BasePathFs, or nil if it
// is neither.
func BasePath(fs afero.Fs) *afero.BasePathFs {
	switch f := fs.(type) {
	case *ScopedFs:
		return f.BasePathFs()
	case *afero.BasePathFs:
		return f
	}
	return nil
}

// BasePathFs returns the underlying *afero.BasePathFs.
func (s *ScopedFs) BasePathFs() *afero.BasePathFs { return s.base }

// RealPath resolves a scoped path to the real on-disk path by delegating to
// the underlying BasePathFs. This is needed by callers that need the actual
// filesystem path (e.g. disk.UsageWithContext).
func (s *ScopedFs) RealPath(name string) (string, error) {
	return s.base.RealPath(name)
}

// guard returns an error if name's on-disk target resolves outside the scope.
func (s *ScopedFs) guard(name string) error {
	if !s.private && IsPrivatePath(name) {
		return os.ErrPermission
	}
	ok, err := s.within(name)
	if err != nil {
		return err
	}
	if !ok {
		return os.ErrPermission
	}
	return nil
}

// within reports whether the on-disk target of p — after resolving any symbolic
// links — stays within the scoped root. It exists to stop a symlink that lives
// lexically inside the scope but points outside it from being followed for
// reads, writes, or shares.
//
// Paths that do not exist yet (e.g. a brand-new file being created) are
// validated against their nearest existing ancestor, so legitimate new files
// are always allowed. A dangling symlink — a link whose target does not exist
// yet — is the exception: it is followed to where it points and validated
// there, so a write cannot dereference the link to create a file outside the
// scope.
func (s *ScopedFs) within(p string) (bool, error) {
	rootName := "/"
	if s.boundary != "" {
		rootName = s.boundary
	}
	if IsVirtual(s) {
		root := afero.FullBaseFsPath(s.base, rootName)
		target := afero.FullBaseFsPath(s.base, p)
		return target == root || strings.HasPrefix(target, strings.TrimRight(root, string(filepath.Separator))+string(filepath.Separator)), nil
	}
	root, err := filepath.EvalSymlinks(afero.FullBaseFsPath(s.base, rootName))
	if err != nil {
		return false, err
	}

	target := afero.FullBaseFsPath(s.base, p)
	resolved, err := filepath.EvalSymlinks(target)
	// When target does not resolve, work out where the operation would actually
	// land. A non-existent regular path resolves to the file that would be
	// created inside its containing directory, so walk up to the nearest
	// existing ancestor and validate that. But when target itself is a dangling
	// symlink, follow it one level instead: validating its lexical parent would
	// wrongly accept a link pointing outside the scope, letting a write follow
	// the link and create the file out of bounds.
	for hops := 0; errors.Is(err, fs.ErrNotExist); {
		if fi, lerr := os.Lstat(target); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return false, os.ErrPermission
			}
			dest, rerr := os.Readlink(target)
			if rerr != nil {
				return false, rerr
			}
			if !filepath.IsAbs(dest) {
				// Resolve the link relative to the directory that really contains
				// it, not its lexical parent: a symlinked ancestor could otherwise
				// shift the computed target back into scope while the real write
				// lands outside it. The parent is guaranteed to resolve here
				// because os.Lstat above already traversed it.
				base, berr := filepath.EvalSymlinks(filepath.Dir(target))
				if berr != nil {
					return false, berr
				}
				dest = filepath.Join(base, dest)
			}
			target = filepath.Clean(dest)
		} else {
			parent := filepath.Dir(target)
			if parent == target {
				break
			}
			target = parent
		}
		resolved, err = filepath.EvalSymlinks(target)
	}
	if err != nil {
		return false, err
	}

	// Compare against root with a trailing separator so a sibling like
	// "/srvother" is not treated as being inside "/srv". When root is itself the
	// filesystem boundary (e.g. "/"), it already ends in a separator, so avoid
	// producing "//" — which no path would match — and accept any path under it.
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}

	// Even internal callers must use an explicit private path. Never allow
	// links inside staging to redirect a private write or a cleanup operation.
	if !IsPrivatePath(p) && IsPrivatePath(resolved) {
		return false, nil
	}
	if s.private && IsPrivatePath(p) {
		path := afero.FullBaseFsPath(s.base, filepath.Clean(p))
		for IsPrivatePath(path) {
			i, e := os.Lstat(path)
			if e != nil && !os.IsNotExist(e) {
				return false, e
			}
			if e == nil && i.Mode()&os.ModeSymlink != 0 {
				return false, nil
			}
			parent := filepath.Dir(path)
			if parent == path {
				break
			}
			path = parent
		}
	}
	return s.followExternal || resolved == root || strings.HasPrefix(resolved, prefix), nil
}

func (s *ScopedFs) Create(name string) (afero.File, error) {
	return s.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0666)
}

func (s *ScopedFs) Mkdir(name string, perm os.FileMode) error {
	if err := s.guard(name); err != nil {
		return err
	}
	err := s.base.Mkdir(name, perm)
	if err == nil {
		s.changed(Change{Kind: "mkdir", Path: name})
	}
	return err
}

func (s *ScopedFs) MkdirAll(path string, perm os.FileMode) error {
	if err := s.guard(path); err != nil {
		return err
	}
	_, before := s.base.Stat(path)
	err := s.base.MkdirAll(path, perm)
	if err == nil && os.IsNotExist(before) {
		s.changed(Change{Kind: "mkdir", Path: path})
	}
	return err
}

func (s *ScopedFs) Open(name string) (afero.File, error) {
	if err := s.guard(name); err != nil {
		return nil, err
	}
	if !s.private && s.policy != nil && s.policy.Read != nil {
		if e := s.policy.Read(name); e != nil {
			return nil, e
		}
	}
	f, err := s.base.Open(name)
	if err != nil || s.private {
		return f, err
	}
	return &privateFilteredFile{File: f}, nil
}

func (s *ScopedFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if err := s.guard(name); err != nil {
		return nil, err
	}
	if !s.private && s.policy != nil && s.policy.Read != nil && flag&(os.O_WRONLY|os.O_TRUNC) == 0 {
		if e := s.policy.Read(name); e != nil {
			return nil, e
		}
	}
	delta := int64(0)
	if flag&os.O_TRUNC != 0 {
		if i, e := s.base.Stat(name); e == nil && i.Mode().IsRegular() {
			delta = -i.Size()
		}
	}
	done, err := s.grow(name, delta)
	if err != nil {
		return nil, err
	}
	f, err := s.base.OpenFile(name, flag, perm)
	if err != nil {
		done(0)
		return nil, err
	}
	done(delta)
	f = s.wrapFile(f, name, flag)
	if flag&os.O_TRUNC != 0 {
		s.changed(Change{Kind: "write", Path: name})
	}
	if s.private {
		return f, nil
	}
	return &privateFilteredFile{File: f}, nil
}

func (s *ScopedFs) Remove(name string) error {
	if err := s.guard(name); err != nil {
		return err
	}
	n, e := TreeBytes(s, name)
	if e != nil {
		return e
	}
	done, e := s.grow(name, -n)
	if e != nil {
		return e
	}
	e = s.base.Remove(name)
	if e == nil {
		done(-n)
		s.changed(Change{Kind: "delete", Path: name, Bytes: n})
	} else {
		done(0)
	}
	return e
}

func (s *ScopedFs) RemoveAll(path string) error {
	if err := s.guard(path); err != nil {
		return err
	}
	n, e := TreeBytes(s, path)
	if e != nil {
		return e
	}
	done, e := s.grow(path, -n)
	if e != nil {
		return e
	}
	e = s.base.RemoveAll(path)
	if e == nil {
		done(-n)
		s.changed(Change{Kind: "delete", Path: path, Bytes: n})
	} else {
		done(0)
	}
	return e
}

func (s *ScopedFs) Rename(oldname, newname string) error {
	if err := s.guard(oldname); err != nil {
		return err
	}
	if err := s.guard(newname); err != nil {
		return err
	}
	if oldname == newname {
		return nil
	}
	if a, e := s.base.Stat(oldname); e == nil {
		if b, e := s.base.Stat(newname); e == nil && os.SameFile(a, b) {
			return s.base.Rename(oldname, newname)
		}
	}
	if s.policy != nil && s.policy.Move != nil {
		done, e := s.policy.Move(oldname, newname)
		if e != nil {
			return e
		}
		e = s.base.Rename(oldname, newname)
		completed := done(e == nil)
		if e == nil {
			s.changed(Change{Kind: "rename", Path: newname, Previous: oldname})
		}
		if e == nil {
			e = completed
		}
		return e
	}
	return s.base.Rename(oldname, newname)
}

func (s *ScopedFs) Stat(name string) (os.FileInfo, error) {
	if err := s.guard(name); err != nil {
		return nil, err
	}
	return s.base.Stat(name)
}

func (s *ScopedFs) Name() string { return "ScopedFs" }

func (s *ScopedFs) Chmod(name string, mode os.FileMode) error {
	if err := s.guard(name); err != nil {
		return err
	}
	return s.base.Chmod(name, mode)
}

func (s *ScopedFs) Chown(name string, uid, gid int) error {
	if err := s.guard(name); err != nil {
		return err
	}
	return s.base.Chown(name, uid, gid)
}

func (s *ScopedFs) Chtimes(name string, atime, mtime time.Time) error {
	if err := s.guard(name); err != nil {
		return err
	}
	return s.base.Chtimes(name, atime, mtime)
}

func (s *ScopedFs) LstatIfPossible(name string) (os.FileInfo, bool, error) {
	if err := s.guard(name); err != nil {
		return nil, false, err
	}
	return s.base.LstatIfPossible(name)
}

// Private directory entries never enter user listings or recursive walks.
type privateFilteredFile struct{ afero.File }

func (f *privateFilteredFile) Readdir(n int) ([]os.FileInfo, error) {
	out := []os.FileInfo{}
	for {
		request := n
		if n > 0 {
			request = n - len(out)
		}
		entries, e := f.File.Readdir(request)
		for _, i := range entries {
			if !IsPrivatePath(i.Name()) {
				out = append(out, i)
			}
		}
		if e != nil {
			if e == io.EOF && len(out) > 0 {
				return out, nil
			}
			return out, e
		}
		if n <= 0 || len(out) >= n {
			return out, nil
		}
	}
}
func (f *privateFilteredFile) Readdirnames(n int) ([]string, error) {
	entries, e := f.Readdir(n)
	names := make([]string, len(entries))
	for i, v := range entries {
		names[i] = v.Name()
	}
	return names, e
}
