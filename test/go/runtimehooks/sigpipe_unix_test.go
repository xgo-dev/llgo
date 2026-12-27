//go:build unix

package runtimehooks

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"
)

const sigpipeHelperModeEnv = "LLGO_TEST_SIGPIPE_HELPER_MODE"

// canReceiveDirectSigpipeNotify reports whether syscall.Kill(pid, SIGPIPE)
// is delivered to os/signal.Notify on the current runtime and OS.
// Upstream Go's runtime/signal_unix.go (sigfwdgo) unconditionally ignores
// kernel-delivered SIGPIPE on darwin (golang.org/issue/33384), whereas LLGo's
// async-signal-safe handler delivers wanted SIGPIPE notifications on both
// darwin and linux.
func canReceiveDirectSigpipeNotify() bool {
	return sigpipeIsLLGo || runtime.GOOS != "darwin"
}

func checkClosedPipeWriteReturnsEPIPE() error {
	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("os.Pipe: %w", err)
	}
	defer w.Close()
	if err := r.Close(); err != nil {
		return fmt.Errorf("close read end: %w", err)
	}
	_, err = w.Write([]byte("broken-pipe-write"))
	if err == nil {
		return errors.New("expected error writing to closed pipe, got nil")
	}
	if !errors.Is(err, syscall.EPIPE) {
		return fmt.Errorf("write to closed pipe: got %v, want EPIPE", err)
	}
	return nil
}

func checkClosedTCPWriteReturnsError() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("net.Listen: %w", err)
	}
	defer ln.Close()

	accepted := make(chan error, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			accepted <- aerr
			return
		}
		accepted <- conn.Close()
	}()

	c, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		return fmt.Errorf("net.DialTimeout: %w", err)
	}
	defer c.Close()

	if aerr := <-accepted; aerr != nil {
		return fmt.Errorf("server accept/close: %w", aerr)
	}

	// Wait for peer FIN so subsequent writes trigger peer RST + EPIPE/ECONNRESET.
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var one [1]byte
	if _, rerr := c.Read(one[:]); rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, syscall.ECONNRESET) {
		return fmt.Errorf("unexpected read err waiting for peer close: %w", rerr)
	}

	_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	payload := make([]byte, 4096)
	var writeErr error
	for i := 0; i < 64; i++ {
		_, writeErr = c.Write(payload)
		if writeErr != nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if writeErr == nil {
		return errors.New("expected error writing to peer-closed TCP socket, got nil")
	}
	if !errors.Is(writeErr, syscall.EPIPE) &&
		!errors.Is(writeErr, syscall.ECONNRESET) &&
		!errors.Is(writeErr, net.ErrClosed) {
		return fmt.Errorf("write to peer-closed TCP socket: got %v, want EPIPE/ECONNRESET/net.ErrClosed", writeErr)
	}
	return nil
}

func checkChildShSigpipe(wantKilledBySigpipe bool) error {
	cmd := exec.Command("/bin/sh", "-c", "kill -PIPE $$")
	err := cmd.Run()
	if wantKilledBySigpipe {
		if err == nil {
			return errors.New("child /bin/sh exited 0; SIGPIPE was unexpectedly ignored (SIG_IGN leaked)")
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return fmt.Errorf("unexpected child exec error %T: %w", err, err)
		}
		ws, ok := exitErr.Sys().(syscall.WaitStatus)
		if !ok {
			return fmt.Errorf("unexpected WaitStatus type %T", exitErr.Sys())
		}
		// Some /bin/sh implementations exit with 128+SIGPIPE (141) rather than
		// dying directly from SIGPIPE when executing `kill -PIPE $$`.
		if ws.Signaled() && ws.Signal() == syscall.SIGPIPE {
			return nil
		}
		if ws.Exited() && ws.ExitStatus() == 128+int(syscall.SIGPIPE) {
			return nil
		}
		return fmt.Errorf("child /bin/sh did not terminate from SIGPIPE: err=%v signaled=%v sig=%v exit=%d",
			err, ws.Signaled(), ws.Signal(), ws.ExitStatus())
	}
	if err != nil {
		return fmt.Errorf("expected child /bin/sh to ignore SIGPIPE and exit 0, got %v", err)
	}
	return nil
}

