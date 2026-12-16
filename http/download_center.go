package fbhttp

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/gorilla/mux"
)

func artifactAccountingPath(id string) string {
	return "/" + files.StagingDirectory + "/artifacts/" + id
}
func (f *featureRuntime) invalidateQuota() {
	f.quotaMu.Lock()
	f.quotaTrack = map[uint]*quotaTracker{}
	f.quotaMu.Unlock()
}
func (f *featureRuntime) artifactConsumption(scope string) int64 {
	var total int64
	for _, j := range f.list() {
		if j.Kind != "download" && j.Kind != "erugo" || !insidePath(scope, j.Scope) {
			continue
		}
		for _, p := range []string{f.artifactPath(j.ID), f.artifactPath(j.ID) + ".part"} {
			if i, e := os.Lstat(p); e == nil && i.Mode().IsRegular() {
				total += i.Size()
			}
		}
	}
	return total
}
func (f *featureRuntime) cleanupArtifacts() {
	f.artifacts.Lock()
	defer f.artifacts.Unlock()
	entries, e := os.ReadDir(f.artifactDir())
	if os.IsNotExist(e) {
		return
	}
	if e != nil {
		return
	}
	removed := false
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		id := strings.Split(entry.Name(), ".")[0]
		j, e := f.get(id)
		if e == nil && !jobTerminal(j.State) {
			continue
		}
		expired := e != nil
		var a artifact
		b, err := os.ReadFile(f.artifactPath(id) + ".json")
		if err == nil && json.Unmarshal(b, &a) == nil {
			expired = expired || time.Now().After(a.Expires)
		} else if info, err := entry.Info(); err == nil {
			expired = expired || time.Since(info.ModTime()) > 24*time.Hour
		}
		if expired && os.Remove(filepath.Join(f.artifactDir(), entry.Name())) == nil {
			removed = true
		}
	}
	if removed {
		f.invalidateQuota()
	}
}

var downloadListHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	out := []map[string]any{}
	for _, j := range d.features.list() {
		if j.Kind != "download" || !jobVisible(d, j) {
			continue
		}
		var a artifact
		_ = json.Unmarshal(j.Result, &a)
		available := d.user.Perm.Download && j.State == "succeeded" && a.ID == j.ID && time.Now().Before(a.Expires)
		if available {
			info, e := os.Lstat(d.features.artifactPath(j.ID))
			available = e == nil && info.Mode().IsRegular() && info.Size() == a.Size && (a.Revision == "" || artifactRevision(info) == a.Revision)
		}
		out = append(out, map[string]any{"job": j, "artifact": a, "available": available})
	}
	return renderJSON(w, r, out)
})
var downloadRemoveHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	id := mux.Vars(r)["id"]
	j, e := d.features.get(id)
	if e != nil || j.Kind != "download" || !jobVisible(d, j) {
		return http.StatusNotFound, nil
	}
	if !jobTerminal(j.State) {
		return http.StatusConflict, nil
	}
	d.features.artifacts.Lock()
	defer d.features.artifacts.Unlock()
	for _, p := range []string{d.features.artifactPath(id), d.features.artifactPath(id) + ".json", d.features.artifactPath(id) + ".part"} {
		if e = os.Remove(p); e != nil && !os.IsNotExist(e) {
			return errToStatus(e), e
		}
	}
	d.features.invalidateQuota()
	d.features.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: "download_removed", JobID: id})
	return http.StatusNoContent, nil
})
