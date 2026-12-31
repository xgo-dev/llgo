package crosscompile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPatchNewlibRVSetjmp(t *testing.T) {
	sourceDir := t.TempDir()
	path := filepath.Join(sourceDir, "newlib", "libc", "machine", "riscv", "setjmp.S")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	original := "\tFREG_S fs0, 14*SZREG+ 0*SZFREG(a0)\n\tFREG_L fs1, 14*SZREG+ 1*SZFREG(a0)\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := patchNewlibRVSetjmp(sourceDir); err != nil {
		t.Fatal(err)
	}
	patched, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"FREG_S fs0, 56(a0)", "FREG_L fs1, 60(a0)"} {
		if !strings.Contains(string(patched), want) {
			t.Errorf("patched setjmp.S misses %q:\n%s", want, patched)
		}
	}
	if newlibRVSetjmpArith.Match(patched) {
		t.Errorf("patched setjmp.S still contains GNU-as arithmetic:\n%s", patched)
	}

	// Idempotent: a second run leaves the patched file untouched.
	if err := patchNewlibRVSetjmp(sourceDir); err != nil {
		t.Fatal(err)
	}
	again, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(patched) {
		t.Errorf("second patch changed the file:\n%s", again)
	}
}

func TestPatchNewlibRVSetjmpMissingFile(t *testing.T) {
	if err := patchNewlibRVSetjmp(t.TempDir()); err != nil {
		t.Fatalf("missing setjmp.S should be a no-op, got %v", err)
	}
}
