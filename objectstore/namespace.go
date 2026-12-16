package objectstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/spf13/afero"
	bolt "go.etcd.io/bbolt"
)

var _ afero.Fs = (*FS)(nil)

func (f *FS) Name() string { return "S3NamespaceFs" }
func (f *FS) get(key string) (node, error) {
	var n node
	e := f.db.View(func(tx *bolt.Tx) error { return decode(tx, "nodes", key, &n) })
	return n, e
}
func (f *FS) Stat(name string) (os.FileInfo, error) {
	key, e := f.key(name)
	if e != nil {
		return nil, pathError("stat", name, e)
	}
	n, e := f.get(key)
	if e != nil {
		return nil, pathError("stat", name, e)
	}
	return f.info(n), nil
}
func (f *FS) LstatIfPossible(name string) (os.FileInfo, bool, error) {
	i, e := f.Stat(name)
	return i, true, e
}
func (f *FS) info(n node) os.FileInfo { return fileInfo{n, f.device} }

type fileInfo struct {
	n      node
	device uint64
}

func (i fileInfo) Name() string       { return path.Base(i.n.Path) }
func (i fileInfo) Size() int64        { return i.n.Size }
func (i fileInfo) Mode() os.FileMode  { return os.FileMode(i.n.Mode) }
func (i fileInfo) ModTime() time.Time { return i.n.Modified }
func (i fileInfo) IsDir() bool        { return i.Mode().IsDir() }
func (i fileInfo) Sys() any {
	return objectStat{Dev: i.device, Ino: i.n.ID, UID: uint32(i.n.UID), GID: uint32(i.n.GID)}
}

type objectStat struct {
	Dev, Ino uint64
	UID      uint32 `json:"Uid"`
	GID      uint32 `json:"Gid"`
}

// FileBrowserDeviceID preserves the original anonymous stat type in persisted
// identities for file requests, scoped tokens and in-progress uploads.
func (s objectStat) FileBrowserDeviceID() string {
	return fmt.Sprintf("struct { Dev uint64; Ino uint64; Uid uint32; Gid uint32 }:%d", int64(s.Dev))
}

