//go:build unix

package runtimehooks

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

func TestSignalNotifyIgnoreStopReset(t *testing.T) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGWINCH)
	defer signal.Stop(ch)

	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatalf("FindProcess: %v", err)
	}
	if err := p.Signal(syscall.SIGWINCH); err != nil {
		t.Fatalf("Signal(SIGWINCH): %v", err)
	}
	select {
	case got := <-ch:
		if got != syscall.SIGWINCH {
			t.Fatalf("got signal %v, want SIGWINCH", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("signal timeout")
	}
	signal.Stop(ch)
	signal.Ignore(syscall.SIGWINCH)
	ignored := signal.Ignored(syscall.SIGWINCH)
	signal.Reset(syscall.SIGWINCH)
	if !ignored {
		t.Fatal("expected SIGWINCH ignored")
	}
}
