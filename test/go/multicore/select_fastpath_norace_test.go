//go:build !race

package multicore

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestSelectBlockingSendClosedDeferReuseNoRace exercises a blocking send in
// select woken by a concurrent close(ch), verifying that recovering the panic
// in defer and executing another blocking select cleanly reuses cachedSelect
// and inlineLeaf.
func TestSelectBlockingSendClosedDeferReuseNoRace(t *testing.T) {
	orig := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(orig)

	sendClosed := make(chan int)
	deferCh := make(chan int, 1)
	idle := make(chan int)
	senderDone := make(chan struct{})
	var gotInDefer int
	var panicRecovered bool
	go func() {
		defer close(senderDone)
		time.Sleep(time.Millisecond)
		close(sendClosed)
		time.Sleep(time.Millisecond)
		deferCh <- 77
	}()
	func() {
		defer func() {
			if r := recover(); r != nil && strings.Contains(fmt.Sprint(r), "send on closed channel") {
				panicRecovered = true
				select {
				case gotInDefer = <-deferCh:
				case <-idle:
					t.Errorf("unexpected idle recv in defer")
				}
			}
		}()
		select {
		case sendClosed <- 1:
		case <-idle:
		}
	}()
	<-senderDone
	if !panicRecovered || gotInDefer != 77 {
		t.Fatalf("panicRecovered=%v gotInDefer=%d, want true and 77", panicRecovered, gotInDefer)
	}
}
