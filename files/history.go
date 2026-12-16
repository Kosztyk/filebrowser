package files

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/afero"
)

// Versions live beside the file on the same filesystem, behind the existing
// private-path protection. Old contents are copied, never hardlinked to a file
// that an external editor could still modify in place.
type PreviousVersion struct {
	ID      string      `json:"id"`
	Created time.Time   `json:"created"`
	Size    int64       `json:"size"`
	Version FileVersion `json:"version"`
	Path    string      `json:"-"`
}

const historyBudget int64 = 100 << 30

func historyPrefix(dest string) string {
	s := sha256.Sum256([]byte(filepath.Base(dest)))
	return hex.EncodeToString(s[:16]) + "-"
}
func historyDir(dest string) string {
	return filepath.Join(filepath.Dir(dest), StagingDirectory, "history")
}

// ReadVersionMetadata checks the private metadata and data as a pair before
// listing, serving or removing them. No path is taken from the JSON.
func ReadVersionMetadata(fs afero.Fs, path string) (PreviousVersion, error) {
	const maxMetadata = 16 << 10
	var v PreviousVersion
	dir := filepath.Dir(path)
	prefix, suffix, ok := strings.Cut(filepath.Base(path), "-")
	if !ok || len(prefix) != 32 || !strings.HasSuffix(suffix, ".json") ||
		filepath.Base(dir) != "history" || filepath.Base(filepath.Dir(dir)) != StagingDirectory {
		return v, os.ErrInvalid
	}
	if _, e := hex.DecodeString(prefix); e != nil {
		return v, os.ErrInvalid
	}
	id := strings.TrimSuffix(suffix, ".json")
	if n, e := strconv.ParseInt(id, 10, 64); e != nil || n <= 0 || strconv.FormatInt(n, 10) != id {
		return v, os.ErrInvalid
	}
	i, _, e := Lstat(fs, path)
	if e != nil {
		return v, e
	}
	if !i.Mode().IsRegular() || i.Size() > maxMetadata {
		return v, os.ErrInvalid
	}
	f, e := fs.Open(path)
	if e != nil {
		return v, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, maxMetadata+1))
	if e != nil {
		return v, e
	}
	if len(b) > maxMetadata || json.Unmarshal(b, &v) != nil || v.ID != id ||
		v.Created.IsZero() || !v.Version.Exists || v.Size < 0 || v.Size != v.Version.Size {
		return PreviousVersion{}, os.ErrInvalid
	}
	v.Path = strings.TrimSuffix(path, ".json") + ".data"
	i, _, e = Lstat(fs, v.Path)
	if e != nil {
		return PreviousVersion{}, e
	}
	if !i.Mode().IsRegular() || i.Size() != v.Size {
		return PreviousVersion{}, ErrWriteConflict
	}
	return v, nil
}

