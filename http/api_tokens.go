package fbhttp

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

type apiCredential struct {
	ID                             string    `json:"id"`
	Name                           string    `json:"name"`
	Owner                          uint      `json:"owner"`
	Path                           string    `json:"path"`
	Scopes                         []string  `json:"scopes"`
	Created                        time.Time `json:"created"`
	Expires                        time.Time `json:"expires"`
	LastUsed                       time.Time `json:"lastUsed"`
	RequestsMinute                 int       `json:"requestsMinute"`
	MaxUploadBytes                 int64     `json:"maxUploadBytes"`
	Revoked                        bool      `json:"revoked"`
	Hash, Root, Password, Identity string    `json:"-"`
	Window                         int64     `json:"-"`
	Count                          int       `json:"-"`
}
type diskCredential struct {
	apiCredential
	Hash, Root, Password, Identity string
	Window                         int64
	Count                          int
}

func diskToken(c apiCredential) diskCredential {
	return diskCredential{c, c.Hash, c.Root, c.Password, c.Identity, c.Window, c.Count}
}
func loadCredential(tx *bolt.Tx, id string) (apiCredential, error) {
	var disk diskCredential
	e := getJSON(tx, "api-tokens-v1", id, &disk)
	c := disk.apiCredential
	c.Hash = disk.Hash
	c.Root = disk.Root
	c.Password = disk.Password
	c.Identity = disk.Identity
	c.Window = disk.Window
	c.Count = disk.Count
	return c, e
}
func tokenHas(c *apiCredential, scope string) bool {
	if c == nil {
		return false
	}
	for _, v := range c.Scopes {
		if v == scope {
			return true
		}
	}
	return false
}
func tokenRequest(r *http.Request) string {
	if v := r.Header.Get("X-Api-Token"); v != "" {
		return v
	}
	if v := r.Header.Get("Authorization"); strings.HasPrefix(v, "Bearer fbk_") {
		return strings.TrimPrefix(v, "Bearer ")
	}
	if v := r.Header.Get("X-Auth"); strings.HasPrefix(v, "fbk_") {
		return v
	}
	return ""
}
func apiPath(r *http.Request, d *data) string {
	path := r.URL.Path
	if u, e := url.ParseRequestURI(r.RequestURI); e == nil {
		path = u.Path
	}
	base := strings.TrimRight(d.server.BaseURL, "/")
	if base != "" && strings.HasPrefix(path, base+"/") {
		path = strings.TrimPrefix(path, base)
	}
	return path
}

// Match the complete route segment before allowing any file path suffix.
func tokenRoute(path, route string) bool {
	return path == route || strings.HasPrefix(path, route+"/")
}

func tokenOperation(r *http.Request, d *data, c *apiCredential) bool {
	path := apiPath(r, d)
	read := (r.Method == http.MethodGet || r.Method == http.MethodHead)
	canRead := tokenHas(c, "read") && d.user.Perm.Download
	canUpload := tokenHas(c, "upload") && d.user.Perm.Create
	canWrite := tokenHas(c, "write")
	switch {
	case tokenRoute(path, "/api/tus"), tokenRoute(path, "/api/uploads"):
		return canUpload
	case tokenRoute(path, "/api/jobs"), path == "/api/activity":
		return tokenHas(c, "jobs")
	case tokenRoute(path, "/api/downloads"):
		return canRead && tokenHas(c, "jobs")
	case tokenRoute(path, "/api/resources"):
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			return canRead
		case http.MethodDelete:
			return tokenHas(c, "delete")
		case http.MethodPost:
			return canUpload && (r.URL.Query().Get("override") != "true" || canWrite)
		case http.MethodPut:
			return canUpload && canWrite
		case http.MethodPatch:
			return canWrite && (r.URL.Query().Get("action") != "copy" || canRead)
		default:
			return false
		}
	case tokenRoute(path, "/api/raw"), tokenRoute(path, "/api/preview"), tokenRoute(path, "/api/text-preview"), tokenRoute(path, "/api/search"), path == "/api/catalog/search":
		return read && canRead
	case tokenRoute(path, "/api/conflicts"):
		return canRead || canUpload
	case tokenRoute(path, "/api/history"):
		return canRead && (read || canWrite)
	case tokenRoute(path, "/api/archive/resources"), tokenRoute(path, "/api/archive/raw"):
		return read && canRead
	case tokenRoute(path, "/api/archive"), tokenRoute(path, "/api/convertx"):
		return canWrite && canRead && tokenHas(c, "jobs")
	case tokenRoute(path, "/api/clamav"), path == "/api/security":
		return tokenHas(c, "scan") && canRead
	case tokenRoute(path, "/api/share"), path == "/api/shares", path == "/api/share-config":
		return canRead && tokenHas(c, "share")
	default:
		// Inboxes and reverse-share invitations grant independent upload
		// capabilities. Creation and management require an interactive session.
		return false
	}
}

