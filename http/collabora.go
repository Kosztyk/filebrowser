package fbhttp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	gopath "path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/filebrowser/filebrowser/v2/settings"
)

const defaultCollaboraTokenTTL = 2 * time.Hour

var collaboraPlaceholder = regexp.MustCompile(`<[^>]+>`)

var collaboraOfficeExtensions = map[string]struct{}{
	"doc": {}, "docx": {}, "docm": {}, "dot": {}, "dotx": {}, "odt": {}, "ott": {}, "rtf": {},
	"xls": {}, "xlsx": {}, "xlsm": {}, "xlt": {}, "xltx": {}, "ods": {}, "ots": {}, "csv": {},
	"ppt": {}, "pptx": {}, "pptm": {}, "pot": {}, "potx": {}, "odp": {}, "otp": {},
	"vsd": {}, "vsdx": {}, "odg": {}, "pdf": {},
}

type collaboraOpenResponse struct {
	URL      string `json:"url"`
	FileID   string `json:"fileID"`
	CanWrite bool   `json:"canWrite"`
	Name     string `json:"name"`
}

type collaboraTestRequest struct {
	Collabora settings.Collabora `json:"collabora"`
}

type collaboraTestResponse struct {
	OK     bool                 `json:"ok"`
	Checks []collaboraTestCheck `json:"checks"`
}

type collaboraTestCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type collaboraDiscovery struct {
	serverVersion string
	Apps          []collaboraDiscoveryApp `xml:"net-zone>app"`
}

type collaboraDiscoveryApp struct {
	Name    string                     `xml:"name,attr"`
	Actions []collaboraDiscoveryAction `xml:"action"`
}

type collaboraDiscoveryAction struct {
	Ext      string `xml:"ext,attr"`
	Name     string `xml:"name,attr"`
	URLSrc   string `xml:"urlsrc,attr"`
	Requires string `xml:"requires,attr"`
}

type wopiTokenClaims struct {
	Account  string `json:"account"`
	Session  string `json:"session,omitempty"`
	UserID   uint   `json:"uid"`
	Path     string `json:"path"`
	FileID   string `json:"fid"`
	CanWrite bool   `json:"can_write"`
	jwt.RegisteredClaims
}

var collaboraTestHandler = withAdmin(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	req := &collaboraTestRequest{}
	if err := decodeBody(w, r, req); err != nil {
		return http.StatusBadRequest, err
	}

	cfg := req.Collabora
	if cfg.WOPISecret == savedSecret {
		cfg.WOPISecret = d.collaboraConfig().WOPISecret
	}
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	cfg.PublicURL = strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	cfg.InternalURL = strings.TrimRight(strings.TrimSpace(cfg.InternalURL), "/")
	cfg.WOPISecret = strings.TrimSpace(cfg.WOPISecret)
	cfg.TokenTTL = strings.TrimSpace(cfg.TokenTTL)
	if cfg.TokenTTL == "" {
		cfg.TokenTTL = "2h"
	}

	checks := make([]collaboraTestCheck, 0, 8)
	add := func(name, status, message string) {
		checks = append(checks, collaboraTestCheck{Name: name, Status: status, Message: message})
	}

	if !cfg.Enabled {
		add("enabled", "warning", "Collabora integration is disabled. Enable it before testing document editing.")
	} else {
		add("enabled", "success", "Collabora integration is enabled.")
	}

	collaboraURL, err := url.Parse(cfg.URL)
	if err != nil || !validIntegrationBase(collaboraURL) {
		add("collabora_url", "error", "Collabora URL must be a valid absolute URL, for example http://collabora.lan:9980.")
		return renderCollaboraTest(w, r, checks), nil
	}
	add("collabora_url", "success", "Collabora URL format is valid: "+cfg.URL)

	validExternal := validateCollaboraBaseURL("external_url", "External File Browser URL", cfg.PublicURL, false, add)
	validInternal := validateCollaboraBaseURL("internal_url", "Internal File Browser URL", cfg.InternalURL, true, add)
	if !validExternal && !validInternal {
		add("wopi_urls", "error", "At least one File Browser WOPI URL must be configured. Set External File Browser URL, Internal File Browser URL, or both.")
		return renderCollaboraTest(w, r, checks), nil
	}

	selectedWOPIURL := selectCollaboraWOPIBaseURL(cfg, r, d)
	if selectedWOPIURL != "" {
		add("selected_wopi_url", "success", "For this request File Browser would use WOPI URL: "+selectedWOPIURL)
	}

	if strings.TrimSpace(cfg.WOPISecret) == "" {
		add("wopi_secret", "warning", "WOPI token secret is empty. File Browser will fall back to the instance key, but a dedicated long random secret is recommended.")
	} else if len(cfg.WOPISecret) < 32 {
		add("wopi_secret", "warning", "WOPI token secret is set but short. Use a long random value, for example openssl rand -hex 32.")
	} else {
		add("wopi_secret", "success", "WOPI token secret is set.")
	}

	if ttl, err := time.ParseDuration(cfg.TokenTTL); err != nil || ttl <= 0 {
		add("token_ttl", "error", "WOPI token lifetime is invalid. Use a Go duration such as 2h, 30m, or 1h30m.")
	} else {
		add("token_ttl", "success", "WOPI token lifetime is valid: "+cfg.TokenTTL)
	}

	discovery, err := fetchCollaboraDiscovery(r.Context(), cfg.URL)
	if err != nil {
		add("discovery", "error", err.Error())
		return renderCollaboraTest(w, r, checks), nil
	}
	add("discovery", "success", "Collabora /hosting/discovery is reachable and returned valid XML.")

	required := []string{"docx", "xlsx", "pptx"}
	missing := make([]string, 0)
	for _, ext := range required {
		if !collaboraDiscoveryHasAction(discovery, ext) {
			missing = append(missing, ext)
		}
	}
	if len(missing) > 0 {
		add("office_actions", "error", "Missing Collabora edit/view actions for: "+strings.Join(missing, ", "))
	} else {
		add("office_actions", "success", "Collabora discovery contains actions for docx, xlsx, and pptx.")
	}

	if validExternal {
		probeCollaboraWOPIURL(r.Context(), "external", cfg.PublicURL, add)
	}
	if validInternal {
		probeCollaboraWOPIURL(r.Context(), "internal", cfg.InternalURL, add)
	}
	return renderCollaboraTest(w, r, checks), nil
})

