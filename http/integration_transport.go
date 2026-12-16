package fbhttp

import (
	"net/http"
	"net/url"
	"strings"
)

// Redirects must neither disclose credentials on another origin nor change
// mutation requests into successful GETs at a login page. Never replay a POST.
func integrationRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 || len(via) >= 5 || req.URL.User != nil ||
		via[0].Method != req.Method || (req.Method != http.MethodGet && req.Method != http.MethodHead) ||
		!sameURLOrigin(via[0].URL.String(), req.URL.String()) {
		return http.ErrUseLastResponse
	}
	return nil
}

func validIntegrationBase(u *url.URL) bool {
	return u != nil && (u.Scheme == "http" || u.Scheme == "https") &&
		u.Hostname() != "" && u.User == nil && u.RawQuery == "" &&
		!u.ForceQuery && u.Fragment == "" && !strings.Contains(u.Path, "\\")
}
