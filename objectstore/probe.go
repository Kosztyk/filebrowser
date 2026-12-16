package objectstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/filebrowser/filebrowser/v2/settings"
	minio "github.com/minio/minio-go/v7"
)

// Probe uses an isolated tiny key and an aborted multipart session. It does not
// acquire or change the namespace lease, enumerate files or publish user data.
func Probe(ctx context.Context, cfg settings.ObjectStorage) (resultInfo map[string]any, probeErr error) {
	cfg = cfg.Effective()
	cfg.Enabled = true
	if e := cfg.Validate(); e != nil {
		return nil, e
	}
	// Provider errors can quote signed request metadata. Redact even if a
	// custom provider includes a credential verbatim in its response.
	defer func() {
		if probeErr == nil {
			return
		}
		msg := probeErr.Error()
		for _, name := range []string{cfg.SecretKeyEnv, cfg.SessionTokenEnv, cfg.AccessKeyEnv} {
			if value := os.Getenv(name); value != "" {
				msg = strings.ReplaceAll(msg, value, "[redacted]")
			}
		}
		if msg != probeErr.Error() {
			probeErr = errors.New(msg)
		}
	}()
	client, e := newCore(cfg)
	if e != nil {
		return nil, e
	}
	exists, e := client.BucketExists(ctx, cfg.Bucket)
	if e != nil {
		return nil, e
	}
	if !exists {
		return nil, errors.New("S3 bucket is not available")
	}
	key := cfg.Prefix + "/health/" + randomID()
	body := []byte("FileBrowserProbe")
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := client.RemoveObject(cleanup, cfg.Bucket, key, minio.RemoveObjectOptions{}); err != nil && probeErr == nil {
			resultInfo = nil
			probeErr = errors.New("S3 checks passed but the temporary probe could not be removed")
		}
	}()
	opts := minio.PutObjectOptions{}
	opts.SetMatchETagExcept("*")
	result, e := client.PutObject(ctx, cfg.Bucket, key, bytes.NewReader(body), int64(len(body)), "", "", opts)
	if e != nil {
		return nil, e
	}
	_, e = client.PutObject(ctx, cfg.Bucket, key, bytes.NewReader(body), int64(len(body)), "", "", opts)
	if e == nil || minio.ToErrorResponse(e).StatusCode != 412 {
		return nil, errors.New("provider does not enforce If-None-Match conditional writes")
	}
	wrong := minio.PutObjectOptions{}
	wrong.SetMatchETag("deliberately-wrong-etag")
	_, e = client.PutObject(ctx, cfg.Bucket, key, bytes.NewReader(body), int64(len(body)), "", "", wrong)
	if e == nil || minio.ToErrorResponse(e).StatusCode != 412 {
		return nil, errors.New("provider does not enforce If-Match conditional writes")
	}
	good := minio.PutObjectOptions{}
	good.SetMatchETag(result.ETag)
	if _, e = client.PutObject(ctx, cfg.Bucket, key, bytes.NewReader(body), int64(len(body)), "", "", good); e != nil {
		return nil, e
	}
	get := minio.GetObjectOptions{}
	_ = get.SetRange(4, 7)
	reader, _, _, e := client.GetObject(ctx, cfg.Bucket, key, get)
	if e != nil {
		return nil, e
	}
	part, e := io.ReadAll(io.LimitReader(reader, 100))
	_ = reader.Close()
	if e != nil {
		return nil, e
	}
	if !bytes.Equal(part, body[4:8]) {
		return nil, errors.New("provider did not honor byte ranges")
	}
	id, e := client.NewMultipartUpload(ctx, cfg.Bucket, key+"-multipart", minio.PutObjectOptions{})
	if e != nil {
		return nil, e
	}
	aborted := false
	defer func() {
		if aborted {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.AbortMultipartUpload(cleanup, cfg.Bucket, key+"-multipart", id)
	}()
	if _, e = client.PutObjectPart(ctx, cfg.Bucket, key+"-multipart", id, 1, bytes.NewReader(body), int64(len(body)), minio.PutObjectPartOptions{}); e != nil {
		return nil, e
	}
	list, e := client.ListObjectParts(ctx, cfg.Bucket, key+"-multipart", id, 0, 100)
	if e != nil {
		return nil, e
	}
	if len(list.ObjectParts) != 1 || list.ObjectParts[0].Size != int64(len(body)) {
		return nil, errors.New("provider did not report multipart part status")
	}
	if e = client.AbortMultipartUpload(ctx, cfg.Bucket, key+"-multipart", id); e != nil {
		return nil, e
	}
	aborted = true
	return map[string]any{"contract": "S3 Signature V4", "conditionalWrites": true, "byteRanges": true, "multipartUpload": true, "multipartStatus": true, "multipartAbort": true, "namespaceMode": "single writer; immutable payloads and transactional local metadata"}, nil
}
