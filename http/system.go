package fbhttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/version"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

var systemHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	info := map[string]any{"version": version.Version, "build": version.CommitSHA, "sourceChecksum": version.SourceSHA, "go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH, "features": []string{"persistent jobs", "resumable uploads", "prepared downloads", "office locks", "previous versions", "paged listings", "revocable sessions", "transfer center", "recycle bin", "recursive catalog", "favorites and recents", "scan quarantine", "upload-only inboxes", "scoped API tokens", "storage quotas", "integration compatibility", "optional S3 multipart storage"}}
	if d.user.Perm.Admin {
		info["limits"] = d.settings.Work.Effective()
		info["productPolicy"] = policyConfig(d)
		info["integrations"] = map[string]bool{"convertx": d.settings.ConvertX.Enabled, "erugo": d.settings.Erugo.Enabled, "clamav": d.settings.ClamAV.Enabled, "collabora": d.collaboraConfig().Enabled}
		if b, ok := debug.ReadBuildInfo(); ok {
			deps := map[string]string{}
			for _, dep := range b.Deps {
				deps[dep.Path] = dep.Version
			}
			info["dependencies"] = deps
		}
	}
	return renderJSON(w, r, info)
})

type integrationDiagnostic struct {
	Integration  string         `json:"integration"`
	Checked      time.Time      `json:"checked"`
	Status       string         `json:"status"`
	Message      string         `json:"message"`
	Version      string         `json:"version"`
	Capabilities map[string]any `json:"capabilities"`
}
type storedDiagnostic struct {
	integrationDiagnostic
	Config string
}

func redactDiagnostic(s string, d *data) string {
	cfg := d.collaboraConfig()
	// URL errors may contain the full request, including query credentials.
	secrets := []string{d.settings.ConvertX.APIKey, d.settings.Erugo.APIKey, cfg.WOPISecret}
	for _, raw := range []string{d.settings.ConvertX.URL, d.settings.Erugo.URL, d.settings.Erugo.ShareEndpoint, d.settings.Erugo.ReverseShareEndpoint, d.settings.ClamAV.URL, cfg.URL, cfg.PublicURL, cfg.InternalURL} {
		if !strings.ContainsAny(raw, "@?") {
			continue
		}
		if u, err := url.Parse(raw); err == nil {
			if password, ok := u.User.Password(); ok {
				secrets = append(secrets, password, url.PathEscape(password))
			}
			if u.RawQuery != "" {
				secrets = append(secrets, u.RawQuery)
				for _, values := range u.Query() {
					for _, value := range values {
						secrets = append(secrets, value, url.QueryEscape(value))
					}
				}
			}
		}
	}
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return safeJobMessage(s)
}

// A changed probe or configuration invalidates only this service's result.
// Never show the previous host's version or capabilities for a new endpoint.
func diagnosticConfig(d *data, name string) string {
	var cfg any
	switch name {
	case "erugo":
		cfg = d.settings.Erugo
	case "clamav":
		cfg = d.settings.ClamAV
	case "collabora":
		cfg = d.collaboraConfig()
	case "convertx":
		cfg = d.settings.ConvertX
	}
	raw, _ := json.Marshal(cfg)
	return credentialHash("probe-v3:" + name + ":" + string(raw))
}

func savedDiagnostic(d *data, name string) (integrationDiagnostic, error) {
	var saved storedDiagnostic
	e := d.features.m.journal.View(func(tx *bolt.Tx) error {
		return getJSON(tx, "diagnostics-v1", name, &saved)
	})
	diag := integrationDiagnostic{Integration: name, Status: "unchecked", Version: "not advertised", Capabilities: map[string]any{}}
	switch {
	case os.IsNotExist(e):
		diag.Message = "No diagnostic has been run."
	case e != nil:
		return diag, e
	case saved.Config != diagnosticConfig(d, name):
		diag.Status = "stale"
		diag.Checked = saved.Checked
		diag.Message = "The configuration or API check changed. Test the saved connection again."
	default:
		diag = saved.integrationDiagnostic
		if diag.Capabilities == nil {
			diag.Capabilities = map[string]any{}
		}
	}
	return diag, nil
}

