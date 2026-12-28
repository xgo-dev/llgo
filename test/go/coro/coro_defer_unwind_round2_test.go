package coro_test

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func r2WaitGate(delay bool, gate <-chan struct{}) {
	if delay {
		<-gate
	}
}

func r2SeqOne(yield func(int) bool) {
	yield(1)
}

func r2SeqTwo(yield func(int) bool) {
	if !yield(1) {
		return
	}
	yield(2)
}

//go:noinline
func r2HelperGoexitParkedPanic(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	defer func() {
		r2WaitGate(delay, gate)
		rec("H.D0-panic")
		panic("h-nested")
	}()
	defer func() {
		r2WaitGate(delay, gate)
		rec("H.D1-park")
	}()
	runtime.Goexit()
}

//go:noinline
func r2CallerRecoveringGoexitPanic(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	defer func() {
		r := recover()
		rec(fmt.Sprintf("F.rec:%v", r))
	}()
	r2HelperGoexitParkedPanic(delay, gate, log, mu)
	rec("F.afterH-BAD")
}

//go:noinline
func r2SubSyncRecoverParkedRemain(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) (res int) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	defer func() {
		r2WaitGate(delay, gate)
		rec(fmt.Sprintf("H.D0:%v", recover()))
		res += 5
	}()
	defer func() {
		rec(fmt.Sprintf("H.D1:%v", recover()))
		res = 40
	}()
	panic("inner")
}

//go:noinline
func r2Test6Child(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	defer recover()
	defer func() {
		r2WaitGate(delay, gate)
		rec(fmt.Sprintf("H.D1:%v", recover()))
	}()
	panic("inner")
}

//go:noinline
func r2Test6IndirectWrapper(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) {
	r2Test6Child(delay, gate, log, mu)
}

//go:noinline
func r2Test6NestedSupersededChild(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	defer recover()
	defer func() {
		r2WaitGate(delay, gate)
		rec(fmt.Sprintf("H.D1:%v", recover()))
	}()
	defer func() {
		r2WaitGate(delay, gate)
		panic("inner2")
	}()
	panic("inner1")
}

//go:noinline
func r2NormalReturnChildPanicRecover(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	defer func() {
		r2WaitGate(delay, gate)
		rec(fmt.Sprintf("child.D0:%v", recover()))
	}()
	defer func() {
		r2WaitGate(delay, gate)
		panic("child-inner")
	}()
	r2WaitGate(delay, gate)
}

//go:noinline
func r2RangeDeferRecover(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	for range r2SeqOne {
		defer recover()
	}
	defer func() {
		r2WaitGate(delay, gate)
		rec("D1-park")
	}()
	panic("old")
}

//go:noinline
func r2RangeDeferChainNestedPanic(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) (res int) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	for range r2SeqOne {
		defer func() {
			r2WaitGate(delay, gate)
			r := recover()
			rec(fmt.Sprintf("chain.rec:%v", r))
			if r == "new" {
				res = 77
			}
		}()
	}
	defer func() {
		r2WaitGate(delay, gate)
		rec("chain.panic")
		panic("new")
	}()
	panic("old")
}

//go:noinline
func r2RangeDeferChainMultiNodes(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	for i := range r2SeqTwo {
		idx := i
		defer func() {
			r2WaitGate(delay, gate)
			rec(fmt.Sprintf("node%d:%v", idx, recover()))
		}()
	}
	for range r2SeqOne {
		defer func() {
			r2WaitGate(delay, gate)
			rec("nodePanic")
			panic("chain-boom")
		}()
	}
	panic("outer-old")
}

//go:noinline
func r2GoexitWithSubRecover(delay bool, gate <-chan struct{}, log *[]string, mu *sync.Mutex) {
	rec := func(s string) {
		mu.Lock()
		*log = append(*log, s)
		mu.Unlock()
	}
	sub := func() {
		defer func() {
			r2WaitGate(delay, gate)
			rec(fmt.Sprintf("sub.rec:%v", recover()))
		}()
		panic("sub-only")
	}
	defer func() {
		r2WaitGate(delay, gate)
		sub()
		rec("after-sub")
	}()
	defer func() {
		r2WaitGate(delay, gate)
		rec("H.D1")
	}()
	runtime.Goexit()
}

