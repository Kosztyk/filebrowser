package fbhttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/filebrowser/filebrowser/v2/settings"
)

const clamAVUploadField = "FILES"

// Files strictly larger than 1.9 GB bypass automatic antivirus scans. Manual
// scan actions remain available and are intentionally not subject to this cap.
const clamAVAutomaticScanMaxBytes int64 = 1900000000

func shouldBypassAutomaticClamAV(fileSize int64) bool {
	return fileSize > clamAVAutomaticScanMaxBytes
}

type clamAVThreatError struct {
	FileName string
	Threat   string
	Details  string
}

func (e *clamAVThreatError) Error() string {
	fileName := strings.TrimSpace(e.FileName)
	if fileName == "" {
		fileName = "uploaded file"
	}

	threat := cleanClamAVMessage(e.Threat, fileName)
	details := cleanClamAVMessage(e.Details, fileName)

	switch {
	case threat != "":
		return fmt.Sprintf("Security scan blocked the upload. Malware was detected in %q. Threat: %s. The upload was not published; any previous destination was preserved.", fileName, threat)
	case details != "":
		return fmt.Sprintf("Security scan blocked the upload. Malware was detected in %q. Scanner details: %s. The upload was not published; any previous destination was preserved.", fileName, details)
	default:
		return fmt.Sprintf("Security scan blocked the upload. Malware was detected in %q. The upload was not published; any previous destination was preserved.", fileName)
	}
}

type clamAVServiceError struct {
	Message string
	Unknown bool
}

func (e *clamAVServiceError) Error() string {
	return "ClamAV scan failed: " + e.Message
}

func clamAVHTTPStatus(err error) int {
	var threat *clamAVThreatError
	if errors.As(err, &threat) {
		return http.StatusBadRequest
	}

	var svc *clamAVServiceError
	if errors.As(err, &svc) {
		return http.StatusBadGateway
	}

	return errToStatus(err)
}

func testClamAVConnection(ctx context.Context, cfg settings.ClamAV) error {
	return probeClamAV(ctx, cfg, nil)
}

func probeClamAV(ctx context.Context, cfg settings.ClamAV, diag *integrationDiagnostic) error {
	return scanWithClamAVReport(ctx, cfg, "filebrowser-clamav-test.txt", strings.NewReader("filebrowser ClamAV connectivity test\n"), diag)
}

func scanWithClamAV(ctx context.Context, cfg settings.ClamAV, filename string, reader io.Reader) error {
	return scanWithClamAVReport(ctx, cfg, filename, reader, nil)
}

