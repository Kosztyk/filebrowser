package fbhttp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/spf13/afero"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type ScanResult struct {
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

func explicitCleanText(value string) bool {
	for _, line := range strings.Split(strings.ToUpper(strings.TrimSpace(value)), "\n") {
		line = strings.TrimSpace(line)
		if line != "OK" && line != "CLEAN" && !strings.HasSuffix(line, ": OK") {
			return false
		}
	}
	return true
}
func scannerHasError(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return strings.TrimSpace(v) != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}
func explicitCleanJSON(value any) bool {
	return cleanScannerRecord(value, false)
}

func cleanScannerRecord(value any, item bool) bool {
	switch v := value.(type) {
	case string:
		return explicitCleanText(v)
	case []any:
		if len(v) == 0 {
			return false
		}
		for _, child := range v {
			if !cleanScannerRecord(child, true) {
				return false
			}
		}
		return true
	case map[string]any:
		evidence := false
		for key, raw := range v {
			name := normalizeClamAVKey(key)
			switch {
			case name == "success" || name == "scanned" || name == "completed":
				if raw != true {
					return false
				}
			case name == "skipped" || name == "pending" || name == "partial":
				if raw != false {
					return false
				}
			case name == "error" || name == "errors" || isThreatFieldKey(name):
				if scannerHasError(raw) {
					return false
				}
			case isInfectionBoolKey(name):
				if raw != false {
					return false
				}
				evidence = true
			case name == "clean" || name == "is_clean":
				if raw != true {
					return false
				}
				evidence = true
			case name == "status" || name == "scan_status" || name == "scan_result" || name == "result":
				if text, ok := raw.(string); ok {
					text = strings.ToLower(strings.TrimSpace(text))
					if text == "success" || (text == "ok" && name == "status" && !item) {
						// A top-level API health/status field alone is not a scan.
						continue
					}
					if !explicitCleanText(text) {
						return false
					}
				} else if (name != "result" && name != "scan_result") || !cleanScannerRecord(raw, true) {
					return false
				}
				evidence = true
			case name == "data" || name == "results" || name == "files" || name == "scans":
				if !cleanScannerRecord(raw, true) {
					return false
				}
				evidence = true
			}
		}
		return evidence
	}
	return false
}

func scanUpload(ctx context.Context, fs afero.Fs, path string, cfg settings.ClamAV, names ...string) (ScanResult, error) {
	if !cfg.Enabled {
		return ScanResult{Status: "disabled", Message: "Automatic scanning is disabled"}, nil
	}
	if cfg.AutomaticMaxBytes == 0 {
		cfg.AutomaticMaxBytes = clamAVAutomaticScanMaxBytes
	}
	if cfg.OversizePolicy == "" {
		cfg.OversizePolicy = "skip"
	}
	duration, err := time.ParseDuration(cfg.ScanTimeout)
	if err != nil || duration <= 0 {
		duration = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	info, e := fs.Stat(path)
	if e != nil {
		return ScanResult{Status: "error", Message: e.Error()}, e
	}
	if cfg.AutomaticMaxBytes >= 0 && info.Size() > cfg.AutomaticMaxBytes && cfg.OversizePolicy != "scan" {
		r := ScanResult{Status: "skipped", Reason: "size_limit", Message: "File exceeds the configured automatic scan limit"}
		if cfg.OversizePolicy == "block" {
			return r, &clamAVServiceError{Message: "oversized file kept unpublished by scan policy"}
		}
		return r, nil
	}
	f, e := fs.Open(path)
	if e != nil {
		return ScanResult{Status: "error", Message: e.Error()}, e
	}
	defer f.Close()
	name := filepath.Base(path)
	if len(names) > 0 {
		name = filepath.Base(names[0])
	}
	e = scanWithClamAV(ctx, cfg, name, f)
	if e == nil {
		return ScanResult{Status: "clean", Message: "Scanner explicitly reported a clean result"}, nil
	}
	r := ScanResult{Status: "error", Message: e.Error()}
	var threat *clamAVThreatError
	var service *clamAVServiceError
	if errors.As(e, &threat) {
		r.Status = "infected"
	}
	if errors.As(e, &service) && service.Unknown {
		r.Status = "unknown"
	}
	return r, e
}
func writeScannedFile(ctx context.Context, fs afero.Fs, dest string, in io.Reader, cfg settings.ClamAV, mode, dirMode os.FileMode, expected ...*files.FileVersion) (os.FileInfo, ScanResult, error) {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		return nil, ScanResult{}, e
	}
	s, f, e := files.NewStagedFile(fs, dest, hex.EncodeToString(b), mode, dirMode)
	if e != nil {
		return nil, ScanResult{}, e
	}
	defer func() { _ = s.Abort() }()
	if len(expected) > 0 && expected[0] != nil && s.Before != *expected[0] {
		_ = f.Close()
		return nil, ScanResult{}, files.ErrWriteConflict
	}
	_, e = io.Copy(f, in)
	if e == nil {
		e = f.Sync()
	}
	c := f.Close()
	if e != nil {
		return nil, ScanResult{}, e
	}
	if c != nil {
		return nil, ScanResult{}, c
	}
	result, e := scanUpload(ctx, s.Fs, s.Path, cfg, dest)
	if e != nil {
		return nil, result, e
	}
	info, e := s.Commit()
	return info, result, e
}
func runPublicationHook(d *data, event, path string, action func() error) error {
	published := false
	e := d.RunHook(func() error { e := action(); published = e == nil; return e }, event, path, "", d.user)
	if e != nil && published {
		log.Printf("after-publication hook failed for %q: %v", path, e)
		return nil
	}
	return e
}
