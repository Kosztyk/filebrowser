package fbhttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

func TestScannerRequiresFinalTypedVerdict(t *testing.T) {
	for _, raw := range []string{
		`{"status":"ok"}`,
		`{"status":"clean","infected":"false"}`,
		`{"infected":false,"status":"skipped"}`,
		`{"infected":false,"skipped":true}`,
		`{"infected":false,"scanned":false}`,
		`{"infected":false,"success":"no"}`,
		`{"infected":false,"results":null}`,
		`{"infected":true,"infected":false}`,
		`{"infected":true,"INFECTED":false}`,
		`{"infected":false,"data":[{"infected":false},{"status":"pending"}]}`,
		`{"clean":false,"infected":false}`,
	} {
		if evaluateClamAVResponse("sample", []byte(raw)) == nil {
			t.Errorf("accepted inconclusive response %s", raw)
		}
	}
	for _, status := range []int{202, 206, 307, 400, 503} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"infected":false}`)
		}))
		err := probeClamAV(context.Background(), settings.ClamAV{URL: s.URL}, nil)
		s.Close()
		if err == nil {
			t.Errorf("accepted HTTP %d as clean", status)
		}
	}
}

func TestIntegrationTransportGuards(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Add(1)
		_, _ = io.WriteString(w, `{"infected":false}`)
	}))
	defer target.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer s.Close()
	if err := probeClamAV(context.Background(), settings.ClamAV{URL: s.URL}, nil); err == nil {
		t.Fatal("scanner followed redirect")
	}
	if _, err := createErugoReverseShare(context.Background(), settings.Erugo{URL: s.URL, APIKey: "fixture"}, erugoReverseShareRequest{}); err == nil {
		t.Fatal("reverse invitation followed redirect")
	}
	if _, err := fetchCollaboraDiscovery(context.Background(), s.URL); err == nil {
		t.Fatal("office discovery followed redirect")
	}
	if err := probeConvertX(context.Background(), settings.ConvertX{URL: s.URL}, nil); err == nil {
		t.Fatal("conversion followed redirect")
	}
	if followed.Load() != 0 {
		t.Fatal("an integration followed a cross-origin redirect")
	}
	old := httptest.NewRequest(http.MethodGet, "https://service.test/old", nil)
	next := httptest.NewRequest(http.MethodGet, "https://service.test:443/new", nil)
	if err := integrationRedirect(next, []*http.Request{old}); err != nil {
		t.Fatal("safe read redirect rejected", err)
	}
	old.Method, next.Method = http.MethodPost, http.MethodPost
	if integrationRedirect(next, []*http.Request{old}) == nil {
		t.Fatal("mutation replay allowed")
	}
}

func TestErugoMaskedDefaultsAndEndpointChange(t *testing.T) {
	saved := settings.Erugo{URL: "https://service.test", APIKey: "saved-private"}
	cfg := settings.Erugo{URL: saved.URL + "/", APIKey: savedSecret, ShareEndpoint: defaultErugoShareEndpoint, ReverseShareEndpoint: defaultErugoReverseShareEndpoint}
	if err := restoreSavedErugoKey(&cfg, saved); err != nil || cfg.APIKey != saved.APIKey {
		t.Fatal("unchanged effective defaults", err)
	}
	cfg.APIKey = savedSecret
	cfg.ShareEndpoint = "/changed"
	if restoreSavedErugoKey(&cfg, saved) == nil {
		t.Fatal("sentinel reused on changed endpoint")
	}
}

func TestWOPILaunchUsesTrustedViewAndChecksSession(t *testing.T) {
	f, d, root, _ := featureFixture(t)
	fixtureFile(t, root, "book.docx", "document")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<wopi-discovery><net-zone><app><action ext="docx" name="edit" urlsrc="https://other.invalid/app"/><action ext="docx" name="view" urlsrc="/office/view?lang=en&amp;permission=edit&amp;WOPISrc=old&amp;access_token=old"/></app></net-zone></wopi-discovery>`)
	}))
	defer s.Close()
	d.settings.Collabora = settings.Collabora{URL: s.URL, PublicURL: "https://files.test", Enabled: true, Configured: true}
	if err := d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	w := productCall(t, collaboraOpenHandler, d, "GET", "/collabora/open?path=/book.docx", nil, nil, nil, false)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code, w.Body.String())
	}
	var opened collaboraOpenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &opened); err != nil {
		t.Fatal(err)
	}
	editor, err := url.Parse(opened.URL)
	if err != nil || !sameURLOrigin(opened.URL, s.URL) || opened.CanWrite || editor.Query().Get("permission") != "view" || editor.Query().Get("lang") != "en" || len(editor.Query()["access_token"]) != 1 || !strings.HasPrefix(editor.Query().Get("WOPISrc"), "https://files.test/") {
		t.Fatal("untrusted or incorrect editor action")
	}
	request := mux.SetURLVars(httptest.NewRequest("GET", "/wopi/files/"+opened.FileID+"?access_token="+url.QueryEscape(editor.Query().Get("access_token")), nil), map[string]string{"id": opened.FileID})
	callback := *d
	ctx, status, err := loadWOPIFile(request, &callback)
	if status != 0 || err != nil || ctx.Claims.CanWrite || ctx.Claims.Session == "" {
		t.Fatal("view launch", status, err)
	}
	if err = f.m.journal.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("sessions-v1")).Delete([]byte(ctx.Claims.Session)) }); err != nil {
		t.Fatal(err)
	}
	if _, code, _ := loadWOPIFile(request, &callback); code != http.StatusUnauthorized {
		t.Fatal("revoked session still active", code)
	}
}

