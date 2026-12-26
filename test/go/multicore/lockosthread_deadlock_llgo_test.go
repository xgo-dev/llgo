//go:build llgo

package multicore

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestLockOSThreadMainGenuineDeadlockDetected verifies under the LLGo runtime
// that when pinned main parks on a channel while a worker is still busy and
// that worker subsequently exits without sending, the all-idle notification
// wakes pinned main so the genuine deadlock is reported promptly instead of
// hanging forever.
func TestLockOSThreadMainGenuineDeadlockDetected(t *testing.T) {
	out, err := runLockOSThreadSubprocess(t, "main_lock_genuine_deadlock", 3*time.Second)
	if err == nil {
		t.Fatalf("expected genuine deadlock exit status 2, got exit 0\noutput:\n%s", strings.TrimSpace(out))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("genuine deadlock hung instead of exiting with diagnostic\noutput:\n%s", strings.TrimSpace(out))
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("expected exit status 2, got %v\noutput:\n%s", err, strings.TrimSpace(out))
	}
	if !strings.Contains(out, "all goroutines are asleep - deadlock!") {
		t.Fatalf("missing deadlock diagnostic in output:\n%s", strings.TrimSpace(out))
	}
}
