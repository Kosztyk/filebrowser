package objectstore

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"sync"

	"github.com/spf13/afero"
	bolt "go.etcd.io/bbolt"
)

var _ afero.File = (*file)(nil)

type file struct {
	mu             sync.Mutex
	fs             *FS
	n              node
	flag           int
	offset         int64
	reader         io.ReadCloser
	readerCancel   context.CancelFunc
	writer         *multipartWriter
	dirAfter       string
	dirEOF, closed bool
}

func (f *file) Name() string { return f.fs.physical(f.n.Path) }
func (f *file) Stat() (os.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, os.ErrClosed
	}
	n := f.n
	if f.writer != nil {
		n.Size = f.writer.m.Size
	}
	return f.fs.info(n), nil
}
func (f *file) read(p []byte) (int, error) {
	if f.closed {
		return 0, os.ErrClosed
	}
	if f.flag&os.O_WRONLY != 0 || os.FileMode(f.n.Mode).IsDir() {
		return 0, os.ErrPermission
	}
	if len(p) == 0 {
		return 0, nil
	}
	if f.offset >= f.n.Size {
		return 0, io.EOF
	}
	if f.writer != nil {
		return 0, errors.New("read is unavailable during an unacknowledged multipart append")
	}
	if f.n.Blob == "" {
		return 0, errors.New("multipart contents must be completed before reading")
	}
	if f.reader == nil {
		ctx, cancel := context.WithCancel(f.fs.ctx)
		r, e := f.fs.readObject(ctx, f.n.Blob, f.offset, -1)
		if e != nil {
			cancel()
			return 0, e
		}
		f.reader = r
		f.readerCancel = cancel
	}
	n, e := f.reader.Read(p)
	f.offset += int64(n)
	return n, e
}
func (f *file) Read(p []byte) (int, error) { f.mu.Lock(); defer f.mu.Unlock(); return f.read(p) }
func (f *file) ReadAt(p []byte, offset int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, os.ErrClosed
	}
	if offset < 0 {
		return 0, os.ErrInvalid
	}
	if offset >= f.n.Size {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if f.n.Blob == "" || f.writer != nil {
		return 0, os.ErrPermission
	}
	ctx, cancel := f.fs.requestContext()
	defer cancel()
	reader, e := f.fs.readObject(ctx, f.n.Blob, offset, min(f.n.Size-1, offset+int64(len(p))-1))
	if e != nil {
		return 0, e
	}
	defer reader.Close()
	n, e := io.ReadFull(reader, p)
	if errors.Is(e, io.ErrUnexpectedEOF) {
		e = io.EOF
	}
	return n, e
}
func (f *file) closeReader() {
	if f.reader != nil {
		_ = f.reader.Close()
		f.reader = nil
	}
	if f.readerCancel != nil {
		f.readerCancel()
		f.readerCancel = nil
	}
}
func (f *file) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, os.ErrClosed
	}
	size := f.n.Size
	if f.writer != nil {
		size = f.writer.m.Size
	}
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.offset
	case io.SeekEnd:
		offset += size
	default:
		return f.offset, os.ErrInvalid
	}
	if offset < 0 {
		return f.offset, os.ErrInvalid
	}
	if offset != f.offset {
		f.closeReader()
	}
	f.offset = offset
	return offset, nil
}
func (f *file) write(p []byte) (int, error) {
	if f.closed {
		return 0, os.ErrClosed
	}
	if f.flag&(os.O_RDWR|os.O_WRONLY) == 0 || os.FileMode(f.n.Mode).IsDir() {
		return 0, os.ErrPermission
	}
	if e := f.fs.ensureWrite(); e != nil {
		return 0, e
	}
	size := f.n.Size
	if f.writer != nil {
		size = f.writer.m.Size
	}
	if f.flag&os.O_APPEND != 0 {
		f.offset = size
	}
	if f.offset != size {
		return 0, errors.New("object writes must append or use an atomic staged replacement")
	}
	if f.writer != nil && f.writer.synced {
		current, e := f.fs.getMultipart(f.n)
		if e != nil {
			return 0, e
		}
		if !f.n.Persistent {
			if e = f.fs.AcknowledgeUpload(f.Name(), f.n.Size); e != nil {
				return 0, e
			}
		} else if current.Before != nil {
			return 0, errors.New("previous upload append is not acknowledged")
		}
		_ = f.writer.tail.Close()
		f.writer = nil
	}
	if f.writer == nil {
		writer, e := f.fs.beginMultipart(&f.n)
		if e != nil {
			return 0, e
		}
		f.writer = writer
	}
	f.closeReader()
	n, e := f.writer.Write(p)
	f.offset += int64(n)
	return n, e
}
func (f *file) Write(p []byte) (int, error) { f.mu.Lock(); defer f.mu.Unlock(); return f.write(p) }
func (f *file) WriteAt(p []byte, offset int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	previous := f.offset
	f.offset = offset
	n, e := f.write(p)
	f.offset = previous
	return n, e
}
func (f *file) WriteString(s string) (int, error) { return f.Write([]byte(s)) }
func (f *file) Sync() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return os.ErrClosed
	}
	if f.writer != nil {
		return f.writer.Sync()
	}
	return nil
}
func (f *file) truncateLocked(size int64) error {
	if size < 0 {
		return os.ErrInvalid
	}
	if f.flag&(os.O_RDWR|os.O_WRONLY) == 0 {
		return os.ErrPermission
	}
	if e := f.fs.ensureWrite(); e != nil {
		return e
	}
	m, e := f.fs.getMultipart(f.n)
	if f.writer != nil {
		m = f.writer.m
		e = nil
	}
	if e == nil && m.Before != nil && m.Before.Size == size {
		if f.writer != nil {
			_ = f.writer.tail.Close()
			f.writer = nil
		}
		if e = f.fs.rollbackMultipart(&f.n, m); e != nil {
			return e
		}
		f.offset = min(f.offset, size)
		return nil
	}
	if size == f.n.Size && f.writer == nil {
		return nil
	}
	if size != 0 {
		return errors.New("object truncation must match the saved append checkpoint")
	}
	if f.writer != nil {
		_ = f.writer.tail.Close()
		f.writer = nil
	}
	if e = f.fs.abortNode(f.n); e != nil {
		return e
	}
	old := f.n
	f.n.Blob = ""
	f.n.ETag = ""
	f.n.Size = 0
	f.offset = 0
	return f.fs.db.Update(func(tx *bolt.Tx) error {
		if e := f.fs.retire(tx, old.Blob, old.Size); e != nil {
			return e
		}
		return encode(tx, "nodes", f.n.Path, f.n)
	})
}
func (f *file) Truncate(size int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return os.ErrClosed
	}
	return f.truncateLocked(size)
}
func (f *file) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closeReader()
	var e error
	if f.writer != nil {
		e = f.writer.Close()
		f.writer = nil
	}
	if e == nil && f.flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 && !os.FileMode(f.n.Mode).IsDir() {
		current, err := f.fs.get(f.n.Path)
		if err != nil {
			e = err
		} else {
			f.n = current
			if !current.Persistent {
				if err = f.fs.AcknowledgeUpload(f.Name(), current.Size); err == nil {
					e = f.fs.completeNode(&f.n)
				} else {
					e = err
				}
			}
		}
	}
	f.closed = true
	return e
}
func (f *file) Readdir(n int) ([]os.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, os.ErrClosed
	}
	if !os.FileMode(f.n.Mode).IsDir() {
		return nil, os.ErrInvalid
	}
	if f.dirEOF {
		if n <= 0 {
			return []os.FileInfo{}, nil
		}
		return nil, io.EOF
	}
	entries, e := f.fs.readDir(f.n.Path, f.dirAfter, n)
	if len(entries) > 0 {
		f.dirAfter = path.Join(f.n.Path, entries[len(entries)-1].Name())
	}
	if errors.Is(e, io.EOF) || n <= 0 {
		f.dirEOF = true
	}
	return entries, e
}
func (f *file) Readdirnames(n int) ([]string, error) {
	entries, e := f.Readdir(n)
	names := make([]string, len(entries))
	for i, v := range entries {
		names[i] = v.Name()
	}
	return names, e
}