func TestWOPIAccountChangeInvalidatesToken(t *testing.T) {
	_, d, root, _ := featureFixture(t)
	fixtureFile(t, root, "book.docx", "document")
	d.settings.Collabora = settings.Collabora{URL: "https://office.test", PublicURL: "https://files.test", Enabled: true, Configured: true}
	id := wopiFileID(d.user.ID, "/book.docx")
	token, _, err := createWOPIToken(d, d.user.ID, "/book.docx", id, true, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	r := mux.SetURLVars(httptest.NewRequest("GET", "/wopi/files/"+id+"?access_token="+url.QueryEscape(token), nil), map[string]string{"id": id})
	if _, code, err := loadWOPIFile(r, d); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	d.user.Password = "changed"
	if err = d.store.Users.Save(d.user); err != nil {
		t.Fatal(err)
	}
	if _, code, _ := loadWOPIFile(r, d); code != http.StatusUnauthorized {
		t.Fatal("expired account binding accepted", code)
	}
}

func TestOfficeSaveRequiresFinalScan(t *testing.T) {
	f, d, root, _ := featureFixture(t)
	fixtureFile(t, root, "book.docx", "original")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"infected":false}`)
	}))
	defer s.Close()
	d.settings.ClamAV = settings.ClamAV{Enabled: true, URL: s.URL}
	if err := d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	before, _ := files.Version(d.user.Fs, "/book.docx")
	if err := f.persistOfficeLock(d, "/book.docx", files.Lease{Value: "office", Expires: time.Now().Add(time.Hour), Before: before}); err != nil {
		t.Fatal(err)
	}
	defer files.ClearLease(d.user.Fs, "/book.docx")
	info, _ := d.user.Fs.Stat("/book.docx")
	r := httptest.NewRequest("POST", "/wopi", strings.NewReader("replacement"))
	r.Header.Set("X-WOPI-Lock", "office")
	status, e := wopiPutFile(httptest.NewRecorder(), r, d, &wopiFileContext{Claims: wopiTokenClaims{Path: "/book.docx", CanWrite: true}, Info: info})
	if status == 0 || e == nil {
		t.Fatal("inconclusive scan published")
	}
	expectContent(t, root, "book.docx", "original")
}

func TestJobCancelledBeforeDispatchAndUnknownSubmission(t *testing.T) {
	f, d, _, _ := featureFixture(t)
	j, err := f.submit(d, "erugo", erugoWork{Path: "/document"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.change(j.ID, func(j *Job) error { j.State = "cancelled"; return nil }); err != nil {
		t.Fatal(err)
	}
	f.execute(j)
	j, err = f.get(j.ID)
	if err != nil || j.State != "cancelled" {
		t.Fatal(j.State, err)
	}
	for _, state := range []string{"succeeded", "cancelled", "needs_review", "closed"} {
		record := Job{State: state, Phase: "submitting"}
		recoverInterruptedJob(&record)
		if record.State != state {
			t.Error("terminal state reset", state)
		}
	}
	j, err = f.submit(d, "convert", convertXConvertPlan{Source: "/document", Destination: "/out"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.change(j.ID, func(j *Job) error { j.State, j.Phase = "running", "submitting"; return nil }); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"id": j.ID}
	w := productCall(t, jobControlHandler, d, "POST", "/jobs/"+j.ID+"?action=cancel", nil, vars, nil, false)
	j, _ = f.get(j.ID)
	if w.Code != 200 || j.State != "needs_review" {
		t.Fatal(w.Code, j.State)
	}
	w = productCall(t, jobControlHandler, d, "POST", "/jobs/"+j.ID+"?action=cancel", nil, vars, nil, false)
	if w.Code != 409 {
		t.Fatal("second cancellation lost review state", w.Code)
	}
}

func TestJobEndpointChangeRejectsPendingTransfer(t *testing.T) {
	f, d, _, _ := featureFixture(t)
	d.settings.Erugo.URL = "https://first.test"
	j, err := f.submit(d, "erugo", erugoWork{Path: "/document"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.settings.Erugo.URL = "https://second.test"
	if err = d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	got, err := f.get(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.jobData(got); !errors.Is(err, os.ErrPermission) {
		t.Fatal("pending transfer accepted changed integration", err)
	}
}

func TestConvertSyncUsesDurableWorker(t *testing.T) {
	f, d, root, _ := featureFixture(t)
	fixtureFile(t, root, "a.txt", "input")
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/convert":
			calls.Add(1)
			if r.Header.Get("Idempotency-Key") == "" {
				t.Error("missing operation key")
			}
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, `{"success":true,"jobId":"upstream","expectedOutput":"a.pdf"}`)
		case "/api/jobs/upstream":
			_, _ = io.WriteString(w, `{"success":true,"status":"completed","files":[{"status":"done","output":"a.pdf","downloadUrl":"/result"}]}`)
		case "/result":
			_, _ = io.WriteString(w, "converted")
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	d.settings.ConvertX.Enabled, d.settings.ConvertX.URL = true, s.URL
	if err := d.store.Settings.Save(d.settings); err != nil {
		t.Fatal(err)
	}
	f.m.workers.Add(1)
	go func() { defer f.m.workers.Done(); f.worker() }()
	w := productCall(t, convertXConvertHandler, d, "POST", "/convertx?sync=true", []byte(`{"path":"/a.txt","convertTo":"pdf"}`), nil, nil, false)
	if w.Code != 200 || calls.Load() != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
	j, err := f.get(w.Header().Get("X-Filebrowser-Job-ID"))
	if err != nil || j.State != "succeeded" || j.Upstream == nil || j.Upstream.JobID != "upstream" {
		t.Fatal(j.State, err)
	}
	expectContent(t, root, "a.pdf", "converted")
}

func TestConvertRejectsPartialOutput(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "incomplete")
	}))
	defer s.Close()
	if body, err := downloadConvertXOutput(context.Background(), s.Client(), "", s.URL, "/result"); err == nil {
		body.Close()
		t.Fatal("partial output accepted")
	}
}
