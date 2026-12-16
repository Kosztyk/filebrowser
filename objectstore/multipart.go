package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	minio "github.com/minio/minio-go/v7"
	bolt "go.etcd.io/bbolt"
)

type checkpoint struct {
	Size      int64
	Parts     []minio.CompletePart
	Tail      string
	TailBytes int64
}
type multipart struct {
	NodeID                              uint64
	Path, Key, UploadID, Tail, WorkTail string
	Size, TailBytes, PartSize           int64
	Parts                               []minio.CompletePart
	Before                              *checkpoint
	Completing                          bool
	Created                             time.Time
}

func nodeKey(id uint64) string { return strconv.FormatUint(id, 10) }
func multipartExists(tx *bolt.Tx, id uint64) bool {
	return tx.Bucket([]byte("multipart")).Get([]byte(nodeKey(id))) != nil
}
func (f *FS) getMultipart(n node) (multipart, error) {
	var m multipart
	e := f.db.View(func(tx *bolt.Tx) error { return decode(tx, "multipart", nodeKey(n.ID), &m) })
	return m, e
}
func (f *FS) saveMultipart(m multipart, n *node) error {
	return f.db.Update(func(tx *bolt.Tx) error {
		if n != nil {
			var old node
			if e := decode(tx, "nodes", n.Path, &old); e != nil {
				return e
			}
			if old.ID != n.ID {
				return os.ErrNotExist
			}
			if e := encode(tx, "nodes", n.Path, n); e != nil {
				return e
			}
		}
		return encode(tx, "multipart", nodeKey(m.NodeID), m)
	})
}
func (f *FS) tailPath(name string) (string, error) {
	if name == "" || filepath.Base(name) != name || len(name) > 100 {
		return "", os.ErrPermission
	}
	return filepath.Join(f.cache, name), nil
}
func (f *FS) removeTail(name string) {
	if p, e := f.tailPath(name); e == nil {
		_ = os.Remove(p)
	}
}
func (f *FS) PrepareUpload(name string, length int64) error {
	key, e := f.key(name)
	if e != nil {
		return e
	}
	if length < 0 || length > 5*(1<<40) {
		return errors.New("object uploads support up to 5 TiB")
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
		if n.Size != 0 {
			return os.ErrInvalid
		}
		n.Persistent = true
		part := max(f.cfg.PartMiB*(1<<20), ((length+9999)/10000+(1<<20)-1)/(1<<20)*(1<<20))
		if part > 512<<20 {
			return os.ErrInvalid
		}
		n.PartSize = part
		if e := f.checkCacheCapacity(2*part, 0); e != nil {
			return e
		}
		if e := encode(tx, "nodes", key, n); e != nil {
			return e
		}
		return encode(tx, "multipart", nodeKey(n.ID), multipart{NodeID: n.ID, Path: key, Key: f.objectName(randomID()), PartSize: part, Created: time.Now().UTC()})
	})
}
func (f *FS) AcknowledgeUpload(name string, offset int64) error {
	key, e := f.key(name)
	if e != nil {
		return e
	}
	n, e := f.get(key)
	if e != nil {
		return e
	}
	m, e := f.getMultipart(n)
	if errors.Is(e, os.ErrNotExist) {
		if n.Size == offset {
			return nil
		}
		return os.ErrInvalid
	}
	if e != nil {
		return e
	}
	if m.Size != offset || n.Size != offset {
		return errors.New("object acknowledgement offset does not match durable contents")
	}
	old := ""
	if m.Before != nil {
		old = m.Before.Tail
	}
	m.Before = nil
	if e = f.saveMultipart(m, nil); e == nil && old != m.Tail {
		f.removeTail(old)
	}
	return e
}
func (f *FS) ReconcileUpload(name string, offset int64) error {
	key, e := f.key(name)
	if e != nil {
		return e
	}
	n, e := f.get(key)
	if e != nil {
		return e
	}
	m, e := f.getMultipart(n)
	if errors.Is(e, os.ErrNotExist) {
		if n.Size != offset {
			return errors.New("object stage is shorter than its upload checkpoint")
		}
		return nil
	}
	if e != nil {
		return e
	}
	if m.Size == offset && n.Size == offset && m.WorkTail == "" {
		return f.AcknowledgeUpload(name, offset)
	}
	if m.Before == nil || m.Before.Size != offset {
		return errors.New("multipart checkpoint cannot be reconciled without discarding acknowledged bytes")
	}
	return f.rollbackMultipart(&n, m)
}
func (f *FS) rollbackMultipart(n *node, m multipart) error {
	if m.Before == nil {
		return os.ErrInvalid
	}
	discard := []string{m.Tail, m.WorkTail}
	before := m.Before
	m.Size = before.Size
	m.Parts = append([]minio.CompletePart(nil), before.Parts...)
	m.Tail = before.Tail
	m.TailBytes = before.TailBytes
	m.WorkTail = ""
	m.Before = nil
	m.Completing = false
	n.Size = m.Size
	if e := f.saveMultipart(m, n); e != nil {
		return e
	}
	for _, tail := range discard {
		if tail != m.Tail {
			f.removeTail(tail)
		}
	}
	return nil
}
func (f *FS) CompleteUpload(name string, offset int64) error {
	return f.CompleteUploadContext(f.ctx, name, offset)
}
func (f *FS) CompleteUploadContext(ctx context.Context, name string, offset int64) error {
	if e := f.ReconcileUpload(name, offset); e != nil {
		return e
	}
	key, e := f.key(name)
	if e != nil {
		return e
	}
	n, e := f.get(key)
	if e != nil {
		return e
	}
	return f.completeNode(&n, ctx)
}
func (f *FS) beginMultipart(n *node) (*multipartWriter, error) {
	if e := f.ensureWrite(); e != nil {
		return nil, e
	}
	m, e := f.getMultipart(*n)
	if errors.Is(e, os.ErrNotExist) {
		m = multipart{NodeID: n.ID, Path: n.Path, Key: f.objectName(randomID()), PartSize: max(f.cfg.PartMiB*(1<<20), n.PartSize), Created: time.Now().UTC()}
		if n.Size > 0 {
			if e = f.seedMultipart(*n, &m); e != nil {
				return nil, e
			}
		}
		e = f.saveMultipart(m, nil)
	}
	if e != nil {
		return nil, e
	}
	if m.Before != nil {
		return nil, errors.New("previous multipart append has not been acknowledged")
	}
	if e = f.checkCacheCapacity(2*m.PartSize, 0); e != nil {
		return nil, e
	}
	m.Before = &checkpoint{Size: m.Size, Parts: append([]minio.CompletePart(nil), m.Parts...), Tail: m.Tail, TailBytes: m.TailBytes}
	m.WorkTail = randomID() + ".tail"
	out, e := f.newTail(m.WorkTail, m.TailBytes)
	if e != nil {
		return nil, e
	}
	if m.TailBytes > 0 {
		old, e := f.tailPath(m.Tail)
		if e != nil {
			out.Close()
			f.removeTail(m.WorkTail)
			return nil, e
		}
		in, e := os.Open(old)
		if e != nil {
			out.Close()
			f.removeTail(m.WorkTail)
			return nil, e
		}
		_, e = io.Copy(out, in)
		_ = in.Close()
		if e != nil {
			out.Close()
			f.removeTail(m.WorkTail)
			return nil, e
		}
	}
	if e = out.Sync(); e == nil {
		e = f.saveMultipart(m, nil)
	}
	if e != nil {
		out.Close()
		f.removeTail(m.WorkTail)
		return nil, e
	}
	return &multipartWriter{fs: f, n: n, m: m, tail: out}, nil
}

