package fbhttp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	bolt "go.etcd.io/bbolt"

	fbAuth "github.com/filebrowser/filebrowser/v2/auth"
	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/users"
)

func signedAccess(t *testing.T, d *data, claims jwt.RegisteredClaims) string {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, authToken{User: userInfo{ID: d.user.ID}, RegisteredClaims: claims}).SignedString(d.settings.Key)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestAccessRenewalRequiresExplicitHandlerAndCurrentProxy(t *testing.T) {
	_, d, _, _ := productFixture(t)
	id, err := mintSession(httptest.NewRequest("POST", "/api/login", nil), d, d.user.ID, d.user.Password)
	if err != nil {
		t.Fatal(err)
	}
	claims := jwt.RegisteredClaims{ID: id, ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Minute))}
	headers := map[string]string{"X-Auth": signedAccess(t, d, claims)}
	protected := withUser(func(http.ResponseWriter, *http.Request, *data) (int, error) { return 200, nil })
	if w := productCall(t, protected, d, "POST", "/api/resources/renew", nil, nil, headers, true); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := productCall(t, renewHandler(time.Hour), d, "GET", "/api/renew", nil, nil, headers, true); w.Code != 405 {
		t.Fatal(w.Code)
	}
	if w := productCall(t, loginHandler(time.Hour), d, "GET", "/api/login", nil, nil, nil, true); w.Code != 405 {
		t.Fatal(w.Code)
	}
	claims.NotBefore = jwt.NewNumericDate(time.Now().Add(time.Hour))
	headers["X-Auth"] = signedAccess(t, d, claims)
	if w := productCall(t, renewHandler(time.Hour), d, "POST", "/api/renew", nil, nil, headers, true); w.Code != 401 {
		t.Fatal(w.Code)
	}
	claims.NotBefore = nil
	headers["X-Auth"] = signedAccess(t, d, claims)
	d.settings.AuthMethod = fbAuth.MethodProxyAuth
	if err := d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	if err := d.store.Auth.Save(&fbAuth.ProxyAuth{Header: "X-Fb-User"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		status int
	}{{"", 401}, {"another", 401}, {d.user.Username, 200}} {
		headers["X-Fb-User"] = tc.name
		w := productCall(t, renewHandler(time.Hour), d, "POST", "/api/renew", nil, nil, headers, true)
		if w.Code != tc.status {
			t.Fatalf("proxy %q status %d, want %d", tc.name, w.Code, tc.status)
		}
	}
}

func TestAccessRevokeAllPersistsAndPreservesOtherOwners(t *testing.T) {
	f, d, _, journal := productFixture(t)
	req := httptest.NewRequest("POST", "/api/login", nil)
	var ids []string
	for i := 0; i < 27; i++ {
		id, err := mintSession(req, d, d.user.ID, d.user.Password)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	other, err := mintSession(req, d, d.user.ID+1, "different")
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"X-Auth": signedAccess(t, d, jwt.RegisteredClaims{ID: ids[0], ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))})}
	if w := productCall(t, sessionsHandler, d, "DELETE", "/api/sessions?id=all", nil, nil, headers, true); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	f = restartFeatures(t, f, d, journal)
	if w := productCall(t, renewHandler(time.Hour), d, "POST", "/api/renew", nil, nil, headers, true); w.Code != 401 {
		t.Fatal(w.Code)
	}
	err = f.m.journal.View(func(tx *bolt.Tx) error {
		for _, id := range append(ids, other) {
			var record storedSession
			if err := getJSON(tx, "sessions-v1", id, &record); err != nil {
				return err
			}
			if record.Revoked != (id != other) {
				return fmt.Errorf("incorrect revocation for owner %d", record.Owner)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAccessUserFieldPolicy(t *testing.T) {
	_, d, _, _ := productFixture(t)
	d.settings.AuthMethod = fbAuth.MethodJSONAuth
	if err := d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	const password = "local-account-test-only"
	hash, err := users.HashPwd(password)
	if err != nil {
		t.Fatal(err)
	}
	d.user.Password = hash
	if err := d.store.Users.Save(d.user); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"id": fmt.Sprint(d.user.ID)}
	put := func(fields []string, body any, password string, expected int) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"what": "user", "which": fields, "data": body, "current_password": password})
		if err != nil {
			t.Fatal(err)
		}
		w := productCall(t, userPutHandler, d, "PUT", "/api/users/"+vars["id"], payload, vars, nil, false)
		if w.Code != expected {
			t.Fatalf("%v: %d want %d: %s", fields, w.Code, expected, w.Body.String())
		}
	}
	put(nil, nil, "", 400)
	input := map[string]any{"id": d.user.ID, "locale": "en", "lockPassword": true, "username": "u", "quotaBytes": 100}
	for _, fields := range [][]string{nil, {"lockPassword"}, {"Rules"}, {"quotaBytes"}, {"locale", "id"}, {"Fs"}, {"all", "locale"}} {
		put(fields, input, "", 400)
	}
	put([]string{"lockPassword"}, input, password, 200)
	d.user.Perm.Admin = false
	d.user.LockPassword = true
	if err := d.store.Users.Save(d.user); err != nil {
		t.Fatal(err)
	}
	put([]string{"quotaBytes"}, input, password, 403)
	put([]string{"password"}, input, password, 403)
	put([]string{"locale", "unknown"}, input, "", 400)
	put([]string{"locale", "singleClick"}, input, "", 200)
}

