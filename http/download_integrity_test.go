package fbhttp

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/mholt/archives"
)

func TestProtectedShareRequiresNonemptyCredential(t *testing.T) {
	for _, encoded := range []string{"", "%", "wrong"} {
		r := httptest.NewRequest(http.MethodGet, "/?token=", nil)
		r.Header.Set("X-SHARE-PASSWORD", encoded)
		status, _ := authenticateShareRequest(r, &share.Link{PasswordHash: "unusable"})
		if status != http.StatusUnauthorized {
			t.Fatalf("missing or invalid credentials returned %d", status)
		}
	}
}

func TestRawLargeSparseResumeAndReplacement(t *testing.T) {
	_, d, root, _ := featureFixture(t)
	const offset = int64(4<<30) + 32
	name := filepath.Join(root, "large")
	fd, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fd.WriteAt([]byte("abcd"), offset); err != nil {
		t.Fatal(err)
	}
	if err = fd.Close(); err != nil {
		t.Fatal(err)
	}
	file := &files.FileInfo{Path: "/large", Name: "large", Fs: d.user.Fs, ModTime: time.Unix(1, 0)}
	request := func(method, interval, validator string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/large", nil)
		if interval != "" {
			r.Header.Set("Range", interval)
		}
		if validator != "" {
			r.Header.Set("If-Range", validator)
		}
		if _, err := rawFileHandler(w, r, file); err != nil {
			t.Fatal(err)
		}
		return w
	}
	head := request("HEAD", "", "")
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	etag := head.Header().Get("ETag")
	if head.Code != 200 || head.Body.Len() != 0 || etag == "" || head.Header().Get("Content-Length") != "4294967332" || head.Header().Get("Last-Modified") != info.ModTime().UTC().Format(http.TimeFormat) {
		t.Fatal(head.Code, head.Header())
	}
	// A mismatched If-Range can cause a full response. Use a HEAD request
	// with the validator first to avoid ever materializing the sparse file.
	if resumed := request("HEAD", "bytes=4294967328-", etag); resumed.Code != 206 {
		t.Fatal(resumed.Code)
	}
	if part := request("GET", "bytes=4294967328-", ""); part.Code != 206 || part.Body.String() != "abcd" || part.Header().Get("Content-Range") != "bytes 4294967328-4294967331/4294967332" {
		t.Fatal(part.Code, part.Header())
	}
	if bad := request("GET", "bytes=4294967332-", ""); bad.Code != 416 {
		t.Fatal(bad.Code)
	}
	fixtureFile(t, root, "replacement", "fresh")
	if err = os.Rename(filepath.Join(root, "replacement"), name); err != nil {
		t.Fatal(err)
	}
	if fresh := request("GET", "bytes=1-", etag); fresh.Code != 200 || fresh.Body.String() != "fresh" || fresh.Header().Get("ETag") == etag {
		t.Fatal(fresh.Code, fresh.Header())
	}
}

func TestArchiveSelectionBoundedTogether(t *testing.T) {
	_, d, root, _ := featureFixture(t)
	fixtureFile(t, root, "a", "abc")
	fixtureFile(t, root, "b", "def")
	d.settings.Work.ArchiveBytes = 5
	request := func(query string) (*httptest.ResponseRecorder, error) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/?files="+query, nil)
		_, e := rawDirHandler(w, r, d, &files.FileInfo{Fs: d.user.Fs, Path: "/", Name: "folder"})
		return w, e
	}
	if w, e := request("a,b"); e == nil || w.Body.Len() != 0 {
		t.Fatal("aggregate byte budget not enforced before streaming", e)
	}
	if w, e := request("a,missing"); e == nil || w.Body.Len() != 0 {
		t.Fatal("missing source silently skipped", e)
	}
	for _, q := range []string{"a", "a,a"} {
		w, e := request(q)
		if e != nil {
			t.Fatal(e)
		}
		z, e := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
		if e != nil || len(z.File) != 1 || z.File[0].Name != "a" {
			t.Fatalf("expected a single a from %q: %v", q, e)
		}
	}
}