func scanWithClamAVReport(ctx context.Context, cfg settings.ClamAV, filename string, reader io.Reader, diag *integrationDiagnostic) error {
	endpoint := strings.TrimSpace(cfg.URL)
	if endpoint == "" {
		return &clamAVServiceError{Message: "no ClamAV URL is configured"}
	}

	bodyReader, bodyWriter := io.Pipe()
	defer bodyReader.Close()
	multipartWriter := multipart.NewWriter(bodyWriter)
	sent := make(chan struct{})

	go func() {
		defer bodyWriter.Close()

		part, err := multipartWriter.CreateFormFile(clamAVUploadField, filename)
		if err != nil {
			_ = bodyWriter.CloseWithError(err)
			return
		}

		if _, err = io.Copy(part, reader); err != nil {
			_ = bodyWriter.CloseWithError(err)
			return
		}

		if err = multipartWriter.Close(); err != nil {
			_ = bodyWriter.CloseWithError(err)
			return
		}
		close(sent)
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bodyReader)
	if err != nil {
		return &clamAVServiceError{Message: "invalid scanner endpoint"}
	}

	req.Header.Set("Content-Type", multipartWriter.FormDataContentType())
	req.Header.Set("Accept", "application/json, text/plain;q=0.9, */*;q=0.8")
	if cfg.ScanDepth > 0 {
		// Most HTTP ClamAV wrappers ignore per-request recursion settings because
		// ClamAV normally controls archive recursion server-side through MaxRecursion.
		// Sending this as a header keeps compatibility with APIs that reject extra
		// multipart fields while still allowing wrappers that support scan depth to use it.
		req.Header.Set("X-ClamAV-Scan-Depth", strconv.Itoa(cfg.ScanDepth))
	}

	// Do not set a client-level timeout here. Large manual scans and large
	// upload scans can legitimately take longer than a fixed deadline. The
	// request context still controls cancellation when the caller disconnects
	// or when a higher-level handler cancels the operation.
	client := &http.Client{CheckRedirect: integrationRedirect}
	resp, err := client.Do(req)
	if err != nil {
		message := "could not contact the scanner or send the complete file"
		if ctx.Err() != nil {
			message = ctx.Err().Error()
		}
		return &clamAVServiceError{Message: message}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil {
		return &clamAVServiceError{Message: fmt.Sprintf("could not read scanner response: %v", err)}
	}

	if len(body) > 1<<20 {
		return &clamAVServiceError{Message: "scanner result exceeds limit", Unknown: true}
	}
	verdict := evaluateClamAVResponse(filename, body)
	var threat *clamAVThreatError
	if errors.As(verdict, &threat) {
		return threat
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		message := fmt.Sprintf("scanner did not return a final result (HTTP %d)", resp.StatusCode)
		if resp.StatusCode == http.StatusRequestEntityTooLarge {
			message += ". Check scanner and reverse proxy upload limits."
		}
		return &clamAVServiceError{Message: message, Unknown: resp.StatusCode < 400}
	}
	if verdict == nil {
		select {
		case <-sent:
		default:
			return &clamAVServiceError{Message: "scanner responded before the complete file was transferred", Unknown: true}
		}
	}
	diag.captureVersion(resp.Header.Get("X-ClamAV-Version"), body)
	return verdict
}

func evaluateClamAVResponse(filename string, body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return &clamAVServiceError{Message: "scanner returned an empty result", Unknown: true}
	}
	if json.Valid(trimmed) {
		parsed, ok := scannerJSONValue(json.NewDecoder(bytes.NewReader(trimmed)), 0)
		if !ok {
			return &clamAVServiceError{Message: "scanner returned ambiguous JSON", Unknown: true}
		}
		if infected, threat, details := jsonContainsInfection(parsed); infected {
			return &clamAVThreatError{FileName: filename, Threat: threat, Details: details}
		}
		if obj, ok := parsed.(map[string]any); ok && obj["success"] == false {
			return &clamAVServiceError{Message: "scanner reported an unsuccessful scan"}
		}
		if explicitCleanJSON(parsed) {
			return nil
		}
		return &clamAVServiceError{Message: "scanner returned an unrecognized or incomplete result", Unknown: true}
	}
	upper := strings.ToUpper(string(trimmed))
	if strings.Contains(upper, " FOUND") || upper == "INFECTED" {
		return &clamAVThreatError{FileName: filename, Threat: extractClamAVTextThreat(string(trimmed)), Details: string(trimmed)}
	}
	if explicitCleanText(string(trimmed)) {
		return nil
	}
	return &clamAVServiceError{Message: "scanner returned an unrecognized result", Unknown: true}
}

func jsonContainsInfection(value any) (bool, string, string) {
	switch v := value.(type) {
	case map[string]any:
		for key, raw := range v {
			normalized := normalizeClamAVKey(key)
			if isInfectionBoolKey(normalized) {
				if infected, ok := raw.(bool); ok && infected {
					return true, bestJSONThreat(v), firstJSONString(v, "message", "error", "detail", "details", "result", "scan_result")
				}
			}

			if isThreatFieldKey(normalized) {
				if threat := stringFromJSONValue(raw); threat != "" {
					return true, threat, firstJSONString(v, "message", "error", "detail", "details", "result", "scan_result")
				}
			}

			if infected, threat, details := jsonContainsInfection(raw); infected {
				if threat == "" {
					threat = bestJSONThreat(v)
				}
				if details == "" {
					details = firstJSONString(v, "message", "error", "detail", "details", "result", "scan_result")
				}
				return true, threat, details
			}
		}
	case []any:
		for _, item := range v {
			if infected, threat, details := jsonContainsInfection(item); infected {
				return true, threat, details
			}
		}
	}

	return false, "", ""
}

