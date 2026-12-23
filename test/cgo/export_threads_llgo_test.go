//go:build !wasm

package cgo

import (
	"os"
	"os/exec"
	"testing"
)

// mode optionally selects a build mode and build tags; omission uses exe.
func buildCExportFixture(t *testing.T, dir, output string, mode ...string) {
	t.Helper()
	compiler := os.Getenv("LLGO_TEST_LLGO")
	if compiler == "" {
		var err error
		compiler, err = exec.LookPath("llgo")
		if err != nil {
			t.Skip("llgo binary not found in PATH (set LLGO_TEST_LLGO to run C-export fixture)")
		}
	}
	args := []string{"build", "-o", output}
	if len(mode) != 0 {
		args = append(args, "-buildmode="+mode[0])
	}
	if len(mode) > 1 {
		args = append(args, "-tags="+mode[1])
	}
	cmd := exec.Command(compiler, append(args, ".")...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build C-export fixture: %v\n%s", err, out)
	}
}
