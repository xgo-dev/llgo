//go:build unix

package runtimehooks

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

const sigpipeStdioHelperModeEnv = "LLGO_TEST_SIGPIPE_STDIO_MODE"

func sigpipeStdioFail(status *os.File, code int, format string, args ...any) {
	if status != nil {
		_, _ = fmt.Fprintf(status, format+"\n", args...)
	}
	os.Exit(code)
}

func waitSigpipeNotification(ch <-chan os.Signal) error {
	select {
	case got := <-ch:
		if got != syscall.SIGPIPE {
			return fmt.Errorf("got signal %v, want SIGPIPE", got)
		}
		return nil
	case <-time.After(3 * time.Second):
		return errors.New("timeout waiting for SIGPIPE notification")
	}
}

func drainSigpipeChan(ch <-chan os.Signal) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func runSigpipeStdioHelper(mode string) {
	switch mode {
	case "stdout_default":
		_, _ = os.Stdout.Write([]byte("broken-stdout\n"))
		os.Exit(0)

	case "stderr_default":
		_, _ = os.Stderr.Write([]byte("broken-stderr\n"))
		os.Exit(0)

	case "extra_fd_default":
		f3 := os.NewFile(3, "fd3")
		if f3 == nil {
			fmt.Println("missing fd 3")
			os.Exit(10)
		}
		_, err := f3.Write([]byte("broken-fd3"))
		if !errors.Is(err, syscall.EPIPE) {
			fmt.Printf("fd 3 write: got %v, want EPIPE\n", err)
			os.Exit(11)
		}
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			fmt.Printf("local pipe write: %v\n", err)
			os.Exit(12)
		}
		os.Exit(0)

	case "ignore_stdio":
		status := os.NewFile(3, "status")
		signal.Ignore(syscall.SIGPIPE)
		if !signal.Ignored(syscall.SIGPIPE) {
			sigpipeStdioFail(status, 20, "expected signal.Ignored(SIGPIPE)=true after Ignore")
		}
		if _, err := os.Stdout.Write([]byte("ignored-stdout")); !errors.Is(err, syscall.EPIPE) {
			sigpipeStdioFail(status, 21, "ignored stdout write: got %v, want EPIPE", err)
		}
		if _, err := os.Stderr.Write([]byte("ignored-stderr")); !errors.Is(err, syscall.EPIPE) {
			sigpipeStdioFail(status, 22, "ignored stderr write: got %v, want EPIPE", err)
		}
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			sigpipeStdioFail(status, 23, "ignored local pipe: %v", err)
		}
		os.Exit(0)

	case "notify_stdio":
		status := os.NewFile(3, "status")
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, syscall.SIGPIPE)
		if _, err := os.Stdout.Write([]byte("notify-stdout")); !errors.Is(err, syscall.EPIPE) {
			sigpipeStdioFail(status, 30, "notify stdout write: got %v, want EPIPE", err)
		}
		if err := waitSigpipeNotification(ch); err != nil {
			sigpipeStdioFail(status, 31, "notify stdout signal: %v", err)
		}
		drainSigpipeChan(ch)
		if _, err := os.Stderr.Write([]byte("notify-stderr")); !errors.Is(err, syscall.EPIPE) {
			sigpipeStdioFail(status, 32, "notify stderr write: got %v, want EPIPE", err)
		}
		if err := waitSigpipeNotification(ch); err != nil {
			sigpipeStdioFail(status, 33, "notify stderr signal: %v", err)
		}
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			sigpipeStdioFail(status, 34, "notify local pipe: %v", err)
		}
		os.Exit(0)

	case "stdout_after_notify_stop":
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGPIPE)
		signal.Stop(ch)
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			fmt.Fprintf(os.Stderr, "post-stop local pipe: %v\n", err)
			os.Exit(40)
		}
		_, _ = os.Stdout.Write([]byte("post-stop-stdout"))
		os.Exit(0)

	case "stderr_after_notify_reset":
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGPIPE)
		signal.Reset(syscall.SIGPIPE)
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			fmt.Fprintf(os.Stdout, "post-reset local pipe: %v\n", err)
			os.Exit(41)
		}
		_, _ = os.Stderr.Write([]byte("post-reset-stderr"))
		os.Exit(0)

	case "stdout_after_ignore_reset":
		signal.Ignore(syscall.SIGPIPE)
		signal.Reset(syscall.SIGPIPE)
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			fmt.Fprintf(os.Stderr, "post-ignore-reset local pipe: %v\n", err)
			os.Exit(42)
		}
		_, _ = os.Stdout.Write([]byte("post-ignore-reset-stdout"))
		os.Exit(0)

	case "inherited_ignore_stdio":
		status := os.NewFile(3, "status")
		if !signal.Ignored(syscall.SIGPIPE) {
			sigpipeStdioFail(status, 50, "expected inherited SIG_IGN to report Ignored=true")
		}
		if _, err := os.Stdout.Write([]byte("inherited-stdout")); !errors.Is(err, syscall.EPIPE) {
			sigpipeStdioFail(status, 51, "inherited stdout write: got %v, want EPIPE", err)
		}
		if _, err := os.Stderr.Write([]byte("inherited-stderr")); !errors.Is(err, syscall.EPIPE) {
			sigpipeStdioFail(status, 52, "inherited stderr write: got %v, want EPIPE", err)
		}
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, syscall.SIGPIPE)
		if _, err := os.Stdout.Write([]byte("inherited-notify-stdout")); !errors.Is(err, syscall.EPIPE) {
			sigpipeStdioFail(status, 53, "inherited notify stdout write: got %v, want EPIPE", err)
		}
		if err := waitSigpipeNotification(ch); err != nil {
			sigpipeStdioFail(status, 54, "inherited notify stdout signal: %v", err)
		}
		signal.Stop(ch)
		if !signal.Ignored(syscall.SIGPIPE) {
			sigpipeStdioFail(status, 55, "expected inherited SIG_IGN restored after Stop")
		}
		if _, err := os.Stderr.Write([]byte("inherited-post-stop-stderr")); !errors.Is(err, syscall.EPIPE) {
			sigpipeStdioFail(status, 56, "inherited post-stop stderr write: got %v, want EPIPE", err)
		}
		os.Exit(0)

	default:
		os.Exit(99)
	}
}

