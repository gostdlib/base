// Package genfile writes the files the generators under values/generators produce.
package genfile

import (
	"crypto/rand"
	"os"
	"path/filepath"
)

// Write replaces the file at path with data. The data is written to a temporary file in the same directory that is
// then renamed over path, so a symbolic or hard link already at path is replaced rather than written through: a
// link committed under a generated file's name cannot redirect the write to a file elsewhere on the machine. A
// failed run also leaves the previous file intact instead of a truncated one. Regular files keep their permissions;
// new files are created with mode 0644 subject to the process umask.
func Write(path string, data []byte) error {
	info, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	mode := os.FileMode(0o644)
	preserveMode := info != nil && info.Mode().IsRegular()
	if preserveMode {
		mode = info.Mode().Perm()
	}
	// The leading dot makes the go command ignore a temporary file left behind by a crash.
	tmp := filepath.Join(filepath.Dir(path), ".genfile-"+rand.Text()+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil && preserveMode {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}