func TestAccessScopedSharesAndActivity(t *testing.T) {
	f, d, root, _ := productFixture(t)
	if err := os.Mkdir(filepath.Join(root, "allowed"), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, root, "allowed/file", "ok")
	fixtureFile(t, root, "outside", "private")
	for key, path := range map[string]string{"inner": "/allowed/file", "private": "/outside"} {
		if err := d.store.Share.Save(&share.Link{Hash: key, Path: path, UserID: d.user.ID}); err != nil {
			t.Fatal(err)
		}
	}
	_, raw, err := f.newCredential(d, apiCredential{Name: "share", Path: "/allowed", Scopes: []string{"read", "share", "jobs"}})
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"Authorization": "Bearer " + raw}
	w := productCall(t, shareListHandler, d, "GET", "/api/shares", nil, nil, headers, true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "inner") || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, tc := range []struct {
		method, path string
		fn           handleFunc
	}{{"GET", "/outside", shareGetsHandler}, {"DELETE", "/private", shareDeleteHandler}} {
		r := httptest.NewRequest(tc.method, "/api/share"+tc.path, nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		w = httptest.NewRecorder()
		handle(tc.fn, "/api/share", d.store, d.server, f).ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("%s status %d", tc.method, w.Code)
		}
	}
	if _, err := d.store.Share.GetByHash("private"); err != nil {
		t.Fatal(err)
	}
	protected := withUser(func(http.ResponseWriter, *http.Request, *data) (int, error) { return 200, nil })
	for _, path := range []string{"/api/requests", "/api/erugo/reverse-share", "/api/shares-extra", "/api/tokens"} {
		if w = productCall(t, protected, d, "POST", path, nil, nil, headers, true); w.Code != 403 {
			t.Fatal(path, w.Code)
		}
	}
	f.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: "rename", Path: "/allowed/file", Previous: "/outside"})
	if w = productCall(t, activityHandler, d, "GET", "/api/activity", nil, nil, headers, true); w.Code != 200 || strings.Contains(w.Body.String(), "/outside") || !strings.Contains(w.Body.String(), "/allowed/file") {
		t.Fatal(w.Code, w.Body.String())
	}
}

type accessTestReader struct {
	io.Reader
	onRead func()
}

func (r *accessTestReader) Read(b []byte) (int, error) {
	if fn := r.onRead; fn != nil {
		r.onRead = nil
		fn()
	}
	return r.Reader.Read(b)
}

