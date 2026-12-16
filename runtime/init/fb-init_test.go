package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, dir, file, content string) string {
	t.Helper()
	p := filepath.Join(dir, file)
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSeed(t *testing.T) {
	dir := t.TempDir()
	defaults := write(t, dir, "default.json", "initial")
	cfg := filepath.Join(dir, "settings.json")
	if err := seed(defaults, cfg); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(cfg); err != nil || string(b) != "initial" {
		t.Fatal("missing initial config")
	}
	write(t, dir, "settings.json", "existing")
	if err := seed(defaults, cfg); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(cfg); err != nil || string(b) != "existing" {
		t.Fatal("config replaced")
	}
	if err := seed(defaults, dir); err == nil {
		t.Fatal("accepted directory as config")
	}
}

func TestAppArgs(t *testing.T) {
	for _, args := range [][]string{{"--config", "custom"}, {"--config=custom"}, {"-c", "file"}, {"-c=file"}, {"-cfile"}} {
		if !slices.Equal(args, appArgs(args)) {
			t.Fatalf("modified %q", args)
		}
	}
	for _, args := range [][]string{nil, {"version"}, {"users", "add", "--", "-c"}} {
		if !slices.Equal(append([]string{"--config=" + config}, args...), appArgs(args)) {
			t.Fatalf("wrong default for %q", args)
		}
	}
}

func clearEnv(t *testing.T) {
	for _, key := range []string{"FB_ADDRESS", "FB_PORT", "FB_BASE_URL", "FB_KEY", "FB_CERT"} {
		t.Setenv(key, "")
	}
}

func TestEndpoint(t *testing.T) {
	clearEnv(t)
	for _, tc := range []struct{ cfg, want string }{
		{`{"address":"","port":80,"baseURL":""}`, "http://127.0.0.1:80/health"},
		{`{"address":"0.0.0.0","port":"8080","baseURL":"/files/"}`, "http://127.0.0.1:8080/files/health"},
		{`{"address":"[::]","port":8888,"baseURL":"/"}`, "http://[::1]:8888/health"},
		{`{"address":"localhost","port":"443","cert":"/c","key":"/k"}`, "https://localhost:443/health"},
	} {
		got, err := endpoint(write(t, t.TempDir(), "config.json", tc.cfg))
		if err != nil || got != tc.want {
			t.Errorf("%s => %q, %v; wanted %q", tc.cfg, got, err, tc.want)
		}
	}
	for _, cfg := range []string{`{`, `{"port":"oops"}`, `{"port":65536}`, `{"port":0}`} {
		if _, err := endpoint(write(t, t.TempDir(), "config.json", cfg)); err == nil {
			t.Errorf("accepted %s", cfg)
		}
	}
}

func TestHealth(t *testing.T) {
	clearEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files/health":
			_, _ = io.WriteString(w, `{"status":"OK"}`)
		case "/redirect/health":
			http.Redirect(w, r, "/files/health", http.StatusFound)
		case "/bad/health":
			fmt.Fprint(w, "<html>login</html>")
		default:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	_, port, _ := strings.Cut(server.Listener.Addr().String(), ":")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("FB_ADDRESS", "127.0.0.1")
	t.Setenv("FB_PORT", port)
	file := write(t, t.TempDir(), "config.json", `{"port":80,"address":"127.0.0.2","baseURL":"/unused"}`)
	for _, test := range []struct {
		prefix string
		ok     bool
	}{{"/files", true}, {"/redirect", false}, {"/bad", false}, {"/missing", false}} {
		t.Setenv("FB_BASE_URL", test.prefix)
		if err := run([]string{"health", file}); (err == nil) != test.ok {
			t.Errorf("%s: %v", test.prefix, err)
		}
	}
}
