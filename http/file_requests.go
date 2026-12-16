package fbhttp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

type FileRequest struct {
	ID                    string    `json:"id"`
	Owner                 uint      `json:"owner"`
	Title                 string    `json:"title"`
	Destination           string    `json:"destination"`
	Expires               time.Time `json:"expires"`
	Created               time.Time `json:"created"`
	Revoked               bool      `json:"revoked"`
	MaxBytes              int64     `json:"maxBytes"`
	MaxFileBytes          int64     `json:"maxFileBytes"`
	MaxFiles              int       `json:"maxFiles"`
	ReceivedBytes         int64     `json:"receivedBytes"`
	ReservedBytes         int64     `json:"reservedBytes"`
	ReceivedFiles         int       `json:"receivedFiles"`
	ReservedFiles         int       `json:"reservedFiles"`
	Generation            int       `json:"generation"`
	AllowedExtensions     []string  `json:"allowedExtensions"`
	Hash, Scope, Identity string    `json:"-"`
	Window                int64     `json:"-"`
	Count                 int       `json:"-"`
}
type diskRequest struct {
	FileRequest
	Hash, Scope, Identity string
	Window                int64
	Count                 int
}
type requestUpload struct {
	RequestID, Seal string
	Generation      int
	ID, Name        string
	Length          int64
	State           string
	Created         time.Time
}

func newInboxSecret() (string, error) {
	var b [32]byte
	_, err := rand.Read(b[:])
	return hex.EncodeToString(b[:]), err
}

