package fbhttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/users"
)

func TestStaticJavaScriptWithoutGzip(t *testing.T) {
	const chunk = `export{default}from"./pt-BR.js";`
	assets := fstest.MapFS{"assets/pt.js": &fstest.MapFile{Data: []byte(chunk)}}
	store := scopedUserStorage(t, t.TempDir(), users.Permissions{}, []byte("test-key"))
	_, static := getStaticHandlers(store, &settings.Server{}, assets)

	for _, encoding := range []string{"identity", "gzip"} {
		t.Run(encoding, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/static/assets/pt.js", nil)
			req.Header.Set("Accept-Encoding", encoding)
			rec := httptest.NewRecorder()
			static.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || rec.Body.String() != chunk {
				t.Fatalf("status %d, body %q", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("unexpected Content-Encoding %q for plain JavaScript", got)
			}
			if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/javascript") ||
				rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
				!strings.Contains(rec.Header().Get("Content-Security-Policy"), "worker-src 'self' blob:") {
				t.Fatalf("unexpected JavaScript headers %v", rec.Header())
			}
		})
	}

	rec := httptest.NewRecorder()
	static.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/assets/missing.js", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing asset returned %d", rec.Code)
	}
}