func ListVersions(fs afero.Fs, dest string) ([]PreviousVersion, error) {
	policy := historyPolicy(fs)
	fs = InternalFs(fs)
	dir := historyDir(dest)
	infos, e := afero.ReadDir(fs, dir)
	if os.IsNotExist(e) {
		return []PreviousVersion{}, nil
	}
	if e != nil {
		return nil, e
	}
	out := []PreviousVersion{}
	prefix := historyPrefix(dest)
	for _, i := range infos {
		if !strings.HasPrefix(i.Name(), prefix) || !strings.HasSuffix(i.Name(), ".json") {
			continue
		}
		v, e := ReadVersionMetadata(fs, filepath.Join(dir, i.Name()))
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, e
		}
		if time.Since(v.Created) > time.Duration(policy.Days)*24*time.Hour {
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}
func snapshotPrevious(fs afero.Fs, dest string, current FileVersion) error {
	if !current.Exists {
		return nil
	}
	if p := policyOf(fs); p != nil && p.Read != nil {
		if e := p.Read(dest); e != nil {
			return e
		}
	}
	policy := historyPolicy(fs)
	fs = InternalFs(fs)
	dir := historyDir(dest)
	if i, _, e := Lstat(fs, dir); e == nil && (!i.IsDir() || i.Mode()&os.ModeSymlink != 0) {
		return os.ErrPermission
	} else if e != nil && !os.IsNotExist(e) {
		return e
	}
	if e := fs.MkdirAll(dir, 0700); e != nil {
		return e
	}
	if e := fs.Chmod(dir, 0700); e != nil {
		return e
	}
	versions, e := ListVersions(fs, dest)
	if e != nil {
		return e
	}
	infos, e := afero.ReadDir(fs, dir)
	if e != nil {
		return e
	}
	used := int64(0)
	for _, i := range infos {
		if i.Size() < 0 || i.Size() > policy.Bytes-used {
			return ErrCapacity
		}
		used += i.Size()
	}
	if current.Size > policy.Bytes-used {
		return fmt.Errorf("previous-version capacity reached (%d bytes); remove old versions before replacing this file", policy.Bytes)
	}
	id := fmt.Sprintf("%d", time.Now().UnixNano())
	name := filepath.Join(dir, historyPrefix(dest)+id)
	src, e := fs.Open(dest)
	if e != nil {
		return e
	}
	defer src.Close()
	out, e := fs.OpenFile(name+".data", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	ok := false
	createdMetadata := false
	defer func() {
		_ = out.Close()
		if !ok {
			_ = fs.Remove(name + ".data")
			if createdMetadata {
				_ = fs.Remove(name + ".json")
			}
		}
	}()
	if e = HintFileSize(fs, name+".data", current.Size); e != nil {
		return e
	}
	n, e := io.Copy(out, src)
	if e != nil {
		return e
	}
	if n != current.Size {
		return ErrWriteConflict
	}
	if e = out.Sync(); e != nil {
		return e
	}
	if e = out.Close(); e != nil {
		return e
	}
	v := PreviousVersion{ID: id, Created: time.Now(), Size: n, Version: current}
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	meta, e := fs.OpenFile(name+".json", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	createdMetadata = true
	_, e = meta.Write(b)
	if e == nil {
		e = meta.Sync()
	}
	c := meta.Close()
	if e != nil {
		return e
	}
	if c != nil {
		return c
	}
	if before, e := Version(fs, dest); e != nil || before != current {
		return ErrWriteConflict
	}
	syncPublicationDirectory(fs, dir)
	ok = true
	// Never evict the last usable snapshot before a replacement has been synced.
	for n, v := range versions {
		if n >= policy.Versions-1 {
			if e = fs.Remove(v.Path); e != nil && !os.IsNotExist(e) {
				return e
			}
			if e = fs.Remove(strings.TrimSuffix(v.Path, ".data") + ".json"); e != nil && !os.IsNotExist(e) {
				return e
			}
		}
	}
	return nil
}

// HistoryMoves records exact names before a namespace rename. Replaying these
// moves is idempotent, so a rename interrupted between content and metadata can
// finish after restart without detaching previous versions from their file.
func HistoryMoves(fs afero.Fs, source, destination string) ([][2]string, error) {
	fs = InternalFs(fs)
	info, e := fs.Stat(source)
	if e != nil || info.IsDir() {
		return nil, e
	}
	entries, e := afero.ReadDir(fs, historyDir(source))
	if os.IsNotExist(e) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var out [][2]string
	for _, i := range entries {
		if !strings.HasPrefix(i.Name(), historyPrefix(source)) {
			continue
		}
		suffix := strings.TrimPrefix(i.Name(), historyPrefix(source))
		if !strings.HasSuffix(suffix, ".data") && !strings.HasSuffix(suffix, ".json") {
			continue
		}
		from := filepath.Join(historyDir(source), i.Name())
		to := filepath.Join(historyDir(destination), historyPrefix(destination)+suffix)
		if from != to {
			out = append(out, [2]string{from, to})
		}
	}
	return out, nil
}
func ReplayHistoryMoves(fs afero.Fs, moves [][2]string) error {
	fs = WithoutPolicy(InternalFs(fs))
	for _, p := range moves {
		if _, e := fs.Stat(p[0]); os.IsNotExist(e) {
			if _, e = fs.Stat(p[1]); e != nil {
				return e
			}
			continue
		} else if e != nil {
			return e
		}
		if e := fs.MkdirAll(filepath.Dir(p[1]), 0700); e != nil {
			return e
		}
		if e := fs.Rename(p[0], p[1]); e != nil {
			return e
		}
	}
	return nil
}
func Snapshot(fs afero.Fs, path string) error {
	v, e := Version(fs, path)
	if e != nil {
		return e
	}
	return snapshotPrevious(fs, path, v)
}