func isInfectionBoolKey(key string) bool {
	switch key {
	case "is_infected", "infected", "virus_found", "malware_found", "malicious", "found":
		return true
	default:
		return false
	}
}

func isThreatFieldKey(key string) bool {
	switch key {
	case "virus", "viruses", "signature", "signatures", "threat", "threats", "malware", "malwares", "virus_name", "threat_name":
		return true
	default:
		return false
	}
}

func normalizeClamAVKey(key string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	key = strings.ReplaceAll(key, "-", "_")
	key = strings.ReplaceAll(key, " ", "_")
	return key
}

func bestJSONThreat(value any) string {
	return firstJSONString(value, "virus", "viruses", "signature", "signatures", "threat", "threats", "malware", "malwares", "virus_name", "threat_name")
}

func stringFromJSONValue(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		items := make([]string, 0, len(v))
		for _, item := range v {
			if itemString := stringFromJSONValue(item); itemString != "" {
				items = append(items, itemString)
			}
		}
		return strings.Join(items, ", ")
	case map[string]any:
		return bestJSONThreat(v)
	default:
		return ""
	}
}

func cleanClamAVMessage(message string, fileName string) string {
	message = strings.TrimSpace(message)
	message = strings.Trim(message, "\r\n\t ")
	message = strings.Trim(message, "\"'")
	message = strings.TrimSpace(message)

	if message == "" {
		return ""
	}

	if fileName != "" {
		trimmedFile := strings.TrimSpace(fileName)
		if strings.EqualFold(message, trimmedFile) || strings.EqualFold(message, trimmedFile+":"+trimmedFile) {
			return ""
		}
	}

	return message
}

func extractClamAVTextThreat(message string) string {
	message = strings.TrimSpace(message)
	upper := strings.ToUpper(message)
	idx := strings.LastIndex(upper, " FOUND")
	if idx < 0 {
		return ""
	}

	prefix := strings.TrimSpace(message[:idx])
	if prefix == "" {
		return ""
	}

	if colon := strings.LastIndex(prefix, ":"); colon >= 0 && colon+1 < len(prefix) {
		return strings.TrimSpace(prefix[colon+1:])
	}

	fields := strings.Fields(prefix)
	if len(fields) == 0 {
		return ""
	}
	return fields[len(fields)-1]
}

// A map decoded via json.Unmarshal silently overwrites duplicate fields. A
// scanner verdict must be unambiguous, including aliases differing by case.
func scannerJSONValue(dec *json.Decoder, depth int) (any, bool) {
	if depth > 64 {
		return nil, false
	}
	t, err := dec.Token()
	if err != nil {
		return nil, false
	}
	switch t {
	case json.Delim('{'):
		obj := map[string]any{}
		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return nil, false
			}
			name = normalizeClamAVKey(name)
			if _, found := obj[name]; found {
				return nil, false
			}
			v, ok := scannerJSONValue(dec, depth+1)
			if !ok {
				return nil, false
			}
			obj[name] = v
		}
		_, err = dec.Token()
		return obj, err == nil
	case json.Delim('['):
		var arr []any
		for dec.More() {
			v, ok := scannerJSONValue(dec, depth+1)
			if !ok {
				return nil, false
			}
			arr = append(arr, v)
		}
		_, err = dec.Token()
		return arr, err == nil
	default:
		return t, true
	}
}

func firstJSONString(value any, fields ...string) string {
	fieldSet := map[string]struct{}{}
	for _, field := range fields {
		fieldSet[normalizeClamAVKey(field)] = struct{}{}
	}

	switch v := value.(type) {
	case map[string]any:
		for key, raw := range v {
			if _, ok := fieldSet[normalizeClamAVKey(key)]; ok {
				if message := stringFromJSONValue(raw); message != "" {
					return message
				}
			}
		}
		for _, raw := range v {
			if s := firstJSONString(raw, fields...); s != "" {
				return s
			}
		}
	case []any:
		for _, item := range v {
			if s := firstJSONString(item, fields...); s != "" {
				return s
			}
		}
	}

	return ""
}
