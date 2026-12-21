package genfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "x_string.go")
	if err := os.Symlink(victim, out); err != nil {
		t.Skipf("TestWrite: cannot create symlink: %s", err)
	}

	if err := Write(out, []byte("package x\n")); err != nil {
		t.Fatalf("TestWrite: got err == %s, want err == nil", err)
	}

	if got, _ := os.ReadFile(victim); string(got) != "keep" {
		t.Errorf("TestWrite: the link target was written: got %q, want %q", got, "keep")
	}
	fi, err := os.Lstat(out)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Errorf("TestWrite: got mode %s at the output path, want a regular file", fi.Mode())
	}
	if got, _ := os.ReadFile(out); string(got) != "package x\n" {
		t.Errorf("TestWrite: got output %q, want %q", got, "package x\n")
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 2 {
		t.Errorf("TestWrite: got %d directory entries, want 2 (a temporary file was left behind)", len(ents))
	}
}
