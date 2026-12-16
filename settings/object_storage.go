package settings

import (
	"errors"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

// Secrets are read from the process environment, never saved in the app database.
type ObjectStorage struct {
	Enabled         bool   `json:"enabled"`
	Endpoint        string `json:"endpoint"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix"`
	Region          string `json:"region"`
	AccessKeyEnv    string `json:"accessKeyEnv"`
	SecretKeyEnv    string `json:"secretKeyEnv"`
	SessionTokenEnv string `json:"sessionTokenEnv"`
	CAFile          string `json:"caFile"`
	AllowHTTP       bool   `json:"allowHTTP"`
	PartMiB         int64  `json:"partMiB"`
	CacheBytes      int64  `json:"cacheBytes"`
	RetiredDays     int    `json:"retiredDays"`
	LeaseSeconds    int    `json:"leaseSeconds"`
	RequestTimeout  string `json:"requestTimeout"`
}

func (c ObjectStorage) Effective() ObjectStorage {
	if c.Prefix == "" {
		c.Prefix = "filebrowser"
	}
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	if c.AccessKeyEnv == "" {
		c.AccessKeyEnv = "FILEBROWSER_S3_ACCESS_KEY_ID"
	}
	if c.SecretKeyEnv == "" {
		c.SecretKeyEnv = "FILEBROWSER_S3_SECRET_ACCESS_KEY"
	}
	if c.PartMiB == 0 {
		c.PartMiB = 16
	}
	if c.CacheBytes == 0 {
		c.CacheBytes = 4 << 30
	}
	if c.RetiredDays == 0 {
		c.RetiredDays = 90
	}
	if c.LeaseSeconds == 0 {
		c.LeaseSeconds = 120
	}
	if c.RequestTimeout == "" {
		c.RequestTimeout = "30m"
	}
	return c
}

// The access ID and session token can be visible on a signed request. Keep
// their namespaces distinct from the signing secret and unrelated service keys.
var (
	s3AccessName  = regexp.MustCompile(`^FILEBROWSER_S3_([A-Z0-9]+_)*ACCESS_KEY_ID$`)
	s3SecretName  = regexp.MustCompile(`^FILEBROWSER_S3_([A-Z0-9]+_)*SECRET_ACCESS_KEY$`)
	s3SessionName = regexp.MustCompile(`^FILEBROWSER_S3_([A-Z0-9]+_)*SESSION_TOKEN$`)
)

func (c ObjectStorage) Validate() error {
	if !c.Enabled {
		return nil
	}
	c = c.Effective()
	u, e := url.Parse(c.Endpoint)
	if e != nil || u.Hostname() == "" || u.ForceQuery || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Path != "" && u.Path != "/" || u.Scheme != "https" && (u.Scheme != "http" || !c.AllowHTTP) {
		return errors.New("S3 endpoint must use HTTPS, or HTTP explicitly enabled for a trusted endpoint")
	}
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`).MatchString(c.Bucket) {
		return errors.New("invalid S3 bucket name")
	}
	if c.Prefix != strings.Trim(c.Prefix, "/") || path.Clean(c.Prefix) != c.Prefix || strings.Contains(c.Prefix, "\\") || strings.Contains(c.Prefix, "..") || len(c.Prefix) > 512 {
		return errors.New("invalid object prefix")
	}
	if !s3AccessName.MatchString(c.AccessKeyEnv) || !s3SecretName.MatchString(c.SecretKeyEnv) || (c.SessionTokenEnv != "" && !s3SessionName.MatchString(c.SessionTokenEnv)) {
		return errors.New("S3 credentials must use role-specific FILEBROWSER_S3_ names ending in ACCESS_KEY_ID, SECRET_ACCESS_KEY or SESSION_TOKEN")
	}
	if pin := os.Getenv("FILEBROWSER_S3_ENDPOINT"); pin != "" && strings.TrimSuffix(pin, "/") != strings.TrimSuffix(c.Endpoint, "/") {
		return errors.New("S3 endpoint does not match the operator's FILEBROWSER_S3_ENDPOINT")
	}
	if c.CAFile != "" {
		approved := os.Getenv("FILEBROWSER_S3_CA_FILE")
		if approved == "" {
			approved = "/etc/filebrowser-s3-ca.pem"
		}
		if c.CAFile != approved {
			return errors.New("use /etc/filebrowser-s3-ca.pem or set FILEBROWSER_S3_CA_FILE to the approved CA path")
		}
	}
	timeout, e := time.ParseDuration(c.RequestTimeout)
	if e != nil || timeout < time.Second || timeout > 24*time.Hour || c.PartMiB < 8 || c.PartMiB > 512 || c.CacheBytes < 64<<20 || c.RetiredDays < 7 || c.RetiredDays > 3650 || c.LeaseSeconds < 60 || c.LeaseSeconds > 3600 {
		return errors.New("invalid object multipart, cache, lease or retention limits")
	}
	return nil
}