func requestDisk(v FileRequest) diskRequest {
	return diskRequest{v, v.Hash, v.Scope, v.Identity, v.Window, v.Count}
}
func loadRequest(tx *bolt.Tx, id string) (FileRequest, error) {
	var raw diskRequest
	e := getJSON(tx, "requests-v1", id, &raw)
	v := raw.FileRequest
	if v.AllowedExtensions == nil {
		v.AllowedExtensions = []string{}
	}
	v.Hash = raw.Hash
	v.Scope = raw.Scope
	v.Identity = raw.Identity
	v.Window = raw.Window
	v.Count = raw.Count
	return v, e
}
func (f *featureRuntime) newRequest(d *data, input FileRequest) (FileRequest, string, error) {
	if d.apiCredential != nil || !d.user.Perm.Create || !d.user.Perm.Share {
		return input, "", os.ErrPermission
	}
	input.Title = strings.TrimSpace(input.Title)
	if input.Title == "" || len(input.Title) > 160 {
		return input, "", os.ErrInvalid
	}
	input.Destination = filepath.ToSlash(filepath.Clean("/" + input.Destination))
	if !d.CheckRules(input.Destination) {
		return input, "", os.ErrPermission
	}
	info, e := d.user.Fs.Stat(input.Destination)
	if e != nil || !info.IsDir() {
		return input, "", os.ErrInvalid
	}
	cfg := policyConfig(d)
	now := time.Now().UTC()
	if input.Expires.IsZero() {
		input.Expires = now.Add(time.Duration(cfg.RequestDays) * 24 * time.Hour)
	}
	if !input.Expires.After(now) || input.Expires.After(now.Add(365*24*time.Hour)) {
		return input, "", os.ErrInvalid
	}
	if input.MaxBytes <= 0 || input.MaxFileBytes < 0 || input.MaxFiles < 1 || input.MaxFiles > 100000 {
		return input, "", os.ErrInvalid
	}
	if input.MaxFileBytes == 0 {
		input.MaxFileBytes = cfg.RequestFileBytes
	}
	input.MaxFileBytes = min(input.MaxFileBytes, input.MaxBytes)
	if len(input.AllowedExtensions) > 128 {
		return input, "", os.ErrInvalid
	}
	if input.AllowedExtensions == nil {
		input.AllowedExtensions = []string{}
	}
	for i, ext := range input.AllowedExtensions {
		ext = strings.ToLower(strings.TrimSpace(ext))
		if ext == "" || len(ext) > 32 || strings.ContainsAny(ext, "/\\\x00 ") {
			return input, "", os.ErrInvalid
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		input.AllowedExtensions[i] = ext
	}
	id, e := randomUploadID()
	if e != nil {
		return input, "", e
	}
	secret, e := newInboxSecret()
	if e != nil {
		return input, "", e
	}
	input.ID = id
	input.Owner = d.user.ID
	input.Scope = scopeOf(d)
	input.Identity = files.StableIdentity(info)
	input.Created = now
	input.Hash = credentialHash(secret)
	input.Generation = 1
	input.ReceivedBytes = 0
	input.ReservedBytes = 0
	input.ReceivedFiles = 0
	input.ReservedFiles = 0
	input.Revoked = false
	e = f.m.journal.Update(func(tx *bolt.Tx) error {
		if tx.Bucket([]byte("requests-v1")).Stats().KeyN >= 10000 {
			return files.ErrCapacity
		}
		return putJSON(tx, "requests-v1", id, requestDisk(input))
	})
	if e != nil {
		return input, "", e
	}
	f.activity(Activity{Owner: d.user.ID, Scope: scopeOf(d), Kind: "request_created", Path: input.Destination, Message: input.Title})
	return input, id + "." + secret, nil
}
func requestVisible(d *data, v FileRequest) bool {
	return (v.Owner == d.user.ID || d.user.Perm.Admin) && sameScope(d, v.Scope) && d.CheckRules(v.Destination)
}

var requestsHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if e := requireRuntime(d); e != nil {
		return http.StatusServiceUnavailable, e
	}
	w.Header().Set("Cache-Control", "no-store")
	if d.apiCredential != nil || !d.user.Perm.Share {
		return http.StatusForbidden, nil
	}
	id := mux.Vars(r)["id"]
	if r.Method == http.MethodGet {
		if id != "" {
			var v FileRequest
			e := d.features.m.journal.View(func(tx *bolt.Tx) error { var e error; v, e = loadRequest(tx, id); return e })
			if e != nil || !requestVisible(d, v) {
				return http.StatusNotFound, nil
			}
			rows := []map[string]any{}
			limit := pageSize(r, 100)
			next := ""
			cursor := r.URL.Query().Get("cursor")
			e = d.features.m.journal.View(func(tx *bolt.Tx) error {
				c := tx.Bucket([]byte("request-uploads-v1")).Cursor()
				k, b := c.First()
				if cursor != "" {
					k, b = c.Seek([]byte(cursor))
					if string(k) == cursor {
						k, b = c.Next()
					}
				}
				for ; k != nil; k, b = c.Next() {
					var row requestUpload
					if e := json.Unmarshal(b, &row); e != nil {
						return e
					}
					if row.RequestID != id {
						continue
					}
					if len(rows) == limit {
						next = rows[len(rows)-1]["id"].(string)
						break
					}
					status := row.State
					if data := tx.Bucket(uploadBucket).Get(k); data != nil {
						var upload uploadRecord
						if json.Unmarshal(data, &upload) == nil {
							status = upload.Status
						}
					}
					rows = append(rows, map[string]any{"id": row.ID, "name": row.Name, "length": row.Length, "state": status, "created": row.Created})
				}
				return nil
			})
			if e != nil {
				return errToStatus(e), e
			}
			return renderJSON(w, r, map[string]any{"request": v, "items": rows, "nextCursor": next})
		}
		items := []FileRequest{}
		e := d.features.m.journal.View(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte("requests-v1")).ForEach(func(k, _ []byte) error {
				v, e := loadRequest(tx, string(k))
				if e != nil {
					return e
				}
				if requestVisible(d, v) {
					items = append(items, v)
				}
				return nil
			})
		})
		if e != nil {
			return errToStatus(e), e
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Created.After(items[j].Created) })
		return renderJSON(w, r, items)
	}
	if id == "" {
		var input FileRequest
		if e := decodeBody(w, r, &input); e != nil {
			return http.StatusBadRequest, e
		}
		v, capability, e := d.features.newRequest(d, input)
		if e != nil {
			return errToStatus(e), e
		}
		w.WriteHeader(http.StatusCreated)
		return renderJSON(w, r, map[string]any{"request": v, "link": strings.TrimRight(d.server.BaseURL, "/") + "/request/" + capability})
	}
	var v FileRequest
	e := d.features.m.journal.View(func(tx *bolt.Tx) error { var e error; v, e = loadRequest(tx, id); return e })
	if e != nil || !requestVisible(d, v) {
		return http.StatusNotFound, nil
	}
	revoke := r.Method == http.MethodDelete
	secret := ""
	if !revoke {
		secret, e = newInboxSecret()
		if e != nil {
			return http.StatusInternalServerError, e
		}
	}
	m := d.features.m
	// Rotation and revocation are serialized against final publication, but
	// never against a guest waiting for the next chunk or an antivirus scan.
	m.requestGate.Lock()
	e = m.journal.Update(func(tx *bolt.Tx) error {
		current, err := loadRequest(tx, id)
		if err != nil {
			return err
		}
		current.Revoked = revoke
		if !revoke {
			current.Hash = credentialHash(secret)
			current.Generation++
			current.Window, current.Count = 0, 0
			if !time.Now().Before(current.Expires) {
				current.Expires = time.Now().Add(time.Duration(policyConfig(d).RequestDays) * 24 * time.Hour)
			}
		}
		return putJSON(tx, "requests-v1", id, requestDisk(current))
	})
	m.requestGate.Unlock()
	if e != nil {
		return errToStatus(e), e
	}
	m.expireUploads(id)
	if revoke {
		return http.StatusOK, nil
	}
	e = m.journal.View(func(tx *bolt.Tx) error { var err error; v, err = loadRequest(tx, id); return err })
	if e != nil {
		return errToStatus(e), e
	}
	if v.Revoked || v.Hash != credentialHash(secret) {
		return http.StatusConflict, nil
	}
	return renderJSON(w, r, map[string]any{"request": v, "link": strings.TrimRight(d.server.BaseURL, "/") + "/request/" + id + "." + secret})
})

