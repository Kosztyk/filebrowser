package fbhttp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/filebrowser/filebrowser/v2/settings"
)

func TestSettingsRedactedRoundTrip(t *testing.T) {
	_, d, _, _ := productFixture(t)
	d.settings.Collabora = settings.Collabora{Configured: true, WOPISecret: "office-test-private", URL: "https://office.example.invalid"}
	d.settings.ConvertX = settings.ConvertX{Configured: true, APIKey: "convert-test-private", URL: "https://convert.example.invalid"}
	d.settings.Erugo = settings.Erugo{Configured: true, APIKey: "erugo-test-private", URL: "https://share.example.invalid"}
	if err := d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	get := productCall(t, settingsGetHandler, d, "GET", "/api/settings", nil, nil, nil, false)
	if get.Code != 200 || strings.Contains(get.Body.String(), "test-private") || strings.Count(get.Body.String(), savedSecret) != 3 {
		t.Fatalf("unmasked or missing settings, HTTP %d", get.Code)
	}
	var edit settingsData
	if err := json.Unmarshal(get.Body.Bytes(), &edit); err != nil {
		t.Fatal(err)
	}
	put := func(want int) {
		t.Helper()
		body, err := json.Marshal(edit)
		if err != nil {
			t.Fatal(err)
		}
		got := productCall(t, settingsPutHandler, d, "PUT", "/api/settings", body, nil, nil, false)
		if got.Code != want {
			t.Fatalf("settings returned %d, wanted %d (%s)", got.Code, want, got.Body)
		}
	}
	edit.Erugo.ShareEndpoint = erugoShareEndpoint(edit.Erugo)
	edit.Erugo.ReverseShareEndpoint = erugoReverseShareEndpoint(edit.Erugo)
	edit.ConvertX.URL += "/"
	put(200)
	current, err := d.store.Settings.Get()
	if err != nil || current.Collabora.WOPISecret != d.settings.Collabora.WOPISecret || current.ConvertX.APIKey != d.settings.ConvertX.APIKey || current.Erugo.APIKey != d.settings.Erugo.APIKey {
		t.Fatal("unrelated edits must preserve all three secrets")
	}
	edit.ConvertX.URL = "https://new.example.invalid"
	put(400)
	edit.ConvertX.APIKey = "new-key"
	edit.Erugo.ShareEndpoint = "/new"
	put(400)
	edit.Erugo.APIKey = ""
	edit.Collabora.WOPISecret = ""
	put(200)
	current, err = d.store.Settings.Get()
	if err != nil || current.Collabora.WOPISecret != "" || current.ConvertX.APIKey != "new-key" || current.Erugo.APIKey != "" {
		t.Fatal("explicit replacement/clear was not persisted")
	}
}
func TestBrowserWriteBoundaryAndSize(t *testing.T) {
	h := browserSafety(limitMetadata(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })))
	for _, tc := range []struct {
		method, path, origin string
		length               int64
		want                 int
	}{
		{"POST", "/api/settings", "https://different.example.invalid", 0, 403},
		{"POST", "/api/requests/public/guest/uploads", "https://files.example.invalid", 0, 204},
		{"POST", "/api/login", "", 3 << 20, 413},
		{"PATCH", "/api/uploads/id", "", 64 << 20, 204},
		{"PATCH", "/api/requests/public/guest/uploads/id", "", 64 << 20, 204},
		{"POST", "/api/resources/path", "", 1 << 34, 204},
		{"GET", "/share/token", "", 0, 204},
	} {
		r := httptest.NewRequest(tc.method, "https://files.example.invalid"+tc.path, bytes.NewReader(nil))
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		r.ContentLength = tc.length
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s returned %d with headers %v", tc.path, w.Code, w.Header())
		}
	}
}
func TestReviewLogRedactionAndFramePolicy(t *testing.T) {
	for _, tc := range [][2]string{{"/api/requests/public/secret", ""}, {"/share/secret", ""}, {"/secret", "/api/public/dl/"}, {"/wopi/files/secret", ""}, {"/api/settings/secret", ""}} {
		if strings.Contains(logRoute(tc[0], tc[1]), "secret") {
			t.Error("log route retained private URL segment")
		}
	}
	cfg := settings.Collabora{Enabled: true, URL: "https://example.invalid:8443/path"}
	c := pageCSP(cfg, "abc", true)
	for _, want := range []string{"'nonce-abc'", "frame-ancestors 'self'", "https://example.invalid:8443", "manifest-src 'self' blob:", "worker-src 'self' blob:"} {
		if !strings.Contains(c, want) {
			t.Errorf("page policy missing %s", want)
		}
	}
	if len(collaboraCSPOrigins("https://invalid;host")) > 0 {
		t.Error("invalid frame source")
	}
}

func TestReadDenialsAreNotAcceptedJobs(t *testing.T) {
	_, d, root, _ := productFixture(t)
	d.user.Perm.Download = false
	d.user.Perm.Admin = false
	if err := d.store.Users.Save(d.user); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, root, "sample.txt", "read-denied-test")
	for _, fn := range []handleFunc{rawHandler, subtitleHandler, previewHandler(nil, nil, true, true), archiveRawHandler, archiveResourceHandler, resourceGetHandler} {
		w := productCall(t, fn, d, "GET", "/sample.txt", nil, nil, map[string]string{"X-Encoding": "true"}, false)
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "read-denied-test") {
			t.Fatalf("expected 403, got %d", w.Code)
		}
	}
}