func TestAccessDirectUploadsRespectLimitsAndRevocation(t *testing.T) {
	f, d, root, _ := productFixture(t)
	token, raw, err := f.newCredential(d, apiCredential{Name: "upload", Path: "/", Scopes: []string{"upload", "write"}, MaxUploadBytes: 3})
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path string, body io.Reader, status int) {
		t.Helper()
		fn := resourcePostHandler(diskcache.NewNoOp())
		if method == "PUT" {
			fn = resourcePutHandler
		}
		r := httptest.NewRequest(method, "/api/resources"+path, body)
		r.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		handle(fn, "/api/resources", d.store, d.server, f).ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d want %d, %s", method, path, w.Code, status, w.Body.String())
		}
	}
	send("POST", "/target", strings.NewReader("old"), 200)
	send("POST", "/target?override=true", strings.NewReader("oversize"), 413)
	send("PUT", "/target", &accessTestReader{Reader: strings.NewReader("oversize")}, 413)
	expectContent(t, root, "target", "old")
	send("PUT", "/target", &accessTestReader{Reader: strings.NewReader("new"), onRead: func() {
		w := productCall(t, tokensHandler, d, "DELETE", "/api/tokens/"+token.ID, nil, map[string]string{"id": token.ID}, nil, false)
		if w.Code != 204 {
			t.Fatal(w.Code, w.Body.String())
		}
	}}, 403)
	expectContent(t, root, "target", "old")
}

func TestAccessPathChecksOnGeneratedAndRootNames(t *testing.T) {
	_, d, root, _ := productFixture(t)
	fixtureFile(t, root, "target.txt", "old")
	if err := os.Mkdir(filepath.Join(root, "denied"), 0700); err != nil {
		t.Fatal(err)
	}
	d.settings.Rules = []rules.Rule{{Path: "/target (1).txt"}, {Path: "/denied"}}
	if err := d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	w := productCall(t, resourcePostHandler(diskcache.NewNoOp()), d, "POST", "/target.txt?conflict=keep-both", []byte("new"), nil, nil, false)
	if w.Code != 403 {
		t.Fatal(w.Code, w.Body.String())
	}
	expectContent(t, root, "target.txt", "old")
	if w = productCall(t, resourceGetRecursiveHandler, d, "GET", "/denied", nil, nil, nil, false); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w = productCall(t, sharePostHandler, d, "POST", "/denied", []byte("{}"), nil, nil, false); w.Code != 403 {
		t.Fatal(w.Code)
	}
}

func TestAccessDirectResourcePublishesOneScan(t *testing.T) {
	_, d, root, _ := productFixture(t)
	var calls atomic.Int32
	scanner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{\"status\":\"clean\"}")
	}))
	defer scanner.Close()
	d.settings.ClamAV.Enabled = true
	d.settings.ClamAV.URL = scanner.URL
	if err := d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		method string
		fn     handleFunc
		body   string
	}{{"POST", resourcePostHandler(diskcache.NewNoOp()), "first"}, {"PUT", resourcePutHandler, "second"}} {
		w := productCall(t, tc.fn, d, tc.method, "/doc.txt", []byte(tc.body), nil, nil, false)
		if w.Code != 200 || w.Header().Get("Upload-Scan-State") != "clean" || calls.Load() != int32(i+1) {
			t.Fatalf("%s: status=%d scan=%s calls=%d %s", tc.method, w.Code, w.Header().Get("Upload-Scan-State"), calls.Load(), w.Body.String())
		}
		expectContent(t, root, "doc.txt", tc.body)
	}
}

func TestAccessFallbackWriteScopes(t *testing.T) {
	f, d, root, _ := productFixture(t)
	fixtureFile(t, root, "target.txt", "old")
	for _, scopes := range [][]string{{"upload"}, {"write"}} {
		_, raw, err := f.newCredential(d, apiCredential{Name: "partial", Path: "/", Scopes: scopes})
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			method, path string
			fn           handleFunc
		}{{"POST", "/target.txt?override=true", resourcePostHandler(diskcache.NewNoOp())}, {"PUT", "/target.txt", resourcePutHandler}} {
			r := httptest.NewRequest(tc.method, "/api/resources"+tc.path, strings.NewReader("new"))
			r.Header.Set("X-Api-Token", raw)
			w := httptest.NewRecorder()
			handle(tc.fn, "/api/resources", d.store, d.server, f).ServeHTTP(w, r)
			if w.Code != 403 {
				t.Fatalf("%v %s status=%d", scopes, tc.method, w.Code)
			}
		}
	}
	expectContent(t, root, "target.txt", "old")
}
