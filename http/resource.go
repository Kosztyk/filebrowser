package fbhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/fileutils"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/spf13/afero"
)

var resourceGetHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	q := r.URL.Query()
	encoding := r.Header.Get("X-Encoding") == "true"
	if d.features != nil && q.Get("paged") == "true" {
		status, err := d.features.directoryPage(w, r, d)
		if status != -1 {
			return status, err
		}
	}
	file, err := files.NewFileInfo(&files.FileOptions{
		Fs:         d.user.Fs,
		Path:       r.URL.Path,
		Modify:     d.user.Perm.Modify,
		Expand:     true,
		ReadHeader: d.server.TypeDetectionByHeader,
		Checker:    d,
		Content:    d.user.Perm.Download && q.Get("paged") != "true" && (!encoding || !d.user.Perm.Modify) && q.Get("checksum") == "",
	})
	if err != nil {
		return errToStatus(err), err
	}

	if file.IsDir {
		file.Sorting = d.user.Sorting
		file.ApplySort()
		return renderJSON(w, r, file)
	} else if encoding {
		if !d.user.Perm.Download {
			return http.StatusForbidden, nil
		}
		if file.Type != "text" {
			return renderJSON(w, r, file)
		}

		f, err := d.user.Fs.Open(r.URL.Path)
		if err != nil {
			return errToStatus(err), err
		}
		defer f.Close()

		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, err = io.CopyN(w, f, file.Size)
		return 0, err
	}

	if checksum := q.Get("checksum"); checksum != "" {
		if !d.user.Perm.Download {
			return http.StatusForbidden, nil
		}

		err := file.Checksum(checksum)
		if errors.Is(err, fberrors.ErrInvalidOption) {
			return http.StatusBadRequest, nil
		} else if err != nil {
			return http.StatusInternalServerError, err
		}
	}

	if d.features != nil && !file.IsDir {
		_ = d.features.mark(d, "recent", file.Path, false)
	}
	return renderJSON(w, r, file)
})

func resourceDeleteHandler(fileCache FileCache) handleFunc {
	return withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		if r.URL.Path == "/" || !d.user.Perm.Delete {
			return http.StatusForbidden, nil
		}

		file, err := files.NewFileInfo(&files.FileOptions{
			Fs:         d.user.Fs,
			Path:       r.URL.Path,
			Modify:     d.user.Perm.Modify,
			Expand:     false,
			ReadHeader: d.server.TypeDetectionByHeader,
			Checker:    d,
		})
		if err != nil {
			return errToStatus(err), err
		}

		if err = checkDescendants(d, r.URL.Path, ""); err != nil {
			return errToStatus(err), err
		}

		// The durable recycle path preserves files and directories. API clients
		// retain synchronous DELETE semantics; the app can request a queued job.
		if d.features != nil {
			if strings.Contains(r.Header.Get("Prefer"), "respond-async") {
				j, e := d.features.submit(d, "trash", struct{ Path string }{r.URL.Path}, nil)
				if e != nil {
					return errToStatus(e), e
				}
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusAccepted)
				return renderJSON(w, r, j)
			}
			_, err = d.features.trash(r.Context(), d, r.URL.Path)
			if err != nil {
				return errToStatus(err), err
			}
			_ = delThumbs(r.Context(), fileCache, file)
			return http.StatusNoContent, nil
		}
		return http.StatusServiceUnavailable, errors.New("recoverable deletion requires the persistent journal")
	})
}