func (v FileRequest) active(owner uint, scope, path string, generation int) bool {
	return !v.Revoked && time.Now().Before(v.Expires) && v.Owner == owner && v.Scope == scope && v.Generation == generation && insidePath(v.Destination, path)
}

func (v FileRequest) checkAdmission(owner uint, scope, path string, generation int, length int64) error {
	if !v.active(owner, scope, path, generation) {
		return os.ErrPermission
	}
	if length > v.MaxFileBytes || length > v.MaxBytes-v.ReceivedBytes-v.ReservedBytes || v.ReceivedFiles+v.ReservedFiles >= v.MaxFiles {
		return files.ErrCapacity
	}
	return nil
}

// Validate both rows in a single transaction. Earlier journals only recorded
// the link generation on the request-upload row.
func validRequestSession(tx *bolt.Tx, r uploadRecord) (FileRequest, error) {
	request, err := loadRequest(tx, r.RequestID)
	if err != nil {
		return FileRequest{}, err
	}
	var session requestUpload
	if err = getJSON(tx, "request-uploads-v1", r.ID, &session); err != nil {
		return FileRequest{}, err
	}
	if session.RequestID != r.RequestID || session.Seal != r.PublicSealHash || session.ID != r.ID || (r.RequestGeneration != 0 && r.RequestGeneration != session.Generation) || !request.active(r.OwnerID, r.Scope, r.Path, session.Generation) {
		return FileRequest{}, os.ErrPermission
	}
	return request, nil
}

func updateRequestAccounting(tx *bolt.Tx, r uploadRecord) error {
	if r.RequestID == "" {
		return nil
	}
	request, e := loadRequest(tx, r.RequestID)
	if e != nil {
		return e
	}
	var row requestUpload
	err := getJSON(tx, "request-uploads-v1", r.ID, &row)
	if os.IsNotExist(err) {
		if err := request.checkAdmission(r.OwnerID, r.Scope, r.Path, r.RequestGeneration, r.Length); err != nil {
			return err
		}
		row = requestUpload{RequestID: r.RequestID, Seal: r.PublicSealHash, Generation: request.Generation, ID: r.ID, Name: r.Name, Length: r.Length, State: "reserved", Created: r.CreatedAt}
		request.ReservedBytes += r.Length
		request.ReservedFiles++
	} else if err != nil {
		return err
	}
	if row.RequestID != r.RequestID {
		return os.ErrPermission
	}
	if row.State == "reserved" && r.Status == "ready" {
		request.ReservedBytes -= row.Length
		request.ReservedFiles--
		request.ReceivedBytes += row.Length
		request.ReceivedFiles++
		row.State = "received"
	}
	if row.State == "reserved" && (r.Status == "cancelled" || r.Status == "expired" || r.Status == "rejected") {
		request.ReservedBytes -= row.Length
		request.ReservedFiles--
		row.State = "cancelled"
	}
	if e = putJSON(tx, "request-uploads-v1", r.ID, row); e != nil {
		return e
	}
	return putJSON(tx, "requests-v1", r.RequestID, requestDisk(request))
}
func publicRequestData(w http.ResponseWriter, r *http.Request, d *data) (FileRequest, *data, int) {
	if d.features == nil {
		return FileRequest{}, nil, http.StatusServiceUnavailable
	}
	parts := strings.Split(mux.Vars(r)["cap"], ".")
	if len(parts) != 2 || !validUploadID(parts[0]) || len(parts[1]) != 64 {
		return FileRequest{}, nil, http.StatusNotFound
	}
	var v FileRequest
	e := d.features.m.journal.Update(func(tx *bolt.Tx) error {
		var e error
		v, e = loadRequest(tx, parts[0])
		if e != nil {
			return e
		}
		if v.Revoked || time.Now().After(v.Expires) || subtle.ConstantTimeCompare([]byte(v.Hash), []byte(credentialHash(parts[1]))) != 1 {
			return os.ErrPermission
		}
		window := time.Now().Unix() / 60
		if window != v.Window {
			v.Window = window
			v.Count = 0
		}
		if v.Count >= 240 {
			return errTokenRate
		}
		v.Count++
		return putJSON(tx, "requests-v1", v.ID, requestDisk(v))
	})
	if errors.Is(e, errTokenRate) {
		w.Header().Set("Retry-After", "60")
		return v, nil, http.StatusTooManyRequests
	}
	if e != nil {
		return v, nil, http.StatusGone
	}
	owner, e := d.features.ownerData(v.Owner, v.Scope)
	if e != nil || bindRequestOwner(owner, v) != nil {
		return v, nil, http.StatusGone
	}
	return v, owner, 0
}

