package fbhttp

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/objectstore"
	"github.com/filebrowser/filebrowser/v2/settings"
)

var objectStorageStatusHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	backend := files.Backend(d.user.Fs)
	actual := backend != nil
	result := map[string]any{"enabled": actual, "configured": d.settings.ObjectStorage.Enabled, "restartRequired": actual != d.settings.ObjectStorage.Enabled, "policy": d.settings.ObjectStorage.Effective(), "root": d.server.Root, "note": "Object storage is opt-in and requires a separate empty native root, disabled command execution and external symlinks, S3 credential environment variables, and a service restart. Existing native files and mounted folders are never imported or hidden."}
	if backend != nil {
		metrics := backend.Metrics()
		result["metrics"] = metrics
		raw, _ := json.Marshal(d.settings.ObjectStorage.Effective())
		result["restartRequired"] = !d.settings.ObjectStorage.Enabled || metrics["configHash"] != credentialHash(string(raw))
	}
	return renderJSON(w, r, result)
})
var objectStorageProbeHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	var body struct {
		Config settings.ObjectStorage `json:"config"`
	}
	if e := decodeBody(w, r, &body); e != nil {
		return http.StatusBadRequest, e
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	capabilities, e := objectstore.Probe(ctx, body.Config)
	if e != nil {
		return renderJSON(w, r, map[string]any{"status": "error", "message": redactDiagnostic(e.Error(), d)})
	}
	return renderJSON(w, r, map[string]any{"status": "ok", "message": "Conditional writes, ranged reads and multipart creation/status/abort passed. The tiny probe object was removed.", "capabilities": capabilities})
})
