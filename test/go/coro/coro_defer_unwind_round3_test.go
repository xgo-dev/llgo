package coro_test

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
)

//go:noinline
func r3NormalChildRangeDefer(p *r2Parker, log *[]string, mu *sync.Mutex) {
	for range r2SeqOne {
		defer func() {
			r := recover()
			mu.Lock()
			*log = append(*log, fmt.Sprintf("H.rec:%v", r))
			mu.Unlock()
		}()
		defer func() {
			p.park()
			panic("B")
		}()
	}
}

//go:noinline
func r3PoppedHostResumedChainPanics(p *r2Parker, log *[]string, mu *sync.Mutex) {
	defer recover()
	for range r2SeqOne {
		defer func() {
			r := recover()
			mu.Lock()
			*log = append(*log, fmt.Sprintf("H.rec:%v", r))
			mu.Unlock()
		}()
	}
	defer func() {
		p.park()
		panic("B")
	}()
	panic("H")
}

//go:noinline
func r3PoppedHostIndirectWrapper(p *r2Parker, log *[]string, mu *sync.Mutex) {
	r3PoppedHostResumedChainPanics(p, log, mu)
}

var r3CallersOut []string

//go:noinline
func r3RangeCallersRec() {
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		r3CallersOut = append(r3CallersOut, fr.Function)
		if !more {
			break
		}
	}
	_ = recover()
}

//go:noinline
func r3RangeCallersHost() {
	for range r2SeqOne {
		defer r3RangeCallersRec()
	}
	panic("callers-boom")
}

func TestCoroDeferUnwindRound3Regressions(t *testing.T) {
	for _, delay := range []bool{false, true} {
		mode := fmt.Sprintf("delay=%v", delay)

		// Round-3 P1 #1: Normal-returning child H with range-over-func defer chain
		// (boom parks & panics "B", rec recovers "B") MUST NOT supersede caller F's "F"!
		t.Run("r3_p1_1_normal_child_range_defer_preserves_outer/"+mode, func(t *testing.T) {
			p := newR2Parker(delay)
			defer p.close()
			gotCh := make(chan any, 1)
			var mu sync.Mutex
			var log []string
			go func() {
				defer func() { gotCh <- recover() }()
				func() {
					defer r3NormalChildRangeDefer(p, &log, &mu)
					panic("F")
				}()
			}()
			if got := <-gotCh; got != "F" {
				t.Fatalf("outer F lost across normal-returning child range defer: got %v, want F (log=%v)", got, log)
			}
			if got := strings.Join(log, ","); got != "H.rec:B" {
				t.Fatalf("child log = %q, want H.rec:B", got)
			}
		})

		// Round-3 P1 #2: Popped host H whose resumed .$deferChain panics "B", recovers "B",
		// then runs `defer recover()`: direct (range and non-range) MUST recover "F",
		// indirect M -> H MUST leave "F" unrecovered!
		t.Run("r3_p1_2_popped_host_resumed_chain_panics_direct_and_indirect/"+mode, func(t *testing.T) {
			p := newR2Parker(delay)
			defer p.close()
			var mu sync.Mutex
			var log1, log2, log3 []string

			rangeDirect := make(chan any, 1)
			rangeDone := make(chan struct{})
			go func() {
				defer close(rangeDone)
				defer close(rangeDirect)
				func() {
					defer func() { rangeDirect <- recover() }()
					for range r2SeqOne {
						defer r3PoppedHostResumedChainPanics(p, &log1, &mu)
					}
					panic("F-range")
				}()
			}()
			got1, ok1 := <-rangeDirect
			<-rangeDone
			if !ok1 || got1 != nil {
				t.Fatalf("direct range-deferred popped host failed test6: ok=%v F.next=%v, want ok=true nil (log=%v)", ok1, got1, log1)
			}
			if gotLog := strings.Join(log1, ","); gotLog != "H.rec:B" {
				t.Fatalf("direct range-deferred popped host log = %q, want H.rec:B", gotLog)
			}

			plainDirect := make(chan any, 1)
			plainDone := make(chan struct{})
			go func() {
				defer close(plainDone)
				defer close(plainDirect)
				func() {
					defer func() { plainDirect <- recover() }()
					defer r3PoppedHostResumedChainPanics(p, &log2, &mu)
					panic("F-plain")
				}()
			}()
			got2, ok2 := <-plainDirect
			<-plainDone
			if !ok2 || got2 != nil {
				t.Fatalf("direct plain-deferred popped host failed test6: ok=%v F.next=%v, want ok=true nil (log=%v)", ok2, got2, log2)
			}
			if gotLog := strings.Join(log2, ","); gotLog != "H.rec:B" {
				t.Fatalf("direct plain-deferred popped host log = %q, want H.rec:B", gotLog)
			}

			indirectCh := make(chan any, 1)
			indirectDone := make(chan struct{})
			go func() {
				defer close(indirectDone)
				defer close(indirectCh)
				func() {
					defer func() { indirectCh <- recover() }()
					defer r3PoppedHostIndirectWrapper(p, &log3, &mu)
					panic("F-indirect")
				}()
			}()
			got3, ok3 := <-indirectCh
			<-indirectDone
			if !ok3 || got3 != "F-indirect" {
				t.Fatalf("indirect M->H popped host illegally stole F-indirect: ok=%v F.next=%v, want ok=true F-indirect (log=%v)", ok3, got3, log3)
			}
			if gotLog := strings.Join(log3, ","); gotLog != "H.rec:B" {
				t.Fatalf("indirect M->H popped host log = %q, want H.rec:B", gotLog)
			}
		})
	}

	// Round-3 P2 #3: runtime.Callers inside a no-arg range-over-func deferred panic
	// handler MUST hide internal .$deferChain / .$deferChain$resume frames and report
	// r3RangeCallersRec immediately followed by runtime.gopanic (matching stock Go).
	t.Run("r3_p2_3_callers_hides_deferChain", func(t *testing.T) {
		r3CallersOut = nil
		r3RangeCallersHost()
		recIdx := -1
		for i, fn := range r3CallersOut {
			if strings.Contains(fn, "$deferChain") || strings.Contains(fn, "$deferUnwind") || strings.Contains(fn, "$resumeUnwind") {
				t.Fatalf("runtime.Callers leaked internal defer frame %q in %v", fn, r3CallersOut)
			}
			if recIdx < 0 && strings.HasSuffix(fn, ".r3RangeCallersRec") {
				recIdx = i
			}
		}
		if recIdx < 0 || recIdx+1 >= len(r3CallersOut) || r3CallersOut[recIdx+1] != "runtime.gopanic" {
			t.Fatalf("expected adjacent r3RangeCallersRec -> runtime.gopanic, got recIdx=%d frames=%v", recIdx, r3CallersOut)
		}
	})
}
