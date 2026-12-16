package objectstore

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Optional release acceptance: real executable, HTTP auth/tus pipeline, real
// S3 protocol fixture and persistent namespace restart (no cloud credentials).
func TestS3NativeApplicationLifecycle(t *testing.T) {
	binary := os.Getenv("FILEBROWSER_TEST_BINARY")
	if binary == "" {
		t.Skip("release acceptance requires FILEBROWSER_TEST_BINARY")
	}
	binary, _ = filepath.Abs(binary)
	wire := newS3Fixture(t)
	t.Setenv("FILEBROWSER_S3_ENDPOINT", wire.server.URL)
	t.Setenv("FILEBROWSER_S3_TEST_ACCESS_KEY_ID", "test-access")
	t.Setenv("FILEBROWSER_S3_TEST_SECRET_ACCESS_KEY", "test-secret")
	tmp := t.TempDir()
	root := filepath.Join(tmp, "root")
	if e := os.Mkdir(root, 0700); e != nil {
		t.Fatal(e)
	}
	db := filepath.Join(tmp, "app.db")
	run := func(args ...string) []byte {
		t.Helper()
		c := exec.Command(binary, append([]string{"--database", db}, args...)...)
		c.Dir = tmp
		b, e := c.CombinedOutput()
		if e != nil {
			t.Fatalf("native command %s: %v %s", args[0], e, b)
		}
		return b
	}
	run("config", "init", "--root", root, "--disableExec=true")
	run("users", "add", "native-test", "native-test-password", "--perm.admin=true", "--perm.execute=false")
	run("object-storage", "configure", "--enabled", "--endpoint", wire.server.URL, "--bucket", "test-bucket", "--prefix", "native-test", "--allow-http", "--access-key-env", "FILEBROWSER_S3_TEST_ACCESS_KEY_ID", "--secret-key-env", "FILEBROWSER_S3_TEST_SECRET_ACCESS_KEY")
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	var server *exec.Cmd
	var output bytes.Buffer
	stop := func() {
		t.Helper()
		if server == nil || server.Process == nil {
			return
		}
		if err := server.Process.Signal(os.Interrupt); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("interrupt server: %v", err)
		}
		done := make(chan error, 1)
		go func() { done <- server.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("server exited unexpectedly: %v", err)
			}
		case <-time.After(10 * time.Second):
			if err := server.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("kill server: %v", err)
			}
			t.Errorf("server shutdown timed out: %v", <-done)
		}
		server = nil
	}
	defer func() {
		stop()
		if t.Failed() {
			t.Log(output.String())
		}
	}()
	start := func() {
		t.Helper()
		output.Reset()
		server = exec.Command(binary, "--database", db, "--address", "127.0.0.1", "--port", fmt.Sprint(port))
		server.Dir = tmp
		server.Stdout = &output
		server.Stderr = &output
		if e := server.Start(); e != nil {
			t.Fatal(e)
		}
		for i := 0; i < 100; i++ {
			r, e := http.Get(base + "/health")
			if e == nil {
				r.Body.Close()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		stop()
		t.Fatalf("native S3 health: %s", output.String())
	}
	start()
	jwt := ""
	call := func(method, path string, body []byte, headers map[string]string) (int, []byte, http.Header) {
		t.Helper()
		r, _ := http.NewRequest(method, base+path, bytes.NewReader(body))
		r.Header.Set("X-Auth", jwt)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		res, e := http.DefaultClient.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		b, e := io.ReadAll(res.Body)
		if e != nil {
			t.Fatal(e)
		}
		return res.StatusCode, b, res.Header
	}
	status, b, _ := call("POST", "/api/login", []byte(`{"username":"native-test","password":"native-test-password"}`), map[string]string{"Content-Type": "application/json"})
	if status != 200 {
		t.Fatal(status, string(b))
	}
	jwt = string(b)
	payload := bytes.Repeat([]byte("multipart native fixture\n"), 700000)
	status, b, h := call("POST", "/api/tus/large.bin", nil, map[string]string{"Tus-Resumable": "1.0.0", "Upload-Length": fmt.Sprint(len(payload)), "Upload-Metadata": "filename " + base64.StdEncoding.EncodeToString([]byte("large.bin"))})
	if status != 201 {
		t.Fatal(status, string(b))
	}
	location := strings.TrimPrefix(h.Get("Location"), base)
	status, b, _ = call("PATCH", location, payload[:9<<20], map[string]string{"Tus-Resumable": "1.0.0", "Upload-Offset": "0", "Content-Type": "application/offset+octet-stream"})
	if status != 204 {
		t.Fatal(status, string(b))
	}
	stop()
	start()
	status, b, _ = call("GET", location, nil, nil)
	if status != 200 {
		t.Fatal(status, string(b))
	}
	var info struct {
		Offset int64  `json:"offset"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(b, &info); err != nil {
		t.Fatal(err)
	}
	if info.Offset != 9<<20 {
		t.Fatal(string(b))
	}
	status, b, _ = call("PATCH", location, payload[9<<20:], map[string]string{"Tus-Resumable": "1.0.0", "Upload-Offset": fmt.Sprint(9 << 20), "Content-Type": "application/offset+octet-stream"})
	if status != 204 {
		t.Fatal(status, string(b))
	}
	for i := 0; i < 100; i++ {
		_, b, _ = call("GET", location, nil, nil)
		if err := json.Unmarshal(b, &info); err != nil {
			t.Fatal(err)
		}
		if info.Status == "ready" {
			break
		}
		if info.Status == "failed" {
			t.Fatal(string(b))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if info.Status != "ready" {
		t.Fatal(string(b))
	}
	status, b, _ = call("GET", "/api/raw/large.bin", nil, map[string]string{"Range": "bytes=8388600-8388620"})
	if status != 206 || !bytes.Equal(b, payload[8388600:8388621]) {
		t.Fatal(status, string(b))
	}
	status, b, _ = call("PUT", "/api/resources/large.bin", []byte("replacement"), nil)
	if status != 200 {
		t.Fatal(status, string(b))
	}
	status, b, _ = call("GET", "/api/history/large.bin", nil, nil)
	if status != 200 || !bytes.Contains(b, []byte(`"size"`)) {
		t.Fatal(status, string(b))
	}
	status, b, _ = call("DELETE", "/api/resources/large.bin", nil, nil)
	if status != 204 {
		t.Fatal(status, string(b))
	}
	status, b, _ = call("GET", "/api/trash", nil, nil)
	if status != 200 {
		t.Fatal(status, string(b))
	}
	var trash struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &trash); err != nil {
		t.Fatal(err)
	}
	if len(trash.Items) != 1 {
		t.Fatal(string(b))
	}
	status, b, _ = call("POST", "/api/trash/"+trash.Items[0].ID, []byte(`{}`), map[string]string{"Content-Type": "application/json"})
	if status != 200 {
		t.Fatal(status, string(b))
	}
	stop()
	start()
	status, b, _ = call("GET", "/api/raw/large.bin", nil, nil)
	if status != 200 || string(b) != "replacement" {
		t.Fatal(status, string(b))
	}
	stop()
	archive := filepath.Join(tmp, "portable.tar")
	run("object-storage", "export", "--output", archive)
	if _, e := os.Stat(archive); e != nil {
		t.Fatal(e)
	}
	t.Log("native S3 HTTP upload across restart, range, atomic overwrite/history, recycle/restore and portable export passed")

}