func resourcePostHandler(fileCache FileCache) handleFunc {
	return withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
		if !d.user.Perm.Create || !d.Check(r.URL.Path) {
			return http.StatusForbidden, nil
		}

		// Directories creation on POST.
		if strings.HasSuffix(r.URL.Path, "/") {
			err := d.RunHook(func() error {
				return d.user.Fs.MkdirAll(r.URL.Path, d.settings.DirMode)
			}, "upload", r.URL.Path, "", d.user)
			return errToStatus(err), err
		}

		expected, err := expectedVersion(r)
		if err != nil {
			return http.StatusBadRequest, err
		}
		if r.URL.Query().Get("conflict") == "keep-both" {
			if _, err := d.user.Fs.Stat(r.URL.Path); err == nil {
				next, e := keepBothPath(d.user.Fs, r.URL.Path)
				if e != nil {
					return errToStatus(e), e
				}
				if !d.Check(next) {
					return http.StatusForbidden, nil
				}
				r.URL.Path = next
				absent := files.FileVersion{}
				expected = &absent
			} else if !os.IsNotExist(err) {
				return errToStatus(err), err
			}
		}
		// Pin the authorization decision to what is actually on disk. A
		// newly appeared file must not turn a create-only upload into a
		// replacement between this check and taking the staging reservation.
		current, err := files.Version(d.user.Fs, r.URL.Path)
		if err != nil {
			return errToStatus(err), err
		}
		if current.Exists {
			if r.URL.Query().Get("override") != "true" {
				return http.StatusConflict, nil
			}
			if !d.user.Perm.Modify {
				return http.StatusForbidden, nil
			}
			file, err := files.NewFileInfo(&files.FileOptions{Fs: d.user.Fs, Path: r.URL.Path, Checker: d})
			if err != nil {
				return errToStatus(err), err
			}
			if err = delThumbs(r.Context(), fileCache, file); err != nil {
				return errToStatus(err), err
			}
		}
		if expected != nil && *expected != current {
			return http.StatusConflict, files.ErrWriteConflict
		}
		err = runPublicationHook(d, "upload", r.URL.Path, func() error {
			info, scan, writeErr := writeDirectResource(r, d, &current)
			if writeErr != nil {
				return writeErr
			}

			w.Header().Set("Upload-Scan-State", scan.Status)

			etag := fmt.Sprintf(`"%x%x"`, info.ModTime().UnixNano(), info.Size())
			w.Header().Set("ETag", etag)
			return nil
		})

		return clamAVHTTPStatus(err), err
	})
}

// The runtime scans once inside the publication policy. Scanning here
// first would duplicate clean scans and discard infected staging files
// before the quarantine policy has a chance to retain them.
func writeDirectResource(r *http.Request, d *data, expected *files.FileVersion) (os.FileInfo, ScanResult, error) {
	path := r.URL.Path
	body := contextReader{r.Context(), r.Body}
	if d.features == nil {
		return writeScannedFile(r.Context(), d.user.Fs, path, body, d.settings.ClamAV, d.settings.FileMode, d.settings.DirMode, expected)
	}
	info, err := files.AtomicWriteExpected(d.user.Fs, path, body, d.settings.FileMode, d.settings.DirMode, expected)
	if err != nil {
		return nil, ScanResult{}, err
	}
	record, err := d.features.security(d, path)
	if err != nil || !record.Current || record.Version != files.VersionInfo(info) {
		// A later edit can win immediately after commit. Never attribute a
		// different version's scan status to this upload.
		return info, ScanResult{Status: "unknown"}, nil
	}
	return info, record.Scan, nil
}

var resourcePutHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Modify || !d.Check(r.URL.Path) {
		return http.StatusForbidden, nil
	}

	// Only allow PUT for files.
	if strings.HasSuffix(r.URL.Path, "/") {
		return http.StatusMethodNotAllowed, nil
	}

	current, err := files.Version(d.user.Fs, r.URL.Path)
	if err != nil {
		return errToStatus(err), err
	}
	if !current.Exists {
		return http.StatusNotFound, nil
	}

	expected, err := expectedVersion(r)
	if err != nil {
		return http.StatusBadRequest, err
	}
	if expected != nil && *expected != current {
		return http.StatusConflict, files.ErrWriteConflict
	}
	err = runPublicationHook(d, "save", r.URL.Path, func() error {
		info, scan, writeErr := writeDirectResource(r, d, &current)
		if writeErr != nil {
			return writeErr
		}

		w.Header().Set("Upload-Scan-State", scan.Status)
		etag := fmt.Sprintf(`"%x%x"`, info.ModTime().UnixNano(), info.Size())
		w.Header().Set("ETag", etag)
		return nil
	})

	return clamAVHTTPStatus(err), err
})

