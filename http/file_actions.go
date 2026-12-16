package fbhttp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	gopath "path"
	"strings"
	"time"

	"github.com/mholt/archives"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/fileutils"
)

type clamAVPathScanResponse struct {
	JobID    string `json:"jobId,omitempty"`
	Status   string `json:"status"`
	Message  string `json:"message"`
	Path     string `json:"path"`
	Scanned  int    `json:"scanned"`
	Infected bool   `json:"infected"`
	Threat   string `json:"threat,omitempty"`
	Done     bool   `json:"done"`
}

type archiveCreateRequest struct {
	Items       []string `json:"items"`
	Destination string   `json:"destination,omitempty"`
	Format      string   `json:"format,omitempty"`
	Rename      *bool    `json:"rename,omitempty"`
	Overwrite   bool     `json:"overwrite,omitempty"`
}

type archiveCreateResponse struct {
	JobID       string `json:"jobId,omitempty"`
	Status      string `json:"status,omitempty"`
	Message     string `json:"message,omitempty"`
	Destination string `json:"destination"`
	Archived    int    `json:"archived"`
	Format      string `json:"format"`
	Done        bool   `json:"done,omitempty"`
}

type archiveCreatePlan struct {
	Paths       []string
	Destination string
	Extension   string
	Archiver    archives.Archival
	Overwrite   bool
}

var clamAVPathScanHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download {
		return http.StatusForbidden, nil
	}

	requestedPath := gopath.Clean("/" + r.URL.Path)
	if requestedPath == "/" || !d.Check(requestedPath) {
		return http.StatusForbidden, nil
	}

	if d.features != nil {
		j, e := d.features.submit(d, "scan", struct{ Path string }{requestedPath}, nil)
		if e != nil {
			return errToStatus(e), e
		}
		if strings.EqualFold(r.URL.Query().Get("sync"), "true") {
			return awaitSubmittedJob(w, r, d, j)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		return renderJSON(w, r, clamAVPathScanResponse{JobID: j.ID, Status: "running", Path: requestedPath})
	}
	return http.StatusServiceUnavailable, nil
})

var clamAVScanJobStatusHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download {
		return http.StatusForbidden, nil
	}

	jobID := strings.Trim(gopath.Clean("/"+r.URL.Path), "/")
	if jobID == "" {
		return http.StatusBadRequest, fberrors.ErrInvalidRequestParams
	}

	if d.features != nil {
		return legacyJobStatus(w, r, d, jobID, "scan")
	}
	return http.StatusServiceUnavailable, nil
})

var archiveCreateHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download || !d.user.Perm.Create {
		return http.StatusForbidden, nil
	}

	request := archiveCreateRequest{Format: "zip"}
	if err := decodeBody(w, r, &request); err != nil {
		return http.StatusBadRequest, err
	}

	plan, status, err := prepareArchiveCreatePlan(request, d)
	if err != nil {
		return status, err
	}

	if d.features != nil {
		rename := false
		request.Rename = &rename
		request.Destination = plan.Destination
		j, e := d.features.submit(d, "archive", request, []string{plan.Destination})
		if e != nil {
			return errToStatus(e), e
		}
		if strings.EqualFold(r.URL.Query().Get("sync"), "true") {
			return awaitSubmittedJob(w, r, d, j)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		return renderJSON(w, r, archiveCreateResponse{JobID: j.ID, Status: "running", Destination: plan.Destination, Format: strings.TrimPrefix(plan.Extension, ".")})
	}
	return http.StatusServiceUnavailable, nil
})

var archiveCreateJobStatusHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download || !d.user.Perm.Create {
		return http.StatusForbidden, nil
	}

	jobID := strings.Trim(gopath.Clean("/"+r.URL.Path), "/")
	if jobID == "" {
		return http.StatusBadRequest, fberrors.ErrInvalidRequestParams
	}

	if d.features != nil {
		return legacyJobStatus(w, r, d, jobID, "archive")
	}
	return http.StatusServiceUnavailable, nil
})

