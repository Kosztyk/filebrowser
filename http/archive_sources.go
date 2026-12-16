package fbhttp

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/mholt/archives"
	"github.com/spf13/afero"
)

const archiveMetadataLimit = 128 << 20

// Some archivers finalize buffered output in a deferred Close and discard
// its error. Remember even the last write failure before publishing a result.
type archiveOutput struct {
	io.Writer
	err error
}

func (w *archiveOutput) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.Writer.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

func writeArchive(ctx context.Context, archiver archives.Archival, output io.Writer, entries []archives.FileInfo) error {
	w := &archiveOutput{Writer: output}
	if err := archiver.Archive(ctx, w, entries); err != nil {
		return err
	}
	if w.err != nil {
		return w.err
	}
	return ctx.Err()
}

// The manifest has already charged each regular file's exact length against
// the aggregate size limit. Do not copy data appended after enumeration.
type checkedArchiveReader struct {
	fs.File
	ctx    context.Context
	before files.FileVersion
	read   int64
}

func (r *checkedArchiveReader) Read(p []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	if len(p) == 0 {
		return 0, nil
	}
	remaining := r.before.Size - r.read
	if remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, e := r.File.Read(p)
	r.read += int64(n)
	// The archiver uses io.CopyN. It can stop before EOF and disregard
	// an error returned alongside the last bytes. Verify before returning
	// that chunk, and withhold it if the file changed during the read.
	if e != nil && e != io.EOF {
		return 0, e
	}
	if r.read == r.before.Size || e == io.EOF {
		after, err := r.Stat()
		if err != nil || r.read != r.before.Size || files.VersionInfo(after) != r.before {
			return 0, files.ErrWriteConflict
		}
	}
	return n, e
}

func collectArchiveFiles(ctx context.Context, d *data, paths []string, common string) ([]archives.FileInfo, error) {
	limits := d.settings.Work.Effective()
	remaining := limits.ArchiveBytes
	common = filepath.Clean("/" + common)
	out := []archives.FileInfo{}
	visited, scheduled, names := map[string]bool{}, map[string]bool{}, map[string]bool{}
	type node struct {
		path  string
		depth int
	}
	pending := []node{}
	metadataBytes := 0
	enqueue := func(p string, depth int) error {
		if scheduled[p] {
			return nil
		}
		if depth > limits.ArchiveDepth {
			return errors.New("archive source depth limit exceeded")
		}
		metadataBytes += len(p) + 512
		// The common root directory is not itself an archive entry.
		if int64(len(scheduled)) >= limits.ArchiveEntries+1 || metadataBytes > archiveMetadataLimit {
			return errors.New("archive source count or metadata budget exceeded")
		}
		scheduled[p] = true
		pending = append(pending, node{p, depth})
		return nil
	}
	for i := len(paths) - 1; i >= 0; i-- {
		if err := enqueue(filepath.Clean("/"+paths[i]), 0); err != nil {
			return nil, err
		}
	}
	for len(pending) > 0 {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		n := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if !d.Check(n.path) {
			if n.depth == 0 {
				return nil, os.ErrPermission
			}
			continue
		}
		info, e := d.user.Fs.Stat(n.path)
		if e != nil {
			// A symlink pointing outside a shared folder must be omitted.
			if n.depth > 0 && errors.Is(e, os.ErrPermission) {
				continue
			}
			return nil, e
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		if info.IsDir() {
			physical := n.path
			if base := files.BasePath(d.user.Fs); base != nil && !files.IsVirtual(d.user.Fs) {
				physical = afero.FullBaseFsPath(base, n.path)
				if resolved, e := filepath.EvalSymlinks(physical); e == nil {
					physical = resolved
				}
			}
			if visited[physical] {
				continue
			}
			visited[physical] = true
		} else {
			if info.Size() < 0 || info.Size() > remaining {
				return nil, errors.New("archive source byte budget exceeded")
			}
			if e := ensureReadable(d, n.path); e != nil {
				return nil, e
			}
			remaining -= info.Size()
		}
		if n.path != common || !info.IsDir() {
			name, err := filepath.Rel(common, n.path)
			if err != nil {
				return nil, err
			}
			if n.path == common {
				name = filepath.Base(n.path)
			}
			name = filepath.ToSlash(strings.ReplaceAll(name, "\\", "_"))
			if strings.Count(name, "/")+1 > limits.ArchiveDepth {
				return nil, errors.New("archive source depth limit exceeded")
			}
			if !fs.ValidPath(name) || name == "." || names[name] {
				return nil, os.ErrPermission
			}
			if int64(len(out)) >= limits.ArchiveEntries {
				return nil, errors.New("archive source entry budget exceeded")
			}
			names[name] = true
			path, before := n.path, files.VersionInfo(info)
			out = append(out, archives.FileInfo{FileInfo: info, NameInArchive: name, Open: func() (fs.File, error) {
				if e := ctx.Err(); e != nil {
					return nil, e
				}
				fd, e := d.user.Fs.Open(path)
				if e != nil {
					return nil, e
				}
				current, e := fd.Stat()
				if e != nil || files.VersionInfo(current) != before {
					_ = fd.Close()
					return nil, files.ErrWriteConflict
				}
				reportJobProgress(ctx, 1, 0)
				return &checkedArchiveReader{File: fd, ctx: ctx, before: before}, nil
			}})
		}
		if info.IsDir() {
			dir, e := d.user.Fs.Open(n.path)
			if e != nil {
				return nil, e
			}
			for {
				if err := ctx.Err(); err != nil {
					_ = dir.Close()
					return nil, err
				}
				entries, err := dir.Readdir(256)
				for _, entry := range entries {
					if e := enqueue(filepath.Join(n.path, entry.Name()), n.depth+1); e != nil {
						_ = dir.Close()
						return nil, e
					}
				}
				if err == io.EOF {
					break
				}
				if err != nil {
					_ = dir.Close()
					return nil, err
				}
			}
			if e := dir.Close(); e != nil {
				return nil, e
			}
		}
	}
	return out, nil
}

func archiveContext(ctx context.Context, d *data) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(d.settings.Work.Effective().ArchiveSeconds)*time.Second)
}
