package objectstore

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/spf13/afero"
)

type storedObject struct {
	Body []byte
	ETag string
}
type s3Upload struct {
	Key     string
	Parts   map[int]storedObject
	Created time.Time
}
type s3Fixture struct {
	mu                          sync.Mutex
	objects                     map[string]storedObject
	uploads                     map[string]*s3Upload
	next, parts, copies, aborts int
	ignoreConditions            bool
	server                      *httptest.Server
}

func objectETag(body []byte) string { sum := md5.Sum(body); return hex.EncodeToString(sum[:]) }
func newS3Fixture(t *testing.T) *s3Fixture {
	t.Helper()
	f := &s3Fixture{objects: map[string]storedObject{}, uploads: map[string]*s3Upload{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}
func s3Error(w http.ResponseWriter, code string, status int) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message><RequestId>fixture</RequestId></Error>", code, code)
}
func fixtureBody(r *http.Request) ([]byte, error) {
	body, e := io.ReadAll(r.Body)
	if e != nil {
		return nil, e
	}
	if !strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
		return body, nil
	}
	out := []byte{}
	for len(body) > 0 {
		end := bytes.Index(body, []byte("\r\n"))
		if end < 0 {
			return nil, io.ErrUnexpectedEOF
		}
		line := strings.SplitN(string(body[:end]), ";", 2)[0]
		n, e := strconv.ParseInt(line, 16, 64)
		if e != nil {
			return nil, e
		}
		body = body[end+2:]
		if n == 0 {
			return out, nil
		}
		if int64(len(body)) < n+2 {
			return nil, io.ErrUnexpectedEOF
		}
		out = append(out, body[:int(n)]...)
		body = body[int(n)+2:]
	}
	return out, nil
}
func (f *s3Fixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	locked := true
	defer func() {
		if locked {
			f.mu.Unlock()
		}
	}()
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		s3Error(w, "AccessDenied", 403)
		return
	}
	w.Header().Set("x-amz-request-id", "fixture")
	if r.URL.Path == "/test-bucket/" || r.URL.Path == "/test-bucket" {
		if r.Method == "HEAD" {
			w.WriteHeader(200)
			return
		}
	}
	key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
	query := r.URL.Query()
	id := query.Get("uploadId")
	if r.Method == "POST" {
		if _, ok := query["uploads"]; ok {
			f.next++
			id = strconv.Itoa(f.next)
			f.uploads[id] = &s3Upload{Key: key, Parts: map[int]storedObject{}, Created: time.Now()}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, "<InitiateMultipartUploadResult><Bucket>test-bucket</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>", key, id)
			return
		}
	}
	if id != "" {
		upload := f.uploads[id]
		if upload == nil {
			s3Error(w, "NoSuchUpload", 404)
			return
		}
		if r.Method == "DELETE" {
			delete(f.uploads, id)
			f.aborts++
			w.WriteHeader(204)
			return
		}
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, "<ListPartsResult><Bucket>test-bucket</Bucket><Key>"+key+"</Key><UploadId>"+id+"</UploadId><IsTruncated>false</IsTruncated>")
			for number, part := range upload.Parts {
				fmt.Fprintf(w, "<Part><PartNumber>%d</PartNumber><ETag>\"%s\"</ETag><Size>%d</Size><LastModified>%s</LastModified></Part>", number, part.ETag, len(part.Body), time.Now().UTC().Format(time.RFC3339))
			}
			fmt.Fprint(w, "</ListPartsResult>")
			return
		}
		if r.Method == "PUT" {
			number, _ := strconv.Atoi(query.Get("partNumber"))
			var body []byte
			var e error
			if source := r.Header.Get("X-Amz-Copy-Source"); source != "" {
				source = strings.TrimPrefix(strings.TrimPrefix(source, "/"), "test-bucket/")
				obj, ok := f.objects[source]
				if !ok {
					s3Error(w, "NoSuchKey", 404)
					return
				}
				start, end, e := parseFixtureRange(r.Header.Get("X-Amz-Copy-Source-Range"), int64(len(obj.Body)))
				if e != nil {
					s3Error(w, "InvalidRange", 416)
					return
				}
				body = append([]byte(nil), obj.Body[start:end+1]...)
				f.copies++
			} else {
				body, e = fixtureBody(r)
				if e != nil {
					s3Error(w, "InvalidRequest", 400)
					return
				}
				f.parts++
			}
			etag := objectETag(body)
			upload.Parts[number] = storedObject{body, etag}
			w.Header().Set("ETag", `"`+etag+`"`)
			if r.Header.Get("X-Amz-Copy-Source") != "" {
				_, _ = fmt.Fprintf(w, "<CopyPartResult><ETag>\"%s\"</ETag><LastModified>%s</LastModified></CopyPartResult>", etag, time.Now().UTC().Format(time.RFC3339))
			}
			return
		}
		if r.Method == "POST" {
			var req struct {
				Parts []struct {
					Number int    `xml:"PartNumber"`
					ETag   string `xml:"ETag"`
				} `xml:"Part"`
			}
			if xml.NewDecoder(r.Body).Decode(&req) != nil {
				s3Error(w, "MalformedXML", 400)
				return
			}
			var body []byte
			for i, part := range req.Parts {
				data, ok := upload.Parts[part.Number]
				if !ok || strings.Trim(part.ETag, `"`) != data.ETag || i < len(req.Parts)-1 && len(data.Body) < 5<<20 {
					s3Error(w, "InvalidPart", 400)
					return
				}
				body = append(body, data.Body...)
			}
			etag := objectETag(body)
			f.objects[key] = storedObject{body, etag}
			delete(f.uploads, id)
			w.Header().Set("ETag", `"`+etag+`"`)
			_, _ = fmt.Fprintf(w, "<CompleteMultipartUploadResult><Bucket>test-bucket</Bucket><Key>%s</Key><ETag>\"%s\"</ETag></CompleteMultipartUploadResult>", key, etag)
			return
		}
	}
	if r.Method == "PUT" {
		old, exists := f.objects[key]
		if !f.ignoreConditions {
			if r.Header.Get("If-None-Match") == "*" && exists {
				s3Error(w, "PreconditionFailed", 412)
				return
			}
			if match := r.Header.Get("If-Match"); match != "" && (!exists || strings.Trim(match, `"`) != old.ETag) {
				s3Error(w, "PreconditionFailed", 412)
				return
			}
		}
		body, e := fixtureBody(r)
		if e != nil {
			s3Error(w, "InvalidRequest", 400)
			return
		}
		etag := objectETag(body)
		f.objects[key] = storedObject{body, etag}
		w.Header().Set("ETag", `"`+etag+`"`)
		return
	}
	if r.Method == "DELETE" {
		delete(f.objects, key)
		w.WriteHeader(204)
		return
	}
	obj, exists := f.objects[key]
	if !exists {
		s3Error(w, "NoSuchKey", 404)
		return
	}
	w.Header().Set("ETag", `"`+obj.ETag+`"`)
	w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Type", "application/octet-stream")
	start, end, e := parseFixtureRange(r.Header.Get("Range"), int64(len(obj.Body)))
	if e != nil {
		s3Error(w, "InvalidRange", 416)
		return
	}
	length := int64(len(obj.Body))
	if length == 0 {
		start = 0
		end = -1
	}
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	if r.Header.Get("Range") != "" {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, length))
		w.WriteHeader(206)
	}
	f.mu.Unlock()
	locked = false
	if r.Method != "HEAD" && end >= start {
		_, _ = w.Write(obj.Body[start : end+1])
	}
}
func parseFixtureRange(value string, size int64) (int64, int64, error) {
	if value == "" {
		return 0, size - 1, nil
	}
	parts := strings.Split(strings.TrimPrefix(value, "bytes="), "-")
	if len(parts) != 2 {
		return 0, 0, os.ErrInvalid
	}
	start, e := strconv.ParseInt(parts[0], 10, 64)
	if e != nil {
		return 0, 0, e
	}
	end := size - 1
	if parts[1] != "" {
		end, e = strconv.ParseInt(parts[1], 10, 64)
	}
	if e != nil || start < 0 || start >= size || end < start {
		return 0, 0, os.ErrInvalid
	}
	return start, min(end, size-1), nil
}
func objectFixture(t *testing.T) (*FS, *s3Fixture, settings.ObjectStorage, string, string) {
	t.Helper()
	wire := newS3Fixture(t)
	t.Setenv("FILEBROWSER_S3_ENDPOINT", wire.server.URL)
	t.Setenv("FILEBROWSER_S3_TEST_ACCESS_KEY_ID", "test-access")
	t.Setenv("FILEBROWSER_S3_TEST_SECRET_ACCESS_KEY", "test-secret")
	cfg := settings.ObjectStorage{Enabled: true, Endpoint: wire.server.URL, Bucket: "test-bucket", Prefix: "test", AllowHTTP: true, AccessKeyEnv: "FILEBROWSER_S3_TEST_ACCESS_KEY_ID", SecretKeyEnv: "FILEBROWSER_S3_TEST_SECRET_ACCESS_KEY", PartMiB: 8}
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if e := os.Mkdir(root, 0700); e != nil {
		t.Fatal(e)
	}
	db := filepath.Join(base, "objects.db")
	f, e := Open(context.Background(), cfg, db, root)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, wire, cfg, root, db
}
func TestS3AtomicNamespaceHistoryAndRanges(t *testing.T) {
	f, wire, cfg, root, db := objectFixture(t)
	unregister := files.RegisterBackend(root, f)
	defer func() { unregister() }()
	fs := files.NewFs(afero.NewOsFs(), root, false)
	contents := bytes.Repeat([]byte("01234567"), 3<<20)
	if _, e := files.AtomicWrite(fs, "/big.bin", bytes.NewReader(contents), 0640, 0750); e != nil {
		t.Fatal(e)
	}
	reader, e := fs.Open("/big.bin")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = reader.Seek(7, io.SeekStart); e != nil {
		t.Fatal(e)
	}
	b := make([]byte, 31)
	if _, e = io.ReadFull(reader, b); e != nil || !bytes.Equal(b, contents[7:38]) {
		t.Fatal(string(b), e)
	}
	_ = reader.Close()
	if e = fs.Mkdir("/folder", 0700); e != nil {
		t.Fatal(e)
	}
	if e = fs.Rename("/big.bin", "/folder/moved.bin"); e != nil {
		t.Fatal(e)
	}
	if _, e = files.AtomicWrite(fs, "/folder/moved.bin", strings.NewReader("replacement"), 0640, 0750); e != nil {
		t.Fatal(e)
	}
	history, e := files.ListVersions(fs, "/folder/moved.bin")
	if e != nil || len(history) != 1 {
		t.Fatal(history, e)
	}
	old, e := afero.ReadFile(files.InternalFs(fs), history[0].Path)
	if e != nil || !bytes.Equal(old, contents) {
		t.Fatal("history lost immutable contents", e)
	}
	wire.mu.Lock()
	parts := wire.parts
	wire.mu.Unlock()
	if parts < 3 {
		t.Fatal("large payload did not use S3 multipart", parts)
	}
	if e = f.Close(); e != nil {
		t.Fatal(e)
	}
	unregister()
	next, e := Open(context.Background(), cfg, db, root)
	if e != nil {
		t.Fatal(e)
	}
	defer next.Close()
	unregister = files.RegisterBackend(root, next)
	fs = files.NewFs(afero.NewOsFs(), root, false)
	b, e = afero.ReadFile(fs, "/folder/moved.bin")
	if e != nil || string(b) != "replacement" {
		t.Fatal(string(b), e)
	}
	readonly, e := fs.OpenFile("/folder/moved.bin", os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	if e = readonly.Sync(); e != nil {
		t.Fatal(e)
	}
	_ = readonly.Close()
	b, e = afero.ReadFile(fs, "/folder/moved.bin")
	if e != nil || string(b) != "replacement" {
		t.Fatal("metadata sync rewrote payload", e)
	}
}
func TestS3DurableMultipartRollbackAndRestart(t *testing.T) {
	f, wire, cfg, root, db := objectFixture(t)
	unregister := files.RegisterBackend(root, f)
	defer func() { unregister() }()
	fs := files.NewFs(afero.NewOsFs(), root, false)
	staged, first, e := files.NewStagedFile(fs, "/large.bin", "fixturetoken", 0600, 0700)
	if e != nil {
		t.Fatal(e)
	}
	if e = files.PrepareUpload(fs, staged.Path, 20<<20); e != nil {
		t.Fatal(e)
	}
	_ = first.Close()
	prefix := bytes.Repeat([]byte{'A'}, 10<<20)
	fd, e := files.InternalFs(fs).OpenFile(staged.Path, os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = fd.Write(prefix); e != nil {
		t.Fatal(e)
	}
	if e = fd.Sync(); e != nil {
		t.Fatal(e)
	}
	_ = fd.Close()
	if e = files.AcknowledgeUpload(fs, staged.Path, 10<<20); e != nil {
		t.Fatal(e)
	}
	fd, e = files.InternalFs(fs).OpenFile(staged.Path, os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	_, _ = fd.Seek(10<<20, io.SeekStart)
	if _, e = fd.Write(bytes.Repeat([]byte{'X'}, 6<<20)); e != nil {
		t.Fatal(e)
	}
	if e = fd.Sync(); e != nil {
		t.Fatal(e)
	}
	_ = fd.Close()
	// The object append was durable, but the application's upload journal still
	// acknowledged only 10 MiB when the process stopped.
	if e = f.Close(); e != nil {
		t.Fatal(e)
	}
	unregister()
	next, e := Open(context.Background(), cfg, db, root)
	if e != nil {
		t.Fatal(e)
	}
	defer next.Close()
	unregister = files.RegisterBackend(root, next)
	fs = files.NewFs(afero.NewOsFs(), root, false)
	if e = files.ReconcileUpload(fs, staged.Path, 10<<20); e != nil {
		t.Fatal(e)
	}
	info, e := files.InternalFs(fs).Stat(staged.Path)
	if e != nil || info.Size() != 10<<20 {
		t.Fatal(info, e)
	}
	fd, e = files.InternalFs(fs).OpenFile(staged.Path, os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	_, _ = fd.Seek(10<<20, io.SeekStart)
	suffix := bytes.Repeat([]byte{'B'}, 10<<20)
	if _, e = fd.Write(suffix); e != nil {
		t.Fatal(e)
	}
	if e = fd.Sync(); e != nil {
		t.Fatal(e)
	}
	_ = fd.Close()
	if e = files.AcknowledgeUpload(fs, staged.Path, 20<<20); e != nil {
		t.Fatal(e)
	}
	if e = files.CompleteUpload(fs, staged.Path, 20<<20); e != nil {
		t.Fatal(e)
	}
	staged.Fs = files.InternalFs(fs)
	if _, e = staged.Commit(); e != nil {
		t.Fatal(e)
	}
	b, e := afero.ReadFile(fs, "/large.bin")
	if e != nil || !bytes.Equal(b, append(prefix, suffix...)) {
		t.Fatal("multipart rollback changed acknowledged prefix", e, len(b))
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	if len(wire.uploads) != 0 {
		t.Fatal("multipart uploads were not completed", len(wire.uploads))
	}
}
func TestS3LeaseAndConditionalProviderRequirement(t *testing.T) {
	f, wire, cfg, root, db := objectFixture(t)
	raw, e := os.ReadFile(db)
	if e != nil {
		t.Fatal(e)
	}
	clone := filepath.Join(t.TempDir(), "clone.db")
	if e = os.WriteFile(clone, raw, 0600); e != nil {
		t.Fatal(e)
	}
	if other, e := Open(context.Background(), cfg, clone, root); e == nil {
		other.Close()
		t.Fatal("second installation acquired a live namespace")
	}
	if e = f.Close(); e != nil {
		t.Fatal(e)
	}
	other, e := Open(context.Background(), cfg, clone, root)
	if e != nil {
		t.Fatal(e)
	}
	_ = other.Close()
	wire.mu.Lock()
	wire.ignoreConditions = true
	wire.mu.Unlock()
	if other, e = Open(context.Background(), cfg, clone, root); e == nil {
		other.Close()
		t.Fatal("unsafe provider accepted")
	}
}
func TestS3PreparedPartialSnapshotCanResumeWithServerSideCopies(t *testing.T) {
	f, wire, _, root, _ := objectFixture(t)
	unregister := files.RegisterBackend(root, f)
	defer unregister()
	fs := files.NewFs(afero.NewOsFs(), root, false)
	stage, fd, e := files.NewStagedFile(fs, "/partial.bin", "partialfixture", 0600, 0700)
	if e != nil {
		t.Fatal(e)
	}
	if e = files.PrepareUpload(fs, stage.Path, 20<<20); e != nil {
		t.Fatal(e)
	}
	prefix := bytes.Repeat([]byte{'P'}, 10<<20)
	if _, e = fd.Write(prefix); e != nil {
		t.Fatal(e)
	}
	if e = fd.Sync(); e != nil {
		t.Fatal(e)
	}
	_ = fd.Close()
	if e = files.AcknowledgeUpload(fs, stage.Path, 10<<20); e != nil {
		t.Fatal(e)
	}
	if e = files.CompleteUpload(fs, stage.Path, 10<<20); e != nil {
		t.Fatal(e)
	}
	fd, e = files.InternalFs(fs).OpenFile(stage.Path, os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	_, _ = fd.Seek(10<<20, io.SeekStart)
	suffix := bytes.Repeat([]byte{'Q'}, 10<<20)
	if _, e = fd.Write(suffix); e != nil {
		t.Fatal(e)
	}
	if e = fd.Sync(); e != nil {
		t.Fatal(e)
	}
	_ = fd.Close()
	if e = files.AcknowledgeUpload(fs, stage.Path, 20<<20); e != nil {
		t.Fatal(e)
	}
	if e = files.CompleteUpload(fs, stage.Path, 20<<20); e != nil {
		t.Fatal(e)
	}
	if _, e = stage.Commit(); e != nil {
		t.Fatal(e)
	}
	result, e := afero.ReadFile(fs, "/partial.bin")
	if e != nil || !bytes.Equal(result, append(prefix, suffix...)) {
		t.Fatal("partial snapshot resume lost bytes", e)
	}
	wire.mu.Lock()
	copies := wire.copies
	wire.mu.Unlock()
	if copies == 0 {
		t.Fatal("resume copied prefix through the application instead of S3")
	}
}

func TestS3PortableExportImportAndUnfinishedPrefix(t *testing.T) {
	f, _, cfg, root, _ := objectFixture(t)
	unregister := files.RegisterBackend(root, f)
	defer unregister()
	fs := files.NewFs(afero.NewOsFs(), root, false)
	contents := bytes.Repeat([]byte("portable contents\n"), 700000)
	if _, e := files.AtomicWrite(fs, "/saved.bin", bytes.NewReader(contents), 0640, 0700); e != nil {
		t.Fatal(e)
	}
	stage, fd, e := files.NewStagedFile(fs, "/in-progress.bin", "portablefixture", 0600, 0700)
	if e != nil {
		t.Fatal(e)
	}
	defer files.ReleaseWrite(fs, stage.Destination, stage.Token)
	if e = files.PrepareUpload(fs, stage.Path, 20<<20); e != nil {
		t.Fatal(e)
	}
	if _, e = fd.Write(bytes.Repeat([]byte{'P'}, 10<<20)); e != nil {
		t.Fatal(e)
	}
	if e = fd.Sync(); e != nil {
		t.Fatal(e)
	}
	_ = fd.Close()
	if e = files.AcknowledgeUpload(fs, stage.Path, 10<<20); e != nil {
		t.Fatal(e)
	}
	archive := filepath.Join(t.TempDir(), "objects.tar")
	if e = f.Export(context.Background(), archive); e != nil {
		t.Fatal(e)
	}
	target := t.TempDir()
	newRoot := filepath.Join(target, "root")
	_ = os.Mkdir(newRoot, 0700)
	newDB := filepath.Join(target, "objects.db")
	cfg.Prefix = "restored"
	if e = Import(context.Background(), cfg, newDB, newRoot, archive); e != nil {
		t.Fatal(e)
	}
	restored, e := Open(context.Background(), cfg, newDB, newRoot)
	if e != nil {
		t.Fatal(e)
	}
	defer restored.Close()
	remove := files.RegisterBackend(newRoot, restored)
	defer remove()
	other := files.NewFs(afero.NewOsFs(), newRoot, false)
	b, e := afero.ReadFile(other, "/saved.bin")
	if e != nil || !bytes.Equal(b, contents) {
		t.Fatal("portable backup contents changed", e)
	}
	info, e := files.InternalFs(other).Stat(stage.Path)
	if e != nil || info.Size() != 10<<20 {
		t.Fatal(info, e)
	}
	if _, e = other.Stat(stage.Destination); !os.IsNotExist(e) {
		t.Fatal("unfinished destination published by backup", e)
	}
	fd, e = files.InternalFs(other).OpenFile(stage.Path, os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	_, _ = fd.Seek(10<<20, io.SeekStart)
	if _, e = fd.Write(bytes.Repeat([]byte{'Q'}, 10<<20)); e != nil {
		t.Fatal(e)
	}
	if e = fd.Sync(); e != nil {
		t.Fatal(e)
	}
	_ = fd.Close()
	if e = files.AcknowledgeUpload(other, stage.Path, 20<<20); e != nil {
		t.Fatal(e)
	}
	if e = files.CompleteUpload(other, stage.Path, 20<<20); e != nil {
		t.Fatal(e)
	}
	if e = files.ReserveWrite(other, stage.Destination, stage.Token); e != nil {
		t.Fatal(e)
	}
	stage.Fs = files.InternalFs(other)
	if _, e = stage.Commit(); e != nil {
		t.Fatal(e)
	}
	b, e = afero.ReadFile(other, stage.Destination)
	if e != nil || len(b) != 20<<20 || b[0] != 'P' || b[10<<20] != 'Q' {
		t.Fatal("portable prefix did not resume", e, len(b))
	}
}
func TestS3CorruptPortableExportRejectedBeforeProviderAccess(t *testing.T) {
	f, wire, cfg, _, _ := objectFixture(t)
	path := filepath.Join(t.TempDir(), "objects.tar")
	if e := f.Export(context.Background(), path); e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	raw[1024] ^= 1
	if e = os.WriteFile(path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	wire.mu.Lock()
	before := len(wire.objects)
	wire.mu.Unlock()
	cfg.Prefix = "corrupt-restore"
	if e = Import(context.Background(), cfg, filepath.Join(t.TempDir(), "objects.db"), t.TempDir(), path); e == nil {
		t.Fatal("corrupt archive accepted")
	}
	wire.mu.Lock()
	after := len(wire.objects)
	wire.mu.Unlock()
	if before != after {
		t.Fatal("corrupt archive contacted destination")
	}
}

func TestS3CapabilityProbeChecksPartsAndCleansUp(t *testing.T) {
	_, wire, cfg, _, _ := objectFixture(t)
	caps, err := Probe(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if caps["multipartStatus"] != true || caps["conditionalWrites"] != true {
		t.Fatal(caps)
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	if len(wire.uploads) != 0 {
		t.Fatal("probe left a multipart session")
	}
	for key := range wire.objects {
		if strings.Contains(key, "/health/") {
			t.Fatal("probe left a payload", key)
		}
	}
}

func TestS3RootListingDoesNotIncludeItself(t *testing.T) {
	f, _, _, root, _ := objectFixture(t)
	fd, e := f.Open(root)
	if e != nil {
		t.Fatal(e)
	}
	defer fd.Close()
	entries, e := fd.Readdir(-1)
	if e != nil {
		t.Fatal(e)
	}
	if len(entries) != 0 {
		t.Fatal("empty namespace root enumerated itself", entries)
	}
	if e = f.Mkdir(filepath.Join(root, "child"), 0700); e != nil {
		t.Fatal(e)
	}
	fd2, e := f.Open(root)
	if e != nil {
		t.Fatal(e)
	}
	defer fd2.Close()
	entries, e = fd2.Readdir(2)
	if e != nil || len(entries) != 1 || entries[0].Name() != "child" {
		t.Fatal(entries, e)
	}
}

func TestObjectStatCompatibility(t *testing.T) {
	info := fileInfo{n: node{ID: 8, UID: 123, GID: 456}, device: 42}
	version := files.VersionInfo(info)
	if version.UID != 123 || version.GID != 456 || version.Identity != "42:8" {
		t.Fatalf("unexpected object version: %+v", version)
	}
	const oldIdentity = "struct { Dev uint64; Ino uint64; Uid uint32; Gid uint32 }:42:8"
	if got := files.StableIdentity(info); got != oldIdentity {
		t.Fatalf("persisted object identity changed: %q", got)
	}
	raw, err := json.Marshal(info.Sys())
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"Dev":42,"Ino":8,"Uid":123,"Gid":456}` {
		t.Fatalf("object stat JSON changed: %s", raw)
	}
}