// Apply the same current authorization and filesystem boundary on every guest
// request and whenever a worker reconstructs a session after a restart.
func bindRequestOwner(owner *data, v FileRequest) error {
	if owner.user.ID != v.Owner || !sameScope(owner, v.Scope) || !owner.user.Perm.Create || !owner.user.Perm.Share || !owner.CheckRules(v.Destination) {
		return os.ErrPermission
	}
	info, e := owner.user.Fs.Stat(v.Destination)
	if e != nil || !info.IsDir() || v.Identity != "" && v.Identity != files.StableIdentity(info) {
		return os.ErrPermission
	}
	owner.capabilityPath = v.Destination
	owner.user.Perm.Download = false
	owner.user.Perm.Modify = false
	owner.user.Perm.Delete = false
	owner.user.Perm.Share = false
	owner.user.Perm.Execute = false
	owner.user.Perm.Rename = false
	owner.user.Perm.Admin = false
	owner.user.Fs = files.WithBoundary(owner.user.Fs, v.Destination)
	return nil
}

var publicRequestInfo = func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	w.Header().Set("Cache-Control", "no-store")
	v, _, status := publicRequestData(w, r, d)
	if status != 0 {
		return status, nil
	}
	return renderJSON(w, r, map[string]any{"id": v.ID, "title": v.Title, "expires": v.Expires, "maxBytes": v.MaxBytes, "remainingBytes": max(0, v.MaxBytes-v.ReceivedBytes-v.ReservedBytes), "maxFileBytes": v.MaxFileBytes, "maxFiles": v.MaxFiles, "remainingFiles": max(0, v.MaxFiles-v.ReceivedFiles-v.ReservedFiles), "allowedExtensions": v.AllowedExtensions})
}

func safeInboxName(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" || !utf8.ValidString(name) || files.IsPrivatePath(name) || len(name) > 4096 || strings.Count(name, "/") >= 256 || strings.HasPrefix(name, "/") || strings.ContainsRune(name, 0) {
		return "", os.ErrInvalid
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || len(part) > 255 || part == "." || part == ".." {
			return "", os.ErrInvalid
		}
	}
	return name, nil
}