// A completed partial checkpoint (for backup/export) can restart multipart using
// server-side copies of its immutable prefix; only its short final tail is read.
func (f *FS) seedMultipart(n node, m *multipart) error {
	if n.Blob == "" {
		return errors.New("non-empty object has no immutable payload")
	}
	if e := f.checkCacheCapacity(2*m.PartSize, 0); e != nil {
		return e
	}
	ctx, cancel := f.requestContext()
	defer cancel()
	id, e := f.core.NewMultipartUpload(ctx, f.cfg.Bucket, m.Key, minio.PutObjectOptions{})
	if e != nil {
		return e
	}
	m.UploadID = id
	ok := false
	defer func() {
		if !ok {
			_ = f.core.AbortMultipartUpload(ctx, f.cfg.Bucket, m.Key, id)
		}
	}()
	full := n.Size / m.PartSize
	for part := int64(0); part < full; part++ {
		copied, e := f.core.CopyObjectPart(ctx, f.cfg.Bucket, n.Blob, f.cfg.Bucket, m.Key, id, int(part+1), part*m.PartSize, m.PartSize, nil)
		if e != nil {
			return e
		}
		m.Parts = append(m.Parts, copied)
	}
	m.TailBytes = n.Size - full*m.PartSize
	m.Size = n.Size
	if m.TailBytes > 0 {
		m.Tail = randomID() + ".tail"
		out, e := f.newTail(m.Tail, m.TailBytes)
		if e != nil {
			return e
		}
		reader, e := f.readObject(ctx, n.Blob, full*m.PartSize, n.Size-1)
		if e == nil {
			_, e = io.Copy(out, reader)
			_ = reader.Close()
		}
		if e == nil {
			e = out.Sync()
		}
		closed := out.Close()
		if e == nil {
			e = closed
		}
		if e != nil {
			f.removeTail(m.Tail)
			return e
		}
	}
	ok = true
	return nil
}

