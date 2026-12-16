package fbhttp

import (
	"net/url"
	"strings"

	"github.com/filebrowser/filebrowser/v2/settings"
)

const cspBoundary = "base-uri 'self'; frame-ancestors 'self'; object-src 'self' blob:; "

func contentSecurityPolicy() string {
	// The API and file content endpoints do not serve executable documents.
	return cspBoundary + "default-src 'self'; script-src 'none'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; worker-src 'self' blob:;"
}

func pageCSP(cfg settings.Collabora, nonce string, captcha bool) string {
	// Vite's feature probe imports a data module. Trust the initiating nonced
	// scripts and their module imports in CSP3 browsers, without enabling inline JS.
	frame := "frame-src 'self' blob:"
	connect := "connect-src 'self' blob: data:"
	if cfg.Enabled {
		for _, origin := range collaboraCSPOrigins(cfg.URL) {
			frame += " " + origin
			connect += " " + origin
		}
	}
	if captcha {
		frame += " https://www.google.com https://recaptcha.google.com https://www.recaptcha.net"
		connect += " https://www.google.com https://www.recaptcha.net https://www.gstatic.com"
	}
	return cspBoundary + strings.Join([]string{
		"default-src 'self'", "script-src 'nonce-" + nonce + "' 'strict-dynamic' 'self'",
		"style-src 'self' 'unsafe-inline'", "img-src 'self' data: blob: https:", "font-src 'self' data:",
		"worker-src 'self' blob:", "media-src 'self' blob:", "manifest-src 'self' blob:", frame, connect,
	}, "; ") + ";"
}

func collaboraCSPOrigins(raw string) []string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || strings.ContainsAny(u.Host, ";,\t\r\n ") {
		return []string{}
	}

	origin := u.Scheme + "://" + u.Host
	wsScheme := "ws"
	if u.Scheme == "https" {
		wsScheme = "wss"
	}

	return []string{origin, wsScheme + "://" + u.Host}
}
