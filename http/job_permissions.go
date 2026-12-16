package fbhttp

import (
	"encoding/json"
	"path/filepath"
	"strings"
)

// Bind queued external transfers to the configured endpoint and principal.
// A changed URL must never redirect pending file contents to a different service.
func jobIntegrationPolicy(d *data, kind string) string {
	var endpoint string
	switch kind {
	case "erugo":
		endpoint = diagnosticConfig(d, "erugo")
	case "convert":
		endpoint = diagnosticConfig(d, "convertx")
	default:
		return ""
	}
	return credentialHash(endpoint + ":" + directoryPolicy(d))
}

func jobPaths(explicit, embedded []string) []string {
	var paths []string
	seen := make(map[string]bool)
	for _, group := range [][]string{explicit, embedded} {
		for _, path := range group {
			if !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	return paths
}

func payloadPaths(kind string, raw []byte) []string {
	var p any
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	out := []string{}
	var walk func(any, string)
	walk = func(v any, key string) {
		switch a := v.(type) {
		case map[string]any:
			for k, x := range a {
				walk(x, strings.ToLower(k))
			}
		case []any:
			for _, x := range a {
				walk(x, key)
			}
		case string:
			switch key {
			case "path", "source", "destination", "items", "paths", "files":
				if a != "" && strings.HasPrefix(a, "/") {
					out = append(out, filepath.Clean(a))
				}
			}
		}
	}
	walk(p, "")
	return out
}
func firstJobPath(j Job) string {
	if len(j.Paths) > 0 {
		return j.Paths[0]
	}
	return ""
}
func jobVisible(d *data, j Job) bool {
	if j.Owner != d.user.ID && !d.user.Perm.Admin {
		return false
	}
	if !d.user.Perm.Admin {
		perm := d.user.Perm
		switch j.Kind {
		case "scan", "quarantine_scan", "download":
			if !perm.Download {
				return false
			}
		case "trash":
			if !perm.Delete {
				return false
			}
		case "convert", "archive", "extract":
			if !perm.Download || !perm.Create {
				return false
			}
		case "erugo":
			if !perm.Download || !perm.Share {
				return false
			}
		}
	}
	paths := j.Paths
	if len(paths) == 0 {
		paths = payloadPaths(j.Kind, j.Payload)
	}
	if len(paths) == 0 && (d.apiCredential != nil && d.apiCredential.Path != "/" || d.capabilityPath != "") {
		return false
	}
	// A scoped administrator cannot inspect jobs from a tree outside their scope.
	if !insidePath(scopeOf(d), j.Scope) {
		return false
	}
	for _, p := range paths {
		physical := filepath.Join(j.Scope, p)
		if !insidePath(scopeOf(d), physical) {
			return false
		}
		rel, _ := filepath.Rel(scopeOf(d), physical)
		if !d.CheckRules(filepath.Join("/", rel)) {
			return false
		}
	}
	if d.apiCredential != nil {
		switch j.Kind {
		case "scan", "quarantine_scan":
			return tokenHas(d.apiCredential, "scan") && tokenHas(d.apiCredential, "read")
		case "trash":
			return tokenHas(d.apiCredential, "delete")
		case "convert", "archive", "extract":
			return tokenHas(d.apiCredential, "write") && tokenHas(d.apiCredential, "read")
		case "erugo":
			return tokenHas(d.apiCredential, "share") && tokenHas(d.apiCredential, "read")
		case "download":
			return tokenHas(d.apiCredential, "read")
		case "catalog", "index", "storage":
			return d.apiCredential.Path == "/" && tokenHas(d.apiCredential, "read")
		default:
			return false
		}
	}
	return true
}
