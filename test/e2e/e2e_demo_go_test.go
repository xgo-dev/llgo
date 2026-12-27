package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2E_DemoGo_RunnableMatrix builds and executes all pure-Go runnable
// packages in _demo/go using the llgo CLI and compares stdout, stderr, and
// exit status byte-for-byte against stock `go run`.
func TestE2E_DemoGo_RunnableMatrix(t *testing.T) {
	t.Parallel()
	requireClang(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not found on PATH; skipping stock go run comparison")
	}

	demoGoDir := filepath.Join(resolvedRepoRoot, "_demo", "go")
	cases := []string{
		"./abimethod",
		"./cabi",
		"./createtemp-1654",
		"./gobuild",
		"./issue1538",
		"./linkname",
		"./osfile",
		"./stdlib",
		"./sync",
		"./sysopen-1654",
		"./timer",
	}

	for _, pkg := range cases {
		name := strings.TrimPrefix(pkg, "./")
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			goCmd := exec.Command(goBin, "run", pkg)
			goCmd.Dir = demoGoDir
			goCmd.Env = append(os.Environ(), "GOWORK=off")
			var goOut, goErr bytes.Buffer
			goCmd.Stdout = &goOut
			goCmd.Stderr = &goErr
			if err := goCmd.Run(); err != nil {
				t.Fatalf("stock go run %s failed: %v\nstdout:\n%s\nstderr:\n%s", pkg, err, goOut.String(), goErr.String())
			}

			bin := filepath.Join(t.TempDir(), name+".bin")
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:      demoGoDir,
				Output:   bin,
				Opt:      "-O2",
				Patterns: []string{pkg},
			})

			var llgoOut, llgoErr bytes.Buffer
			err := runWithETXTBSYRetry(context.Background(), func() error {
				llgoOut.Reset()
				llgoErr.Reset()
				llgoCmd := exec.Command(binPath)
				llgoCmd.Dir = demoGoDir
				llgoCmd.Stdout = &llgoOut
				llgoCmd.Stderr = &llgoErr
				return llgoCmd.Run()
			})
			if err != nil {
				t.Fatalf("llgo run %s failed: %v\nstdout:\n%s\nstderr:\n%s", pkg, err, llgoOut.String(), llgoErr.String())
			}

			if llgoOut.String() != goOut.String() {
				t.Fatalf("%s stdout mismatch:\ngot:\n%s\nwant:\n%s", pkg, llgoOut.String(), goOut.String())
			}
			if llgoErr.String() != goErr.String() {
				t.Fatalf("%s stderr mismatch:\ngot:\n%s\nwant:\n%s", pkg, llgoErr.String(), goErr.String())
			}
		})
	}
}
