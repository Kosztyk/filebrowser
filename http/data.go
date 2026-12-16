package fbhttp

import (
	"log"
	"net/http"
	gopath "path"
	"strconv"
	"strings"

	"github.com/tomasen/realip"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/runner"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/users"
)

type handleFunc func(w http.ResponseWriter, r *http.Request, d *data) (int, error)

type data struct {
	features       *featureRuntime
	apiCredential  *apiCredential
	capabilityPath string
	sessionID      string
	idempotency    string
	*runner.Runner
	settings *settings.Settings
	server   *settings.Server
	store    *storage.Storage
	user     *users.User
	raw      interface{}

	// checkerPrefix is prepended to every path before evaluating rules. It is
	// set when the user's filesystem has been rebased onto a subdirectory (as
	// done for public shares), so that rules — which are relative to the user's
	// original scope — are still matched against the real path instead of the
	// rebased one. Empty for regular requests.
	checkerPrefix string
}

// Check implements rules.Checker.
func (d *data) Check(path string) bool {
	if d.user.HideDotfiles && rules.MatchHidden(d.rulePath(path)) {
		return false
	}

	return d.CheckRules(path)
}

// CheckRules reports whether the global and user rules allow path. Unlike
// Check, it ignores HideDotfiles: hiding dotfiles is a display preference, so
// it must not stop a user from operating on a tree that contains one.
func (d *data) CheckRules(path string) bool {
	if d.capabilityPath != "" && !insidePath(d.capabilityPath, path) {
		return false
	}
	if d.apiCredential != nil && !credentialPaths(d, path) {
		return false
	}
	if files.IsPrivatePath(path) {
		return false
	}

	path = d.rulePath(path)

	allow := true
	for _, rule := range d.settings.Rules {
		if rule.Matches(path, d.server.CaseInsensitiveFs) {
			allow = rule.Allow
		}
	}

	for _, rule := range d.user.Rules {
		if rule.Matches(path, d.server.CaseInsensitiveFs) {
			allow = rule.Allow
		}
	}

	return allow
}

// rulePath canonicalizes path into the form the rules are written in.
func (d *data) rulePath(path string) string {
	// Rules are written as "/"-separated virtual paths, but callers hand us
	// paths built by the OS as well as ones taken from the request: afero.Walk
	// and filepath.Join use "\" on Windows, where the filesystem also treats it
	// as a separator. Canonicalize first so the authorization decision does not
	// depend on which separator the caller happened to use.
	path = slashClean(path)

	// When the filesystem has been rebased (e.g. a public share rooted at a
	// subdirectory), the incoming path is relative to that root. Resolve it
	// back to the user's original scope before matching rules, otherwise rules
	// targeting paths below the share root would be silently bypassed.
	if d.checkerPrefix != "" {
		path = gopath.Join(d.checkerPrefix, path)
	}

	return path
}

func handle(fn handleFunc, prefix string, store *storage.Storage, server *settings.Server, runtime ...*featureRuntime) http.Handler {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range globalHeaders {
			w.Header().Set(k, v)
		}

		settings, err := store.Settings.Get()
		if err != nil {
			log.Printf("settings unavailable (%T)", err)
			http.Error(w, "settings unavailable", http.StatusServiceUnavailable)
			return
		}

		w.Header().Set("Content-Security-Policy", contentSecurityPolicy())
		var features *featureRuntime
		if len(runtime) > 0 {
			features = runtime[0]
		}
		status, err := fn(w, r, &data{
			features: features,
			Runner:   &runner.Runner{Enabled: server.EnableExec, Settings: settings},
			store:    store,
			settings: settings,
			server:   server,
		})

		if status >= 400 || err != nil {
			clientIP := realip.FromRequest(r)
			// A URL or a nested transport error may contain a share capability,
			// a filename, an upstream query string or a WOPI token.
			log.Printf("%s %q status=%d peer=%q error=%T", r.Method, logRoute(r.URL.Path, prefix), status, clientIP, err)
		}

		if status != 0 {
			txt := http.StatusText(status)
			if status == http.StatusBadRequest && err != nil {
				txt += " (" + err.Error() + ")"
			}
			http.Error(w, strconv.Itoa(status)+" "+txt, status)
			return
		}
	})

	return stripPrefix(prefix, handler)
}

// Log a fixed category only. Many handlers receive a path with the API prefix removed.
func logRoute(path, prefix string) string {
	if prefix != "" {
		return prefix
	}
	if strings.HasPrefix(path, "/wopi/") {
		return "/wopi"
	}
	if strings.HasPrefix(path, "/api/") {
		category, _, _ := strings.Cut(strings.TrimPrefix(path, "/api/"), "/")
		switch category {
		case "archive", "requests", "security", "catalog", "auth", "login", "renew", "signup", "sessions", "settings", "shares", "storage", "integrations", "diagnostics", "jobs", "object-storage", "tokens", "marks", "trash", "quarantine", "activity", "downloads", "uploads", "users", "collabora", "convertx", "erugo":
			return "/api/" + category
		}
		return "/api"
	}
	return "/"
}
