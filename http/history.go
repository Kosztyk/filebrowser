package fbhttp

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/filebrowser/filebrowser/v2/files"
)

var historyHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	path := cleanFileBrowserPath(r.URL.Path)
	if !d.user.Perm.Download || !d.Check(path) {
		return http.StatusForbidden, nil
	}
	versions, e := files.ListVersions(d.user.Fs, path)
	if e != nil {
		return errToStatus(e), e
	}
	id := r.URL.Query().Get("id")
	if r.Method == http.MethodGet && id == "" {
		return renderJSON(w, r, versions)
	}
	for _, v := range versions {
		if v.ID != id {
			continue
		}
		src, e := files.InternalFs(d.user.Fs).Open(v.Path)
		if e != nil {
			return errToStatus(e), e
		}
		defer src.Close()
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			w.Header().Set("Content-Disposition", "attachment; filename*=utf-8''"+url.PathEscape("version-"+v.ID+"-"+urlBase(path)))
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("ETag", strconv.Quote(v.ID+":"+strconv.FormatInt(v.Size, 10)))
			http.ServeContent(w, r, path, v.Created, src)
			return 0, nil
		}
		if !d.user.Perm.Modify {
			return http.StatusForbidden, nil
		}
		expected, e := expectedVersion(r)
		if e != nil {
			return http.StatusBadRequest, e
		}
		// Pin the authorization decision to the exact version we inspected.
		current, e := files.Version(d.user.Fs, path)
		if e != nil {
			return errToStatus(e), e
		}
		if !current.Exists && !d.user.Perm.Create {
			return http.StatusForbidden, nil
		}
		if expected != nil && *expected != current {
			return http.StatusConflict, files.ErrWriteConflict
		}
		expected = &current
		e = runPublicationHook(d, "save", path, func() error {
			_, e := files.AtomicWriteExpected(d.user.Fs, path, src, d.settings.FileMode, d.settings.DirMode, expected)
			return e
		})
		if e == nil && d.features != nil {
			d.features.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: "version_restored", Path: path, Message: v.ID})
		}
		return errToStatus(e), e
	}
	return http.StatusNotFound, nil
})

func urlBase(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}
