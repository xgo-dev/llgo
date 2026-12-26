//go:build unix

package llvm

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestConfigureCompileAsmProcUnix(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "true")
	configureCompileAsmProc(cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("expected Unix process-group SysProcAttr{Setpgid: true}, got %+v", cmd.SysProcAttr)
	}
	if cmd.Cancel == nil {
		t.Fatal("expected Unix Cancel hook for process-group termination")
	}
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("unstarted cmd.Cancel() = %v, want os.ErrProcessDone", err)
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("cmd.Run(true): %v", err)
	}
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("reaped cmd.Cancel() = %v, want os.ErrProcessDone", err)
	}

	// Verify cancelling a running process group kills child processes too:
	// `sleep 60` inherits stdout, so if only `sh` were killed without the
	// negative-PGID kill, Wait would block until WaitDelay (6s).
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pgCmd := exec.CommandContext(ctx, "sh", "-c", "sleep 60 & echo ready; wait")
	configureCompileAsmProc(pgCmd)
	pgCmd.WaitDelay = 6 * time.Second
	stdout, err := pgCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := pgCmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var ready [6]byte
	if _, err := io.ReadFull(stdout, ready[:]); err != nil {
		t.Fatalf("reading ready marker: %v", err)
	}
	start := time.Now()
	cancel()
	waitErr := pgCmd.Wait()
	elapsed := time.Since(start)
	if waitErr == nil {
		t.Fatal("expected non-nil error after cancelling process group")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("process-group cancellation took %v (want < 3s); child sleep may have survived", elapsed)
	}
}
