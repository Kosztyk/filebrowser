package fbhttp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/mux"
	"github.com/spf13/afero"
	bolt "go.etcd.io/bbolt"
)

func productFixture(t *testing.T) (*featureRuntime, *data, string, string) {
	t.Helper()
	f, d, root, journal := featureFixture(t)
	d.server.Root = root
	f.attach(d)
	return f, d, root, journal
}
func productCall(t *testing.T, fn handleFunc, d *data, method, path string, body []byte, vars, headers map[string]string, anonymous bool) *httptest.ResponseRecorder {
	t.Helper()
	r := mux.SetURLVars(httptest.NewRequest(method, path, bytes.NewReader(body)), vars)
	if !anonymous {
		token, e := jwt.NewWithClaims(jwt.SigningMethodHS256, authToken{User: userInfo{ID: d.user.ID}, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}}).SignedString(d.settings.Key)
		if e != nil {
			t.Fatal(e)
		}
		r.Header.Set("X-Auth", token)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	handle(fn, "", d.store, d.server, d.features).ServeHTTP(w, r)
	return w
}
func TestProductCatalogAndHistoryFollowRecoveredRename(t *testing.T) {
	f, d, root, journal := productFixture(t)
	fixtureFile(t, root, "old.txt", "old contents")
	if _, e := files.AtomicWrite(d.user.Fs, "/old.txt", strings.NewReader("new contents"), 0600, 0700); e != nil {
		t.Fatal(e)
	}
	if e := f.mark(d, "favorite", "/old.txt", false); e != nil {
		t.Fatal(e)
	}
	j, e := f.submit(d, "catalog", struct{}{}, nil)
	if e != nil {
		t.Fatal(e)
	}
	if j = runJob(t, f, j); j.State != "succeeded" {
		t.Fatal(j.Message)
	}
	history, e := files.HistoryMoves(d.user.Fs, "/old.txt", "/renamed.txt")
	if e != nil {
		t.Fatal(e)
	}
	info, e := d.user.Fs.Stat("/old.txt")
	if e != nil {
		t.Fatal(e)
	}
	id, _ := randomUploadID()
	intent := moveIntent{id, d.user.ID, scopeOf(d), "/old.txt", "/renamed.txt", files.StableIdentity(info), history}
	if e = f.m.journal.Update(func(tx *bolt.Tx) error { return putJSON(tx, "moves-v1", id, intent) }); e != nil {
		t.Fatal(e)
	}
	if e = files.WithoutPolicy(d.user.Fs).Rename("/old.txt", "/renamed.txt"); e != nil {
		t.Fatal(e)
	}
	f = restartFeatures(t, f, d, journal)
	f.attach(d)
	versions, e := files.ListVersions(d.user.Fs, "/renamed.txt")
	if e != nil || len(versions) != 1 {
		t.Fatal(versions, e)
	}
	b, e := afero.ReadFile(files.InternalFs(d.user.Fs), versions[0].Path)
	if e != nil || string(b) != "old contents" {
		t.Fatal(string(b), e)
	}
	w := productCall(t, marksHandler, d, "GET", "/api/marks?kind=favorite", nil, nil, nil, false)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "/renamed.txt") || strings.Contains(w.Body.String(), "/old.txt") {
		t.Fatal(w.Code, w.Body.String())
	}
	w = productCall(t, indexedSearchHandler, d, "GET", "/api/catalog/search?name=renamed", nil, nil, nil, false)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "renamed.txt") {
		t.Fatal(w.Code, w.Body.String())
	}
	fixtureFile(t, root, "renamed.txt", "much longer external replacement contents")
	w = productCall(t, indexedSearchHandler, d, "GET", "/api/catalog/search?name=renamed&maxSize=15", nil, nil, nil, false)
	var result struct{ Items []CatalogItem }
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	if w.Code != 200 || len(result.Items) != 0 {
		t.Fatal("stale metadata bypassed size filter", w.Code, w.Body.String())
	}
}
func TestProductTokenScopeRateAndRevocation(t *testing.T) {
	f, d, root, _ := productFixture(t)
	if e := os.Mkdir(filepath.Join(root, "allowed"), 0700); e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "allowed/file.txt", "allowed")
	fixtureFile(t, root, "outside.txt", "private")
	token, secret, e := f.newCredential(d, apiCredential{Name: "automation", Path: "/allowed", Scopes: []string{"read", "upload", "jobs"}, RequestsMinute: 20})
	if e != nil {
		t.Fatal(e)
	}
	raw := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/api/raw"+path, nil)
		r.Header.Set("Authorization", "Bearer "+secret)
		r.URL.Path = path
		w := httptest.NewRecorder()
		handle(rawHandler, "", d.store, d.server, f).ServeHTTP(w, r)
		return w
	}
	if w := raw("/allowed/file.txt"); w.Code != 200 || w.Body.String() != "allowed" {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := raw("/outside.txt"); w.Code != 403 {
		t.Fatal(w.Code, w.Body.String())
	}
	inside, _ := f.submit(d, "download", downloadWork{Items: []string{"/allowed/file.txt"}, Name: "yes.zip"}, nil)
	outside, _ := f.submit(d, "download", downloadWork{Items: []string{"/outside.txt"}, Name: "no.zip"}, nil)
	headers := map[string]string{"Authorization": "Bearer " + secret}
	w := productCall(t, jobsListHandler, d, "GET", "/api/jobs", nil, nil, headers, false)
	if w.Code != 200 || !strings.Contains(w.Body.String(), inside.ID) || strings.Contains(w.Body.String(), outside.ID) {
		t.Fatal(w.Code, w.Body.String())
	}
	if e = os.Symlink(filepath.Join(root, "outside.txt"), filepath.Join(root, "allowed", "escape")); e != nil {
		t.Fatal(e)
	}
	if w = raw("/allowed/escape"); w.Code != 403 {
		t.Fatal(w.Code, w.Body.String())
	}
	if e = f.m.journal.Update(func(tx *bolt.Tx) error {
		v, e := loadCredential(tx, token.ID)
		if e != nil {
			return e
		}
		v.RequestsMinute = 1
		v.Count = 0
		v.Window = 0
		return putJSON(tx, "api-tokens-v1", v.ID, diskToken(v))
	}); e != nil {
		t.Fatal(e)
	}
	w = productCall(t, jobsListHandler, d, "GET", "/api/jobs", nil, nil, headers, false)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = productCall(t, jobsListHandler, d, "GET", "/api/jobs", nil, nil, headers, false)
	if w.Code != 429 {
		t.Fatal(w.Code, w.Body.String())
	}
	_ = f.m.journal.Update(func(tx *bolt.Tx) error {
		v, e := loadCredential(tx, token.ID)
		if e != nil {
			return e
		}
		v.Revoked = true
		return putJSON(tx, "api-tokens-v1", v.ID, diskToken(v))
	})
	w = productCall(t, jobsListHandler, d, "GET", "/api/jobs", nil, nil, headers, false)
	if w.Code != 401 {
		t.Fatal(w.Code, w.Body.String())
	}
}
func TestProductInboxQuotaIdempotencyRestartAndRotation(t *testing.T) {
	f, d, root, journal := productFixture(t)
	if e := os.Mkdir(filepath.Join(root, "inbox"), 0700); e != nil {
		t.Fatal(e)
	}
	request, capability, e := f.newRequest(d, FileRequest{Title: "Send files", Destination: "/inbox", MaxBytes: 12, MaxFileBytes: 8, MaxFiles: 2, AllowedExtensions: []string{"txt"}})
	if e != nil {
		t.Fatal(e)
	}
	vars := map[string]string{"cap": capability}
	headers := map[string]string{"Upload-Length": "8", "Upload-Metadata": "filename " + base64.StdEncoding.EncodeToString([]byte("file.txt")), "Idempotency-Key": "first"}
	path := "/api/requests/public/" + capability + "/uploads"
	w := productCall(t, publicRequestUpload, d, "POST", path, nil, vars, headers, true)
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	location := w.Header().Get("Location")
	same := productCall(t, publicRequestUpload, d, "POST", path, nil, vars, headers, true)
	if same.Code != 201 || same.Header().Get("Location") != location {
		t.Fatal("creation was not deduplicated", same.Code, same.Header())
	}
	w = productCall(t, publicRequestUpload, d, "POST", path, nil, vars, map[string]string{"Upload-Length": "5", "Upload-Metadata": headers["Upload-Metadata"], "Idempotency-Key": "second"}, true)
	if w.Code != 507 {
		t.Fatal("inbox did not reserve capacity", w.Code, w.Body.String())
	}
	parsed, _ := url.Parse(location)
	session := filepath.Base(parsed.Path)
	vars["upload"] = session
	w = productCall(t, publicRequestUpload, d, "PATCH", location, []byte("abcd"), vars, map[string]string{"Content-Type": "application/offset+octet-stream", "Upload-Offset": "0"}, true)
	if w.Code != 204 || w.Header().Get("Upload-Offset") != "4" {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}
	vars["action"] = "pause"
	w = productCall(t, publicRequestUpload, d, "POST", location+"/pause", nil, vars, nil, true)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	f = restartFeatures(t, f, d, journal)
	f.attach(d)
	w = productCall(t, publicRequestUpload, d, "GET", location, nil, vars, nil, true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "prefixSha256") || strings.Contains(w.Body.String(), "/inbox") {
		t.Fatal(w.Code, w.Body.String())
	}
	vars["upload"] = strings.Split(session, ".")[0] + "." + strings.Repeat("0", 64)
	w = productCall(t, publicRequestUpload, d, "GET", location, nil, vars, nil, true)
	if w.Code != 404 {
		t.Fatal(w.Code, w.Body.String())
	}
	vars["upload"] = session
	vars["action"] = "resume"
	w = productCall(t, publicRequestUpload, d, "POST", location+"/resume", nil, vars, nil, true)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = productCall(t, publicRequestUpload, d, "PATCH", location, []byte("efgh"), vars, map[string]string{"Content-Type": "application/offset+octet-stream", "Upload-Offset": "4"}, true)
	if w.Code != 204 {
		t.Fatal(w.Code, w.Body.String())
	}
	if !f.m.processOne() {
		t.Fatal("received request was not processed")
	}
	b, e := os.ReadFile(filepath.Join(root, "inbox", "file.txt"))
	if e != nil || string(b) != "abcdefgh" {
		t.Fatal(string(b), e)
	}
	var saved FileRequest
	_ = f.m.journal.View(func(tx *bolt.Tx) error { var e error; saved, e = loadRequest(tx, request.ID); return e })
	if saved.ReceivedBytes != 8 || saved.ReservedBytes != 0 || saved.ReceivedFiles != 1 {
		t.Fatal(saved)
	}
	w = productCall(t, requestsHandler, d, "POST", "/api/requests/"+request.ID, []byte("{}"), map[string]string{"id": request.ID}, nil, false)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = productCall(t, publicRequestInfo, d, "GET", path, nil, vars, nil, true)
	if w.Code != 410 {
		t.Fatal(w.Code, w.Body.String())
	}
}
func TestProductVersionGuardAndResumableRaw(t *testing.T) {
	_, d, root, _ := productFixture(t)
	fixtureFile(t, root, "file.txt", "first")
	before, e := files.Version(d.user.Fs, "/file.txt")
	if e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "file.txt", "second changed")
	if _, e = files.AtomicWriteExpected(d.user.Fs, "/file.txt", strings.NewReader("stale replacement"), 0600, 0700, &before); !errors.Is(e, files.ErrWriteConflict) {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(filepath.Join(root, "file.txt"))
	if string(b) != "second changed" {
		t.Fatal(string(b))
	}
	w := productCall(t, rawHandler, d, "GET", "/file.txt", nil, nil, map[string]string{"Range": "bytes=3-7"}, false)
	if w.Code != 206 || w.Header().Get("ETag") == "" || w.Body.String() != "ond c" {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}
	w = productCall(t, rawHandler, d, "HEAD", "/file.txt", nil, nil, nil, false)
	if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != "14" {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}
}
func TestProductQuarantineRequiresCleanCurrentVersion(t *testing.T) {
	f, d, root, _ := productFixture(t)
	fixtureFile(t, root, "infected.txt", "fixture contents")
	version, e := files.Version(d.user.Fs, "/infected.txt")
	if e != nil {
		t.Fatal(e)
	}
	if e = f.saveSecurity(FileSecurity{Owner: d.user.ID, Scope: scopeOf(d), Path: "/infected.txt", Version: version, Scan: ScanResult{Status: "infected"}, Policy: scanPolicy(d), Current: true}); e != nil {
		t.Fatal(e)
	}
	if _, e = d.user.Fs.Open("/infected.txt"); !errors.Is(e, os.ErrPermission) {
		t.Fatal("infected contents were readable", e)
	}
	body, _ := json.Marshal(map[string]any{"path": "/infected.txt", "action": "quarantine", "version": version})
	w := productCall(t, securityHandler, d, "POST", "/api/security", body, nil, nil, false)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var retained Retained
	_ = json.Unmarshal(w.Body.Bytes(), &retained)
	saved, e := f.getRetained("quarantine", retained.ID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.restoreRetained(context.Background(), d, saved, "", ""); e == nil {
		t.Fatal("release accepted without clean scan")
	}
	saved.Scan = ScanResult{Status: "clean"}
	saved.ScanPolicy = scanPolicy(d)
	if e = f.saveRetained(saved); e != nil {
		t.Fatal(e)
	}
	if _, e = f.restoreRetained(context.Background(), d, saved, "", ""); e != nil {
		t.Fatal(e)
	}
	fd, e := d.user.Fs.Open("/infected.txt")
	if e != nil {
		t.Fatal("clean restored version remains blocked", e)
	}
	b, _ := io.ReadAll(fd)
	_ = fd.Close()
	if string(b) != "fixture contents" {
		t.Fatal(string(b))
	}
}

func TestProductWorkersRetainTokenBoundaryAndStopAfterRevocation(t *testing.T) {
	f, d, root, _ := productFixture(t)
	if e := os.Mkdir(filepath.Join(root, "allowed"), 0700); e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "allowed/yes.txt", "yes")
	fixtureFile(t, root, "outside.txt", "outside")
	credential, _, e := f.newCredential(d, apiCredential{Name: "worker", Path: "/allowed", Scopes: []string{"read", "upload", "jobs"}})
	if e != nil {
		t.Fatal(e)
	}
	scoped := *d
	scoped.user = userCopy(d.user)
	if e = bindStoredCredential(&scoped, f.m.journal, credential.ID); e != nil {
		t.Fatal(e)
	}
	f.attach(&scoped)
	dirInfo, _ := scoped.user.Fs.Stat("/allowed")
	j, e := f.submit(&scoped, "index", directoryWork{Path: "/allowed", By: "name", Asc: true, Modified: dirInfo.ModTime().UnixNano(), Policy: directoryPolicy(&scoped)}, nil)
	if e != nil {
		t.Fatal(e)
	}
	if result := runJob(t, f, j); result.State != "succeeded" {
		t.Fatal("token directory paging failed", result.Message)
	}
	j, e = f.submit(&scoped, "download", downloadWork{Items: []string{"/allowed/yes.txt"}, Name: "allowed.zip"}, nil)
	if e != nil {
		t.Fatal(e)
	}
	worker, e := f.jobData(j)
	if e != nil {
		t.Fatal(e)
	}
	if worker.user.Perm.Admin || worker.CheckRules("/outside.txt") {
		t.Fatal("worker lost credential boundary")
	}
	upload, e := f.m.Create(&scoped, "/allowed/new.txt", 3, false, "", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.m.Patch(upload.ID, &scoped, 0, strings.NewReader("new"), 3); e != nil {
		t.Fatal(e)
	}
	if e = f.m.journal.Update(func(tx *bolt.Tx) error {
		c, e := loadCredential(tx, credential.ID)
		if e != nil {
			return e
		}
		c.Revoked = true
		return putJSON(tx, "api-tokens-v1", c.ID, diskToken(c))
	}); e != nil {
		t.Fatal(e)
	}
	if _, e = f.jobData(j); !errors.Is(e, os.ErrPermission) {
		t.Fatal("revoked credential still authorized background job", e)
	}
	if !f.m.processOne() {
		t.Fatal("received upload not attempted")
	}
	info, e := f.m.Info(upload.ID, d)
	if e != nil || info.Status != "failed" {
		t.Fatal(info, e)
	}
	if _, e = os.Stat(filepath.Join(root, "allowed", "new.txt")); !os.IsNotExist(e) {
		t.Fatal("revoked upload was published", e)
	}
}

func TestProductRecycledFolderCannotLaunderInfectedContents(t *testing.T) {
	f, d, root, _ := productFixture(t)
	if e := os.Mkdir(filepath.Join(root, "folder"), 0700); e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "folder/blocked.txt", "infected fixture")
	v, e := files.Version(d.user.Fs, "/folder/blocked.txt")
	if e != nil {
		t.Fatal(e)
	}
	if e = f.saveSecurity(FileSecurity{Owner: d.user.ID, Scope: scopeOf(d), Path: "/folder/blocked.txt", Version: v, Scan: ScanResult{Status: "infected"}, Policy: scanPolicy(d)}); e != nil {
		t.Fatal(e)
	}
	retained, e := f.retain(context.Background(), d, "/folder", "trash", ScanResult{})
	if e != nil {
		t.Fatal(e)
	}
	if !retained.RequireScan {
		t.Fatal("folder lost infected descendant policy")
	}
	if _, e = f.restoreRetained(context.Background(), d, retained, "/different-folder", ""); e == nil {
		t.Fatal("restored infected descendant without a scanner")
	}
	if _, e = os.Stat(filepath.Join(root, "different-folder")); !os.IsNotExist(e) {
		t.Fatal("unsafe tree published", e)
	}
}

