package execgroup

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Simulate loss of the driver handle while the worker is blocked on input.
// There is no context cancellation to terminate the process in this test.
func TestWorkerJobClose(t *testing.T) {
	if os.Getenv("LLGO_TEST_JOB_WORKER") == "1" {
		io.Copy(io.Discard, os.Stdin)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(context.Background(), exe, "-test.run=^TestWorkerJobClose$")
	cmd.Env = append(os.Environ(), "LLGO_TEST_JOB_WORKER=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	release, err := StartWorker(cmd)
	if err != nil {
		t.Fatal(err)
	}
	release()
	// Bound the failure path. EOF would let the helper exit successfully.
	timer := time.AfterFunc(10*time.Second, func() { in.Close() })
	defer timer.Stop()
	if err := cmd.Wait(); err == nil {
		t.Fatal("worker survived closing the last job handle")
	}
}