func TestCoroDeferUnwindRound2Regressions(t *testing.T) {
	for _, delay := range []bool{false, true} {
		mode := fmt.Sprintf("delay=%v", delay)

		// P1 #1: Goexit MUST continue after caller F recovers a nested panic raised
		// inside H's resumed Goexit defer (statement after F() MUST NOT execute!).
		t.Run("p1_1_goexit_resumed_panic_caller_recovers/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			done := make(chan struct{})
			var mu sync.Mutex
			var log []string
			ranAfterF := false
			go func() {
				defer close(done)
				r2CallerRecoveringGoexitPanic(delay, gate, &log, &mu)
				ranAfterF = true
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			<-done
			if ranAfterF {
				t.Fatalf("Goexit was lost: statement after F() executed! log=%v", log)
			}
			want := "H.D1-park,H.D0-panic,F.rec:h-nested"
			if got := strings.Join(log, ","); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})

		// Control for P1 #1: a child function sub() called inside a Goexit defer
		// recovering its OWN panic MUST return normally so after-sub runs before Goexit finishes.
		t.Run("p1_1_control_goexit_sub_recover/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			done := make(chan struct{})
			var mu sync.Mutex
			var log []string
			ranAfterH := false
			go func() {
				defer close(done)
				r2GoexitWithSubRecover(delay, gate, &log, &mu)
				ranAfterH = true
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			<-done
			if ranAfterH {
				t.Fatalf("Goexit did not terminate goroutine! log=%v", log)
			}
			want := "H.D1,sub.rec:sub-only,after-sub"
			if got := strings.Join(log, ","); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})

		// P1 #2: Recovered child H's remaining suspending defer MUST be isolated
		// from outer panic F ("inner, nil, outer", NOT "inner, outer, nil") and preserve named result.
		t.Run("p1_2_recovered_child_isolated_from_outer/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			done := make(chan int, 1)
			var mu sync.Mutex
			var log []string
			go func() {
				var childRes int
				func() {
					defer func() {
						mu.Lock()
						log = append(log, fmt.Sprintf("F.D0:%v", recover()))
						mu.Unlock()
					}()
					defer func() {
						childRes = r2SubSyncRecoverParkedRemain(delay, gate, &log, &mu)
					}()
					panic("outer")
				}()
				done <- childRes
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			childRes := <-done
			if childRes != 45 {
				t.Fatalf("childRes = %d, want 45", childRes)
			}
			want := "H.D1:inner,H.D0:<nil>,F.D0:outer"
			if got := strings.Join(log, ","); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})

		// P1 #3: Direct `defer recover()` (test6) after suspended inner recover MUST
		// recover caller F's outer panic (both single inner panic and superseded double inner panic).
		t.Run("p1_3_test6_direct_defer_recover_after_suspended_inner/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			done := make(chan struct{})
			var mu sync.Mutex
			var log []string
			go func() {
				defer close(done)
				func() {
					defer func() {
						mu.Lock()
						log = append(log, fmt.Sprintf("F.next:%v", recover()))
						mu.Unlock()
					}()
					defer r2Test6Child(delay, gate, &log, &mu)
					panic("outer")
				}()
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			<-done
			want := "H.D1:inner,F.next:<nil>"
			if got := strings.Join(log, ","); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})

		t.Run("p1_3_test6_double_superseded_inner/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			done := make(chan struct{})
			var mu sync.Mutex
			var log []string
			go func() {
				defer close(done)
				func() {
					defer func() {
						mu.Lock()
						log = append(log, fmt.Sprintf("F.next:%v", recover()))
						mu.Unlock()
					}()
					defer r2Test6NestedSupersededChild(delay, gate, &log, &mu)
					panic("outer")
				}()
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			<-done
			want := "H.D1:inner2,F.next:<nil>"
			if got := strings.Join(log, ","); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})

		// P1 #3 negative control: indirect wrapper G between F and H MUST prevent test6 from stealing F's outer panic.
		t.Run("p1_3_negative_indirect_wrapper_blocks_test6/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			done := make(chan struct{})
			var mu sync.Mutex
			var log []string
			go func() {
				defer close(done)
				func() {
					defer func() {
						mu.Lock()
						log = append(log, fmt.Sprintf("F.next:%v", recover()))
						mu.Unlock()
					}()
					defer r2Test6IndirectWrapper(delay, gate, &log, &mu)
					panic("outer")
				}()
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			<-done
			want := "H.D1:inner,F.next:outer"
			if got := strings.Join(log, ","); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})

		// Safety control: child returning NORMALLY into its own $deferUnwind which panics & recovers
		// MUST NOT supersede caller F's outer panic!
		t.Run("child_normal_return_deferUnwind_preserves_outer/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			done := make(chan struct{})
			var mu sync.Mutex
			var log []string
			go func() {
				defer close(done)
				func() {
					defer func() {
						mu.Lock()
						log = append(log, fmt.Sprintf("F.D0:%v", recover()))
						mu.Unlock()
					}()
					defer r2NormalReturnChildPanicRecover(delay, gate, &log, &mu)
					panic("outer")
				}()
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			<-done
			want := "child.D0:child-inner,F.D0:outer"
			if got := strings.Join(log, ","); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})

		// P1 #4: range-over-func `defer recover()` ($dwrap) MUST NOT recover F's own panic.
		t.Run("p1_4_range_over_func_defer_recover_dwrap/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			gotCh := make(chan any, 1)
			var mu sync.Mutex
			var log []string
			go func() {
				defer func() { gotCh <- recover() }()
				r2RangeDeferRecover(delay, gate, &log, &mu)
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			if got := <-gotCh; got != "old" {
				t.Fatalf("outer caught = %v, want old (log=%v)", got, log)
			}
		})

		// P1 #5: range-over-func .$deferChain MUST continue draining remaining nodes after a nested panic.
		t.Run("p1_5_range_over_func_defer_chain_nested_panic/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			resCh := make(chan int, 1)
			var mu sync.Mutex
			var log []string
			go func() {
				resCh <- r2RangeDeferChainNestedPanic(delay, gate, &log, &mu)
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			if res := <-resCh; res != 77 {
				t.Fatalf("res = %d, want 77 (log=%v)", res, log)
			}
			want := "chain.panic,chain.rec:new"
			if got := strings.Join(log, ","); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})

		t.Run("p1_5_range_over_func_defer_chain_multi_nodes/"+mode, func(t *testing.T) {
			gate := make(chan struct{})
			done := make(chan struct{})
			var mu sync.Mutex
			var log []string
			go func() {
				defer close(done)
				r2RangeDeferChainMultiNodes(delay, gate, &log, &mu)
			}()
			if delay {
				runtime.Gosched()
				close(gate)
			}
			<-done
			want := "nodePanic,node2:chain-boom,node1:<nil>"
			if got := strings.Join(log, ","); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})

		// Diff5k #1: Goexit cursor barrier when outer F pre-parks and inner FH calls
		// Goexit with a single CursorOK defer that parks and panics into F.
		t.Run("diff5k_goexit_cursor_barrier_preserves_goexit/"+mode, func(t *testing.T) {
			p := newR2Parker(delay)
			defer p.close()
			done := make(chan struct{})
			afterF := false
			var recVal any
			go func() {
				defer close(done)
				func() {
					p.park()
					defer func() {
						p.park()
						recVal = recover()
					}()
					func() {
						p.park()
						for range r2SeqOne {
							defer func() {
								p.park()
								panic("fhd0-pp")
							}()
						}
						runtime.Goexit()
					}()
				}()
				afterF = true
			}()
			<-done
			if afterF {
				t.Fatalf("Goexit lost across cursor barrier: afterF=true (recVal=%v)", recVal)
			}
			if recVal != "fhd0-pp" {
				t.Fatalf("recVal = %v, want fhd0-pp", recVal)
			}
		})

		// Diff5k #2: Single-body deferred callee registered inside range-over-func
		// parks, returns normally, and runs `defer recover()` (test6) -> recovers outer.
		t.Run("diff5k_single_body_range_direct_defer_recover/"+mode, func(t *testing.T) {
			p := newR2Parker(delay)
			defer p.close()
			gotCh := make(chan any, 1)
			go func() {
				defer func() { gotCh <- recover() }()
				for range r2SeqOne {
					defer r2SingleBodyTest6Callee(p)
				}
				panic("outer-sb")
			}()
			if got := <-gotCh; got != nil {
				t.Fatalf("outer panic escaped single-body test6 callee: got %v, want nil", got)
			}
		})

		// Diff5k #3: Normal-returning range-over-func direct defer whose .$deferChain
		// catches an inner panic, recovers+parks, then runs `defer recover()` (test6).
		t.Run("diff5k_defer_chain_normal_host_test6/"+mode, func(t *testing.T) {
			p := newR2Parker(delay)
			defer p.close()
			fNext := make(chan any, 1)
			go func() {
				defer func() { fNext <- recover() }()
				defer r2DeferChainNormalHostTest6(p)
				panic("outer-chain-norm")
			}()
			if got := <-fNext; got != nil {
				t.Fatalf("F next defer saw %v, want nil (outer-chain-norm should be recovered)", got)
			}
		})

		// Diff5k #4: Popped panicking host H whose .$deferChain catches inner2,
		// recovers+parks, then runs `defer recover()` -> direct recovers outer,
		// while indirect M -> H MUST NOT recover outer!
		t.Run("diff5k_defer_chain_popped_host_direct_vs_indirect/"+mode, func(t *testing.T) {
			p := newR2Parker(delay)
			defer p.close()
			directNext := make(chan any, 1)
			go func() {
				defer func() { directNext <- recover() }()
				defer r2DeferChainPoppedHostTest6(p)
				panic("outer-pop-direct")
			}()
			if got := <-directNext; got != nil {
				t.Fatalf("direct popped-host test6 failed: F next defer saw %v, want nil", got)
			}

			indirectNext := make(chan any, 1)
			go func() {
				defer func() { indirectNext <- recover() }()
				defer r2DeferChainIndirectWrapper(p)
				panic("outer-pop-indirect")
			}()
			if got := <-indirectNext; got != "outer-pop-indirect" {
				t.Fatalf("indirect popped-host test6 illegally recovered outer: F next defer saw %v, want outer-pop-indirect", got)
			}
		})
	}
}