func TestArchiveSourceReplacementAndGrowth(t *testing.T) {
	_, d, root, _ := featureFixture(t)
	fixtureFile(t, root, "a", "abc")
	info, e := os.Stat(filepath.Join(root, "a"))
	if e != nil {
		t.Fatal(e)
	}
	d.settings.Work.ArchiveBytes = 3
	manifest, e := collectArchiveFiles(context.Background(), d, []string{"/a"}, "/")
	if e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "b", "def")
	b := filepath.Join(root, "b")
	if e = os.Chtimes(b, info.ModTime(), info.ModTime()); e != nil {
		t.Fatal(e)
	}
	if e = os.Rename(b, filepath.Join(root, "a")); e != nil {
		t.Fatal(e)
	}
	if _, e := manifest[0].Open(); !errors.Is(e, files.ErrWriteConflict) {
		t.Fatal("replacement accepted", e)
	}
	manifest, e = collectArchiveFiles(context.Background(), d, []string{"/a"}, "/")
	if e != nil {
		t.Fatal(e)
	}
	reader, e := manifest[0].Open()
	if e != nil {
		t.Fatal(e)
	}
	defer reader.Close()
	fixtureFile(t, root, "a", "longer")
	n, e := io.CopyN(io.Discard, reader, 3)
	if !errors.Is(e, files.ErrWriteConflict) || n > 3 {
		t.Fatal(n, e)
	}
}

func TestPreparedArtifactLateWriteFailure(t *testing.T) {
	f, d, root, _ := featureFixture(t)
	fixtureFile(t, root, "a", "contents")
	work := downloadWork{Items: []string{"/a"}, Name: "x.zip"}
	j, e := f.submit(d, "download", work, nil)
	if e != nil {
		t.Fatal(e)
	}
	d.settings.Work.ArtifactBytes = 10
	if _, e = f.buildArtifact(context.Background(), &j, d, work); e == nil || !strings.Contains(e.Error(), "size limit") {
		t.Fatalf("final buffered write error lost: %v", e)
	}
	for _, suffix := range []string{"", ".part", ".json"} {
		if _, e = os.Lstat(f.artifactPath(j.ID) + suffix); !os.IsNotExist(e) {
			t.Fatalf("failed artifact left %q: %v", suffix, e)
		}
	}
}

func TestPreparedArtifactMemberPolicyAndIntegrity(t *testing.T) {
	f, d, root, _ := productFixture(t)
	if e := os.Mkdir(filepath.Join(root, "dir"), 0700); e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "dir/a", "contents")
	work := downloadWork{Items: []string{"/dir"}, Name: "x.zip"}
	j, e := f.submit(d, "download", work, nil)
	if e != nil {
		t.Fatal(e)
	}
	j = runJob(t, f, j)
	if j.State != "succeeded" {
		t.Fatal(j.Message)
	}
	var a artifact
	if e = json.Unmarshal(j.Result, &a); e != nil {
		t.Fatal(e)
	}
	get := func() *httptest.ResponseRecorder {
		return productCall(t, downloadArtifactHandler, d, "GET", "/downloads/"+j.ID, nil, map[string]string{"id": j.ID}, nil, false)
	}
	w := get()
	sum := sha256.Sum256(w.Body.Bytes())
	if w.Code != 200 || a.SHA256 != hex.EncodeToString(sum[:]) || a.Sources == "" || a.Revision == "" {
		t.Fatal(w.Code, a)
	}
	d.user.Rules = []rules.Rule{{Path: "/dir/a", Allow: false}}
	if err := d.store.Users.Save(d.user); err != nil {
		t.Fatal(err)
	}
	if w = get(); w.Code != 403 {
		t.Fatal("denied member after rule change", w.Code)
	}
	d.user.Rules = nil
	if err := d.store.Users.Save(d.user); err != nil {
		t.Fatal(err)
	}
	v, e := files.Version(d.user.Fs, "/dir/a")
	if e != nil {
		t.Fatal(e)
	}
	record := FileSecurity{Owner: d.user.ID, Scope: scopeOf(d), Path: "/dir/a", Version: v, Scan: ScanResult{Status: "infected"}, Policy: scanPolicy(d), Current: true}
	if e = f.saveSecurity(record); e != nil {
		t.Fatal(e)
	}
	if w = get(); w.Code != 403 {
		t.Fatal("blocked file in prepared artifact", w.Code)
	}
	if _, e = f.buildArtifact(context.Background(), &j, d, work); !errors.Is(e, os.ErrPermission) {
		t.Fatal("retry bypassed block", e)
	}
	record.Scan.Status = "clean"
	if e = f.saveSecurity(record); e != nil {
		t.Fatal(e)
	}
	fixtureFile(t, root, "dir/b", "replaced")
	if e = os.Rename(filepath.Join(root, "dir/b"), filepath.Join(root, "dir/a")); e != nil {
		t.Fatal(e)
	}
	if w = get(); w.Code != 409 {
		t.Fatal("changed member", w.Code)
	}
	if e = os.Remove(filepath.Join(root, "dir/a")); e != nil {
		t.Fatal(e)
	}
	if w = get(); w.Code != 403 {
		t.Fatal("removed member", w.Code)
	}
	if e = os.Truncate(f.artifactPath(j.ID), 1); e != nil {
		t.Fatal(e)
	}
	if w = get(); w.Code != 410 {
		t.Fatal("truncated archive", w.Code)
	}
}