func TestProductTokenReplacementUsesOwnerAccountingWithoutBroadeningIO(t *testing.T) {
	f, d, root, _ := productFixture(t)
	if e := os.Mkdir(filepath.Join(root, "allowed"), 0700); e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "allowed/existing.txt", "original")
	fixtureFile(t, root, "outside.txt", "outside")
	credential, _, e := f.newCredential(d, apiCredential{Name: "replace", Path: "/allowed", Scopes: []string{"read", "upload", "write", "jobs"}})
	if e != nil {
		t.Fatal(e)
	}
	scoped := *d
	scoped.user = userCopy(d.user)
	if e = bindStoredCredential(&scoped, f.m.journal, credential.ID); e != nil {
		t.Fatal(e)
	}
	f.attach(&scoped)
	if _, e = files.AtomicWrite(scoped.user.Fs, "/allowed/existing.txt", strings.NewReader("replacement"), 0600, 0700); e != nil {
		t.Fatal(e)
	}
	versions, e := files.ListVersions(scoped.user.Fs, "/allowed/existing.txt")
	if e != nil || len(versions) != 1 {
		t.Fatal(versions, e)
	}
	if _, e = scoped.user.Fs.Open("/outside.txt"); !errors.Is(e, os.ErrPermission) {
		t.Fatal("accounting broadened token IO", e)
	}
}

