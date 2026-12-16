package fbhttp

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/gorilla/mux"
	"github.com/mholt/archives"
	"github.com/shirou/gopsutil/v4/disk"
)

type artifact struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	SHA256   string    `json:"sha256"`
	Expires  time.Time `json:"expires"`
	Sources  string    `json:"sources,omitempty"`
	Revision string    `json:"revision,omitempty"`
}
type downloadWork struct {
	Items []string `json:"items"`
	Name  string   `json:"name"`
}

func (f *featureRuntime) artifactDir() string { return f.m.journal.Path() + ".artifacts" }
func (f *featureRuntime) artifactPath(id string) string {
	return filepath.Join(f.artifactDir(), id+".zip")
}
func (f *featureRuntime) artifactSpace(id string, limit int64) (int64, error) {
	dir := f.artifactDir()
	if e := os.MkdirAll(dir, 0700); e != nil {
		return 0, e
	}
	if i, e := os.Lstat(dir); e != nil || !i.IsDir() {
		return 0, os.ErrPermission
	}
	if e := os.Chmod(dir, 0700); e != nil {
		return 0, e
	}
	list, e := os.ReadDir(dir)
	if e != nil {
		return 0, e
	}
	for _, i := range list {
		info, e := i.Info()
		if e != nil {
			return 0, e
		}
		if !info.Mode().IsRegular() {
			return 0, os.ErrPermission
		}
		if i.Name() == id+".zip" || i.Name() == id+".zip.part" || i.Name() == id+".zip.json" {
			continue
		}
		if info.Size() >= limit {
			return 0, errors.New("prepared-download capacity reached")
		}
		limit -= info.Size()
	}
	return limit, nil
}

