//go:build unix

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestCompilerModeInterrupt(t *testing.T) {
	ctx, stop := modeInProcess.buildContext()
	stop()
	if ctx.Done() != nil {
		t.Fatal("in-process compilation should preserve default signal handling")
	}

	realClang := os.Getenv("LLGO_CLANG")
	if realClang == "" {
		realClang = "clang"
	}
	realClang, err := exec.LookPath(realClang)
	if err != nil {
		t.Skipf("clang unavailable: %v", err)
	}
	bin := sharedLLGOBinary(t)
	for _, action := range []string{"build", "test"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			writeTestModuleFile(t, dir, "go.mod", "module example.com/interrupt\n\ngo 1.24\n")
			writeTestModuleFile(t, dir, "main.go", "package main\nfunc main(){println(42)}\n")
			writeTestModuleFile(t, dir, "main_test.go", "package main\nimport \"testing\"\nfunc TestA(t *testing.T){}\n")
			// Block only inside an emit worker. Other clang invocations
			// (such as the driver's version probe) must complete normally.
			clang := filepath.Join(dir, "clang-wrapper")
			script := `#!/bin/sh
case "$TMPDIR" in
  */llgo-emit-*)
    : > "$LLGO_EMIT_READY"
    while test -f "$LLGO_EMIT_READY"; do sleep 1; done
    exit 1 ;;
esac
exec "$LLGO_REAL_CLANG" "$@"
`
			if err := os.WriteFile(clang, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(dir, "emitting")
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, action, "-compiler-mode=exec", "-j=2", ".")
			cmd.Dir = dir
			cmd.WaitDelay = 2 * time.Second
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "LLGOENV=off", "TMPDIR="+dir,
				"LLGO_CLANG="+clang, "LLGO_REAL_CLANG="+realClang, "LLGO_CACHE="+filepath.Join(dir, "cache"), "LLGO_EMIT_READY="+marker)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait(); close(done) }()
			defer func() {
				os.Remove(marker)
				cancel()
				<-done
			}()
			for {
				select {
				case err := <-done:
					t.Fatalf("driver exited before emission: %v\n%s", err, &stderr)
				case <-time.After(20 * time.Millisecond):
				}
				if _, err := os.Stat(marker); err == nil {
					break
				}
			}
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil || cmd.ProcessState.ExitCode() != 1 {
					t.Fatalf("expected a canceled build, got %v\n%s", err, &stderr)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("driver failed to exit after interrupt")
			}
			if left, err := filepath.Glob(filepath.Join(dir, "llgo-emit-*")); err != nil || len(left) > 0 {
				t.Fatalf("driver exited before emitter cleanup: %v, %v", left, err)
			}
		})
	}
}