// Only the service's own version field or product-specific header is evidence.
// Proxy Server headers and XML protocol versions do not identify a service build.
var versionLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+~-]{0,63}$`)

func (diag *integrationDiagnostic) captureVersion(header string, body []byte) {
	if diag == nil {
		return
	}
	var info struct {
		Version string `json:"version"`
	}
	if len(body) > 0 && json.Unmarshal(body, &info) != nil {
		info.Version = ""
	}
	for _, label := range []string{header, info.Version} {
		if v := strings.TrimSpace(label); versionLabel.MatchString(v) {
			diag.Version = v
			return
		}
	}
}

func runDiagnostic(ctx context.Context, d *data, diag *integrationDiagnostic) error {
	caps := diag.Capabilities
	switch diag.Integration {
	case "convertx":
		if err := probeConvertX(ctx, d.settings.ConvertX, diag); err != nil {
			return err
		}
		targets, err := fetchConvertXTargets(ctx, d.settings.ConvertX, "txt")
		if err != nil {
			return err
		}
		caps["textConversionTargets"] = len(targets.Targets)
		caps["schemaChecked"] = "health JSON and conversion targets for txt"
		caps["upstreamResume"] = "poll persisted job ID"
		caps["duplicateSubmission"] = "ambiguous outcomes require review"
		diag.Message = "Health and conversion target discovery responded. No conversion was submitted."
	case "erugo":
		if err := probeErugo(ctx, d.settings.Erugo, diag); err != nil {
			return err
		}
		caps["streaming"] = true
		caps["folderPackaging"] = "persistent local archive"
		caps["byteResume"] = false
		caps["automaticRetryAfterSubmission"] = false
		diag.Message = "Health, share and reverse-share routes responded to validation requests without a file or recipient."
	case "clamav":
		if err := probeClamAV(ctx, d.settings.ClamAV, diag); err != nil {
			return err
		}
		caps["automaticScanMaxBytes"] = d.settings.ClamAV.AutomaticMaxBytes
		caps["strictCleanResponse"] = true
		diag.Message = "The scanner accepted a small text sample and returned an explicit clean verdict."
	case "collabora":
		discovery, err := fetchCollaboraDiscovery(ctx, d.collaboraConfig().URL)
		if err != nil {
			return err
		}
		diag.captureVersion(discovery.serverVersion, nil)
		extensions := []string{}
		for _, app := range discovery.Apps {
			for _, action := range app.Actions {
				ext := strings.ToLower(action.Ext)
				if _, supported := collaboraOfficeExtensions[ext]; supported && action.URLSrc != "" && (strings.EqualFold(action.Name, "view") || strings.EqualFold(action.Name, "edit")) {
					extensions = append(extensions, ext)
				}
			}
		}
		if len(extensions) == 0 {
			return errors.New("the Collabora discovery returned no supported view or edit actions")
		}
		slices.Sort(extensions)
		caps["extensions"] = slices.Compact(extensions)
		caps["persistentLocks"] = true
		caps["previousContents"] = true
		diag.Message = "Discovery lists supported document actions. Open and save a sample document to check the WOPI callback."
	}
	return nil
}

var diagnosticsHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if d.features == nil {
		return http.StatusServiceUnavailable, nil
	}
	name := mux.Vars(r)["integration"]
	if name != "convertx" && name != "erugo" && name != "collabora" && name != "clamav" {
		return http.StatusNotFound, nil
	}
	if r.Method == http.MethodGet {
		diag, err := savedDiagnostic(d, name)
		if err != nil {
			return http.StatusInternalServerError, err
		}
		return renderJSON(w, r, diag)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	diag := integrationDiagnostic{Integration: name, Checked: time.Now().UTC(), Status: "ok", Version: "not advertised", Capabilities: map[string]any{}}
	if err := runDiagnostic(ctx, d, &diag); err != nil {
		diag.Status = "error"
		diag.Message = redactDiagnostic(err.Error(), d)
	}
	if redactDiagnostic(diag.Version, d) != diag.Version {
		diag.Version = "not advertised"
	}
	e := d.features.m.journal.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, "diagnostics-v1", name, storedDiagnostic{diag, diagnosticConfig(d, name)})
	})
	if e != nil {
		return http.StatusInternalServerError, e
	}
	return renderJSON(w, r, diag)
})
