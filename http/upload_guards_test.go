package fbhttp

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/rules"
)

func TestTusVersionAndHeaderContract(t *testing.T) {
	m, d, root, _ := uploadFixture(t)
	d.server.Root = root
	handler, err := NewHandler(nil, nil, m, d.store, d.server, fstest.MapFS{"index.html": {Data: []byte("fallback")}})
	if err != nil {
		t.Fatal(err)
	}
	token := signToken(t, d.user.Perm, []byte("key"))
	call := func(method, path string, headers http.Header) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		for k, values := range headers {
			for _, v := range values {
				req.Header.Add(k, v)
			}
		}
		req.Header.Set("X-Auth", token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	for _, path := range []string{"/api/tus/x", "/api/uploads/x", "/api/requests/public/x/uploads", "/api/requests/public/x/uploads/y"} {
		w := call("OPTIONS", path, nil)
		if w.Code != 204 || w.Header().Get("Tus-Version") != "1.0.0" || !strings.Contains(w.Header().Get("Tus-Extension"), "termination") {
			t.Fatalf("OPTIONS %s returned %d %v", path, w.Code, w.Header())
		}
	}
	for _, headers := range []http.Header{
		{"Upload-Length": {"+1"}},
		{"Upload-Length": {"-0"}},
		{"Upload-Length": {"1", "2"}},
		{"Upload-Length": {"1"}, "Upload-Metadata": {"filename QQ==", "filename Qg=="}},
		{"Upload-Length": {"1"}, "Upload-Metadata": {"sha256 QQ=="}},
	} {
		w := call("POST", "/api/tus/new/test", headers)
		if w.Code != 400 {
			t.Fatal(w.Code, headers)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "new")); !os.IsNotExist(err) {
		t.Fatal("invalid headers created a directory", err)
	}
	w := call("POST", "/api/tus/x", http.Header{"Upload-Length": {"5"}, "Tus-Resumable": {"1.0.0"}})
	if w.Code != 201 || w.Header().Get("Upload-Expires") == "" || w.Header().Get("Upload-Offset") != "0" {
		t.Fatal(w.Code, w.Header())
	}
	url := w.Header().Get("Location")
	for _, method := range []string{"HEAD", "PATCH", "DELETE"} {
		for _, versions := range [][]string{{"0.9.9"}, {"1.0.0", "1.0.0"}} {
			w := call(method, url, http.Header{"Tus-Resumable": versions})
			if w.Code != 412 || w.Header().Get("Tus-Version") != "1.0.0" {
				t.Fatal(method, w.Code, w.Header())
			}
		}
	}
	w = call("PATCH", url, http.Header{"Upload-Offset": {"0", "1"}, "Content-Type": {"application/offset+octet-stream"}})
	if w.Code != 400 {
		t.Fatal("ambiguous offset accepted", w.Code)
	}
	w = call("HEAD", url, nil)
	if w.Code != 200 || w.Header().Get("Upload-State") != "uploading" || w.Header().Get("Upload-Offset") != "0" {
		t.Fatal(w.Code, w.Header())
	}
}

func TestUploadCredentialIsolationAndGeneratedNamePolicy(t *testing.T) {
	f, d, root, _ := productFixture(t)
	m := f.m
	fixtureFile(t, root, "old.txt", "old")
	d.user.Rules = []rules.Rule{{Path: "/old (1).txt"}}
	if _, err := m.Create(d, "/old.txt", 3, false, "", "", UploadOptions{KeepBoth: true}); !os.IsPermission(err) {
		t.Fatal("generated name evaded path rules", err)
	}
	d.idempotency = "shared-client-key"
	browser := startUpload(t, m, d, "/browser", 1, false)
	token := *d
	restrictCredential(&token, &apiCredential{ID: "first", Path: "/", Scopes: []string{"upload", "share"}})
	if _, _, err := f.newRequest(&token, FileRequest{Title: "send", Destination: "/", MaxBytes: 1, MaxFiles: 1}); !os.IsPermission(err) {
		t.Fatal("token created an independent capability", err)
	}
	checkHidden := func(i UploadInfo) {
		t.Helper()
		if _, err := m.Info(i.ID, &token); !os.IsNotExist(err) {
			t.Fatal("other session disclosed", err)
		}
		if _, err := m.Patch(i.ID, &token, 0, strings.NewReader("a"), 1); !os.IsNotExist(err) {
			t.Fatal("other session modified", err)
		}
		if err := m.Cancel(i.ID, &token); !os.IsNotExist(err) {
			t.Fatal("other session cancelled", err)
		}
		if got := m.List(&token); len(got) != 0 {
			t.Fatal("other sessions listed", got)
		}
	}
	checkHidden(browser)
	i := startUpload(t, m, &token, "/token", 1, false)
	if i.ID == browser.ID {
		t.Fatal("different credentials shared an idempotency key")
	}
	if again := startUpload(t, m, &token, "/token", 1, false); again.ID != i.ID {
		t.Fatal("credential retry lost original ID")
	}
	token.apiCredential.ID = "second"
	checkHidden(i)
	if err := m.Cancel(i.ID, d); err != nil {
		t.Fatal("owner unable to cancel token upload", err)
	}
	expectContent(t, root, "old.txt", "old")
}

type stalledUploadBody struct{ started, release chan struct{} }

func (b *stalledUploadBody) Read(_ []byte) (int, error) {
	close(b.started)
	<-b.release
	return 0, io.ErrUnexpectedEOF
}

func TestUploadSlowStreamDoesNotBlockAdmissionOrListing(t *testing.T) {
	m, d, _, _ := uploadFixture(t)
	d.settings.Tus.ConcurrentUploads = 1
	d.idempotency = "one"
	first := startUpload(t, m, d, "/one", 2, false)
	body := &stalledUploadBody{make(chan struct{}), make(chan struct{})}
	done := make(chan error, 1)
	go func() { _, err := m.Patch(first.ID, d, 0, body, 2); done <- err }()
	defer func() {
		if body.release != nil {
			close(body.release)
		}
	}()
	select {
	case <-body.started:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("PATCH did not begin reading")
	}
	other := *d
	other.idempotency = "two"
	admitted := make(chan error, 1)
	go func() {
		second, err := m.Create(&other, "/two", 1, false, "", "")
		if err == nil && len(m.List(&other)) != 2 {
			err = errors.New("list missing active streams")
		}
		if err == nil {
			_, busy := m.Patch(second.ID, &other, 0, strings.NewReader("x"), 1)
			if !errors.Is(busy, ErrUploadBusy) || uploadStatus(busy) != 429 {
				err = errors.New("excess simultaneous stream was accepted")
			}
		}
		admitted <- err
	}()
	select {
	case err := <-admitted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unrelated operation waited on network body")
	}
	close(body.release)
	err := <-done
	body.release = nil
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if i := patchUpload(t, m, d, first, 0, "ok"); i.Status != "received" {
		t.Fatal(i)
	}
}

func TestUploadCapacityPreflightAndRecoveryShortStage(t *testing.T) {
	m, d, root, journal := uploadFixture(t)
	d.settings.Tus.ReserveBytes = ^uint64(0)
	if _, err := m.Create(d, "/nested/large", 1, false, "", ""); !errors.Is(err, ErrUploadStorage) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "nested")); !os.IsNotExist(err) {
		t.Fatal("capacity failure modified the tree", err)
	}
	d.settings.Tus.ReserveBytes = 0
	fixtureFile(t, root, "old", "good")
	i := startUpload(t, m, d, "/old", 10, true)
	patchUpload(t, m, d, i, 0, "part")
	entry, _ := m.entry(i.ID)
	stage := entry.record.Stage
	m.Close()
	if err := os.Truncate(filepath.Join(root, stage), 2); err != nil {
		t.Fatal(err)
	}
	next, err := NewUploadManager(journal, d.store, d.server, false)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	info, err := next.Info(i.ID, d)
	if err != nil || info.Status != "failed" || info.CanRetry || files.WriteReserved(d.user.Fs, "/old") {
		t.Fatal(info, err)
	}
	if err = next.Cancel(i.ID, d); err != nil {
		t.Fatal(err)
	}
	expectContent(t, root, "old", "good")
}