type r2Parker struct {
	delay bool
	req   chan chan struct{}
	done  chan struct{}
}

func newR2Parker(delay bool) *r2Parker {
	p := &r2Parker{delay: delay}
	if delay {
		p.req = make(chan chan struct{}, 1)
		p.done = make(chan struct{})
		go func() {
			defer close(p.done)
			for ch := range p.req {
				runtime.Gosched()
				close(ch)
			}
		}()
	}
	return p
}

func (p *r2Parker) close() {
	if p.delay {
		close(p.req)
		<-p.done
	}
}

//go:noinline
func (p *r2Parker) park() {
	if !p.delay {
		return
	}
	ch := make(chan struct{})
	p.req <- ch
	<-ch
}

//go:noinline
func r2SingleBodyTest6Callee(p *r2Parker) {
	p.park()
	defer recover()
	defer func() {
		_ = recover()
		p.park()
	}()
}

//go:noinline
func r2DeferChainNormalHostTest6(p *r2Parker) {
	defer recover()
	defer func() {
		_ = recover()
		p.park()
	}()
	for range r2SeqOne {
		defer func() { panic("inner-chain-norm") }()
	}
}

//go:noinline
func r2DeferChainPoppedHostTest6(p *r2Parker) {
	defer recover()
	defer func() {
		_ = recover()
		p.park()
	}()
	for range r2SeqOne {
		defer func() { panic("inner2-chain-pop") }()
	}
	panic("inner1-body-pop")
}

//go:noinline
func r2DeferChainIndirectWrapper(p *r2Parker) {
	r2DeferChainPoppedHostTest6(p)
}