type multipartWriter struct {
	fs     *FS
	n      *node
	m      multipart
	tail   *os.File
	synced bool
}

func (w *multipartWriter) ensureUpload() error {
	if w.m.UploadID != "" {
		return nil
	}
	ctx, cancel := w.fs.requestContext()
	defer cancel()
	id, e := w.fs.core.NewMultipartUpload(ctx, w.fs.cfg.Bucket, w.m.Key, minio.PutObjectOptions{})
	if e != nil {
		return e
	}
	w.m.UploadID = id
	return w.fs.saveMultipart(w.m, nil)
}
func (w *multipartWriter) flushPart() error {
	if w.m.TailBytes != w.m.PartSize {
		return os.ErrInvalid
	}
	if len(w.m.Parts) >= 10000 {
		return errors.New("S3 multipart part limit reached")
	}
	if e := w.ensureUpload(); e != nil {
		return e
	}
	if e := w.tail.Sync(); e != nil {
		return e
	}
	if _, e := w.tail.Seek(0, io.SeekStart); e != nil {
		return e
	}
	hash := sha256.New()
	if _, e := io.Copy(hash, w.tail); e != nil {
		return e
	}
	_, _ = w.tail.Seek(0, io.SeekStart)
	ctx, cancel := w.fs.requestContext()
	defer cancel()
	part, e := w.fs.core.PutObjectPart(ctx, w.fs.cfg.Bucket, w.m.Key, w.m.UploadID, len(w.m.Parts)+1, w.tail, w.m.PartSize, minio.PutObjectPartOptions{Sha256Hex: hex.EncodeToString(hash.Sum(nil))})
	if e != nil {
		return e
	}
	w.m.Parts = append(w.m.Parts, minio.CompletePart{PartNumber: part.PartNumber, ETag: part.ETag})
	old := w.m.WorkTail
	_ = w.tail.Close()
	w.m.WorkTail = randomID() + ".tail"
	w.m.TailBytes = 0
	path, _ := w.fs.tailPath(w.m.WorkTail)
	w.tail, e = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	if e = w.fs.saveMultipart(w.m, nil); e != nil {
		return e
	}
	if w.m.Before == nil || old != w.m.Before.Tail {
		w.fs.removeTail(old)
	}
	return nil
}
func (w *multipartWriter) Write(p []byte) (int, error) {
	if w.synced {
		return 0, errors.New("append checkpoint is already synced")
	}
	if e := w.fs.ensureWrite(); e != nil {
		return 0, e
	}
	total := 0
	for len(p) > 0 {
		n := min(int64(len(p)), w.m.PartSize-w.m.TailBytes)
		w.fs.cacheMu.Lock()
		if e := w.fs.checkCacheCapacity(n, 0); e != nil {
			w.fs.cacheMu.Unlock()
			return total, e
		}
		written, e := w.tail.Write(p[:int(n)])
		w.fs.cacheMu.Unlock()
		w.m.TailBytes += int64(written)
		w.m.Size += int64(written)
		total += written
		p = p[written:]
		if e != nil {
			return total, e
		}
		if w.m.TailBytes == w.m.PartSize {
			if e = w.flushPart(); e != nil {
				return total, e
			}
		}
	}
	return total, nil
}
func (w *multipartWriter) Sync() error {
	if w.synced {
		return nil
	}
	if e := w.tail.Sync(); e != nil {
		return e
	}
	w.m.Tail = w.m.WorkTail
	w.m.WorkTail = ""
	w.n.Size = w.m.Size
	w.n.Modified = time.Now().UTC()
	if e := w.fs.saveMultipart(w.m, w.n); e != nil {
		return e
	}
	w.synced = true
	return nil
}
func (w *multipartWriter) Close() error {
	e := w.Sync()
	closed := w.tail.Close()
	if e != nil {
		return e
	}
	return closed
}
func (f *FS) completeNode(n *node, parents ...context.Context) error {
	m, e := f.getMultipart(*n)
	if errors.Is(e, os.ErrNotExist) && n.Blob != "" {
		return nil
	}
	if errors.Is(e, os.ErrNotExist) {
		m = multipart{NodeID: n.ID, Path: n.Path, Key: f.objectName(randomID()), PartSize: max(f.cfg.PartMiB*(1<<20), n.PartSize), Created: time.Now().UTC()}
		if e = f.saveMultipart(m, nil); e != nil {
			return e
		}
	} else if e != nil {
		return e
	}
	if m.Before != nil {
		return errors.New("acknowledge multipart bytes before completion")
	}
	if m.Size != n.Size || m.WorkTail != "" {
		return errors.New("incomplete multipart checkpoint")
	}
	ctx, cancel := f.requestContext()
	if len(parents) > 0 {
		cancel()
		duration, _ := time.ParseDuration(f.cfg.RequestTimeout)
		ctx, cancel = context.WithTimeout(parents[0], duration)
	}
	defer cancel()
	// Completing is durable before the upstream call; StatObject resolves a lost
	// completion response after a crash, without creating another object.
	if m.Completing {
		info, e := f.core.StatObject(ctx, f.cfg.Bucket, m.Key, minio.StatObjectOptions{})
		if e == nil && info.Size == m.Size {
			return f.finishMultipart(n, m, info.ETag)
		}
	}
	m.Completing = true
	if e = f.saveMultipart(m, nil); e != nil {
		return e
	}
	var result minio.UploadInfo
	if len(m.Parts) == 0 {
		var reader io.ReadSeeker = bytes.NewReader(nil)
		var tail *os.File
		if m.TailBytes > 0 {
			path, e := f.tailPath(m.Tail)
			if e != nil {
				return e
			}
			tail, e = os.Open(path)
			if e != nil {
				return e
			}
			defer tail.Close()
			reader = tail
		}
		hash := sha256.New()
		if _, e = io.Copy(hash, reader); e != nil {
			return e
		}
		_, _ = reader.Seek(0, io.SeekStart)
		result, e = f.core.PutObject(ctx, f.cfg.Bucket, m.Key, reader, m.Size, "", hex.EncodeToString(hash.Sum(nil)), minio.PutObjectOptions{})
		if e == nil && m.UploadID != "" {
			_ = f.core.AbortMultipartUpload(ctx, f.cfg.Bucket, m.Key, m.UploadID)
		}
	} else {
		parts := append([]minio.CompletePart(nil), m.Parts...)
		if m.TailBytes > 0 {
			path, e := f.tailPath(m.Tail)
			if e != nil {
				return e
			}
			tail, e := os.Open(path)
			if e != nil {
				return e
			}
			hash := sha256.New()
			_, e = io.Copy(hash, tail)
			if e == nil {
				_, e = tail.Seek(0, io.SeekStart)
			}
			var part minio.ObjectPart
			if e == nil {
				part, e = f.core.PutObjectPart(ctx, f.cfg.Bucket, m.Key, m.UploadID, len(parts)+1, tail, m.TailBytes, minio.PutObjectPartOptions{Sha256Hex: hex.EncodeToString(hash.Sum(nil))})
			}
			_ = tail.Close()
			if e != nil {
				return e
			}
			parts = append(parts, minio.CompletePart{PartNumber: part.PartNumber, ETag: part.ETag})
		}
		result, e = f.core.CompleteMultipartUpload(ctx, f.cfg.Bucket, m.Key, m.UploadID, parts, minio.PutObjectOptions{})
	}
	if e != nil {
		info, statErr := f.core.StatObject(ctx, f.cfg.Bucket, m.Key, minio.StatObjectOptions{})
		if statErr != nil || info.Size != m.Size {
			return e
		}
		return f.finishMultipart(n, m, info.ETag)
	}
	return f.finishMultipart(n, m, result.ETag)
}
func (f *FS) finishMultipart(n *node, m multipart, etag string) error {
	old := n.Blob
	n.Blob = m.Key
	n.ETag = etag
	n.Size = m.Size
	e := f.db.Update(func(tx *bolt.Tx) error {
		var current node
		if e := decode(tx, "nodes", n.Path, &current); e != nil {
			return e
		}
		if current.ID != n.ID {
			return os.ErrNotExist
		}
		if old != "" && old != n.Blob {
			if e := f.retire(tx, old, current.Size); e != nil {
				return e
			}
		}
		if e := encode(tx, "nodes", n.Path, n); e != nil {
			return e
		}
		if e := encode(tx, "blobs", n.Blob, blobRecord{Size: n.Size, Created: time.Now().UTC()}); e != nil {
			return e
		}
		return tx.Bucket([]byte("multipart")).Delete([]byte(nodeKey(n.ID)))
	})
	if e == nil {
		f.removeTail(m.Tail)
		f.removeTail(m.WorkTail)
		if m.Before != nil {
			f.removeTail(m.Before.Tail)
		}
	}
	return e
}
func (f *FS) abortNode(n node) error {
	m, e := f.getMultipart(n)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	if m.UploadID != "" {
		ctx, cancel := f.requestContext()
		e = f.core.AbortMultipartUpload(ctx, f.cfg.Bucket, m.Key, m.UploadID)
		cancel()
		if e != nil && minio.ToErrorResponse(e).Code != "NoSuchUpload" {
			return e
		}
	}
	// A completion may have reached S3 even if its response was lost.
	if m.Completing {
		ctx, cancel := f.requestContext()
		if info, err := f.core.StatObject(ctx, f.cfg.Bucket, m.Key, minio.StatObjectOptions{}); err == nil {
			e = f.db.Update(func(tx *bolt.Tx) error { return f.retire(tx, m.Key, info.Size) })
		}
		cancel()
		if e != nil {
			return e
		}
	}
	if e = f.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("multipart")).Delete([]byte(nodeKey(n.ID))) }); e != nil {
		return e
	}
	f.removeTail(m.Tail)
	f.removeTail(m.WorkTail)
	if m.Before != nil {
		f.removeTail(m.Before.Tail)
	}
	return nil
}
func (f *FS) recoverMultipart() error {
	list := []multipart{}
	e := f.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("multipart")).ForEach(func(_, v []byte) error {
			var m multipart
			if e := json.Unmarshal(v, &m); e != nil {
				return e
			}
			list = append(list, m)
			return nil
		})
	})
	if e != nil {
		return e
	}
	for _, m := range list {
		n, e := f.get(m.Path)
		if e != nil || n.ID != m.NodeID {
			return errors.New("orphaned multipart metadata requires review")
		}
		if m.TailBytes > 0 && m.Tail != "" {
			p, e := f.tailPath(m.Tail)
			if e != nil {
				return e
			}
			info, e := os.Stat(p)
			if e != nil || info.Size() != m.TailBytes {
				if m.Before == nil {
					return fmt.Errorf("multipart tail is missing for %s", m.Path)
				}
			}
		}
		if m.Completing && m.Before == nil {
			if e = f.completeNode(&n); e != nil {
				return e
			}
		}
	}
	return nil
}

func (f *FS) newTail(name string, size int64) (*os.File, error) {
	f.cacheMu.Lock()
	defer f.cacheMu.Unlock()
	if e := f.checkCacheCapacity(size, 0); e != nil {
		return nil, e
	}
	p, e := f.tailPath(name)
	if e != nil {
		return nil, e
	}
	out, e := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = out.Truncate(size); e != nil {
		out.Close()
		f.removeTail(name)
		return nil, e
	}
	return out, nil
}
func (f *FS) SizeHint(name string, size int64) error {
	if size < 0 || size > 5*(1<<40) {
		return os.ErrInvalid
	}
	part := max(f.cfg.PartMiB*(1<<20), ((size+9999)/10000+(1<<20)-1)/(1<<20)*(1<<20))
	if part > 512<<20 {
		return os.ErrInvalid
	}
	return f.update(name, func(n *node) { n.PartSize = max(n.PartSize, part) })
}
