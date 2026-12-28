package coro_test

import (
	"fmt"
	"iter"
	"runtime"
	"strings"
	"testing"
	"time"
)

func runPullInGoroutine(fn func(done chan<- string)) string {
	ch := make(chan string, 1)
	go func() {
		result := "goexit"
		defer func() {
			ch <- result
		}()
		fn(ch)
		result = "normal"
	}()
	return <-ch
}

func TestCoroIterPullGoexitAndDeferPanic(t *testing.T) {
	t.Run("GoexitPanicInitialAndResumed", func(t *testing.T) {
		for _, afterYield := range []bool{false, true} {
			name := "initial"
			if afterYield {
				name = "resumed"
			}
			t.Run(name, func(t *testing.T) {
				res := make(chan string, 1)
				go func() {
					alive := false
					var got any = "UNSET"
					defer func() {
						select {
						case res <- fmt.Sprintf("got=%v alive=%v", got, alive):
						default:
						}
					}()
					func() {
						defer func() {
							got = recover()
						}()
						next, stop := iter.Pull(func(yield func(int) bool) {
							if afterYield {
								if !yield(42) {
									return
								}
							}
							defer func() { panic("boom") }()
							runtime.Goexit()
						})
						defer stop()
						if afterYield {
							v, ok := next()
							if !ok || v != 42 {
								res <- fmt.Sprintf("bad first yield: (%d,%v)", v, ok)
								return
							}
						}
						next()
					}()
					alive = true
				}()
				if got := <-res; got != "got=boom alive=true" {
					t.Fatalf("got %q, want %q", got, "got=boom alive=true")
				}
			})
		}
	})

	t.Run("GoexitPanicOnStop", func(t *testing.T) {
		res := make(chan string, 1)
		go func() {
			var got any = "UNSET"
			alive := false
			defer func() {
				select {
				case res <- fmt.Sprintf("got=%v alive=%v", got, alive):
				default:
				}
			}()
			func() {
				defer func() { got = recover() }()
				next, stop := iter.Pull(func(yield func(int) bool) {
					defer func() { panic("stop-boom") }()
					if !yield(7) {
						runtime.Goexit()
					}
				})
				v, ok := next()
				if !ok || v != 7 {
					res <- fmt.Sprintf("bad yield: (%d,%v)", v, ok)
					return
				}
				stop()
			}()
			alive = true
		}()
		if got := <-res; got != "got=stop-boom alive=true" {
			t.Fatalf("got %q, want %q", got, "got=stop-boom alive=true")
		}
	})

	t.Run("RPE_RecoverThenPanicDuringGoexit", func(t *testing.T) {
		for _, afterYield := range []bool{false, true} {
			var log []string
			res := make(chan string, 1)
			go func() {
				var got any = "UNSET"
				done := false
				defer func() {
					select {
					case res <- fmt.Sprintf("got=%v done=%v", got, done):
					default:
					}
				}()
				func() {
					defer func() { got = recover() }()
					next, stop := iter.Pull(func(yield func(int) bool) {
						if afterYield && !yield(1) {
							return
						}
						defer func() { panic("new") }()
						defer func() {
							log = append(log, fmt.Sprintf("first %v", recover()))
							log = append(log, "first")
						}()
						runtime.Goexit()
					})
					defer stop()
					if afterYield {
						v, ok := next()
						if !ok || v != 1 {
							res <- fmt.Sprintf("bad yield: (%d,%v)", v, ok)
							return
						}
					}
					next()
				}()
				log = append(log, "alive")
				done = true
			}()
			got := <-res
			wantLog := "first <nil>,first,alive"
			if got != "got=new done=true" || strings.Join(log, ",") != wantLog {
				t.Fatalf("afterYield=%v: got=%q log=%q, want got=%q log=%q",
					afterYield, got, strings.Join(log, ","), "got=new done=true", wantLog)
			}
		}
	})

	t.Run("PPE_PanicThenPanicDuringGoexit", func(t *testing.T) {
		for _, afterYield := range []bool{false, true} {
			res := make(chan string, 1)
			go func() {
				var got any = "UNSET"
				alive := false
				defer func() {
					select {
					case res <- fmt.Sprintf("got=%v alive=%v", got, alive):
					default:
					}
				}()
				func() {
					defer func() { got = recover() }()
					next, stop := iter.Pull(func(yield func(int) bool) {
						if afterYield && !yield(2) {
							return
						}
						defer func() { panic("new") }()
						defer func() { panic("old") }()
						runtime.Goexit()
					})
					defer stop()
					if afterYield {
						v, ok := next()
						if !ok || v != 2 {
							res <- fmt.Sprintf("bad yield: (%d,%v)", v, ok)
							return
						}
					}
					next()
				}()
				alive = true
			}()
			if got := <-res; got != "got=new alive=true" {
				t.Fatalf("afterYield=%v: got %q, want %q", afterYield, got, "got=new alive=true")
			}
		}
	})

	t.Run("PlainGoexitPropagatesToConsumer", func(t *testing.T) {
		for _, mode := range []string{"before-yield", "after-yield", "on-stop"} {
			t.Run(mode, func(t *testing.T) {
				var recVal any = "NOT_RUN"
				reachedAfter := false
				status := runPullInGoroutine(func(_ chan<- string) {
					defer func() { recVal = recover() }()
					next, stop := iter.Pull(func(yield func(int) bool) {
						switch mode {
						case "before-yield":
							runtime.Goexit()
						case "after-yield":
							if !yield(10) {
								return
							}
							runtime.Goexit()
						case "on-stop":
							if !yield(10) {
								runtime.Goexit()
							}
						}
					})
					switch mode {
					case "before-yield":
						next()
					case "after-yield":
						v, ok := next()
						if !ok || v != 10 {
							t.Errorf("first next = (%d,%v), want (10,true)", v, ok)
						}
						next()
					case "on-stop":
						v, ok := next()
						if !ok || v != 10 {
							t.Errorf("first next = (%d,%v), want (10,true)", v, ok)
						}
						stop()
					}
					reachedAfter = true
				})
				if status != "goexit" || recVal != nil || reachedAfter {
					t.Fatalf("mode=%s: status=%q recVal=%v reachedAfter=%v, want goexit/<nil>/false",
						mode, status, recVal, reachedAfter)
				}
			})
		}
	})

	t.Run("SuspendingDefersDuringGoexit", func(t *testing.T) {
		t.Run("YieldYieldGoexitNextNextNext", func(t *testing.T) {
			var vals []int
			reachedAfter := false
			status := runPullInGoroutine(func(_ chan<- string) {
				next, stop := iter.Pull(func(y func(int) bool) {
					defer func() { y(2) }()
					defer func() { y(1) }()
					runtime.Goexit()
				})
				defer stop()
				if v, ok := next(); !ok || v != 1 {
					t.Errorf("next 1 = (%d,%v), want (1,true)", v, ok)
				} else {
					vals = append(vals, v)
				}
				if v, ok := next(); !ok || v != 2 {
					t.Errorf("next 2 = (%d,%v), want (2,true)", v, ok)
				} else {
					vals = append(vals, v)
				}
				next()
				reachedAfter = true
			})
			if status != "goexit" || reachedAfter || len(vals) != 2 || vals[0] != 1 || vals[1] != 2 {
				t.Fatalf("status=%q reachedAfter=%v vals=%v, want goexit/false/[1 2]", status, reachedAfter, vals)
			}
		})

		t.Run("YieldYieldGoexitNextStop", func(t *testing.T) {
			var d0Ran bool
			reachedAfter := false
			status := runPullInGoroutine(func(_ chan<- string) {
				next, stop := iter.Pull(func(y func(int) bool) {
					defer func() {
						d0Ran = true
						y(2)
					}()
					defer func() { y(1) }()
					runtime.Goexit()
				})
				if v, ok := next(); !ok || v != 1 {
					t.Errorf("next 1 = (%d,%v), want (1,true)", v, ok)
				}
				stop()
				reachedAfter = true
			})
			if status != "goexit" || !d0Ran || reachedAfter {
				t.Fatalf("status=%q d0Ran=%v reachedAfter=%v, want goexit/true/false", status, d0Ran, reachedAfter)
			}
		})

		t.Run("YieldThenPanicDuringGoexit", func(t *testing.T) {
			res := make(chan string, 1)
			go func() {
				var got any = "UNSET"
				var v1 int
				alive := false
				defer func() {
					select {
					case res <- fmt.Sprintf("v1=%d got=%v alive=%v", v1, got, alive):
					default:
					}
				}()
				func() {
					defer func() { got = recover() }()
					next, stop := iter.Pull(func(y func(int) bool) {
						defer func() { panic("after-yield-boom") }()
						defer func() { y(11) }()
						runtime.Goexit()
					})
					defer stop()
					v, ok := next()
					if !ok {
						res <- "missing first yield"
						return
					}
					v1 = v
					next()
				}()
				alive = true
			}()
			if got := <-res; got != "v1=11 got=after-yield-boom alive=true" {
				t.Fatalf("got %q, want %q", got, "v1=11 got=after-yield-boom alive=true")
			}
		})

		t.Run("PanicThenYieldDuringGoexit", func(t *testing.T) {
			res := make(chan string, 1)
			go func() {
				var got any = "UNSET"
				var v1 int
				alive := false
				defer func() {
					select {
					case res <- fmt.Sprintf("v1=%d got=%v alive=%v", v1, got, alive):
					default:
					}
				}()
				func() {
					defer func() { got = recover() }()
					next, stop := iter.Pull(func(y func(int) bool) {
						defer func() { y(22) }()
						defer func() { panic("before-yield-boom") }()
						runtime.Goexit()
					})
					defer stop()
					v, ok := next()
					if !ok {
						res <- "missing yield"
						return
					}
					v1 = v
					next()
				}()
				alive = true
			}()
			if got := <-res; got != "v1=22 got=before-yield-boom alive=true" {
				t.Fatalf("got %q, want %q", got, "v1=22 got=before-yield-boom alive=true")
			}
		})
	})

	t.Run("ConsumerDeferStopIsolatesConsumerPanic", func(t *testing.T) {
		var producerSaw any
		var outerGot any
		func() {
			defer func() { outerGot = recover() }()
			next, stop := iter.Pull(func(yield func(int) bool) {
				defer func() { producerSaw = recover() }()
				if !yield(5) {
					return
				}
			})
			defer stop()
			if v, ok := next(); !ok || v != 5 {
				t.Fatalf("next = (%d,%v), want (5,true)", v, ok)
			}
			panic("consumer-panic")
		}()
		if producerSaw != nil || outerGot != "consumer-panic" {
			t.Fatalf("producerSaw=%v outerGot=%v, want <nil>/consumer-panic", producerSaw, outerGot)
		}
	})

	t.Run("Pull2GoexitPanic", func(t *testing.T) {
		res := make(chan string, 1)
		go func() {
			var got any = "UNSET"
			alive := false
			defer func() {
				select {
				case res <- fmt.Sprintf("got=%v alive=%v", got, alive):
				default:
				}
			}()
			func() {
				defer func() { got = recover() }()
				next, stop := iter.Pull2(func(yield func(int, string) bool) {
					defer func() { panic("boom2") }()
					runtime.Goexit()
				})
				defer stop()
				next()
			}()
			alive = true
		}()
		if got := <-res; got != "got=boom2 alive=true" {
			t.Fatalf("got %q, want %q", got, "got=boom2 alive=true")
		}
	})

	t.Run("SuspendingRecoverPanicReplacementAndDeferredStop", func(t *testing.T) {
		// 1. Plain Go: suspending defer recovers replacement panic; outer panic must not resurrect.
		t.Run("PlainGo", func(t *testing.T) {
			var innerGot any = "UNSET"
			var outerGot any = "NONE"
			func() {
				defer func() {
					if r := recover(); r != nil {
						outerGot = r
					}
				}()
				func() {
					defer func() {
						time.Sleep(1 * time.Millisecond)
						innerGot = recover()
					}()
					defer func() {
						panic("inner")
					}()
					panic("outer")
				}()
			}()
			if innerGot != "inner" || outerGot != "NONE" {
				t.Fatalf("innerGot=%v outerGot=%v, want inner/NONE", innerGot, outerGot)
			}
		})

		// 2. Deferred iter.Pull stop panics "inner" while outer panics "outer";
		// suspending outer defer recovers "inner" and returns cleanly.
		t.Run("DeferredPullStopReplacement", func(t *testing.T) {
			var innerGot any = "UNSET"
			var outerGot any = "NONE"
			func() {
				defer func() {
					if r := recover(); r != nil {
						outerGot = r
					}
				}()
				func() {
					defer func() {
						time.Sleep(1 * time.Millisecond)
						innerGot = recover()
					}()
					next, stop := iter.Pull(func(yield func(int) bool) {
						if !yield(99) {
							panic("inner-stop")
						}
					})
					defer stop()
					if v, ok := next(); !ok || v != 99 {
						t.Errorf("next = (%d,%v), want (99,true)", v, ok)
					}
					panic("outer")
				}()
			}()
			if innerGot != "inner-stop" || outerGot != "NONE" {
				t.Fatalf("innerGot=%v outerGot=%v, want inner-stop/NONE", innerGot, outerGot)
			}
		})

		// 3. Negative control: F -> defer H(); panic("F") where H recovers its own
		// inner panic after suspending must preserve F's outer panic "F".
		t.Run("NegativeControlChildRecoversOwnPanic", func(t *testing.T) {
			var childGot any = "UNSET"
			var outerGot any = "UNSET"
			h := func() {
				defer func() {
					time.Sleep(1 * time.Millisecond)
					childGot = recover()
				}()
				panic("child-inner")
			}
			func() {
				defer func() { outerGot = recover() }()
				defer h()
				panic("F")
			}()
			if childGot != "child-inner" || outerGot != "F" {
				t.Fatalf("childGot=%v outerGot=%v, want child-inner/F", childGot, outerGot)
			}
		})
	})
}
