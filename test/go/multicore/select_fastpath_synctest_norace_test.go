//go:build !race && go1.25

package multicore

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
)

// TestSelectPass1HintWaiterToCloseNoRace exercises the intentional concurrent
// send-vs-close transition on an unbuffered channel with a confirmed parked
// receiver. synctest.Wait establishes durably that the receiver is queued on
// ch.recvq before racing close(ch) against select-with-default, so ch
// transitions monotonically from waiter-ready to closed-ready and MUST never
// spuriously take default.
func TestSelectPass1HintWaiterToCloseNoRace(t *testing.T) {
	orig := runtime.GOMAXPROCS(min(4, max(2, runtime.NumCPU())))
	defer runtime.GOMAXPROCS(orig)

	synctest.Test(t, func(t *testing.T) {
		for round := 0; round < 200; round++ {
			ch := make(chan int)
			waiterDone := make(chan struct{})
			go func() {
				defer close(waiterDone)
				<-ch
			}()
			synctest.Wait()

			go func() {
				close(ch)
			}()
			var sent, panicked, tookDefault bool
			func() {
				defer func() {
					if r := recover(); r != nil && strings.Contains(fmt.Sprint(r), "send on closed channel") {
						panicked = true
					}
				}()
				select {
				case ch <- 1:
					sent = true
				default:
					tookDefault = true
				}
			}()
			<-waiterDone
			if tookDefault || (!sent && !panicked) {
				t.Fatalf("round %d: waiter->close transition chose default (sent=%v panicked=%v tookDefault=%v)",
					round, sent, panicked, tookDefault)
			}
		}
	})
}