func (f *featureRuntime) newCredential(d *data, input apiCredential) (apiCredential, string, error) {
	if d.apiCredential != nil {
		return input, "", os.ErrPermission
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" || len(input.Name) > 100 {
		return input, "", os.ErrInvalid
	}
	input.Path = filepath.ToSlash(filepath.Clean("/" + input.Path))
	if !d.CheckRules(input.Path) {
		return input, "", os.ErrPermission
	}
	info, e := d.user.Fs.Stat(input.Path)
	if e != nil {
		return input, "", e
	}
	if !info.IsDir() {
		return input, "", os.ErrInvalid
	}
	known := map[string]bool{"read": true, "upload": true, "write": true, "delete": true, "share": true, "jobs": true, "scan": true}
	seen := map[string]bool{}
	for _, scope := range input.Scopes {
		if !known[scope] || seen[scope] {
			return input, "", os.ErrInvalid
		}
		seen[scope] = true
	}
	if len(input.Scopes) == 0 {
		return input, "", os.ErrInvalid
	}
	if seen["read"] && !d.user.Perm.Download || seen["upload"] && !d.user.Perm.Create || seen["write"] && (!d.user.Perm.Create && !d.user.Perm.Modify) || seen["delete"] && !d.user.Perm.Delete || seen["share"] && (!d.user.Perm.Share || !d.user.Perm.Download) || seen["scan"] && !d.user.Perm.Download {
		return input, "", os.ErrPermission
	}
	cfg := policyConfig(d)
	now := time.Now().UTC()
	if input.Expires.IsZero() {
		input.Expires = now.Add(time.Duration(cfg.TokenDays) * 24 * time.Hour)
	}
	if !input.Expires.After(now) || input.Expires.After(now.Add(365*24*time.Hour)) {
		return input, "", os.ErrInvalid
	}
	if input.RequestsMinute == 0 {
		input.RequestsMinute = cfg.TokenRequestsMinute
	}
	if input.RequestsMinute < 1 || input.RequestsMinute > cfg.TokenRequestsMinute || input.MaxUploadBytes < 0 {
		return input, "", os.ErrInvalid
	}
	id, e := randomUploadID()
	if e != nil {
		return input, "", e
	}
	one, e := randomUploadID()
	if e != nil {
		return input, "", e
	}
	two, e := randomUploadID()
	if e != nil {
		return input, "", e
	}
	secret := one + two
	input.ID = id
	input.Owner = d.user.ID
	input.Created = now
	input.LastUsed = time.Time{}
	input.Revoked = false
	input.Hash = credentialHash(secret)
	input.Root = scopeOf(d)
	input.Password = credentialHash(d.user.Password)
	input.Identity = files.StableIdentity(info)
	input.Window = 0
	input.Count = 0
	e = f.m.journal.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("api-tokens-v1"))
		count := 0
		// Drop retired credentials on creation so repeated rotations
		// cannot exhaust the lifetime capacity of the journal.
		var stale []string
		total := 0
		if e := b.ForEach(func(k, v []byte) error {
			var old diskCredential
			if e := json.Unmarshal(v, &old); e != nil {
				return e
			}
			if !old.Expires.After(now) || old.Revoked {
				stale = append(stale, string(k))
				return nil
			}
			total++
			if old.Owner == d.user.ID {
				count++
			}
			return nil
		}); e != nil {
			return e
		}
		if count >= 50 || total >= 10000 {
			return files.ErrCapacity
		}
		for _, k := range stale {
			if err := b.Delete([]byte(k)); err != nil {
				return err
			}
		}
		return putJSON(tx, "api-tokens-v1", id, diskToken(input))
	})
	if e != nil {
		return input, "", e
	}
	f.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: "token_created", Path: input.Path, Message: input.Name})
	return input, "fbk_" + id + "." + secret, nil
}
func authenticateAPI(w http.ResponseWriter, r *http.Request, d *data, raw string) (int, error) {
	if d.features == nil {
		return http.StatusServiceUnavailable, nil
	}
	if len(raw) > 200 || !strings.HasPrefix(raw, "fbk_") {
		return http.StatusUnauthorized, nil
	}
	parts := strings.Split(strings.TrimPrefix(raw, "fbk_"), ".")
	if len(parts) != 2 || !validUploadID(parts[0]) || len(parts[1]) != 64 {
		return http.StatusUnauthorized, nil
	}
	var c apiCredential
	e := d.features.m.journal.View(func(tx *bolt.Tx) error { var e error; c, e = loadCredential(tx, parts[0]); return e })
	if e != nil || c.Revoked || time.Now().After(c.Expires) || subtle.ConstantTimeCompare([]byte(c.Hash), []byte(credentialHash(parts[1]))) != 1 {
		return http.StatusUnauthorized, nil
	}
	u, e := d.store.Users.Get(d.server.Root, d.server.FollowExternalSymlinks, c.Owner)
	if e != nil {
		return http.StatusUnauthorized, nil
	}
	d.user = u
	if status := credentialStatus(d, &c); status != 0 {
		return status, nil
	}
	if !tokenOperation(r, d, &c) {
		return http.StatusForbidden, nil
	}
	limit := policyConfig(d).TokenRequestsMinute
	now := time.Now().UTC()
	e = d.features.m.journal.Update(func(tx *bolt.Tx) error {
		current, e := loadCredential(tx, c.ID)
		if e != nil {
			return e
		}
		if current.Revoked || now.After(current.Expires) {
			return os.ErrPermission
		}
		window := now.Unix() / 60
		if current.Window != window {
			current.Window = window
			current.Count = 0
		}
		if current.Count >= min(current.RequestsMinute, limit) {
			return errTokenRate
		}
		current.Count++
		current.LastUsed = now
		return putJSON(tx, "api-tokens-v1", current.ID, diskToken(current))
	})
	if errors.Is(e, errTokenRate) {
		w.Header().Set("Retry-After", fmt.Sprint(60-now.Unix()%60))
		return http.StatusTooManyRequests, nil
	}
	if e != nil {
		return http.StatusUnauthorized, nil
	}
	// The resumable API enforces the declared session size in Create.
	// Direct uploads and editor writes also need a streaming limit when
	// Content-Length is absent.
	if c.MaxUploadBytes > 0 && (r.Method == http.MethodPost || r.Method == http.MethodPut) && tokenRoute(apiPath(r, d), "/api/resources") {
		if r.ContentLength > c.MaxUploadBytes {
			return http.StatusRequestEntityTooLarge, nil
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, c.MaxUploadBytes)
		}
	}
	restrictCredential(d, &c)
	return 0, nil
}