// Bind each prepared copy to the versions included in that ZIP. A directory
// walk at download time alone cannot find deleted or moved archive members.
func sourceDigest(entries []archives.FileInfo) (string, error) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, entry := range entries {
		if err := digestMember(enc, entry.NameInArchive, entry.FileInfo); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func digestMember(enc *json.Encoder, name string, i os.FileInfo) error {
	v := files.VersionInfo(i)
	if i.IsDir() {
		// Adding an unrelated file must not invalidate an existing ZIP.
		v.Size, v.Modified = 0, 0
	}
	return enc.Encode(struct {
		Name    string
		Dir     bool
		Version files.FileVersion
	}{name, i.IsDir(), v})
}

func artifactRevision(i os.FileInfo) string {
	b, _ := json.Marshal(files.VersionInfo(i))
	return credentialHash(string(b))
}

func (f *featureRuntime) openArtifact(a artifact) (*os.File, error) {
	path := f.artifactPath(a.ID)
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() || info.Size() != a.Size {
		return nil, os.ErrNotExist
	}
	fd, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	current, e := fd.Stat()
	if e != nil || !os.SameFile(info, current) || current.Size() != a.Size || (a.Revision != "" && artifactRevision(current) != a.Revision) {
		_ = fd.Close()
		return nil, os.ErrNotExist
	}
	return fd, nil
}

func validateArtifact(ctx context.Context, fd *os.File, a artifact, work downloadWork, owner, caller *data) error {
	if !owner.user.Perm.Download || !caller.user.Perm.Download || len(work.Items) == 0 {
		return os.ErrPermission
	}
	roots := make(map[string]bool, len(work.Items))
	ownerScope, callerScope := scopeOf(owner), scopeOf(caller)
	allowed := func(p string) bool {
		physical := filepath.Join(ownerScope, p)
		rel, err := filepath.Rel(callerScope, physical)
		return err == nil && insidePath(callerScope, physical) && owner.Check(p) && caller.Check(filepath.Join("/", rel))
	}
	for _, item := range work.Items {
		if !allowed(item) {
			return os.ErrPermission
		}
		roots[filepath.Clean(item)] = true
	}
	common := archiveCreateCommonDir(work.Items)
	z, e := zip.NewReader(fd, a.Size)
	if e != nil {
		return e
	}
	budget := extractionBudget{ctx: ctx, limits: owner.settings.Work.Effective()}
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, entry := range z.File {
		if err := budget.entry(entry.Name, entry.FileInfo()); err != nil {
			return err
		}
		name := strings.TrimSuffix(entry.Name, "/")
		if name == "." || !fs.ValidPath(name) || strings.Contains(name, "\\") {
			return os.ErrPermission
		}
		path := filepath.Join(common, filepath.FromSlash(name))
		for parent := path; !roots[parent]; parent = filepath.Dir(parent) {
			if parent == filepath.Dir(parent) {
				return os.ErrPermission
			}
		}
		if !allowed(path) {
			return os.ErrPermission
		}
		i, e := owner.user.Fs.Stat(path)
		if e != nil || i.IsDir() != entry.FileInfo().IsDir() || (!i.IsDir() && (!i.Mode().IsRegular() || i.Size() != entry.FileInfo().Size())) {
			return os.ErrPermission
		}
		if !i.IsDir() {
			if err := ensureReadable(owner, path); err != nil {
				return err
			}
		}
		if err := digestMember(enc, name, i); err != nil {
			return err
		}
	}
	// Pre-upgrade artifacts have no recorded source digest. They still
	// receive all current per-member permission and scan checks above.
	if a.Sources != "" && hex.EncodeToString(h.Sum(nil)) != a.Sources {
		return files.ErrWriteConflict
	}
	return ctx.Err()
}

type artifactWriter struct {
	ctx     context.Context
	file    *os.File
	limit   int64
	reserve int64
	written int64
	f       *featureRuntime
	id      string
	d       *data
	last    time.Time
}

func (w *artifactWriter) Write(p []byte) (int, error) {
	if e := w.ctx.Err(); e != nil {
		return 0, e
	}
	if int64(len(p)) > w.limit-w.written {
		return 0, errors.New("archive artifact size limit exceeded")
	}
	usage, e := disk.Usage(filepath.Dir(w.file.Name()))
	if e != nil {
		return 0, e
	}
	if usage.Free < uint64(len(p))+uint64(w.reserve) {
		return 0, errors.New("artifact storage free-space reserve reached")
	}
	done, e := w.f.accountGrowth(w.d, artifactAccountingPath(w.id), int64(len(p)))
	if e != nil {
		return 0, e
	}
	n, e := w.file.Write(p)
	done(int64(n))
	w.written += int64(n)
	if time.Since(w.last) > time.Second {
		w.f.progress(w.id, w.written, 0)
		w.last = time.Now()
	}
	return n, e
}
func (f *featureRuntime) buildArtifact(ctx context.Context, j *Job, d *data, p downloadWork) (artifact, error) {
	f.artifacts.Lock()
	defer f.artifacts.Unlock()
	if e := ctx.Err(); e != nil {
		return artifact{}, e
	}
	limits := d.settings.Work.Effective()
	path := f.artifactPath(j.ID)
	meta := path + ".json"
	available, e := f.artifactSpace(j.ID, limits.ArtifactBytes)
	if e != nil {
		return artifact{}, e
	}
	ctx, cancel := archiveContext(ctx, d)
	defer cancel()
	if b, e := os.ReadFile(meta); e == nil {
		var a artifact
		if json.Unmarshal(b, &a) == nil && a.ID == j.ID && time.Now().Before(a.Expires) {
			if fd, e := f.openArtifact(a); e == nil {
				e = validateArtifact(ctx, fd, a, p, d, d)
				_ = fd.Close()
				if e != nil {
					return artifact{}, e
				}
				return a, nil
			}
		}
	}
	for _, old := range []string{path + ".part", meta, path} {
		if e = os.Remove(old); e == nil {
			f.invalidateQuota()
		} else if !os.IsNotExist(e) {
			return artifact{}, e
		}
	}
	if e := f.phase(j, "packaging"); e != nil {
		return artifact{}, e
	}
	all, e := collectArchiveFiles(ctx, d, p.Items, archiveCreateCommonDir(p.Items))
	if e != nil {
		return artifact{}, e
	}

	if len(all) == 0 {
		return artifact{}, os.ErrNotExist
	}
	sources, e := sourceDigest(all)
	if e != nil {
		return artifact{}, e
	}
	out, e := os.OpenFile(path+".part", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return artifact{}, e
	}
	ok := false
	defer func() {
		_ = out.Close()
		if !ok {
			_ = os.Remove(path + ".part")
			_ = os.Remove(path)
			_ = os.Remove(meta)
			f.invalidateQuota()
		}
	}()
	writer := &artifactWriter{ctx: ctx, file: out, limit: available, reserve: limits.ReserveBytes, f: f, id: j.ID, d: d}
	h := sha256.New()
	if e = writeArchive(ctx, archives.Zip{}, io.MultiWriter(writer, h), all); e != nil {
		return artifact{}, e
	}
	if e = out.Sync(); e != nil {
		return artifact{}, e
	}
	if e = out.Close(); e != nil {
		return artifact{}, e
	}
	if e = os.Rename(path+".part", path); e != nil {
		return artifact{}, e
	}
	info, e := os.Lstat(path)
	if e != nil {
		return artifact{}, e
	}
	if !info.Mode().IsRegular() || info.Size() != writer.written || writer.written == 0 {
		return artifact{}, io.ErrShortWrite
	}
	a := artifact{ID: j.ID, Sources: sources, Revision: artifactRevision(info), Name: filepath.Base(p.Name), Size: writer.written, SHA256: hex.EncodeToString(h.Sum(nil)), Expires: time.Now().Add(time.Duration(policyConfig(d).DownloadHours) * time.Hour)}
	if a.Name == "" || a.Name == "." {
		a.Name = "download.zip"
	}
	b, _ := json.Marshal(a)
	if e = os.WriteFile(meta, b, 0600); e != nil {
		return artifact{}, e
	}
	ok = true
	return a, nil
}
func (f *featureRuntime) prepareDownload(ctx context.Context, j *Job, d *data) (any, error) {
	if !d.user.Perm.Download {
		return nil, os.ErrPermission
	}
	var p downloadWork
	if e := json.Unmarshal(j.Payload, &p); e != nil {
		return nil, e
	}
	return f.buildArtifact(ctx, j, d, p)
}

var downloadPrepareHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download {
		return http.StatusForbidden, nil
	}
	if d.features == nil {
		return http.StatusServiceUnavailable, nil
	}
	var p downloadWork
	if e := decodeBody(w, r, &p); e != nil {
		return http.StatusBadRequest, e
	}
	paths, e := cleanArchiveCreateItems(p.Items, d)
	if e != nil {
		return errToStatus(e), e
	}
	p.Items = paths
	if !strings.HasSuffix(strings.ToLower(p.Name), ".zip") {
		p.Name = "download.zip"
	}
	j, e := d.features.submit(d, "download", p, nil)
	if e != nil {
		return errToStatus(e), e
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	return renderJSON(w, r, j)
})
var downloadArtifactHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if d.features == nil || !d.user.Perm.Download {
		return http.StatusForbidden, nil
	}
	j, e := d.features.get(mux.Vars(r)["id"])
	if e != nil || j.Kind != "download" || !jobVisible(d, j) {
		return http.StatusNotFound, nil
	}
	owner, e := d.features.jobData(j)
	if e != nil {
		return http.StatusForbidden, nil
	}
	var work downloadWork
	if !owner.user.Perm.Download || json.Unmarshal(j.Payload, &work) != nil {
		return http.StatusForbidden, nil
	}
	var a artifact
	if j.State != "succeeded" || json.Unmarshal(j.Result, &a) != nil || a.ID != j.ID {
		return http.StatusConflict, nil
	}
	if time.Now().After(a.Expires) {
		return http.StatusGone, nil
	}
	file, e := d.features.openArtifact(a)
	if e != nil {
		return http.StatusGone, nil
	}
	defer file.Close()
	ctx, cancel := archiveContext(r.Context(), owner)
	defer cancel()
	if e = validateArtifact(ctx, file, a, work, owner, d); e != nil {
		if errors.Is(e, files.ErrWriteConflict) {
			return http.StatusConflict, e
		}
		return http.StatusForbidden, nil
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", "\""+a.SHA256+"\"")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename*=utf-8''"+url.PathEscape(a.Name))
	http.ServeContent(w, r, a.Name, j.Updated, file)
	return 0, nil
})
