package fbhttp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/mux"
)

func healthRequest(t *testing.T, d *data, method, service string, code int) string {
	t.Helper()
	h := diagnosticsHandler
	if service == "" {
		h = integrationHealthHandler
	}
	req := mux.SetURLVars(httptest.NewRequest(method, "/api/diagnostics/"+service, nil), map[string]string{"integration": service})
	req.Header.Set("X-Auth", signToken(t, d.user.Perm, d.settings.Key))
	w := httptest.NewRecorder()
	handle(h, "", d.store, d.server, d.features).ServeHTTP(w, req)
	if w.Code != code {
		t.Fatalf("%s %s: %d %s", method, service, w.Code, w.Body.String())
	}
	return w.Body.String()
}

func healthMatrix(t *testing.T, d *data) map[string]integrationHealth {
	t.Helper()
	var response struct{ Items []integrationHealth }
	if e := json.Unmarshal([]byte(healthRequest(t, d, "GET", "", 200)), &response); e != nil {
		t.Fatal(e)
	}
	out := make(map[string]integrationHealth)
	for _, item := range response.Items {
		out[item.Name] = item
	}
	if len(out) != 4 {
		t.Fatal(out)
	}
	return out
}

func TestIntegrationHealthReportsVersionsPerServiceAndInvalidatesOne(t *testing.T) {
	f, d, _, journal := featureFixture(t)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Server", "Proxy 1.0")
		switch r.URL.Path {
		case "/convert/api/health":
			_, _ = io.WriteString(w, `{"success":true,"version":"2.1.0"}`)
		case "/convert/api/conversions":
			_, _ = io.WriteString(w, `{"success":true,"targets":{"pdf":["convert"]}}`)
		case "/erugo/api/health":
			_, _ = io.WriteString(w, `{"version":"v3.2.1","status":"ok"}`)
		case "/erugo" + defaultErugoShareEndpoint, "/erugo" + defaultErugoReverseShareEndpoint:
			if r.Header.Get("X-Erugo-Api-Token") != "sample-token" {
				t.Error("Missing Erugo authentication")
			}
			w.WriteHeader(422)
		case "/scanner":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, `{"infected":false,"version":"1.0.5"}`)
		case "/office/hosting/discovery":
			w.Header().Set("X-Collabora-Version", "24.1.0")
			_, _ = io.WriteString(w, `<wopi-discovery><net-zone><app><action ext="docx" name="view" urlsrc="/office/browser/"/><action ext="docx" name="edit" urlsrc="/office/browser/"/></app></net-zone></wopi-discovery>`)
		default:
			t.Error("Unexpected probe", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer upstream.Close()
	s := d.settings
	s.ConvertX.URL, s.ConvertX.Enabled = upstream.URL+"/convert", true
	s.Erugo.URL, s.Erugo.Enabled, s.Erugo.APIKey = upstream.URL+"/erugo", true, "sample-token"
	s.ClamAV.URL, s.ClamAV.Enabled = upstream.URL+"/scanner", true
	s.Collabora.URL, s.Collabora.Enabled, s.Collabora.Configured = upstream.URL+"/office", true, true
	s.Collabora.PublicURL = "https://files.test"
	if e := d.store.Settings.Save(s); e != nil {
		t.Fatal(e)
	}
	want := map[string]string{"convertx": "2.1.0", "erugo": "v3.2.1", "clamav": "1.0.5", "collabora": "24.1.0"}
	for name := range want {
		healthRequest(t, d, "POST", name, 200)
	}
	restartFeatures(t, f, d, journal)
	rows := healthMatrix(t, d)
	for name, version := range want {
		row := rows[name]
		if row.Status != "ok" || row.Compatibility != "verified_contract" || row.Version != version || len(row.Capabilities) == 0 {
			t.Errorf("%s unexpected row: %+v", name, row)
		}
	}
	s.Erugo.URL = upstream.URL + "/alternate"
	if e := d.store.Settings.Save(s); e != nil {
		t.Fatal(e)
	}
	rows = healthMatrix(t, d)
	if rows["erugo"].Status != "stale" || rows["erugo"].Version != "not advertised" || len(rows["erugo"].Capabilities) > 0 || rows["convertx"].Status != "ok" {
		t.Fatal(rows)
	}
	if !strings.Contains(healthRequest(t, d, "GET", "erugo", 200), `"status":"stale"`) || calls.Load() != 7 {
		t.Fatalf("Unexpected extra probes, received %d calls", calls.Load())
	}
}

func TestIntegrationHealthRejectsLoginPageAndEmptyOfficeActions(t *testing.T) {
	_, d, _, _ := featureFixture(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "Proxy 1.0")
		switch r.URL.Path {
		case "/api/health":
			_, _ = io.WriteString(w, `{"version":"sample-token"}`)
		case "/hosting/discovery":
			_, _ = io.WriteString(w, `<wopi-discovery version="1.0"><net-zone><app><action ext="docx" name="view"/></app></net-zone></wopi-discovery>`)
		default:
			_, _ = io.WriteString(w, "<html>Sign in</html>")
		}
	}))
	defer upstream.Close()
	s := d.settings
	s.Erugo.URL, s.Erugo.Enabled, s.Erugo.APIKey = upstream.URL, true, "sample-token"
	s.Collabora.URL, s.Collabora.Enabled, s.Collabora.Configured = upstream.URL, true, true
	if e := d.store.Settings.Save(s); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"erugo", "collabora"} {
		raw := healthRequest(t, d, "POST", name, 200)
		if strings.Contains(raw, "sample-token") {
			t.Fatal("Credential echoed by probe")
		}
		row := healthMatrix(t, d)[name]
		if row.Status != "error" || row.Version != "not advertised" || len(row.Blocked) == 0 || row.Blocked[0] == row.Message {
			t.Fatal(row)
		}
	}
	d.user.Perm.Admin, d.user.Perm.Download = false, false
	if err := d.store.Users.Save(d.user); err != nil {
		t.Fatal(err)
	}
	healthRequest(t, d, "POST", "erugo", 403)
	row := healthMatrix(t, d)["erugo"]
	if !strings.Contains(row.Message, "administrator") || len(row.Capabilities) != 0 || !strings.Contains(strings.Join(row.Blocked, ","), "Download") {
		t.Fatalf("Non-admin result: %+v", row)
	}
}

func TestIntegrationHealthMissingErugoCredentials(t *testing.T) {
	_, d, _, _ := featureFixture(t)
	d.settings.Erugo.URL, d.settings.Erugo.Enabled = "https://erugo.example.invalid", true
	if err := d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	row := healthMatrix(t, d)["erugo"]
	if row.Compatibility != "missing_credentials" || len(row.Blocked) == 0 || !strings.Contains(row.Blocked[0], "token") {
		t.Fatal(row)
	}
}

func TestIntegrationHealthRedactsConfiguredCredentials(t *testing.T) {
	_, d, _, _ := featureFixture(t)
	d.settings.ClamAV.URL = "https://scanner.example.test/upload?token=sample-query"
	d.settings.Erugo.URL = "https://user:sample-password@erugo.example.test"
	d.settings.Erugo.APIKey = "  sample-token  "
	message := redactDiagnostic(d.settings.ClamAV.URL+" "+d.settings.Erugo.URL+" sample-token", d)
	if strings.Contains(message, "sample-") {
		t.Fatal("Credential in diagnostics")
	}
}