func TestInboxAdmissionRotationAndExpiry(t *testing.T) {
	f, d, root, _ := productFixture(t)
	if err := os.Mkdir(filepath.Join(root, "in"), 0700); err != nil {
		t.Fatal(err)
	}
	v, capability, err := f.newRequest(d, FileRequest{Title: "send", Destination: "/in", MaxBytes: 4, MaxFiles: 1, Expires: time.Now().UTC().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"cap": capability}
	post := func(name, n string) *httptest.ResponseRecorder {
		return productCall(t, publicRequestUpload, d, "POST", "/uploads", nil, vars, map[string]string{"Upload-Length": n, "Upload-Metadata": "filename " + base64.StdEncoding.EncodeToString([]byte(name))}, true)
	}
	w := productCall(t, publicRequestInfo, d, "GET", "/inbox", nil, vars, nil, true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"allowedExtensions":[]`) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code, w.Body.String())
	}
	if w = post("rej/x", "5"); w.Code != 507 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, err = os.Stat(filepath.Join(root, "in", "rej")); !os.IsNotExist(err) {
		t.Fatal("request quota failure modified tree", err)
	}
	for _, name := range []string{"a/" + files.StagingDirectory + "/file", "../file", string([]byte{0xff})} {
		if w = post(name, "1"); w.Code != 400 {
			t.Fatal("malformed filename accepted", w.Code)
		}
	}
	w = post("x", "4")
	if w.Code != 201 || w.Header().Get("Upload-Expires") != v.Expires.UTC().Format(http.TimeFormat) {
		t.Fatal(w.Code, w.Header())
	}
	session := filepath.Base(w.Header().Get("Location"))
	id, _, _ := strings.Cut(session, ".")
	old, _ := f.m.entry(id)
	stage := old.record.Stage
	vars["upload"] = session
	w = productCall(t, publicRequestUpload, d, "PATCH", "/uploads", []byte("ab"), vars, map[string]string{"Content-Type": "application/offset+octet-stream", "Upload-Offset": "0"}, true)
	if w.Code != 204 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = productCall(t, requestsHandler, d, "POST", "/api/requests/"+v.ID, nil, map[string]string{"id": v.ID}, nil, false)
	var rotated struct {
		Request FileRequest
		Link    string
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rotated) != nil || rotated.Request.ReservedFiles != 0 || rotated.Request.ReservedBytes != 0 || rotated.Request.Generation != 2 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, err = os.Stat(filepath.Join(root, stage)); !os.IsNotExist(err) || files.WriteReserved(d.user.Fs, "/in/x") {
		t.Fatal("revocation retained stage or lease", err)
	}
	if _, err = f.m.Create(d, "/in/old-generation/new", 1, false, "", "", UploadOptions{RequestID: v.ID, RequestGeneration: 1, KeepBoth: true}); !os.IsPermission(err) {
		t.Fatal("old generation admitted", err)
	}
	if _, err = os.Stat(filepath.Join(root, "in", "old-generation")); !os.IsNotExist(err) {
		t.Fatal("old generation created directories", err)
	}
	vars = map[string]string{"cap": filepath.Base(rotated.Link)}
	if w = post("x", "4"); w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = productCall(t, requestsHandler, d, "DELETE", "/api/requests/"+v.ID, nil, map[string]string{"id": v.ID}, nil, false)
	if w.Code != 200 || len(f.m.List(d)) != 0 || files.WriteReserved(d.user.Fs, "/in/x") {
		t.Fatal("revocation retained active transfer", w.Code, w.Body.String())
	}
}

func TestInboxWorkerRechecksPermissionsAndBoundary(t *testing.T) {
	f, d, root, journal := productFixture(t)
	if err := os.Mkdir(filepath.Join(root, "in"), 0700); err != nil {
		t.Fatal(err)
	}
	_, capability, err := f.newRequest(d, FileRequest{Title: "send", Destination: "/in", MaxBytes: 1, MaxFiles: 1})
	if err != nil {
		t.Fatal(err)
	}
	w := productCall(t, publicRequestUpload, d, "POST", "/uploads?filename=empty", nil, map[string]string{"cap": capability}, map[string]string{"Upload-Length": "0"}, true)
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	f = restartFeatures(t, f, d, journal)
	entry := f.m.snapshot()[0]
	worker, err := f.m.dataFor(entry.record)
	if err != nil || worker.user.Perm.Share || worker.user.Perm.Download || worker.user.Perm.Admin || worker.CheckRules("/outside") {
		t.Fatal("worker lacks inbox boundary", err)
	}
	if _, err = worker.user.Fs.Stat("/"); !os.IsPermission(err) {
		t.Fatal("worker filesystem boundary missing", err)
	}
	d.user.Perm.Share = false
	if err = d.store.Users.Save(d.user); err != nil {
		t.Fatal(err)
	}
	if !f.m.processOne() || entry.record.Status != "failed" {
		t.Fatal("worker ignored revoked share permission", entry.record.Status)
	}
	if _, err = os.Stat(filepath.Join(root, "in", "empty")); !os.IsNotExist(err) {
		t.Fatal("unauthorized publication", err)
	}
}