func cleanClamAVPathScanResponse(requestedPath string, scanned int) clamAVPathScanResponse {
	message := fmt.Sprintf("Security scan completed. No malware was found in %q.", requestedPath)
	if scanned != 1 {
		message = fmt.Sprintf("Security scan completed. No malware was found in %d files under %q.", scanned, requestedPath)
	}

	return clamAVPathScanResponse{
		Status:  "clean",
		Message: message,
		Path:    requestedPath,
		Scanned: scanned,
		Done:    true,
	}
}

func runArchiveCreateSync(ctx context.Context, d *data, plan *archiveCreatePlan) (archiveCreateResponse, error) {
	response := archiveCreateResponse{Destination: plan.Destination, Format: strings.TrimPrefix(plan.Extension, "."), Done: true}
	err := runPublicationHook(d, "upload", plan.Destination, func() error {
		archived, archiveErr := createArchiveFromPaths(ctx, d, plan.Paths, plan.Destination, plan.Archiver, plan.Overwrite)
		response.Archived = archived
		return archiveErr
	})
	if err != nil {
		return response, err
	}

	response.Status = "done"
	response.Message = fmt.Sprintf("Archive created: %s", plan.Destination)
	return response, nil
}

func prepareArchiveCreatePlan(request archiveCreateRequest, d *data) (*archiveCreatePlan, int, error) {
	paths, err := cleanArchiveCreateItems(request.Items, d)
	if err != nil {
		return nil, errToStatus(err), err
	}

	extension, archiver, err := archiveCreateFormat(request.Format)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}

	destination := strings.TrimSpace(request.Destination)
	if destination == "" {
		destination = defaultArchiveCreateDestination(paths, extension)
	} else {
		destination = gopath.Clean("/" + destination)
	}

	if destination == "/" || !d.Check(destination) {
		return nil, http.StatusForbidden, fberrors.ErrPermissionDenied
	}
	if request.Overwrite && !d.user.Perm.Modify {
		return nil, http.StatusForbidden, fberrors.ErrPermissionDenied
	}
	if !strings.HasSuffix(strings.ToLower(destination), strings.ToLower(extension)) {
		destination += extension
	}

	rename := true
	if request.Rename != nil {
		rename = *request.Rename
	}
	if rename {
		destination = addVersionSuffix(destination, d.user.Fs)
	} else if !request.Overwrite {
		if _, statErr := d.user.Fs.Stat(destination); statErr == nil {
			return nil, http.StatusConflict, os.ErrExist
		}
	}

	if !d.Check(destination) {
		return nil, http.StatusForbidden, fberrors.ErrPermissionDenied
	}

	return &archiveCreatePlan{
		Paths:       paths,
		Destination: destination,
		Extension:   extension,
		Archiver:    archiver,
		Overwrite:   request.Overwrite,
	}, http.StatusOK, nil
}

func newFileActionJobID() string {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(bytes)
}

func cleanArchiveCreateItems(items []string, d *data) ([]string, error) {
	if len(items) == 0 || int64(len(items)) > d.settings.Work.Effective().ArchiveEntries {
		return nil, fberrors.ErrInvalidRequestParams
	}

	paths := make([]string, 0, len(items))
	seen := map[string]struct{}{}
	for _, item := range items {
		item = gopath.Clean("/" + strings.TrimSpace(item))
		if item == "/" || !d.Check(item) {
			return nil, fberrors.ErrPermissionDenied
		}
		if _, err := d.user.Fs.Stat(item); err != nil {
			return nil, err
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		paths = append(paths, item)
	}

	if len(paths) == 0 {
		return nil, fberrors.ErrInvalidRequestParams
	}
	return paths, nil
}

func archiveCreateFormat(format string) (string, archives.Archival, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "zip":
		return ".zip", archives.Zip{}, nil
	case "tar":
		return ".tar", archives.Tar{}, nil
	case "targz", "tar.gz", "tgz":
		return ".tar.gz", archives.CompressedArchive{Compression: archives.Gz{}, Archival: archives.Tar{}}, nil
	case "tarbz2", "tar.bz2", "tbz2":
		return ".tar.bz2", archives.CompressedArchive{Compression: archives.Bz2{}, Archival: archives.Tar{}}, nil
	case "tarxz", "tar.xz", "txz":
		return ".tar.xz", archives.CompressedArchive{Compression: archives.Xz{}, Archival: archives.Tar{}}, nil
	case "tarlz4", "tar.lz4":
		return ".tar.lz4", archives.CompressedArchive{Compression: archives.Lz4{}, Archival: archives.Tar{}}, nil
	case "tarsz", "tar.sz":
		return ".tar.sz", archives.CompressedArchive{Compression: archives.Sz{}, Archival: archives.Tar{}}, nil
	case "tarbr", "tar.br":
		return ".tar.br", archives.CompressedArchive{Compression: archives.Brotli{}, Archival: archives.Tar{}}, nil
	case "tarzst", "tar.zst":
		return ".tar.zst", archives.CompressedArchive{Compression: archives.Zstd{}, Archival: archives.Tar{}}, nil
	default:
		return "", nil, fmt.Errorf("archive format is not supported: %w", fberrors.ErrInvalidRequestParams)
	}
}