func runSigpipeHelper(mode string) {
	switch mode {
	case "fresh":
		if signal.Ignored(syscall.SIGPIPE) {
			fmt.Println("fresh child unexpectedly reported signal.Ignored(SIGPIPE)=true")
			os.Exit(10)
		}
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			fmt.Printf("fresh pipe: %v\n", err)
			os.Exit(11)
		}
		if err := checkClosedTCPWriteReturnsError(); err != nil {
			fmt.Printf("fresh tcp: %v\n", err)
			os.Exit(12)
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGPIPE); err != nil {
			fmt.Printf("fresh self-kill: %v\n", err)
			os.Exit(13)
		}
		if err := checkChildShSigpipe(true); err != nil {
			fmt.Printf("fresh child exec: %v\n", err)
			os.Exit(14)
		}
		os.Exit(0)

	case "notify_stop_reset":
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, syscall.SIGPIPE)
		if canReceiveDirectSigpipeNotify() {
			if err := syscall.Kill(os.Getpid(), syscall.SIGPIPE); err != nil {
				fmt.Printf("notify self-kill: %v\n", err)
				os.Exit(20)
			}
			select {
			case got := <-ch:
				if got != syscall.SIGPIPE {
					fmt.Printf("got signal %v, want SIGPIPE\n", got)
					os.Exit(21)
				}
			case <-time.After(3 * time.Second):
				fmt.Println("timeout waiting for SIGPIPE notification")
				os.Exit(22)
			}
		}
		signal.Stop(ch)
		signal.Reset(syscall.SIGPIPE)
		signal.Reset()

		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			fmt.Printf("post-reset pipe: %v\n", err)
			os.Exit(23)
		}
		if err := checkClosedTCPWriteReturnsError(); err != nil {
			fmt.Printf("post-reset tcp: %v\n", err)
			os.Exit(24)
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGPIPE); err != nil {
			fmt.Printf("post-reset self-kill: %v\n", err)
			os.Exit(25)
		}
		if err := checkChildShSigpipe(true); err != nil {
			fmt.Printf("post-reset child exec: %v\n", err)
			os.Exit(26)
		}
		os.Exit(0)

	case "ignore":
		signal.Ignore(syscall.SIGPIPE)
		if !signal.Ignored(syscall.SIGPIPE) {
			fmt.Println("expected signal.Ignored(SIGPIPE)=true after signal.Ignore")
			os.Exit(30)
		}
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			fmt.Printf("ignored pipe: %v\n", err)
			os.Exit(31)
		}
		if err := checkChildShSigpipe(false); err != nil {
			fmt.Printf("ignored child exec: %v\n", err)
			os.Exit(32)
		}
		if sigpipeIsLLGo {
			// Verify Reset restores LLGo's default caught SIGPIPE handler so
			// writes still return EPIPE and child execs inherit SIG_DFL again.
			signal.Reset(syscall.SIGPIPE)
			if signal.Ignored(syscall.SIGPIPE) {
				fmt.Println("expected signal.Ignored(SIGPIPE)=false after Reset")
				os.Exit(33)
			}
			if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
				fmt.Printf("post-ignore-reset pipe: %v\n", err)
				os.Exit(34)
			}
			if err := checkChildShSigpipe(true); err != nil {
				fmt.Printf("post-ignore-reset child exec: %v\n", err)
				os.Exit(35)
			}
		}
		os.Exit(0)

	case "inherited_ignore":
		if !signal.Ignored(syscall.SIGPIPE) {
			fmt.Println("expected inherited SIG_IGN to report signal.Ignored(SIGPIPE)=true")
			os.Exit(40)
		}
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			fmt.Printf("inherited-ignore pipe: %v\n", err)
			os.Exit(41)
		}
		if err := checkChildShSigpipe(false); err != nil {
			fmt.Printf("inherited-ignore child exec: %v\n", err)
			os.Exit(42)
		}
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, syscall.SIGPIPE)
		if signal.Ignored(syscall.SIGPIPE) {
			fmt.Println("expected signal.Ignored(SIGPIPE)=false while Notify is active")
			os.Exit(43)
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGPIPE); err != nil {
			fmt.Printf("inherited-ignore notify kill: %v\n", err)
			os.Exit(44)
		}
		select {
		case got := <-ch:
			if got != syscall.SIGPIPE {
				fmt.Printf("inherited-ignore notify got %v, want SIGPIPE\n", got)
				os.Exit(45)
			}
		case <-time.After(3 * time.Second):
			fmt.Println("inherited-ignore timeout waiting for SIGPIPE")
			os.Exit(46)
		}
		signal.Stop(ch)
		if !signal.Ignored(syscall.SIGPIPE) {
			fmt.Println("expected inherited SIG_IGN restored after Stop")
			os.Exit(47)
		}
		if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
			fmt.Printf("inherited-ignore post-stop pipe: %v\n", err)
			os.Exit(48)
		}
		if err := checkChildShSigpipe(false); err != nil {
			fmt.Printf("inherited-ignore post-stop child exec: %v\n", err)
			os.Exit(49)
		}
		os.Exit(0)

	default:
		fmt.Printf("unknown helper mode %q\n", mode)
		os.Exit(99)
	}
}