func renderCollaboraTest(w http.ResponseWriter, r *http.Request, checks []collaboraTestCheck) int {
	ok := true
	for _, check := range checks {
		if check.Status != "success" {
			ok = false
			break
		}
	}
	_, _ = renderJSON(w, r, collaboraTestResponse{OK: ok, Checks: checks})
	return 0
}

func collaboraDiscoveryHasAction(discovery *collaboraDiscovery, ext string) bool {
	for _, app := range discovery.Apps {
		for _, action := range app.Actions {
			if strings.EqualFold(action.Ext, ext) && action.URLSrc != "" && (strings.EqualFold(action.Name, "edit") || strings.EqualFold(action.Name, "view")) {
				return true
			}
		}
	}
	return false
}

var collaboraOpenHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	cfg := d.collaboraConfig()
	if !cfg.Enabled || strings.TrimSpace(cfg.URL) == "" {
		return http.StatusNotFound, errors.New("collabora integration is disabled")
	}

	if !d.user.Perm.Download || d.apiCredential != nil {
		return http.StatusForbidden, nil
	}

	filePath := gopath.Clean("/" + strings.TrimPrefix(r.URL.Query().Get("path"), "/"))
	if filePath == "/" || !d.Check(filePath) {
		return http.StatusForbidden, nil
	}

	info, err := d.user.Fs.Stat(filePath)
	if err != nil {
		return errToStatus(err), err
	}
	if info.IsDir() {
		return http.StatusBadRequest, errors.New("collabora can only open files")
	}

	ext := strings.TrimPrefix(strings.ToLower(gopath.Ext(filePath)), ".")
	if !isCollaboraOfficeExtension(ext) {
		return http.StatusBadRequest, fmt.Errorf("unsupported office extension: %s", ext)
	}

	canWrite := d.user.Perm.Modify
	fileID := wopiFileID(d.user.ID, filePath)
	wopiBaseURL := selectCollaboraWOPIBaseURL(cfg, r, d)
	if callback, err := url.Parse(wopiBaseURL); err != nil || !validIntegrationBase(callback) {
		return http.StatusBadRequest, errors.New("configure a valid internal or public File Browser WOPI URL")
	}
	wopiSrc := strings.TrimRight(wopiBaseURL, "/") + "/wopi/files/" + url.PathEscape(fileID)

	action, err := collaboraActionForExt(r.Context(), cfg.URL, ext, canWrite)
	if err != nil {
		return http.StatusBadGateway, err
	}

	canWrite = canWrite && strings.EqualFold(action.Name, "edit")
	ttl := collaboraTokenTTL(cfg.TokenTTL)
	token, expiresAt, err := createWOPIToken(d, d.user.ID, filePath, fileID, canWrite, ttl)
	if err != nil {
		return http.StatusInternalServerError, err
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	editorURL := buildCollaboraActionURL(action.URLSrc, wopiSrc, token, expiresAt, canWrite)
	return renderJSON(w, r, collaboraOpenResponse{
		URL:      editorURL,
		FileID:   fileID,
		CanWrite: canWrite,
		Name:     info.Name(),
	})
})

