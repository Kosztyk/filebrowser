package fbhttp

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/filebrowser/filebrowser/v2/files"
	bolt "go.etcd.io/bbolt"
)

type moveIntent struct {
	ID                                   string
	Owner                                uint
	Scope, Source, Destination, Identity string
	History                              [][2]string
}

func remapPath(p, source, destination string) string {
	if !insidePath(source, p) {
		return p
	}
	rel, _ := filepath.Rel(source, p)
	if rel == "." {
		return destination
	}
	return filepath.Join(destination, rel)
}
func (f *featureRuntime) prepareMove(d *data, source, destination string) (func(bool) error, error) {
	raw := files.WithoutPolicy(files.InternalFs(d.user.Fs))
	// A direct file rename with replacement has the same recovery policy as an
	// upload/editor save. Staged publication already took its own snapshot.
	if !files.IsPrivatePath(source) && !files.IsPrivatePath(destination) {
		if i, e := raw.Stat(destination); e == nil && i.Mode().IsRegular() {
			if e = files.Snapshot(d.user.Fs, destination); e != nil {
				return nil, e
			}
		}
	}
	history, e := files.HistoryMoves(raw, source, destination)
	if e != nil {
		return nil, e
	}
	info, e := raw.Stat(source)
	if e != nil {
		return nil, e
	}
	id, e := randomUploadID()
	if e != nil {
		return nil, e
	}
	intent := moveIntent{id, d.user.ID, scopeOf(d), source, destination, files.StableIdentity(info), history}
	// The quota lock spans the real namespace rename. The intent is durable first.
	done, e := f.accountMove(d, source, destination, history...)
	if e != nil {
		return nil, e
	}
	if e = f.m.journal.Update(func(tx *bolt.Tx) error { return putJSON(tx, "moves-v1", id, intent) }); e != nil {
		done(false)
		return nil, e
	}
	return func(success bool) error {
		done(success)
		if !success {
			return f.m.journal.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("moves-v1")).Delete([]byte(id)) })
		}
		return f.completeMove(d, intent)
	}, nil
}
func (f *featureRuntime) completeMove(d *data, intent moveIntent) error {
	if e := files.ReplayHistoryMoves(d.user.Fs, intent.History); e != nil {
		return e
	}
	e := f.m.journal.Update(func(tx *bolt.Tx) error {
		for _, kind := range []string{"trash", "quarantine"} {
			b := tx.Bucket([]byte(retainedBucket(kind)))
			var updates []storedRetained
			if e := b.ForEach(func(k, v []byte) error {
				var row storedRetained
				if e := json.Unmarshal(v, &row); e != nil {
					return e
				}
				old := filepath.Join(row.Scope, row.Stage)
				next := remapPath(old, filepath.Join(intent.Scope, intent.Source), filepath.Join(intent.Scope, intent.Destination))
				changed := old != next
				if changed {
					rel, e := filepath.Rel(row.Scope, next)
					if e != nil {
						return e
					}
					row.Stage = filepath.Join("/", rel)
					row.Retained.Stage = row.Stage
				}
				// Moving a visible directory changes the original recoverable paths too.
				if !files.IsPrivatePath(intent.Source) && !files.IsPrivatePath(intent.Destination) {
					old = filepath.Join(row.Scope, row.Path)
					next = remapPath(old, filepath.Join(intent.Scope, intent.Source), filepath.Join(intent.Scope, intent.Destination))
					if old != next {
						rel, _ := filepath.Rel(row.Scope, next)
						row.Path = filepath.Join("/", rel)
						row.Name = filepath.Base(row.Path)
						changed = true
					}
				}
				if changed {
					if row.ID != string(k) {
						return os.ErrInvalid
					}
					updates = append(updates, row)
				}
				return nil
			}); e != nil {
				return e
			}
			// Bolt forbids mutating a bucket during ForEach.
			for _, row := range updates {
				if e := putJSON(tx, retainedBucket(kind), row.ID, row); e != nil {
					return e
				}
			}
		}
		// Marks keep their identity on a visible move; private retained data is never
		// exposed as a favorite. Security records are invalidated by the version key.
		if !files.IsPrivatePath(intent.Source) && !files.IsPrivatePath(intent.Destination) {
			b := tx.Bucket([]byte("marks-v1"))
			var updates []storedMark
			var deletes [][]byte
			if e := b.ForEach(func(k, v []byte) error {
				var row storedMark
				if e := json.Unmarshal(v, &row); e != nil {
					return e
				}
				if row.Scope == intent.Scope && insidePath(intent.Source, row.Path) {
					row.Path = remapPath(row.Path, intent.Source, intent.Destination)
					row.Name = filepath.Base(row.Path)
					updates = append(updates, row)
					deletes = append(deletes, append([]byte(nil), k...))
					return nil
				}
				return nil
			}); e != nil {
				return e
			}
			for _, key := range deletes {
				if e := b.Delete(key); e != nil {
					return e
				}
			}
			for _, row := range updates {
				if e := putJSON(tx, "marks-v1", markStorageKey(row.Owner, row.Scope, row.Kind, row.Path), row); e != nil {
					return e
				}
			}
		}
		return tx.Bucket([]byte("moves-v1")).Delete([]byte(intent.ID))
	})
	return e
}
func (f *featureRuntime) recoverMoves() error {
	intents := []moveIntent{}
	e := f.m.journal.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("moves-v1")).ForEach(func(_, v []byte) error {
			var i moveIntent
			if e := json.Unmarshal(v, &i); e != nil {
				return e
			}
			intents = append(intents, i)
			return nil
		})
	})
	if e != nil {
		return e
	}
	for _, i := range intents {
		d, e := f.ownerData(i.Owner, i.Scope)
		if e != nil {
			continue
		}
		raw := files.WithoutPolicy(files.InternalFs(d.user.Fs))
		_, src := raw.Stat(i.Source)
		target, dst := raw.Stat(i.Destination)
		if os.IsNotExist(src) && dst == nil && (i.Identity == "" || files.StableIdentity(target) == i.Identity) {
			if e = f.completeMove(d, i); e != nil {
				return e
			}
			f.fileChanged(d, files.Change{Kind: "rename", Path: i.Destination, Previous: i.Source})
			continue
		}
		if src == nil {
			if e = f.m.journal.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("moves-v1")).Delete([]byte(i.ID)) }); e != nil {
				return e
			}
			continue
		}
		if !errors.Is(src, os.ErrNotExist) || !errors.Is(dst, os.ErrNotExist) {
			return errors.New("a pending file move requires review; refusing ambiguous metadata recovery")
		}
	}
	return nil
}