var publicRequestUpload = func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !beginTus(w, r) {
		return http.StatusPreconditionFailed, nil
	}
	v, owner, status := publicRequestData(w, r, d)
	if status != 0 {
		return status, nil
	}
	setHeaders := func(info UploadInfo) {
		if v.Expires.Before(info.ExpiresAt) {
			info.ExpiresAt = v.Expires
		}
		uploadInfoHeaders(w, info)
	}
	upload := mux.Vars(r)["upload"]
	if upload == "" {
		if r.Method != http.MethodPost {
			return http.StatusMethodNotAllowed, nil
		}
		metadata, e := uploadMetadata(r)
		if e != nil {
			return http.StatusBadRequest, nil
		}
		name := r.URL.Query().Get("filename")
		if name == "" {
			name = metadata["filename"]
		}
		name, e = safeInboxName(name)
		if e != nil {
			return http.StatusBadRequest, nil
		}
		if len(v.AllowedExtensions) > 0 {
			allowed := false
			ext := strings.ToLower(filepath.Ext(name))
			for _, a := range v.AllowedExtensions {
				if a == ext {
					allowed = true
				}
			}
			if !allowed {
				return http.StatusUnsupportedMediaType, nil
			}
		}
		length, e := getUploadLength(r)
		if e != nil {
			return http.StatusBadRequest, nil
		}
		seal, e := newInboxSecret()
		if e != nil {
			return http.StatusInternalServerError, nil
		}
		if key := r.Header.Get("Idempotency-Key"); key != "" {
			if len(key) > 128 {
				return http.StatusBadRequest, nil
			}
			owner.idempotency = credentialHash(v.ID + ":" + strconv.Itoa(v.Generation) + ":" + key)
			mac := hmac.New(sha256.New, []byte(mux.Vars(r)["cap"]))
			_, _ = mac.Write([]byte(key))
			seal = hex.EncodeToString(mac.Sum(nil))
		}
		info, e := d.features.m.Create(owner, filepath.Join(v.Destination, name), length, false, metadata["modified"], metadata["sha256"], UploadOptions{RequestID: v.ID, RequestGeneration: v.Generation, PublicSealHash: credentialHash(seal), KeepBoth: true})
		if e != nil {
			return uploadStatus(e), nil
		}
		location := strings.TrimRight(d.server.BaseURL, "/") + "/api/requests/public/" + mux.Vars(r)["cap"] + "/uploads/" + info.ID + "." + seal
		w.Header().Set("Location", location)
		setHeaders(info)
		return http.StatusCreated, nil
	}
	parts := strings.Split(upload, ".")
	if len(parts) != 2 || !validUploadID(parts[0]) || len(parts[1]) != 64 {
		return http.StatusNotFound, nil
	}
	id := parts[0]
	var session requestUpload
	e := d.features.m.journal.View(func(tx *bolt.Tx) error { return getJSON(tx, "request-uploads-v1", id, &session) })
	if e != nil || session.RequestID != v.ID || session.Generation != v.Generation || subtle.ConstantTimeCompare([]byte(session.Seal), []byte(credentialHash(parts[1]))) != 1 {
		return http.StatusNotFound, nil
	}
	if r.Method == http.MethodDelete {
		e = d.features.m.Cancel(id, owner)
		if e != nil {
			return uploadStatus(e), nil
		}
		return http.StatusNoContent, nil
	}
	var info UploadInfo
	if r.Method == http.MethodPatch {
		if r.Header.Get("Content-Type") != "application/offset+octet-stream" {
			return http.StatusUnsupportedMediaType, nil
		}
		offset, e := getUploadOffset(r)
		if e != nil {
			return http.StatusBadRequest, nil
		}
		if r.ContentLength > 32<<20 {
			return http.StatusRequestEntityTooLarge, nil
		}
		r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
		defer r.Body.Close()
		info, e = d.features.m.Patch(id, owner, offset, r.Body, r.ContentLength)
		setHeaders(info)
		if e != nil {
			if errors.Is(e, ErrUploadBusy) {
				w.Header().Set("Retry-After", "1")
			}
			return uploadStatus(e), nil
		}
		return http.StatusNoContent, nil
	}
	if r.Method == http.MethodPost {
		switch mux.Vars(r)["action"] {
		case "pause":
			info, e = d.features.m.Pause(id, owner, false)
		case "resume":
			info, e = d.features.m.Pause(id, owner, true)
		case "retry":
			info, e = d.features.m.Retry(id, owner)
		default:
			return http.StatusNotFound, nil
		}
	} else {
		info, e = d.features.m.Info(id, owner)
	}
	if e != nil {
		return uploadStatus(e), nil
	}
	if v.Expires.Before(info.ExpiresAt) {
		info.ExpiresAt = v.Expires
	}
	uploadInfoHeaders(w, info)
	if r.Method == http.MethodHead {
		if info.Status == "cancelled" || info.Status == "expired" || time.Now().After(info.ExpiresAt) {
			return http.StatusGone, nil
		}
		return http.StatusNoContent, nil
	}
	info.Path = ""
	info.Name = ""
	if info.Status == "failed" || info.Status == "infected" || info.Status == "rejected" {
		info.Message = "Upload " + info.Status + "; the request owner can review it"
		info.Scan.Message = info.Message
	}
	return renderJSON(w, r, info)
}

func (m *UploadManager) requestStillValid(r uploadRecord, d *data) error {
	if r.RequestID == "" {
		return nil
	}
	var request FileRequest
	err := m.journal.View(func(tx *bolt.Tx) error {
		var err error
		request, err = validRequestSession(tx, r)
		return err
	})
	if err != nil {
		return err
	}
	return bindRequestOwner(d, request)
}