func resourcePatchHandler(fileCache FileCache) handleFunc {
	return withUser(func(_ http.ResponseWriter, r *http.Request, d *data) (int, error) {
		src := r.URL.Path
		dst := r.URL.Query().Get("destination")
		action := r.URL.Query().Get("action")
		dst, err := url.QueryUnescape(dst)
		dst = slashClean(dst)
		src = slashClean(src)
		if !d.Check(src) || !d.Check(dst) {
			return http.StatusForbidden, nil
		}
		if err != nil {
			return errToStatus(err), err
		}
		if dst == "/" || src == "/" {
			return http.StatusForbidden, nil
		}

		err = checkParent(src, dst)
		if err != nil {
			return http.StatusBadRequest, err
		}

		srcInfo, _ := d.user.Fs.Stat(src)
		dstInfo, _ := d.user.Fs.Stat(dst)
		same := os.SameFile(srcInfo, dstInfo)

		if action != "rename" || !same {
			override := r.URL.Query().Get("override") == "true"
			rename := r.URL.Query().Get("rename") == "true"
			if !override && !rename {
				if _, err = d.user.Fs.Stat(dst); err == nil {
					return http.StatusConflict, nil
				}
			}
			if rename {
				dst = addVersionSuffix(dst, d.user.Fs)
				if !d.Check(dst) {
					return http.StatusForbidden, nil
				}
			}

			if override && !d.user.Perm.Modify {
				return http.StatusForbidden, nil
			}
		}

		if err = checkDescendants(d, src, dst); err != nil {
			return errToStatus(err), err
		}

		if err = files.CheckMutation(d.user.Fs, dst); err != nil {
			return errToStatus(err), err
		}
		if action == "rename" {
			if err = files.CheckMutation(d.user.Fs, src); err != nil {
				return errToStatus(err), err
			}
		}
		err = d.RunHook(func() error {
			return patchAction(r.Context(), action, src, dst, d, fileCache)
		}, action, src, dst, d.user)

		return errToStatus(err), err
	})
}

// checkDescendants reports an error if the rules deny any path inside the src
// tree or, when dst is not empty, the location that tree would land on. The
// handlers only authorize the root of the operation, but copy, rename and
// delete then recurse through the whole subtree, so a rule denying a descendant
// of an allowed directory would be bypassed by operating on the parent instead.
func checkDescendants(d *data, src, dst string) error {
	if len(d.settings.Rules) == 0 && len(d.user.Rules) == 0 {
		return nil
	}

	return afero.Walk(d.user.Fs, src, func(fPath string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if !d.CheckRules(fPath) {
			return fberrors.ErrPermissionDenied
		}

		if dst == "" {
			return nil
		}

		rel, err := filepath.Rel(src, fPath)
		if err != nil {
			return err
		}

		if !d.CheckRules(filepath.Join(dst, rel)) {
			return fberrors.ErrPermissionDenied
		}

		return nil
	})
}

func checkParent(src, dst string) error {
	rel, err := filepath.Rel(src, dst)
	if err != nil {
		return err
	}

	rel = filepath.ToSlash(rel)
	if !strings.HasPrefix(rel, "../") && rel != ".." && rel != "." {
		return fberrors.ErrSourceIsParent
	}

	return nil
}

func addVersionSuffix(source string, afs afero.Fs) string {
	counter := 1
	dir, name := path.Split(source)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)

	for {
		if _, err := afs.Stat(source); err != nil {
			break
		}
		renamed := fmt.Sprintf("%s(%d)%s", base, counter, ext)
		source = path.Join(dir, renamed)
		counter++
	}

	return source
}

func delThumbs(ctx context.Context, fileCache FileCache, file *files.FileInfo) error {
	if fileCache == nil {
		return nil
	}
	for _, previewSizeName := range PreviewSizeNames() {
		size, _ := ParsePreviewSize(previewSizeName)
		if err := fileCache.Delete(ctx, previewCacheKey(file, size)); err != nil {
			return err
		}
	}

	return nil
}

func patchAction(ctx context.Context, action, src, dst string, d *data, fileCache FileCache) error {
	switch action {
	case "copy":
		if !d.user.Perm.Create {
			return fberrors.ErrPermissionDenied
		}

		return fileutils.Copy(d.user.Fs, src, dst, d.settings.FileMode, d.settings.DirMode)
	case "rename":
		if !d.user.Perm.Rename {
			return fberrors.ErrPermissionDenied
		}
		src = path.Clean("/" + src)
		dst = path.Clean("/" + dst)

		file, err := files.NewFileInfo(&files.FileOptions{
			Fs:         d.user.Fs,
			Path:       src,
			Modify:     d.user.Perm.Modify,
			Expand:     false,
			ReadHeader: false,
			Checker:    d,
		})
		if err != nil {
			return err
		}

		// delete thumbnails
		err = delThumbs(ctx, fileCache, file)
		if err != nil {
			return err
		}

		return fileutils.MoveFile(d.user.Fs, src, dst, d.settings.FileMode, d.settings.DirMode)
	default:
		return fmt.Errorf("unsupported action %s: %w", action, fberrors.ErrInvalidRequestParams)
	}
}