func isCollaboraOfficeExtension(ext string) bool {
	_, ok := collaboraOfficeExtensions[strings.TrimPrefix(strings.ToLower(ext), ".")]
	return ok
}

func collaboraTokenTTL(raw string) time.Duration {
	if strings.TrimSpace(raw) == "" {
		return defaultCollaboraTokenTTL
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return defaultCollaboraTokenTTL
	}
	return d
}

// Do not place account details or a reusable password hash in the editor URL.
func wopiAccount(d *data) string {
	mac := hmac.New(sha256.New, d.settings.Key)
	_ = json.NewEncoder(mac).Encode([]any{"wopi-v1", d.user.ID, d.user.Username, d.user.Password, scopeOf(d), d.collaboraConfig().URL})
	return hex.EncodeToString(mac.Sum(nil))
}

func createWOPIToken(d *data, userID uint, filePath, fileID string, canWrite bool, ttl time.Duration) (string, time.Time, error) {
	now := time.Now().UTC()
	expiresAt := sessionExpiry(d, now.Add(ttl))
	claims := wopiTokenClaims{
		Account:  wopiAccount(d),
		Session:  d.sessionID,
		UserID:   userID,
		Path:     filePath,
		FileID:   fileID,
		CanWrite: canWrite,
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			Subject:   fmt.Sprintf("%d:%s", userID, filePath),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(wopiSigningKey(d))
	return signed, expiresAt, err
}

func wopiSigningKey(d *data) []byte {
	cfg := d.collaboraConfig()
	if strings.TrimSpace(cfg.WOPISecret) != "" {
		return []byte(cfg.WOPISecret)
	}
	return d.settings.Key
}

func wopiFileID(userID uint, filePath string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", userID, gopath.Clean("/"+strings.TrimPrefix(filePath, "/")))))
	return hex.EncodeToString(sum[:])
}

func validateCollaboraBaseURL(checkName, label, raw string, optional bool, add func(string, string, string)) bool {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		if optional {
			add(checkName, "warning", label+" is empty. It will not be used for WOPI callbacks.")
		} else {
			add(checkName, "warning", label+" is empty. External/public access will only work if another WOPI URL matches the request.")
		}
		return false
	}

	parsed, err := url.Parse(raw)
	if err != nil || !validIntegrationBase(parsed) {
		add(checkName, "error", label+" must be a valid absolute URL.")
		return false
	}
	add(checkName, "success", label+" format is valid: "+raw)
	return true
}

func probeCollaboraWOPIURL(ctx context.Context, label, raw string, add func(string, string, string)) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return
	}

	wopiProbeURL := raw + "/wopi/files/__collabora_test__?access_token=invalid"
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	probeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, wopiProbeURL, nil)
	if err != nil {
		add("wopi_"+label+"_url", "error", "Could not build "+label+" WOPI probe request: "+err.Error())
		return
	}

	probeRes, err := (&http.Client{CheckRedirect: integrationRedirect}).Do(probeReq)
	if err != nil {
		add("wopi_"+label+"_url", "warning", collaboraLabel(label)+" File Browser URL was not reachable from this server: "+err.Error()+". Collabora must be able to reach this URL when this URL is selected.")
		return
	}
	defer probeRes.Body.Close()

	if probeRes.StatusCode == http.StatusUnauthorized || probeRes.StatusCode == http.StatusNotFound {
		add("wopi_"+label+"_url", "success", collaboraLabel(label)+" File Browser URL reached the WOPI endpoint. Add this URL to Collabora aliasgroup/allowed WOPI hosts: "+raw)
		return
	}

	add("wopi_"+label+"_url", "warning", fmt.Sprintf("%s File Browser URL responded with HTTP %d during WOPI probe. Collabora may still fail if the matching aliasgroup/allowed WOPI host is not set to %s.", collaboraLabel(label), probeRes.StatusCode, raw))
}

func collaboraLabel(label string) string {
	if label == "" {
		return label
	}
	return strings.ToUpper(label[:1]) + label[1:]
}

func selectCollaboraWOPIBaseURL(cfg settings.Collabora, r *http.Request, d *data) string {
	externalURL := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	internalURL := strings.TrimRight(strings.TrimSpace(cfg.InternalURL), "/")
	currentURL := currentFileBrowserURL(d, r)

	if internalURL != "" && sameURLOrigin(currentURL, internalURL) {
		return internalURL
	}
	if externalURL != "" && sameURLOrigin(currentURL, externalURL) {
		return externalURL
	}
	if internalURL != "" && requestLooksInternal(currentURL) {
		return internalURL
	}
	if externalURL != "" {
		return externalURL
	}
	if internalURL != "" {
		return internalURL
	}
	return ""
}