func TestSigpipeConcurrentPeerCloseRaces(t *testing.T) {
	if mode := os.Getenv(sigpipeHelperModeEnv); mode != "" {
		runSigpipeHelper(mode)
		return
	}

	const workers = 50
	errCh := make(chan error, workers*2)
	var wg sync.WaitGroup

	// 50 concurrent os.Pipe() peer-close write races without signal.Ignore.
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r, w, err := os.Pipe()
			if err != nil {
				errCh <- fmt.Errorf("pipe[%d] create: %w", id, err)
				return
			}
			defer w.Close()

			var closeWG sync.WaitGroup
			closeWG.Add(1)
			go func() {
				defer closeWG.Done()
				_ = r.Close()
			}()

			var werr error
			buf := []byte("sigpipe-pipe-race")
			for attempt := 0; attempt < 200; attempt++ {
				_, werr = w.Write(buf)
				if werr != nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
			closeWG.Wait()
			if werr == nil {
				errCh <- fmt.Errorf("pipe[%d]: expected EPIPE, got nil", id)
				return
			}
			if !errors.Is(werr, syscall.EPIPE) {
				errCh <- fmt.Errorf("pipe[%d]: got %v, want EPIPE", id, werr)
			}
		}(i)
	}

	// 50 concurrent loopback TCP peer-close write races without signal.Ignore.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	var srvWG sync.WaitGroup
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				_ = c.Close()
			}(conn)
		}
	}()

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			c, derr := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
			if derr != nil {
				errCh <- fmt.Errorf("tcp[%d] dial: %w", id, derr)
				return
			}
			defer c.Close()

			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			var one [1]byte
			_, _ = c.Read(one[:])

			_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
			payload := make([]byte, 4096)
			var werr error
			for attempt := 0; attempt < 64; attempt++ {
				_, werr = c.Write(payload)
				if werr != nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if werr == nil {
				errCh <- fmt.Errorf("tcp[%d]: expected EPIPE/ECONNRESET/net.ErrClosed, got nil", id)
				return
			}
			if !errors.Is(werr, syscall.EPIPE) &&
				!errors.Is(werr, syscall.ECONNRESET) &&
				!errors.Is(werr, net.ErrClosed) {
				errCh <- fmt.Errorf("tcp[%d]: unexpected err %v", id, werr)
			}
		}(i)
	}

	wg.Wait()
	_ = ln.Close()
	srvWG.Wait()
	close(errCh)

	for e := range errCh {
		t.Error(e)
	}
}

func TestSigpipeSubprocessSemantics(t *testing.T) {
	if signal.Ignored(syscall.SIGPIPE) {
		t.Skip("test runner inherited SIG_IGN for SIGPIPE")
	}

	for _, mode := range []string{"fresh", "notify_stop_reset", "ignore"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestSigpipeConcurrentPeerCloseRaces$")
			cmd.Env = append(os.Environ(), sigpipeHelperModeEnv+"="+mode)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("helper mode %s failed: %v\noutput:\n%s", mode, err, out)
			}
		})
	}

	if sigpipeIsLLGo {
		t.Run("inherited_ignore", func(t *testing.T) {
			cmd := exec.Command("/bin/sh", "-c", `trap "" PIPE; exec "$1" -test.run=^TestSigpipeConcurrentPeerCloseRaces$`, "sh", os.Args[0])
			cmd.Env = append(os.Environ(), sigpipeHelperModeEnv+"=inherited_ignore")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("helper mode inherited_ignore failed: %v\noutput:\n%s", err, out)
			}
		})
	}
}

func TestSigpipeNotifyDelivery(t *testing.T) {
	if !canReceiveDirectSigpipeNotify() {
		t.Skip("upstream Go runtime drops kernel-delivered SIGPIPE on darwin (golang.org/issue/33384)")
	}
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGPIPE)
	defer signal.Stop(ch)

	if err := syscall.Kill(os.Getpid(), syscall.SIGPIPE); err != nil {
		t.Fatalf("Kill(SIGPIPE): %v", err)
	}

	select {
	case got := <-ch:
		if got != syscall.SIGPIPE {
			t.Fatalf("got signal %v, want SIGPIPE", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for SIGPIPE delivery")
	}

	signal.Stop(ch)
	if err := checkClosedPipeWriteReturnsEPIPE(); err != nil {
		t.Fatalf("after Stop: %v", err)
	}
}
