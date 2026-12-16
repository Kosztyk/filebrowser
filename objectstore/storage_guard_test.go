package objectstore

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/filebrowser/filebrowser/v2/settings"
)

func TestS3CredentialRolesAndOperatorPolicy(t *testing.T) {
	cfg := settings.ObjectStorage{Enabled: true, Endpoint: "https://storage.example.invalid", Bucket: "test-bucket"}.Effective()
	t.Setenv("FILEBROWSER_S3_ENDPOINT", cfg.Endpoint)
	t.Setenv("FILEBROWSER_S3_CA_FILE", "/approved/example.pem")
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*settings.ObjectStorage){
		func(c *settings.ObjectStorage) { c.SessionTokenEnv = "APP_CONFIG" },
		func(c *settings.ObjectStorage) { c.AccessKeyEnv = c.SecretKeyEnv },
		func(c *settings.ObjectStorage) { c.SecretKeyEnv = c.AccessKeyEnv },
		func(c *settings.ObjectStorage) { c.SessionTokenEnv = c.SecretKeyEnv },
		func(c *settings.ObjectStorage) { c.Endpoint = "https://another.example.invalid" },
		func(c *settings.ObjectStorage) { c.CAFile = "/unapproved/example.pem" },
	} {
		changed := cfg
		edit(&changed)
		if changed.Validate() == nil {
			t.Fatal("unexpected credential mapping or provider accepted", changed)
		}
	}
	cfg.AccessKeyEnv = "FILEBROWSER_S3_BAK_ACCESS_KEY_ID"
	cfg.SecretKeyEnv = "FILEBROWSER_S3_BAK_SECRET_ACCESS_KEY"
	cfg.SessionTokenEnv = "FILEBROWSER_S3_BAK_SESSION_TOKEN"
	cfg.CAFile = "/approved/example.pem"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(cfg.AccessKeyEnv, "test")
	t.Setenv(cfg.SecretKeyEnv, "test")
	t.Setenv(cfg.SessionTokenEnv, "")
	if _, err := newCore(cfg); err == nil || !strings.Contains(err.Error(), "environment variables are empty") {
		t.Fatal(err)
	}
}

func TestS3SignedClientRejectsRedirect(t *testing.T) {
	var calls atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer other.Close()
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer primary.Close()
	cfg := settings.ObjectStorage{Enabled: true, AllowHTTP: true, Endpoint: primary.URL, Bucket: "test-bucket"}.Effective()
	t.Setenv("FILEBROWSER_S3_ENDPOINT", primary.URL)
	t.Setenv(cfg.AccessKeyEnv, "test-id")
	t.Setenv(cfg.SecretKeyEnv, "test-signature")
	if _, err := Probe(t.Context(), cfg); err == nil || calls.Load() != 0 {
		t.Fatal(err, calls.Load())
	}
}

func TestS3MountMarkerDoesNotReplaceExistingFile(t *testing.T) {
	root := t.TempDir()
	if err := ValidateMountRoot(root); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMountRoot(root); err != nil {
		t.Fatalf("restart: %v", err)
	}
	path := filepath.Join(root, ".filebrowser-object-mount")
	if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMountRoot(root); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "existing" {
		t.Fatal(err, string(raw))
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "target"), path); err != nil {
		t.Skip(err)
	}
	if err := ValidateMountRoot(root); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
}