func assertKilledBySigpipe(t *testing.T, mode string, err error, extraOut []byte) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: child exited 0, expected termination by SIGPIPE (output=%q)", mode, extraOut)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("%s: unexpected error type %T: %v", mode, err, err)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		t.Fatalf("%s: unexpected WaitStatus type %T", mode, exitErr.Sys())
	}
	if !ws.Signaled() || ws.Signal() != syscall.SIGPIPE {
		t.Fatalf("%s: got signaled=%v sig=%v exit=%d, want SIGPIPE (output=%q)",
			mode, ws.Signaled(), ws.Signal(), ws.ExitStatus(), extraOut)
	}
}

func TestOsSigpipeStdio(t *testing.T) {
	if mode := os.Getenv(sigpipeStdioHelperModeEnv); mode != "" {
		runSigpipeStdioHelper(mode)
		return
	}
	if signal.Ignored(syscall.SIGPIPE) {
		t.Skip("test runner inherited SIG_IGN for SIGPIPE")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	if err := r.Close(); err != nil {
		_ = w.Close()
		t.Fatalf("close broken pipe reader: %v", err)
	}
	defer w.Close()

	newCmd := func(mode string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestOsSigpipeStdio$")
		cmd.Env = append(os.Environ(), sigpipeStdioHelperModeEnv+"="+mode)
		return cmd
	}

	killCases := []struct {
		mode      string
		breakOut  bool
		breakErr  bool
		wantEmpty bool
	}{
		{mode: "stdout_default", breakOut: true, wantEmpty: true},
		{mode: "stderr_default", breakErr: true, wantEmpty: true},
		{mode: "stdout_after_notify_stop", breakOut: true, wantEmpty: true},
		{mode: "stderr_after_notify_reset", breakErr: true, wantEmpty: true},
	}
	if sigpipeIsLLGo {
		// Upstream Go's signal_disable does not clear sig.ignored after
		// signal.Ignore; LLGo restores the default caught SIGPIPE handler on
		// Reset so broken stdout terminates with SIGPIPE again.
		killCases = append(killCases, struct {
			mode      string
			breakOut  bool
			breakErr  bool
			wantEmpty bool
		}{mode: "stdout_after_ignore_reset", breakOut: true, wantEmpty: true})
	}
	for _, tc := range killCases {
		t.Run(tc.mode, func(t *testing.T) {
			cmd := newCmd(tc.mode)
			var other bytes.Buffer
			if tc.breakOut {
				cmd.Stdout = w
				cmd.Stderr = &other
			} else {
				cmd.Stdout = &other
				cmd.Stderr = w
			}
			err := cmd.Run()
			assertKilledBySigpipe(t, tc.mode, err, other.Bytes())
			if tc.wantEmpty && other.Len() != 0 {
				t.Fatalf("%s: unexpected output on non-broken stream: %q", tc.mode, other.String())
			}
		})
	}

	t.Run("extra_fd_default", func(t *testing.T) {
		cmd := newCmd("extra_fd_default")
		cmd.ExtraFiles = []*os.File{w}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("extra_fd_default failed: %v\noutput:\n%s", err, out)
		}
	})

	for _, mode := range []string{"ignore_stdio", "notify_stdio"} {
		t.Run(mode, func(t *testing.T) {
			sr, sw, err := os.Pipe()
			if err != nil {
				t.Fatalf("status pipe: %v", err)
			}
			defer sr.Close()

			cmd := newCmd(mode)
			cmd.Stdout = w
			cmd.Stderr = w
			cmd.ExtraFiles = []*os.File{sw}
			if err := cmd.Start(); err != nil {
				_ = sw.Close()
				t.Fatalf("%s start: %v", mode, err)
			}
			_ = sw.Close()
			diagBytes, _ := io.ReadAll(sr)
			if err := cmd.Wait(); err != nil {
				t.Fatalf("%s failed: %v\ndiag:\n%s", mode, err, diagBytes)
			}
		})
	}

	if sigpipeIsLLGo {
		t.Run("inherited_ignore_stdio", func(t *testing.T) {
			sr, sw, err := os.Pipe()
			if err != nil {
				t.Fatalf("status pipe: %v", err)
			}
			defer sr.Close()

			cmd := exec.Command("/bin/sh", "-c", `trap "" PIPE; exec "$1" -test.run=^TestOsSigpipeStdio$`, "sh", os.Args[0])
			cmd.Env = append(os.Environ(), sigpipeStdioHelperModeEnv+"=inherited_ignore_stdio")
			cmd.Stdout = w
			cmd.Stderr = w
			cmd.ExtraFiles = []*os.File{sw}
			if err := cmd.Start(); err != nil {
				_ = sw.Close()
				t.Fatalf("inherited_ignore_stdio start: %v", err)
			}
			_ = sw.Close()
			diagBytes, _ := io.ReadAll(sr)
			if err := cmd.Wait(); err != nil {
				t.Fatalf("inherited_ignore_stdio failed: %v\ndiag:\n%s", err, diagBytes)
			}
		})
	}
}
