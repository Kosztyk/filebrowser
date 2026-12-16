package objectstore

import (
	"encoding/json"
	"errors"
	"os"
	"time"

	minio "github.com/minio/minio-go/v7"
	bolt "go.etcd.io/bbolt"
)

func (f *FS) collectGarbage() error {
	if e := f.ensureWrite(); e != nil {
		return e
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := []string{}
	e := f.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("retired")).ForEach(func(k, v []byte) error {
			var row blobRecord
			if e := json.Unmarshal(v, &row); e != nil {
				return e
			}
			if time.Since(row.Created) > time.Duration(f.cfg.RetiredDays)*24*time.Hour && len(keys) < 100 {
				keys = append(keys, string(k))
			}
			return nil
		})
	})
	if e != nil {
		return e
	}
	for _, key := range keys {
		ctx, cancel := f.requestContext()
		e = f.core.RemoveObject(ctx, f.cfg.Bucket, key, minio.RemoveObjectOptions{})
		cancel()
		if e != nil {
			return e
		}
		if e = f.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("retired")).Delete([]byte(key)) }); e != nil {
			return e
		}
	}
	referenced := map[string]bool{}
	e = f.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("multipart")).ForEach(func(_, v []byte) error {
			var m multipart
			if e := json.Unmarshal(v, &m); e != nil {
				return e
			}
			referenced[m.Tail] = true
			referenced[m.WorkTail] = true
			if m.Before != nil {
				referenced[m.Before.Tail] = true
			}
			return nil
		})
	})
	if e != nil {
		return e
	}
	entries, e := os.ReadDir(f.cache)
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	for _, entry := range entries {
		if referenced[entry.Name()] {
			continue
		}
		if i, e := entry.Info(); e == nil && time.Since(i.ModTime()) > time.Hour {
			f.removeTail(entry.Name())
		}
	}
	return nil
}