var errTokenRate = errors.New("API token request rate exceeded")
var tokensHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if d.apiCredential != nil {
		return http.StatusForbidden, nil
	}
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	w.Header().Set("Cache-Control", "no-store")
	id := mux.Vars(r)["id"]
	if r.Method == http.MethodGet {
		out := []apiCredential{}
		e := d.features.m.journal.View(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte("api-tokens-v1")).ForEach(func(k, _ []byte) error {
				c, e := loadCredential(tx, string(k))
				if e != nil {
					return e
				}
				if c.Owner == d.user.ID {
					out = append(out, c)
				}
				return nil
			})
		})
		if e != nil {
			return errToStatus(e), e
		}
		return renderJSON(w, r, map[string]any{"items": out, "maxRequestsMinute": policyConfig(d).TokenRequestsMinute})
	}
	if r.Method == http.MethodDelete {
		e := d.features.m.journal.Update(func(tx *bolt.Tx) error {
			c, e := loadCredential(tx, id)
			if e != nil {
				return e
			}
			if c.Owner != d.user.ID {
				return os.ErrNotExist
			}
			c.Revoked = true
			return putJSON(tx, "api-tokens-v1", id, diskToken(c))
		})
		if e != nil {
			return errToStatus(e), e
		}
		d.features.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: "token_revoked", Message: id})
		return http.StatusNoContent, nil
	}
	var input apiCredential
	if e := decodeBody(w, r, &input); e != nil {
		return http.StatusBadRequest, e
	}
	c, secret, e := d.features.newCredential(d, input)
	if e != nil {
		return errToStatus(e), e
	}
	w.WriteHeader(http.StatusCreated)
	return renderJSON(w, r, map[string]any{"credential": c, "token": secret})
})