func defaultArchiveCreateDestination(paths []string, extension string) string {
	parent := gopath.Dir(paths[0])
	name := "archive"
	if len(paths) == 1 {
		name = strings.TrimSpace(gopath.Base(paths[0]))
		if name == "" || name == "." || name == "/" {
			name = "archive"
		}
	}

	return gopath.Join(parent, name+extension)
}

func createArchiveFromPaths(ctx context.Context, d *data, paths []string, destination string, archiver archives.Archival, overwrite bool) (int, error) {
	ctx, cancel := archiveContext(ctx, d)
	defer cancel()
	allFiles, err := collectArchiveFiles(ctx, d, paths, archiveCreateCommonDir(paths))
	if err != nil {
		return 0, err
	}

	if len(allFiles) == 0 {
		return 0, os.ErrNotExist
	}

	if err := d.user.Fs.MkdirAll(gopath.Dir(destination), d.settings.DirMode); err != nil {
		return 0, err
	}
	token := newFileActionJobID()
	if f, id := jobForContext(ctx); f != nil {
		token = "archive-" + id
		if e := files.InternalFs(d.user.Fs).Remove(filesStagePath(destination, token)); e != nil && !os.IsNotExist(e) {
			return 0, e
		}
	}
	staged, out, err := files.NewStagedFile(d.user.Fs, destination, token, d.settings.FileMode, d.settings.DirMode)
	if err != nil {
		return 0, err
	}
	defer func() { _ = staged.Abort() }()
	defer out.Close()

	if staged.Before.Exists && !overwrite {
		return 0, os.ErrExist
	}
	if staged.Before.Exists && !d.user.Perm.Modify {
		return 0, os.ErrPermission
	}
	if err := writeArchive(ctx, archiver, out, allFiles); err != nil {
		return 0, err
	}

	if err = out.Sync(); err != nil {
		return 0, err
	}
	if err = out.Close(); err != nil {
		return 0, err
	}
	if e := ctx.Err(); e != nil {
		return 0, e
	}
	if f, id := jobForContext(ctx); f != nil {
		j, e := f.get(id)
		if e != nil {
			return 0, e
		}
		fresh, e := f.jobData(j)
		if e != nil || !fresh.user.Perm.Create || !fresh.user.Perm.Download || !fresh.Check(destination) || (staged.Before.Exists && !fresh.user.Perm.Modify) {
			return 0, os.ErrPermission
		}
		if expected, ok := j.Versions[destination]; !ok || expected != staged.Before {
			return 0, files.ErrWriteConflict
		}
		var req archiveCreateRequest
		_ = json.Unmarshal(j.Payload, &req)
		if e = f.recordPublication(&j, staged, archiveCreateResponse{JobID: id, Status: "done", Destination: destination, Format: req.Format, Archived: len(allFiles), Done: true}); e != nil {
			return 0, e
		}
	}
	if _, err = staged.Commit(); err != nil {
		return 0, err
	}
	if f, id := jobForContext(ctx); f != nil {
		v, e := files.Version(d.user.Fs, destination)
		if e != nil {
			return 0, e
		}
		if e = f.finishPublication(id, destination, v); e != nil {
			return 0, e
		}
	}
	return len(allFiles), nil
}

func archiveCreateCommonDir(paths []string) string {
	if len(paths) == 1 {
		return gopath.Dir(paths[0])
	}
	commonDir := fileutils.CommonPrefix('/', paths...)
	if commonDir == "" {
		return "/"
	}
	return commonDir
}
