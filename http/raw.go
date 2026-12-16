package fbhttp

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/fileutils"
	"github.com/mholt/archives"
)

func parseQueryFiles(r *http.Request, f *files.FileInfo, maxEntries int64) ([]string, error) {
	raw := r.URL.Query().Get("files")
	if raw == "" {
		return []string{f.Path}, nil
	}
	if int64(strings.Count(raw, ",")+1) > maxEntries {
		return nil, fmt.Errorf("archive source entry budget exceeded")
	}
	names := strings.Split(raw, ",")
	for i, name := range names {
		name, err := url.QueryUnescape(strings.ReplaceAll(name, "+", "%2B"))
		if err != nil || name == "" {
			return nil, fmt.Errorf("invalid file selector")
		}
		names[i] = filepath.Join(f.Path, slashClean(name))
	}
	return names, nil
}

func parseQueryAlgorithm(r *http.Request) (string, archives.Archival, error) {
	format := r.URL.Query().Get("algo")
	if format == "true" {
		format = "zip"
	}
	return archiveCreateFormat(format)
}

func setContentDisposition(w http.ResponseWriter, r *http.Request, file *files.FileInfo) {
	if r.URL.Query().Get("inline") == "true" {
		// As per RFC6266 section 4.3
		w.Header().Set("Content-Disposition", "inline; filename*=utf-8''"+url.PathEscape(file.Name))
	} else {
		// As per RFC6266 section 4.3
		w.Header().Set("Content-Disposition", "attachment; filename*=utf-8''"+url.PathEscape(file.Name))
		w.Header().Set("Content-Type", "application/octet-stream")
	}
}

var rawHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download {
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

	if !file.IsDir {
		return rawFileHandler(w, r, file)
	}

	return rawDirHandler(w, r, d, file)
})

// Once bytes have been sent, an HTTP error body would become part of the
// download. Abort the incomplete response so clients can detect the failure.
type downloadStream struct {
	http.ResponseWriter
	started bool
}

func (w *downloadStream) Write(p []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(p)
}

func (w *downloadStream) fail(err error) (int, error) {
	if w.started {
		panic(http.ErrAbortHandler)
	}
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Disposition"} {
		w.Header().Del(name)
	}
	return errToStatus(err), err
}

func rawDirHandler(w http.ResponseWriter, r *http.Request, d *data, file *files.FileInfo) (int, error) {
	filenames, err := parseQueryFiles(r, file, d.settings.Work.Effective().ArchiveEntries)
	if err != nil {
		return http.StatusBadRequest, err
	}
	extension, archiver, err := parseQueryAlgorithm(r)
	if err != nil {
		return http.StatusBadRequest, err
	}

	ctx, cancel := archiveContext(r.Context(), d)
	defer cancel()
	commonDir := fileutils.CommonPrefix(filepath.Separator, filenames...)
	allFiles, err := collectArchiveFiles(ctx, d, filenames, commonDir)
	if err != nil {
		return errToStatus(err), err
	}

	name := filepath.Base(commonDir)
	if name == "." || name == "" || name == string(filepath.Separator) {
		if file.Name != "" {
			name = file.Name
		} else {
			actual, statErr := file.Fs.Stat(".")
			if statErr != nil {
				return http.StatusInternalServerError, statErr
			}
			name = actual.Name()
		}
	}
	if len(filenames) > 1 {
		name = "_" + name
	}
	name += extension
	w.Header().Set("Content-Disposition", "attachment; filename*=utf-8''"+url.PathEscape(name))

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		return 0, nil
	}
	stream := &downloadStream{ResponseWriter: w}
	if err := writeArchive(ctx, archiver, stream, allFiles); err != nil {
		return stream.fail(err)
	}

	return 0, nil
}

func rawFileHandler(w http.ResponseWriter, r *http.Request, file *files.FileInfo) (int, error) {
	// Refuse named pipes and devices before opening them, including through
	// links in public shares. Recheck the opened descriptor below.
	if !file.Mode.IsRegular() {
		info, err := file.Fs.Stat(file.Path)
		if err != nil {
			return errToStatus(err), err
		}
		if !info.Mode().IsRegular() {
			return http.StatusForbidden, os.ErrPermission
		}
	}
	fd, err := file.Fs.Open(file.Path)
	if err != nil {
		return errToStatus(err), err
	}
	defer fd.Close()

	i, err := fd.Stat()
	if err != nil {
		return errToStatus(err), err
	}
	if !i.Mode().IsRegular() {
		return http.StatusForbidden, os.ErrPermission
	}
	w.Header().Set("ETag", fmt.Sprintf("\"%s\"", credentialHash(fmt.Sprintf("%s:%d:%d", files.StableIdentity(i), i.Size(), i.ModTime().UnixNano()))))
	setContentDisposition(w, r, file)
	w.Header().Add("Content-Security-Policy", `script-src 'none';`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-cache")
	http.ServeContent(w, r, file.Name, i.ModTime(), fd)
	return 0, nil
}