func credentialPaths(d *data, paths ...string) bool {
	if d.apiCredential == nil {
		return true
	}
	for _, p := range paths {
		if !insidePath(d.apiCredential.Path, filepath.Clean("/"+p)) {
			return false
		}
	}
	return true
}
func (c apiCredential) String() string { return fmt.Sprintf("API credential %s (%s)", c.ID, c.Name) }

// Workers reconstruct the exact credential boundary that admitted the work.
// This also rechecks revocation/expiry, password changes and folder replacement.
func bindStoredCredential(d *data, journal *bolt.DB, id string) error {
	var c apiCredential
	if e := journal.View(func(tx *bolt.Tx) error { var e error; c, e = loadCredential(tx, id); return e }); e != nil {
		return os.ErrPermission
	}
	if credentialStatus(d, &c) != 0 {
		return os.ErrPermission
	}
	restrictCredential(d, &c)
	return nil
}

// Workers and HTTP requests must validate the same live owner and directory.
func credentialStatus(d *data, c *apiCredential) int {
	if c.Revoked || !time.Now().Before(c.Expires) || d.user.ID != c.Owner || !sameScope(d, c.Root) || credentialHash(d.user.Password) != c.Password {
		return http.StatusUnauthorized
	}
	if !d.CheckRules(c.Path) {
		return http.StatusForbidden
	}
	info, e := d.user.Fs.Stat(c.Path)
	if e != nil || !info.IsDir() || c.Identity != "" && c.Identity != files.StableIdentity(info) {
		return http.StatusForbidden
	}
	return 0
}
func restrictCredential(d *data, c *apiCredential) {
	u := userCopy(d.user)
	d.user = u
	d.apiCredential = c
	u.Perm.Admin = false
	u.Perm.Download = u.Perm.Download && tokenHas(c, "read")
	u.Perm.Create = u.Perm.Create && (tokenHas(c, "upload") || tokenHas(c, "write"))
	u.Perm.Modify = u.Perm.Modify && tokenHas(c, "write")
	u.Perm.Rename = u.Perm.Rename && tokenHas(c, "write")
	u.Perm.Delete = u.Perm.Delete && tokenHas(c, "delete")
	u.Perm.Share = u.Perm.Share && tokenHas(c, "share")
	u.Perm.Execute = false
	u.Fs = files.WithBoundary(u.Fs, c.Path)
}

// A direct upload can take hours. Re-read the owner, credential, folder and
// permissions after scanning, just before allowing staged bytes to publish.
func (f *featureRuntime) recheckTokenWrite(d *data, path string, replacing bool) error {
	current, err := f.ownerData(d.user.ID, scopeOf(d))
	if err != nil {
		return err
	}
	if err = bindStoredCredential(current, f.m.journal, d.apiCredential.ID); err != nil {
		return err
	}
	if !current.CheckRules(path) || !current.user.Perm.Create || (replacing && !current.user.Perm.Modify) {
		return os.ErrPermission
	}
	return nil
}
