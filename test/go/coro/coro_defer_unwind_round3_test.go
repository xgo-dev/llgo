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

//go:noinline
func r3RangeCallersRec(out *[]string) {
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		*out = append(*out, fr.Function)
		if !more {
			break
		}
	}
	_ = recover()
}

//go:noinline
func r3RangeCallersHost(out *[]string) {
	for range r2SeqOne {
		defer r3RangeCallersRec(out)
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
			go func() {
				defer close(rangeDirect)
				func() {
					defer func() { rangeDirect <- recover() }()
					for range r2SeqOne {
						defer r3PoppedHostResumedChainPanics(p, &log1, &mu)
					}
					panic("F-range")
				}()
			}()
			if got := <-rangeDirect; got != nil {
				t.Fatalf("direct range-deferred popped host failed test6: F.next=%v, want nil (log=%v)", got, log1)
			}

			plainDirect := make(chan any, 1)
			go func() {
				defer close(plainDirect)
				func() {
					defer func() { plainDirect <- recover() }()
					defer r3PoppedHostResumedChainPanics(p, &log2, &mu)
					panic("F-plain")
				}()
			}()
			if got := <-plainDirect; got != nil {
				t.Fatalf("direct plain-deferred popped host failed test6: F.next=%v, want nil (log=%v)", got, log2)
			}

			indirectCh := make(chan any, 1)
			go func() {
				defer close(indirectCh)
				func() {
					defer func() { indirectCh <- recover() }()
					defer r3PoppedHostIndirectWrapper(p, &log3, &mu)
					panic("F-indirect")
				}()
			}()
			if got := <-indirectCh; got != "F-indirect" {
				t.Fatalf("indirect M->H popped host illegally stole F-indirect: F.next=%v, want F-indirect (log=%v)", got, log3)
			}
		})
	}

	// Round-3 P2 #3: runtime.Callers inside a range-over-func deferred panic handler
	// MUST hide internal .$deferChain / .$deferChain$resume frames.
	t.Run("r3_p2_3_callers_hides_deferChain", func(t *testing.T) {
		var funcs []string
		r3RangeCallersHost(&funcs)
		sawRec := false
		for _, fn := range funcs {
			if strings.Contains(fn, "$deferChain") || strings.Contains(fn, "$deferUnwind") || strings.Contains(fn, "$resumeUnwind") {
				t.Fatalf("runtime.Callers leaked internal defer frame %q in %v", fn, funcs)
			}
			if strings.HasSuffix(fn, "r3RangeCallersRec") {
				sawRec = true
			}
		}
		if !sawRec {
			t.Fatalf("runtime.Callers missing r3RangeCallersRec in %v", funcs)
		}
	})
}
