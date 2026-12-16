package fbhttp

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/filebrowser/filebrowser/v2/files"
)

const compareBytes = 256 << 10

func expectedVersion(r *http.Request) (*files.FileVersion, error) {
	value := r.Header.Get("Upload-Expected-Version")
	if value == "" {
		value = r.Header.Get("X-Expected-Version")
	}
	if value == "" {
		return nil, nil
	}
	if len(value) > 4096 {
		return nil, os.ErrInvalid
	}
	raw, e := base64.StdEncoding.DecodeString(value)
	if e != nil {
		return nil, os.ErrInvalid
	}
	var v files.FileVersion
	if json.Unmarshal(raw, &v) != nil {
		return nil, os.ErrInvalid
	}
	return &v, nil
}
func conflictContext(d *data, path string, text bool) (map[string]any, error) {
	path = filepath.ToSlash(filepath.Clean("/" + path))
	if !d.Check(path) {
		return nil, os.ErrPermission
	}
	info, _, e := files.Lstat(d.user.Fs, path)
	if os.IsNotExist(e) {
		return map[string]any{"path": path, "exists": false, "version": files.FileVersion{}}, nil
	}
	if e != nil {
		return nil, e
	}
	out := map[string]any{"path": path, "exists": true, "name": info.Name(), "isDir": info.IsDir(), "size": info.Size(), "modified": info.ModTime()}
	if !info.Mode().IsRegular() {
		return out, nil
	}
	version, e := files.Version(d.user.Fs, path)
	if e != nil {
		return nil, e
	}
	out["version"] = version
	history, e := files.ListVersions(d.user.Fs, path)
	if e != nil {
		return nil, e
	}
	out["historyCount"] = len(history)
	if text && d.user.Perm.Download {
		if info.Size() > compareBytes {
			out["comparison"] = "File exceeds the 256 KiB text comparison limit"
			return out, nil
		}
		fd, e := d.user.Fs.Open(path)
		if e != nil {
			return nil, e
		}
		defer fd.Close()
		b, e := io.ReadAll(io.LimitReader(fd, compareBytes+1))
		if e != nil {
			return nil, e
		}
		if len(b) <= compareBytes && utf8.Valid(b) && !containsZero(b) {
			out["text"] = string(b)
		} else {
			out["comparison"] = "Binary content cannot be compared as text"
		}
		after, e := files.Version(d.user.Fs, path)
		if e != nil {
			return nil, e
		}
		if after != version {
			return nil, files.ErrWriteConflict
		}
	}
	return out, nil
}
func containsZero(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return true
		}
	}
	return false
}

var conflictHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if r.Method == http.MethodPost {
		var body struct {
			Paths []string `json:"paths"`
		}
		if e := decodeBody(w, r, &body); e != nil || len(body.Paths) > 200 {
			return http.StatusBadRequest, os.ErrInvalid
		}
		items := []map[string]any{}
		for _, p := range body.Paths {
			v, e := conflictContext(d, p, false)
			if e != nil {
				return errToStatus(e), e
			}
			items = append(items, v)
		}
		return renderJSON(w, r, items)
	}
	v, e := conflictContext(d, r.URL.Path, r.URL.Query().Get("text") == "true")
	if e != nil {
		return errToStatus(e), e
	}
	return renderJSON(w, r, v)
})
