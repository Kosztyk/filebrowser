package fileutils

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/spf13/afero"
)

// CopyDir copies a directory from source to dest and all
// of its sub-directories. It doesn't stop if it finds an error
// during the copy. Returns an error if any.
func CopyDir(afs afero.Fs, source, dest string, fileMode, dirMode fs.FileMode) error {
	source, dest = path.Clean(source), path.Clean(dest)
	if dest == source || strings.HasPrefix(dest, source+"/") || source == "/" || dest == "/" {
		return os.ErrInvalid
	}
	// Get properties of source.
	srcinfo, err := afs.Stat(source)
	if err != nil {
		return err
	}

	// Create the destination directory.
	err = afs.MkdirAll(dest, srcinfo.Mode().Perm())
	if err != nil {
		return err
	}

	dir, err := afs.Open(source)
	if err != nil {
		return err
	}
	defer dir.Close()

	// Bound directory reads and preserve the first error while continuing
	// to copy siblings. Avoid a growing list of every failure in a large tree.
	var first error
	for {
		entries, readErr := dir.Readdir(256)
		for _, obj := range entries {
			src, dst := path.Join(source, obj.Name()), path.Join(dest, obj.Name())
			if obj.IsDir() {
				err = CopyDir(afs, src, dst, fileMode, dirMode)
			} else {
				err = CopyFile(afs, src, dst, fileMode, dirMode)
			}
			if err != nil && first == nil {
				first = err
			}
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return errors.Join(first, readErr)
		}
		if readErr != nil || len(entries) == 0 {
			return first
		}
	}
}
