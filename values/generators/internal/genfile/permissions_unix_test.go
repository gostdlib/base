//go:build unix

package genfile

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWritePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "generated.go")
	// Umask is process-wide; do not run this test in parallel.
	prev := syscall.Umask(0o077)
	defer syscall.Umask(prev)
	writeAndCheck := func(mode os.FileMode) {
		t.Helper()
		if err := Write(path, []byte("package example\n")); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != mode {
			t.Errorf("got permissions %o, want %o", got, mode)
		}
	}
	writeAndCheck(0o600)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	writeAndCheck(0o640)
}
