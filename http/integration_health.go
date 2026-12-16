package fbhttp

import (
	"net/http"
	"strings"
	"time"
)

type integrationHealth struct {
	Name          string         `json:"name"`
	Enabled       bool           `json:"enabled"`
	Configured    bool           `json:"configured"`
	Status        string         `json:"status"`
	Compatibility string         `json:"compatibility"`
	Version       string         `json:"version"`
	Checked       time.Time      `json:"checked"`
	Message       string         `json:"message"`
	Contract      string         `json:"contract"`
	Operations    []string       `json:"operations"`
	Blocked       []string       `json:"blocked"`
	Capabilities  map[string]any `json:"capabilities"`
}

func (v *integrationHealth) explain(d *data) {
	p := d.user.Perm
	switch {
	case !v.Configured:
		v.Compatibility = "unconfigured"
		if v.Name == "clamav" {
			v.Blocked = append(v.Blocked, "Set the HTTP scanner upload URL in global settings. A clamd TCP address cannot receive multipart requests.")
		} else {
			v.Blocked = append(v.Blocked, "Set the service base URL in global settings, save it and test the connection.")
		}
	case !v.Enabled:
		v.Compatibility = "disabled"
		if v.Name == "clamav" {
			v.Blocked = append(v.Blocked, "Automatic scanning is off. You can still run manual scans against the configured URL.")
		} else {
			v.Blocked = append(v.Blocked, "Enable this integration in global settings and save the change.")
		}
	case v.Name == "erugo" && strings.TrimSpace(d.settings.Erugo.APIKey) == "":
		v.Compatibility = "missing_credentials"
		v.Blocked = append(v.Blocked, "Set an Erugo API token for sharing and reverse invitations in global settings.")
	case v.Status == "error":
		v.Compatibility = "incompatible_or_unreachable"
		switch v.Name {
		case "convertx":
			v.Blocked = append(v.Blocked, "Check the API key and proxy routes for /api/health and /api/conversions. The ConvertX build must support the File Browser integration API.")
		case "erugo":
			v.Blocked = append(v.Blocked, "Check the Erugo token and both share routes. If either route is missing, verify the proxy path and install a build supporting that integration.")
		case "clamav":
			v.Blocked = append(v.Blocked, "Check scanner availability and upload limits. The HTTP wrapper must accept the multipart FILES field and return an explicit scan verdict.")
		case "collabora":
			v.Blocked = append(v.Blocked, "Check /hosting/discovery for supported view or edit actions. Run the Collabora test in global settings to verify WOPI URLs.")
		}
	case v.Name == "collabora" && d.collaboraConfig().PublicURL == "" && d.collaboraConfig().InternalURL == "":
		v.Compatibility = "unconfigured"
		v.Blocked = append(v.Blocked, "Configure an internal or public File Browser WOPI URL for office callbacks.")
	case v.Status == "ok":
		v.Compatibility = "verified_contract"
	default:
		v.Compatibility = "unverified"
		v.Blocked = append(v.Blocked, "Run a connection and API capability test against the saved configuration.")
	}

	// A passing service probe does not override the current user's permissions.
	switch v.Name {
	case "convertx":
		if !p.Download || !p.Create {
			v.Blocked = append(v.Blocked, "Conversion requires Download and Create permissions.")
		}
	case "erugo":
		if !p.Download || !p.Share {
			v.Blocked = append(v.Blocked, "Erugo shares and reverse invitations require Download and Share permissions.")
		}
	case "clamav":
		v.Capabilities["automaticMaxBytes"] = d.settings.ClamAV.AutomaticMaxBytes
		v.Capabilities["oversizePolicy"] = d.settings.ClamAV.OversizePolicy
		if !p.Download {
			v.Blocked = append(v.Blocked, "Manual scans require Download permission.")
		} else if !p.Delete {
			v.Blocked = append(v.Blocked, "Moving a file to quarantine requires Delete permission.")
		}
	case "collabora":
		if !p.Download {
			v.Blocked = append(v.Blocked, "Opening an office document requires Download permission.")
		} else if !p.Modify {
			v.Blocked = append(v.Blocked, "Saving an office document requires Modify permission.")
		}
	}
}

var integrationHealthHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	cfg := d.collaboraConfig()
	rows := []integrationHealth{
		{Name: "convertx", Enabled: d.settings.ConvertX.Enabled, Configured: strings.TrimSpace(d.settings.ConvertX.URL) != "", Contract: "File Browser ConvertX HTTP API for health, conversion targets, job submission, status and download", Operations: []string{"conversion", "conversion target discovery", "persisted upstream job recovery"}},
		{Name: "erugo", Enabled: d.settings.Erugo.Enabled, Configured: strings.TrimSpace(d.settings.Erugo.URL) != "", Contract: "Configured Erugo share and reverse-share endpoints", Operations: []string{"external shares", "reverse shares", "streaming single-file transfer", "durable folder packaging"}},
		{Name: "clamav", Enabled: d.settings.ClamAV.Enabled, Configured: strings.TrimSpace(d.settings.ClamAV.URL) != "", Contract: "HTTP multipart scanner with explicit clean, infected or error responses", Operations: []string{"automatic publication scans", "manual rescans", "quarantine release"}},
		{Name: "collabora", Enabled: cfg.Enabled, Configured: cfg.URL != "", Contract: "Collabora discovery XML and WOPI file and lock endpoints", Operations: []string{"office launch", "office content save", "persisted expiring document locks"}},
	}
	for i := range rows {
		v := &rows[i]
		diag, err := savedDiagnostic(d, v.Name)
		if err != nil {
			return http.StatusInternalServerError, err
		}
		v.Checked, v.Version = diag.Checked, diag.Version
		v.Status, v.Message, v.Capabilities = diag.Status, diag.Message, diag.Capabilities
		v.explain(d)
		if !d.user.Perm.Admin {
			v.Capabilities = map[string]any{}
			if v.Status == "error" {
				v.Message = "Ask an administrator to review the saved diagnostic."
			}
		}
	}
	return renderJSON(w, r, map[string]any{"items": rows, "note": "The last test covers only the listed checks. Try a disposable file before using the integration with live data. Some services do not report a version."})
})