// RecursiveEntry is a single file/directory entry returned by the recursive listing endpoint.
type RecursiveEntry struct {
	Path    string    `json:"path"`
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modified"`
	IsDir   bool      `json:"isDir"`
}

// resourceGetRecursiveHandler returns a flat list of every file and directory
// under the requested path, walking the tree recursively on the server side
// so the client only needs a single HTTP call.
var resourceGetRecursiveHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	rootPath := r.URL.Path
	if rootPath == "" {
		rootPath = "/"
	}

	if !d.Check(rootPath) {
		return http.StatusForbidden, nil
	}
	// Make sure the root itself exists and is a directory.
	info, err := d.user.Fs.Stat(rootPath)
	if err != nil {
		return errToStatus(err), err
	}
	if !info.IsDir() {
		return http.StatusBadRequest, fmt.Errorf("path is not a directory")
	}

	// Preserve the JSON array contract without buffering all descendants
	// and a second copy of the complete serialized response.
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	encoder := json.NewEncoder(w)
	started := false

	err = afero.Walk(d.user.Fs, rootPath, func(fPath string, info os.FileInfo, err error) error {
		// Walking a large tree is expensive, and every entry is stat'ed through
		// the scoped filesystem. Stop as soon as nobody is waiting for the
		// answer instead of finishing the walk for a client that has gone.
		if ctxErr := r.Context().Err(); ctxErr != nil {
			return ctxErr
		}

		if err != nil {
			return nil // skip entries we cannot read
		}

		// Skip the root directory itself.
		if fPath == rootPath {
			return nil
		}

		// Respect user rules.
		if !d.Check(fPath) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		separator := ","
		if !started {
			started = true
			separator = "["
		}
		if _, e := io.WriteString(w, separator); e != nil {
			return e
		}
		return encoder.Encode(RecursiveEntry{
			// afero.Walk joins paths with the OS separator, so on Windows fPath
			// uses backslashes. The web API contract is forward slashes, so
			// normalize it here (mirrors search/search.go).
			Path:    filepath.ToSlash(fPath),
			Name:    info.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime(),
			IsDir:   info.IsDir(),
		})
	})
	if err != nil {
		// Once the request is done there is nobody left to answer, whatever the
		// walk reported. Asking for a status here only produces a second header
		// write on a connection that is already gone.
		if started || r.Context().Err() != nil {
			return 0, err
		}
		return http.StatusInternalServerError, err
	}
	if !started {
		return renderJSON(w, r, []RecursiveEntry{})
	}
	_, err = io.WriteString(w, "]")
	return 0, err
})

type DiskUsageResponse struct {
	ProviderCapacityUnknown bool   `json:"providerCapacityUnknown,omitempty"`
	Total                   uint64 `json:"total"`
	Used                    uint64 `json:"used"`
}

var diskUsage = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	file, err := files.NewFileInfo(&files.FileOptions{
		Fs:         d.user.Fs,
		Path:       r.URL.Path,
		Modify:     d.user.Perm.Modify,
		Expand:     false,
		ReadHeader: false,
		Checker:    d,
		Content:    false,
	})
	if err != nil {
		return errToStatus(err), err
	}
	fPath := file.RealPath()
	if !file.IsDir {
		return renderJSON(w, r, &DiskUsageResponse{
			Total: 0,
			Used:  0,
		})
	}

	if backend := files.Backend(d.user.Fs); backend != nil {
		var used uint64
		if d.features != nil {
			if view, e := d.features.storageView(d, d.user, false); e == nil {
				used = uint64(view["usedBytes"].(int64))
			}
		}
		total := uint64(max(0, d.user.QuotaBytes))
		return renderJSON(w, r, &DiskUsageResponse{Total: total, Used: used, ProviderCapacityUnknown: d.user.QuotaBytes == 0})
	}
	usage, err := disk.UsageWithContext(r.Context(), fPath)
	if err != nil {
		return errToStatus(err), err
	}
	return renderJSON(w, r, &DiskUsageResponse{
		Total: usage.Total,
		Used:  usage.Used,
	})
})
