package fbhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	gopath "path"
	"path/filepath"
	"strings"
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/settings"
)

const defaultConvertXTimeout = 2 * time.Minute
const convertXJobPollInterval = 1500 * time.Millisecond

var errConvertXIntegrationAPINotFound = errors.New("ConvertX integration API not found")

type convertXTargetsResponse struct {
	Success bool                `json:"success"`
	From    string              `json:"from"`
	Targets map[string][]string `json:"targets"`
	Message string              `json:"message,omitempty"`
}

type convertXConvertRequest struct {
	Path        string `json:"path"`
	ConvertTo   string `json:"convertTo"`
	Converter   string `json:"converter,omitempty"`
	Destination string `json:"destination,omitempty"`
	Rename      *bool  `json:"rename,omitempty"`
	Overwrite   bool   `json:"overwrite,omitempty"`
}

type convertXConvertResponse struct {
	JobID       string `json:"jobId,omitempty"`
	Status      string `json:"status"`
	Message     string `json:"message,omitempty"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	ConvertTo   string `json:"convertTo"`
	Converter   string `json:"converter,omitempty"`
	Done        bool   `json:"done"`
}

type convertXConvertPlan struct {
	Source      string
	Destination string
	From        string
	ConvertTo   string
	Converter   string
	Overwrite   bool
}

type convertXSubmitResponse struct {
	Success        bool   `json:"success"`
	JobID          string `json:"jobId"`
	Status         string `json:"status"`
	InputFile      string `json:"inputFile"`
	From           string `json:"from"`
	ConvertTo      string `json:"convertTo"`
	Converter      string `json:"converter"`
	ExpectedOutput string `json:"expectedOutput"`
	StatusURL      string `json:"statusUrl"`
	Message        string `json:"message,omitempty"`
}

type convertXJobFile struct {
	Input       string `json:"input"`
	Output      string `json:"output"`
	Status      string `json:"status"`
	DownloadURL string `json:"downloadUrl"`
}

type convertXJobResponse struct {
	Success bool              `json:"success"`
	JobID   string            `json:"jobId"`
	Status  string            `json:"status"`
	Total   int               `json:"total"`
	Done    int               `json:"done"`
	Files   []convertXJobFile `json:"files"`
	Message string            `json:"message,omitempty"`
}

func normalizeConvertXURL(raw string) (string, error) {
	cleaned := strings.TrimRight(strings.TrimSpace(raw), "/")
	if cleaned == "" {
		return "", errors.New("no ConvertX URL is configured")
	}

	parsed, err := url.Parse(cleaned)
	if err != nil || !validIntegrationBase(parsed) {
		return "", errors.New("ConvertX requires a base HTTP(S) URL without credentials, query, or fragment")
	}

	return cleaned, nil
}

func convertXTimeout(raw string) time.Duration {
	if strings.TrimSpace(raw) == "" {
		return defaultConvertXTimeout
	}

	duration, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || duration <= 0 {
		return defaultConvertXTimeout
	}

	return duration
}

func testConvertXConnection(ctx context.Context, cfg settings.ConvertX) error {
	return probeConvertX(ctx, cfg, nil)
}

func probeConvertX(ctx context.Context, cfg settings.ConvertX, diag *integrationDiagnostic) error {
	base, err := normalizeConvertXURL(cfg.URL)
	if err != nil {
		return err
	}
	client := convertClient(cfg, convertXTimeout(cfg.Timeout))
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/health", nil)
	if err != nil {
		return err
	}
	addConvertXAuth(req, cfg.APIKey)
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to reach ConvertX: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return errConvertXIntegrationAPINotFound
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("ConvertX health check returned HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil {
		return err
	}
	var health map[string]json.RawMessage
	if len(body) > 1<<20 || json.Unmarshal(body, &health) != nil || health == nil {
		return errors.New("ConvertX returned incompatible health JSON. The File Browser integration API is required")
	}
	diag.captureVersion(res.Header.Get("X-ConvertX-Version"), body)
	if string(health["success"]) == "false" {
		return errors.New("ConvertX health endpoint reported failure")
	}
	return nil
}

var convertXTargetsHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download {
		return http.StatusForbidden, nil
	}
	if !d.settings.ConvertX.Enabled {
		return http.StatusBadRequest, errors.New("ConvertX integration is disabled")
	}

	from := strings.TrimSpace(r.URL.Query().Get("from"))
	if from == "" {
		return http.StatusBadRequest, fberrors.ErrInvalidRequestParams
	}

	result, err := fetchConvertXTargets(r.Context(), d.settings.ConvertX, from)
	if err != nil {
		return http.StatusBadGateway, errors.New(redactDiagnostic(err.Error(), d))
	}

	return renderJSON(w, r, result)
})

var convertXConvertHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download || !d.user.Perm.Create {
		return http.StatusForbidden, nil
	}
	if !d.settings.ConvertX.Enabled {
		return http.StatusBadRequest, errors.New("ConvertX integration is disabled")
	}

	request := convertXConvertRequest{}
	if err := decodeBody(w, r, &request); err != nil {
		return http.StatusBadRequest, err
	}

	plan, status, err := prepareConvertXConversionPlan(request, d)
	if err != nil {
		return status, err
	}

	if d.features != nil {
		j, e := d.features.submit(d, "convert", plan, []string{plan.Source, plan.Destination})
		if e != nil {
			return errToStatus(e), e
		}
		if strings.EqualFold(r.URL.Query().Get("sync"), "true") {
			return awaitSubmittedJob(w, r, d, j)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		return renderJSON(w, r, convertXConvertResponse{JobID: j.ID, Status: "running", Source: plan.Source, Destination: plan.Destination, ConvertTo: plan.ConvertTo})
	}
	return http.StatusServiceUnavailable, nil
})

var convertXConversionJobStatusHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download || !d.user.Perm.Create {
		return http.StatusForbidden, nil
	}

	jobID := strings.Trim(gopath.Clean("/"+r.URL.Path), "/")
	if jobID == "" {
		return http.StatusBadRequest, fberrors.ErrInvalidRequestParams
	}

	if d.features != nil {
		return legacyJobStatus(w, r, d, jobID, "convert")
	}
	return http.StatusServiceUnavailable, nil
})

func prepareConvertXConversionPlan(request convertXConvertRequest, d *data) (*convertXConvertPlan, int, error) {
	source := cleanFileBrowserPath(request.Path)
	if source == "/" || !d.Check(source) {
		return nil, http.StatusForbidden, fberrors.ErrPermissionDenied
	}

	info, err := d.user.Fs.Stat(source)
	if err != nil {
		return nil, errToStatus(err), err
	}
	if info.IsDir() {
		return nil, http.StatusBadRequest, errors.New("ConvertX can convert files, not folders")
	}

	convertTo := sanitizeConvertXFormat(request.ConvertTo)
	if convertTo == "" {
		return nil, http.StatusBadRequest, errors.New("missing target conversion format")
	}

	converter := strings.TrimSpace(request.Converter)
	if converter != "" && !safeConvertXToken(converter) {
		return nil, http.StatusBadRequest, errors.New("invalid ConvertX converter name")
	}

	from := strings.TrimPrefix(strings.ToLower(filepath.Ext(source)), ".")
	if from == "" {
		return nil, http.StatusBadRequest, errors.New("the selected file has no extension; ConvertX cannot detect the source format")
	}

	destination := strings.TrimSpace(request.Destination)
	if destination == "" {
		destination = defaultConvertXDestination(source, convertTo)
	} else {
		destination = cleanFileBrowserPath(destination)
	}

	if destination == "/" || !d.Check(destination) {
		return nil, http.StatusForbidden, fberrors.ErrPermissionDenied
	}
	if request.Overwrite && !d.user.Perm.Modify {
		return nil, http.StatusForbidden, fberrors.ErrPermissionDenied
	}
	if strings.HasSuffix(destination, "/") {
		return nil, http.StatusBadRequest, errors.New("conversion destination must be a file path")
	}
	if !strings.HasSuffix(strings.ToLower(destination), "."+convertTo) {
		destination += "." + convertTo
	}

	rename := true
	if request.Rename != nil {
		rename = *request.Rename
	}
	if rename {
		destination = addVersionSuffix(destination, d.user.Fs)
	} else if !request.Overwrite {
		if _, statErr := d.user.Fs.Stat(destination); statErr == nil {
			return nil, http.StatusConflict, os.ErrExist
		}
	}

	if !d.Check(destination) {
		return nil, http.StatusForbidden, fberrors.ErrPermissionDenied
	}
	return &convertXConvertPlan{
		Source:      source,
		Destination: destination,
		From:        from,
		ConvertTo:   convertTo,
		Converter:   converter,
		Overwrite:   request.Overwrite,
	}, http.StatusOK, nil
}

func fetchConvertXTargets(ctx context.Context, cfg settings.ConvertX, from string) (*convertXTargetsResponse, error) {
	base, err := normalizeConvertXURL(cfg.URL)
	if err != nil {
		return nil, err
	}

	from = sanitizeConvertXFormat(from)
	if from == "" {
		return nil, errors.New("invalid source format")
	}

	targetURL := base + "/api/conversions?from=" + url.QueryEscape(from)
	client := convertClient(cfg, convertXTimeout(cfg.Timeout))
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	addConvertXAuth(req, cfg.APIKey)

	var result convertXTargetsResponse
	if err := doConvertXJSON(client, req, &result); err != nil {
		return nil, err
	}
	if !result.Success {
		return nil, convertXMessageError(result.Message)
	}
	if result.Targets == nil {
		result.Targets = map[string][]string{}
	}

	return &result, nil
}

func submitConvertXConversion(ctx context.Context, cfg settings.ConvertX, fileName, from, convertTo, converter string, file io.Reader) (*convertXSubmitResponse, error) {
	base, err := normalizeConvertXURL(cfg.URL)
	if err != nil {
		return nil, err
	}

	pr, pw := io.Pipe()
	defer pr.Close()
	writer := multipart.NewWriter(pw)

	go func() {
		part, err := writer.CreateFormFile("file", fileName)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, file); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if err := writer.WriteField("from", from); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if err := writer.WriteField("convert_to", convertTo); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if strings.TrimSpace(converter) != "" {
			if err := writer.WriteField("converter", strings.TrimSpace(converter)); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		if err := writer.Close(); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()

	targetURL := base + "/api/convert"
	client := convertClient(cfg, phaseTimeout(cfg.UploadTimeout, 2*time.Hour))
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, pr)
	if err != nil {
		return nil, err
	}
	if id, ok := ctx.Value(convertKey{}).(string); ok {
		req.Header.Set("Idempotency-Key", id)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	addConvertXAuth(req, cfg.APIKey)

	var result convertXSubmitResponse
	if err := doConvertXJSON(client, req, &result); err != nil {
		return nil, err
	}
	if !result.Success || result.JobID == "" {
		return nil, convertXMessageError(result.Message)
	}

	return &result, nil
}

func fetchConvertXJob(ctx context.Context, client *http.Client, apiKey, base, jobID string) (*convertXJobResponse, error) {
	targetURL := base + "/api/jobs/" + url.PathEscape(jobID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	addConvertXAuth(req, apiKey)

	var result convertXJobResponse
	if err := doConvertXJSON(client, req, &result); err != nil {
		return nil, err
	}
	if !result.Success {
		return nil, convertXMessageError(result.Message)
	}
	return &result, nil
}

func downloadConvertXOutput(ctx context.Context, client *http.Client, apiKey, base, downloadURL string) (io.ReadCloser, error) {
	var err error
	downloadURL, err = sameConvertOrigin(base, downloadURL)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, err
	}
	addConvertXAuth(req, apiKey)

	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK || res.ContentLength == 0 || res.Header.Get("Content-Range") != "" {
		defer res.Body.Close()
		return nil, fmt.Errorf("incomplete ConvertX output (HTTP %d)", res.StatusCode)
	}

	return res.Body, nil
}

func doConvertXJSON(client *http.Client, req *http.Request, target interface{}) error {
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to reach ConvertX: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return convertXHTTPError(res)
	}

	const metadataLimit = 4 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, metadataLimit+1))
	if err != nil {
		return err
	}
	if len(body) > metadataLimit {
		return errors.New("ConvertX response metadata exceeds 4 MiB")
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("failed to parse ConvertX response: %w", err)
	}

	return nil
}

func convertXHTTPError(res *http.Response) error {
	limited, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	message := strings.TrimSpace(string(limited))
	if message == "" {
		message = http.StatusText(res.StatusCode)
	}
	return fmt.Errorf("ConvertX returned HTTP %d: %s", res.StatusCode, message)
}

func addConvertXAuth(req *http.Request, apiKey string) {
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}
}

func convertXMessageError(message string) error {
	message = strings.TrimSpace(message)
	if message == "" {
		message = "ConvertX conversion failed"
	}
	return errors.New(message)
}

func firstConvertXDownloadURL(job *convertXJobResponse, expectedOutput string) string {
	for _, file := range job.Files {
		if strings.EqualFold(file.Status, "done") && file.Output == expectedOutput && file.DownloadURL != "" {
			return file.DownloadURL
		}
	}
	for _, file := range job.Files {
		if strings.EqualFold(file.Status, "done") && file.DownloadURL != "" {
			return file.DownloadURL
		}
	}
	return ""
}

func cleanFileBrowserPath(raw string) string {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "/files")
	return gopath.Clean("/" + cleaned)
}

func sanitizeConvertXFormat(raw string) string {
	value := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, ".")))
	if !safeConvertXToken(value) {
		return ""
	}
	return value
}

func safeConvertXToken(value string) bool {
	if value == "" || strings.Contains(value, "..") {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func defaultConvertXDestination(source, convertTo string) string {
	dir, name := gopath.Split(source)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	if base == "" {
		base = strings.TrimSuffix(name, ".")
	}
	return gopath.Join(dir, base+"."+convertTo)
}