func TestArchiveInspectionAndPublicationBudgets(t *testing.T) {
	_, d, root, _ := featureFixture(t)
	makeZip(t, root, map[string]string{"a.txt": "abc", "b.txt": "def"})
	d.settings.Work.ArchiveBytes = 5
	if _, e := buildArchiveResource(context.Background(), "/test.zip", ".", d, false); e == nil || !strings.Contains(e.Error(), "expanded") {
		t.Fatal(e)
	}
	d.settings.Work.ArchiveBytes = 10
	d.settings.Work.ArchiveEntries = 1
	if _, e := buildArchiveResource(context.Background(), "/test.zip", ".", d, false); e == nil || !strings.Contains(e.Error(), "count") {
		t.Fatal(e)
	}
	fixtureFile(t, root, "concurrent", "recent")
	e := writeExtractedVersion(context.Background(), d, "/concurrent", strings.NewReader("old"), files.FileVersion{})
	if !errors.Is(e, files.ErrWriteConflict) {
		t.Fatal(e)
	}
	expectContent(t, root, "concurrent", "recent")
}

// Exercise the ZIP64 directory count boundary without allocating a large payload.
func TestArchiveZIP64Unicode(t *testing.T) {
	if testing.Short() {
		t.Skip("ZIP64 entry count")
	}
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entries := make([]archives.FileInfo, 1<<16)
	for i := range entries {
		entries[i] = archives.FileInfo{FileInfo: info, NameInArchive: fmt.Sprintf("d-%d", i)}
	}
	entries[len(entries)-1].NameInArchive = "fișiere-日本語"
	var out bytes.Buffer
	if e := writeArchive(context.Background(), archives.Zip{}, &out, entries); e != nil {
		t.Fatal(e)
	}
	z, e := zip.NewReader(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if e != nil {
		t.Fatal(e)
	}
	if len(z.File) != len(entries) || z.File[len(entries)-1].Name != "fișiere-日本語/" {
		t.Fatalf("incorrect ZIP64 directory count or Unicode name, entries=%d", len(z.File))
	}
}

func TestArchiveSyncUsesDurableWorkers(t *testing.T) {
	f, d, root, _ := productFixture(t)
	fixtureFile(t, root, "source.txt", "round trip")
	scanner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "file: OK")
	}))
	defer scanner.Close()
	d.settings.ClamAV.URL = scanner.URL
	if e := d.store.Settings.Save(d.settings); e != nil {
		t.Fatal(e)
	}
	f.m.workers.Add(1)
	go func() { defer f.m.workers.Done(); f.worker() }()
	for _, tc := range []struct {
		handler          handleFunc
		path, body, kind string
	}{
		{archiveCreateHandler, "/?sync=true", `{"items":["/source.txt"],"destination":"/bundle.zip"}`, "archive"},
		{archiveExtractHandler, "/bundle.zip?destination=/expanded&sync=true", "", "extract"},
		{clamAVPathScanHandler, "/source.txt?sync=true", "", "scan"},
	} {
		w := productCall(t, tc.handler, d, "POST", tc.path, []byte(tc.body), nil, nil, false)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", tc.kind, w.Code, w.Body.String())
		}
		j, err := f.get(w.Header().Get("X-Filebrowser-Job-ID"))
		if err != nil || j.Kind != tc.kind || j.State != "succeeded" || !bytes.Equal(j.Result, w.Body.Bytes()) {
			t.Fatalf("%s did not return persisted result: %v, state=%q, message=%q", tc.kind, err, j.State, j.Message)
		}
	}
	expectContent(t, root, "expanded/source.txt", "round trip")
	v, e := f.security(d, "/source.txt")
	if e != nil || !v.Current || v.Scan.Status != "clean" {
		t.Fatal(v, e)
	}
}

func TestArchiveInterruptedResponseCannotAppendErrorBody(t *testing.T) {
	w := httptest.NewRecorder()
	stream := &downloadStream{ResponseWriter: w}
	w.Header().Set("Content-Length", "32")
	if status, _ := stream.fail(os.ErrPermission); status != 403 || w.Header().Get("Content-Length") != "" {
		t.Fatal(status, w.Header())
	}
	if _, err := stream.Write([]byte("part")); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if got := recover(); got != http.ErrAbortHandler || w.Body.String() != "part" {
			t.Fatal(got, w.Body.String())
		}
	}()
	_, _ = stream.fail(io.ErrUnexpectedEOF)
}