func (f *FS) touchParent(tx *bolt.Tx, key string) error {
	parent := path.Dir(key)
	var n node
	if e := decode(tx, "nodes", parent, &n); e != nil {
		return e
	}
	n.Modified = time.Now().UTC()
	return encode(tx, "nodes", parent, n)
}
func (f *FS) Mkdir(name string, mode os.FileMode) error    { return f.mkdir(name, mode, false) }
func (f *FS) MkdirAll(name string, mode os.FileMode) error { return f.mkdir(name, mode, true) }
func (f *FS) mkdir(name string, mode os.FileMode, parents bool) error {
	key, e := f.key(name)
	if e != nil {
		return pathError("mkdir", name, e)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if e = f.ensureWrite(); e != nil {
		return e
	}
	return pathError("mkdir", name, f.db.Update(func(tx *bolt.Tx) error {
		parts := []string{key}
		if parents {
			parts = []string{}
			current := "/"
			for _, p := range strings.Split(strings.Trim(key, "/"), "/") {
				if p != "" {
					current = path.Join(current, p)
					parts = append(parts, current)
				}
			}
		}
		for _, p := range parts {
			var old node
			e := decode(tx, "nodes", p, &old)
			if e == nil {
				if !os.FileMode(old.Mode).IsDir() {
					return os.ErrExist
				}
				if !parents {
					return os.ErrExist
				}
				continue
			}
			if !errors.Is(e, os.ErrNotExist) {
				return e
			}
			var parent node
			if e = decode(tx, "nodes", path.Dir(p), &parent); e != nil {
				return e
			}
			if !os.FileMode(parent.Mode).IsDir() {
				return os.ErrInvalid
			}
			id, e := tx.Bucket([]byte("nodes")).NextSequence()
			if e != nil {
				return e
			}
			n := node{ID: id, Path: p, Mode: uint32(os.ModeDir | mode.Perm()), UID: os.Getuid(), GID: os.Getgid(), Modified: time.Now().UTC()}
			if e = encode(tx, "nodes", p, n); e != nil {
				return e
			}
			if e = f.touchParent(tx, p); e != nil {
				return e
			}
		}
		return nil
	}))
}
func (f *FS) Create(name string) (afero.File, error) {
	return f.OpenFile(name, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0666)
}
func (f *FS) Open(name string) (afero.File, error) { return f.OpenFile(name, os.O_RDONLY, 0) }
func (f *FS) OpenFile(name string, flag int, mode os.FileMode) (afero.File, error) {
	key, e := f.key(name)
	if e != nil {
		return nil, pathError("open", name, e)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	n, e := f.get(key)
	exists := e == nil
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	write := flag&(os.O_CREATE|os.O_TRUNC|os.O_WRONLY|os.O_RDWR|os.O_APPEND) != 0
	if write {
		if e = f.ensureWrite(); e != nil {
			return nil, e
		}
	}
	if exists && flag&os.O_EXCL != 0 && flag&os.O_CREATE != 0 {
		return nil, pathError("open", name, os.ErrExist)
	}
	if !exists {
		if flag&os.O_CREATE == 0 {
			return nil, pathError("open", name, os.ErrNotExist)
		}
		e = f.db.Update(func(tx *bolt.Tx) error {
			var parent node
			if e := decode(tx, "nodes", path.Dir(key), &parent); e != nil {
				return e
			}
			if !os.FileMode(parent.Mode).IsDir() {
				return os.ErrInvalid
			}
			id, e := tx.Bucket([]byte("nodes")).NextSequence()
			if e != nil {
				return e
			}
			n = node{ID: id, Path: key, Mode: uint32(mode.Perm()), UID: os.Getuid(), GID: os.Getgid(), Modified: time.Now().UTC()}
			if e = encode(tx, "nodes", key, n); e != nil {
				return e
			}
			return f.touchParent(tx, key)
		})
		if e != nil {
			return nil, pathError("open", name, e)
		}
	}
	if os.FileMode(n.Mode).IsDir() && flag&(os.O_TRUNC|os.O_WRONLY|os.O_RDWR|os.O_APPEND) != 0 {
		return nil, pathError("open", name, os.ErrInvalid)
	}
	fd := &file{fs: f, n: n, flag: flag}
	if flag&os.O_APPEND != 0 {
		fd.offset = n.Size
	}
	if flag&os.O_TRUNC != 0 {
		if e = fd.truncateLocked(0); e != nil {
			return nil, e
		}
	}
	return fd, nil
}
func (f *FS) descendants(tx *bolt.Tx, key string) ([]node, error) {
	result := []node{}
	b := tx.Bucket([]byte("nodes"))
	c := b.Cursor()
	prefix := strings.TrimRight(key, "/") + "/"
	for k, v := c.Seek([]byte(key)); k != nil; k, v = c.Next() {
		p := string(k)
		if p != key && !strings.HasPrefix(p, prefix) {
			break
		}
		var n node
		if e := json.Unmarshal(v, &n); e != nil {
			return nil, e
		}
		result = append(result, n)
		if len(result) > 2000000 {
			return nil, errors.New("namespace operation entry budget exceeded")
		}
	}
	return result, nil
}
func (f *FS) Remove(name string) error    { return f.remove(name, false) }
func (f *FS) RemoveAll(name string) error { return f.remove(name, true) }
func (f *FS) remove(name string, recursive bool) error {
	key, e := f.key(name)
	if e != nil || key == "/" {
		return pathError("remove", name, os.ErrPermission)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if e = f.ensureWrite(); e != nil {
		return e
	}
	var nodes []node
	e = f.db.View(func(tx *bolt.Tx) error { var e error; nodes, e = f.descendants(tx, key); return e })
	if e != nil {
		return e
	}
	if len(nodes) == 0 {
		if recursive {
			return nil
		}
		return pathError("remove", name, os.ErrNotExist)
	}
	if !recursive && len(nodes) > 1 {
		return pathError("remove", name, errors.New("directory not empty"))
	}
	for _, n := range nodes {
		if e = f.abortNode(n); e != nil {
			return e
		}
	}
	return f.db.Update(func(tx *bolt.Tx) error {
		for _, n := range nodes {
			if e = f.retire(tx, n.Blob, n.Size); e != nil {
				return e
			}
			if e = tx.Bucket([]byte("nodes")).Delete([]byte(n.Path)); e != nil {
				return e
			}
		}
		return f.touchParent(tx, key)
	})
}
func (f *FS) Rename(oldname, newname string) error          { return f.rename(oldname, newname, false) }
func (f *FS) RenameNoReplace(oldname, newname string) error { return f.rename(oldname, newname, true) }
func (f *FS) rename(oldname, newname string, noReplace bool) error {
	old, e := f.key(oldname)
	if e != nil {
		return e
	}
	next, e := f.key(newname)
	if e != nil {
		return e
	}
	if old == next {
		return nil
	}
	if old == "/" || next == "/" || strings.HasPrefix(next, old+"/") {
		return os.ErrPermission
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if e = f.ensureWrite(); e != nil {
		return e
	}
	return f.db.Update(func(tx *bolt.Tx) error {
		var source, parent, target node
		if e := decode(tx, "nodes", old, &source); e != nil {
			return e
		}
		if e := decode(tx, "nodes", path.Dir(next), &parent); e != nil {
			return e
		}
		if !os.FileMode(parent.Mode).IsDir() {
			return os.ErrInvalid
		}
		targetExists := decode(tx, "nodes", next, &target) == nil
		if targetExists {
			if noReplace {
				return os.ErrExist
			}
			if os.FileMode(source.Mode).IsDir() != os.FileMode(target.Mode).IsDir() {
				return os.ErrInvalid
			}
			children, e := f.descendants(tx, next)
			if e != nil {
				return e
			}
			if len(children) > 1 {
				return errors.New("destination directory is not empty")
			}
			if e = f.retire(tx, target.Blob, target.Size); e != nil {
				return e
			}
		}
		nodes, e := f.descendants(tx, old)
		if e != nil {
			return e
		}
		for _, n := range nodes {
			if multipartExists(tx, n.ID) {
				return errors.New("complete staged multipart contents before renaming")
			}
		}
		for _, n := range nodes {
			if e = tx.Bucket([]byte("nodes")).Delete([]byte(n.Path)); e != nil {
				return e
			}
		}
		for _, n := range nodes {
			n.Path = next + strings.TrimPrefix(n.Path, old)
			if e = encode(tx, "nodes", n.Path, n); e != nil {
				return e
			}
		}
		if e = f.touchParent(tx, old); e != nil {
			return e
		}
		return f.touchParent(tx, next)
	})
}
func (f *FS) update(name string, fn func(*node)) error {
	key, e := f.key(name)
	if e != nil {
		return e
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if e = f.ensureWrite(); e != nil {
		return e
	}
	return f.db.Update(func(tx *bolt.Tx) error {
		var n node
		if e := decode(tx, "nodes", key, &n); e != nil {
			return e
		}
		fn(&n)
		return encode(tx, "nodes", key, n)
	})
}
func (f *FS) Chmod(name string, mode os.FileMode) error {
	return f.update(name, func(n *node) {
		n.Mode = uint32(os.FileMode(n.Mode).Type() | mode.Perm() | (mode & (os.ModeSetuid | os.ModeSetgid | os.ModeSticky)))
	})
}
func (f *FS) Chown(name string, uid, gid int) error {
	return f.update(name, func(n *node) {
		if uid >= 0 {
			n.UID = uid
		}
		if gid >= 0 {
			n.GID = gid
		}
	})
}
func (f *FS) Chtimes(name string, _ time.Time, mtime time.Time) error {
	return f.update(name, func(n *node) { n.Modified = mtime })
}
func (f *FS) readDir(key, after string, n int) ([]os.FileInfo, error) {
	items := []os.FileInfo{}
	e := f.db.View(func(tx *bolt.Tx) error {
		prefix := strings.TrimRight(key, "/") + "/"
		c := tx.Bucket([]byte("nodes")).Cursor()
		seek := prefix
		if after != "" {
			seek = after
		}
		k, v := c.Seek([]byte(seek))
		if string(k) == after {
			k, v = c.Next()
		}
		for ; k != nil && strings.HasPrefix(string(k), prefix); k, v = c.Next() {
			relative := strings.TrimPrefix(string(k), prefix)
			if relative == "" || strings.Contains(relative, "/") {
				continue
			}
			var row node
			if e := json.Unmarshal(v, &row); e != nil {
				return e
			}
			items = append(items, f.info(row))
			if n > 0 && len(items) == n {
				break
			}
		}
		return nil
	})
	sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
	if e == nil && n > 0 && len(items) == 0 {
		e = io.EOF
	}
	return items, e
}
