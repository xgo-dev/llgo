package execgroup

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Simulate loss of the driver handle while the worker is still running.
// There is no context cancellation to terminate the process in this test.
func TestWorkerJobClose(t *testing.T) {
	if os.Getenv("LLGO_TEST_JOB_WORKER") == "1" {
		os.Stdout.Write([]byte{'R'})
		time.Sleep(time.Minute)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(context.Background(), exe, "-test.run=^TestWorkerJobClose$")
	cmd.Env = append(os.Environ(), "LLGO_TEST_JOB_WORKER=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	release, err := StartWorker(cmd)
	if err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
	var ready [1]byte
	_, readErr := io.ReadFull(out, ready[:])
	release()
	// Closing the job can terminate the process with exit code zero.
	// Require actual exit before the fallback kill, regardless of exit code.
	waitErr := cmd.Wait()
	if !timer.Stop() {
		t.Fatal("worker timed out waiting for startup or job termination")
	}
	if readErr != nil || ready[0] != 'R' {
		t.Fatalf("worker failed to start: %q, %v", ready, readErr)
	}
	if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
		t.Fatalf("worker did not exit after job close: %v", waitErr)
	}
}
