package objectstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	minio "github.com/minio/minio-go/v7"
)

type lease struct {
	Namespace, Instance string
	Until               time.Time
}

func (f *FS) leaseKey() string { return f.cfg.Prefix + "/namespace-owner.json" }
func (f *FS) claimLease() error {
	f.leaseMu.Lock()
	defer f.leaseMu.Unlock()
	ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
	defer cancel()
	opts := minio.PutObjectOptions{ContentType: "application/json"}
	reader, info, _, e := f.core.GetObject(ctx, f.cfg.Bucket, f.leaseKey(), minio.GetObjectOptions{})
	if e == nil {
		raw, readErr := io.ReadAll(io.LimitReader(reader, 4097))
		_ = reader.Close()
		if readErr != nil {
			return readErr
		}
		var old lease
		if len(raw) > 4096 || json.Unmarshal(raw, &old) != nil {
			return errors.New("invalid S3 namespace lease")
		}
		if old.Namespace != f.namespace {
			return errors.New("this S3 prefix belongs to a different namespace; restore its original object database or choose an unused prefix")
		}
		if old.Instance != f.instance && time.Now().Before(old.Until) {
			return errors.New("another File Browser instance owns this S3 namespace; stop it and wait for its lease to expire")
		}
		opts.SetMatchETag(info.ETag)
	} else {
		code := minio.ToErrorResponse(e).Code
		if code != "NoSuchKey" && code != "NoSuchObject" {
			return e
		}
		opts.SetMatchETagExcept("*")
	}
	value := lease{f.namespace, f.instance, time.Now().Add(time.Duration(f.cfg.LeaseSeconds) * time.Second)}
	raw, _ := json.Marshal(value)
	result, e := f.core.PutObject(ctx, f.cfg.Bucket, f.leaseKey(), bytes.NewReader(raw), int64(len(raw)), "", "", opts)
	if e != nil {
		return e
	}
	// Require actual conditional-write support. A service which silently ignores
	// If-None-Match cannot safely coordinate independent native installations.
	probe := minio.PutObjectOptions{}
	probe.SetMatchETagExcept("*")
	_, e = f.core.PutObject(ctx, f.cfg.Bucket, f.leaseKey(), bytes.NewReader(raw), int64(len(raw)), "", "", probe)
	if e == nil {
		return errors.New("S3 provider ignored conditional writes; refusing unsafe namespace access")
	}
	if minio.ToErrorResponse(e).StatusCode != 412 {
		return e
	}
	wrong := minio.PutObjectOptions{}
	wrong.SetMatchETag("deliberately-wrong-etag")
	_, e = f.core.PutObject(ctx, f.cfg.Bucket, f.leaseKey(), bytes.NewReader(raw), int64(len(raw)), "", "", wrong)
	if e == nil || minio.ToErrorResponse(e).StatusCode != 412 {
		return errors.New("S3 provider ignored If-Match; refusing unsafe namespace access")
	}
	f.leaseETag = result.ETag
	f.leaseUntil = value.Until
	return nil
}
func (f *FS) renewLease() error {
	f.leaseMu.Lock()
	defer f.leaseMu.Unlock()
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	next := lease{f.namespace, f.instance, time.Now().Add(time.Duration(f.cfg.LeaseSeconds) * time.Second)}
	raw, _ := json.Marshal(next)
	opts := minio.PutObjectOptions{}
	opts.SetMatchETag(f.leaseETag)
	result, e := f.core.PutObject(ctx, f.cfg.Bucket, f.leaseKey(), bytes.NewReader(raw), int64(len(raw)), "", "", opts)
	if e == nil {
		f.leaseETag = result.ETag
		f.leaseUntil = next.Until
	} else if minio.ToErrorResponse(e).StatusCode == 412 {
		f.leaseUntil = time.Time{}
	}
	return e
}
func (f *FS) releaseLease() error {
	f.leaseMu.Lock()
	defer f.leaseMu.Unlock()
	if f.leaseETag == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, _ := json.Marshal(lease{f.namespace, f.instance, time.Now().Add(-time.Second)})
	opts := minio.PutObjectOptions{}
	opts.SetMatchETag(f.leaseETag)
	_, e := f.core.PutObject(ctx, f.cfg.Bucket, f.leaseKey(), bytes.NewReader(raw), int64(len(raw)), "", "", opts)
	f.leaseUntil = time.Time{}
	return e
}
func (f *FS) heartbeat() {
	defer f.workers.Done()
	t := time.NewTicker(time.Duration(f.cfg.LeaseSeconds/4) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-t.C:
			if e := f.renewLease(); e != nil {
				continue
			}
			_ = f.collectGarbage()
		}
	}
}