func currentFileBrowserURL(d *data, r *http.Request) string {
	scheme := r.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}

	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}

	return strings.TrimRight(scheme+"://"+host+d.server.BaseURL, "/")
}

func sameURLOrigin(left, right string) bool {
	l, err := url.Parse(strings.TrimSpace(left))
	if err != nil || l.Scheme == "" || l.Host == "" {
		return false
	}
	r, err := url.Parse(strings.TrimSpace(right))
	if err != nil || r.Scheme == "" || r.Host == "" {
		return false
	}
	return strings.EqualFold(l.Scheme, r.Scheme) && strings.EqualFold(normalizedHostPort(l), normalizedHostPort(r))
}

func normalizedHostPort(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

func requestLooksInternal(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}

	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	if strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".home") || strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".internal") {
		return true
	}

	addr, err := netip.ParseAddr(host)
	if err == nil {
		return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
	}

	return false
}

func collaboraActionForExt(ctx context.Context, collaboraURL, ext string, canWrite bool) (collaboraDiscoveryAction, error) {
	discovery, err := fetchCollaboraDiscovery(ctx, collaboraURL)
	if err != nil {
		return collaboraDiscoveryAction{}, err
	}

	wanted := []string{"view"}
	if canWrite {
		wanted = []string{"edit", "view"}
	}

	for _, actionName := range wanted {
		for _, app := range discovery.Apps {
			for _, action := range app.Actions {
				if strings.EqualFold(action.Ext, ext) && strings.EqualFold(action.Name, actionName) && action.URLSrc != "" {
					return action, nil
				}
			}
		}
	}

	available := make([]string, 0)
	for _, app := range discovery.Apps {
		for _, action := range app.Actions {
			if action.Ext != "" {
				available = append(available, action.Ext+":"+action.Name)
			}
		}
	}
	sort.Strings(available)
	return collaboraDiscoveryAction{}, fmt.Errorf("no Collabora action found for extension %q; available actions include: %s", ext, strings.Join(available, ", "))
}

func fetchCollaboraDiscovery(ctx context.Context, collaboraURL string) (*collaboraDiscovery, error) {
	base := strings.TrimRight(strings.TrimSpace(collaboraURL), "/")
	origin, err := url.Parse(base + "/")
	if err != nil || !validIntegrationBase(origin) {
		return nil, errors.New("configure a valid Collabora base HTTP(S) URL without credentials, query, or fragment")
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/hosting/discovery", nil)
	if err != nil {
		return nil, err
	}

	res, err := (&http.Client{CheckRedirect: integrationRedirect}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch Collabora discovery: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("collabora discovery returned HTTP %d", res.StatusCode)
	}

	var discovery collaboraDiscovery
	if err := xml.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&discovery); err != nil {
		return nil, fmt.Errorf("failed to parse Collabora discovery XML: %w", err)
	}
	// Discovery is untrusted metadata. An action receives a live WOPI token.
	// Resolve relative paths and retain actions only on the configured origin.
	rejected, accepted := 0, 0
	for i := range discovery.Apps {
		app := &discovery.Apps[i]
		valid := app.Actions[:0]
		for _, action := range app.Actions {
			raw := strings.TrimSpace(collaboraPlaceholder.ReplaceAllString(action.URLSrc, ""))
			if raw == "" {
				continue
			}
			target, err := origin.Parse(raw)
			if err != nil || target.User != nil || target.Fragment != "" || strings.Contains(raw, "\\") || !sameURLOrigin(origin.String(), target.String()) {
				rejected++
				continue
			}
			action.URLSrc = target.String()
			valid = append(valid, action)
			accepted++
		}
		app.Actions = valid
	}
	if accepted == 0 && rejected > 0 {
		return nil, errors.New("the Collabora discovery response must advertise the configured editor origin. Check server_name and proxy TLS settings")
	}
	discovery.serverVersion = res.Header.Get("X-Collabora-Version")
	return &discovery, nil
}

func buildCollaboraActionURL(urlsrc, wopiSrc, token string, expiresAt time.Time, canWrite bool) string {
	target, err := url.Parse(collaboraPlaceholder.ReplaceAllString(urlsrc, ""))
	if err != nil {
		return ""
	}
	permission := "view"
	if canWrite {
		permission = "edit"
	}

	values := target.Query()
	for key := range values {
		switch strings.ToLower(key) {
		case "wopisrc", "access_token", "access_token_ttl", "permission":
			values.Del(key)
		}
	}
	values.Set("WOPISrc", wopiSrc)
	values.Set("access_token", token)
	values.Set("access_token_ttl", fmt.Sprintf("%d", expiresAt.UnixMilli()))
	values.Set("permission", permission)

	target.RawQuery = values.Encode()
	return target.String()
}