func TestProductFallbackUploadsKeepBothAndEditorVersionGuard(t *testing.T) {
	_, d, root, _ := productFixture(t)
	fixtureFile(t, root, "file.txt", "original")
	w := productCall(t, resourcePostHandler(nil), d, "POST", "/file.txt?conflict=keep-both", []byte("second"), nil, nil, false)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	original, _ := os.ReadFile(filepath.Join(root, "file.txt"))
	second, _ := os.ReadFile(filepath.Join(root, "file (1).txt"))
	if string(original) != "original" || string(second) != "second" {
		t.Fatal(string(original), string(second))
	}
	expected, _ := files.Version(d.user.Fs, "/file.txt")
	fixtureFile(t, root, "file.txt", "changed after comparison")
	encoded, _ := json.Marshal(expected)
	w = productCall(t, resourcePutHandler, d, "PUT", "/file.txt", []byte("do not publish"), nil, map[string]string{"X-Expected-Version": base64.StdEncoding.EncodeToString(encoded)}, false)
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
	current, _ := os.ReadFile(filepath.Join(root, "file.txt"))
	if string(current) != "changed after comparison" {
		t.Fatal(string(current))
	}
}

func TestProductInfectedContentsStayBlockedAcrossAliasesRenameAndModeChanges(t *testing.T) {
	f, d, root, _ := productFixture(t)
	fixtureFile(t, root, "blocked.txt", "infected fixture")
	version, e := files.Version(d.user.Fs, "/blocked.txt")
	if e != nil {
		t.Fatal(e)
	}
	if e = f.saveSecurity(FileSecurity{Owner: d.user.ID, Scope: scopeOf(d), Path: "/blocked.txt", Version: version, Scan: ScanResult{Status: "infected"}, Policy: scanPolicy(d)}); e != nil {
		t.Fatal(e)
	}
	if e = os.Link(filepath.Join(root, "blocked.txt"), filepath.Join(root, "hardlink.txt")); e != nil {
		t.Fatal(e)
	}
	if e = os.Symlink("blocked.txt", filepath.Join(root, "alias.txt")); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{"/blocked.txt", "/hardlink.txt", "/alias.txt"} {
		if _, e = d.user.Fs.Open(p); !errors.Is(e, os.ErrPermission) {
			t.Fatal("infected alias readable", p, e)
		}
	}
	if _, e = files.AtomicWrite(d.user.Fs, "/blocked.txt", strings.NewReader("clean replacement"), 0600, 0700); !errors.Is(e, os.ErrPermission) {
		t.Fatal("replacement retained infected contents as history", e)
	}
	if e = d.user.Fs.Rename("/blocked.txt", "/renamed.txt"); e != nil {
		t.Fatal(e)
	}
	if e = d.user.Fs.Chmod("/renamed.txt", 0644); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{"/renamed.txt", "/hardlink.txt"} {
		if _, e = d.user.Fs.Open(p); !errors.Is(e, os.ErrPermission) {
			t.Fatal("rename/mode laundered infection", p, e)
		}
	}
	current, _ := files.Version(d.user.Fs, "/renamed.txt")
	if e = f.saveSecurity(FileSecurity{Owner: d.user.ID, Scope: scopeOf(d), Path: "/renamed.txt", Version: current, Scan: ScanResult{Status: "clean"}, Policy: scanPolicy(d)}); e != nil {
		t.Fatal(e)
	}
	fd, e := d.user.Fs.Open("/hardlink.txt")
	if e != nil {
		t.Fatal("fresh clean scan did not clear alias block", e)
	}
	fd.Close()
}
