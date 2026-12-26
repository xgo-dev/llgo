//go:build !baremetal && !wasm

package faultrecover

import (
	"fmt"
	"testing"
)

func helperRecover() any { return recover() }

func nestedClosureRecover() any {
	var got any
	func() {
		got = recover()
	}()
	return got
}

func recursiveNoRecover(n int) {
	if n == 0 {
		recursiveNoRecover(1)
		return
	}
	if r := recover(); r != nil {
		panic(fmt.Sprintf("spurious recursive recover: %v", r))
	}
}

func checkRecoverResults(rHelper, rClosure, rDirect, rSecond, want any) {
	if rHelper != nil {
		panic(fmt.Sprintf("spurious helper recover: %v", rHelper))
	}
	if rClosure != nil {
		panic(fmt.Sprintf("spurious nested closure recover: %v", rClosure))
	}
	if rDirect != want {
		panic(fmt.Sprintf("recover() = %v, want %v", rDirect, want))
	}
	if rSecond != nil {
		panic(fmt.Sprintf("second recover() = %v, want nil", rSecond))
	}
}

func mustRecoverVal(want any) {
	checkRecoverResults(helperRecover(), nestedClosureRecover(), recover(), recover(), want)
}

func mustNotRecoverDirect() {
	if r := recover(); r != nil {
		panic(fmt.Sprintf("spurious recover: %v", r))
	}
}

type ifaceM interface{ M() }

type ptrRecv struct{}

func (*ptrRecv) M() {
	checkRecoverResults(helperRecover(), nestedClosureRecover(), recover(), recover(), 101)
}

type smallValRecv struct{}

func (smallValRecv) M() {
	checkRecoverResults(helperRecover(), nestedClosureRecover(), recover(), recover(), 102)
}

type largeValRecv [4096]byte

func (largeValRecv) M() {
	checkRecoverResults(helperRecover(), nestedClosureRecover(), recover(), recover(), 103)
}

type innerHelper int

func (*innerHelper) M() {
	if r := helperRecover(); r != nil {
		panic("spurious promoted helper recover")
	}
}

type outerHelper struct{ *innerHelper }

type innerDirect int

func (*innerDirect) M() {
	checkRecoverResults(helperRecover(), nestedClosureRecover(), recover(), recover(), 104)
}

type outerDirect struct{ *innerDirect }

func TestDirectDeferRecoverFrameDepth(t *testing.T) {
	t.Run("helper_cannot_steal_panic", func(t *testing.T) {
		func() {
			defer mustNotRecoverDirect()
			defer mustRecoverVal(1)
			defer func() { _ = helperRecover() }()
			defer recursiveNoRecover(0)
			panic(1)
		}()
	})

	t.Run("defer_recover_noop_in_panicking_frame", func(t *testing.T) {
		func() {
			defer mustRecoverVal(2)
			defer recover()
			panic(2)
		}()
	})

	t.Run("nested_defer_recover_squelches_outer", func(t *testing.T) {
		func() {
			defer mustNotRecoverDirect()
			defer func() {
				defer recover()
			}()
			panic(4)
		}()
	})

	t.Run("sequential_panics_recover_after_inner", func(t *testing.T) {
		func() {
			defer mustNotRecoverDirect()
			defer func() {
				defer recover()
				defer mustRecoverVal(3)
				panic(3)
			}()
			panic(2)
		}()
	})

	t.Run("sequential_panics_swapped_order", func(t *testing.T) {
		func() {
			defer mustRecoverVal(2)
			defer func() {
				defer mustRecoverVal(3)
				defer recover()
				panic(3)
			}()
			panic(2)
		}()
	})

	t.Run("interface_method_defers", func(t *testing.T) {
		func() {
			var i ifaceM = &ptrRecv{}
			defer i.M()
			panic(101)
		}()
		func() {
			var i ifaceM = smallValRecv{}
			defer i.M()
			panic(102)
		}()
		func() {
			var i ifaceM = largeValRecv{}
			defer i.M()
			panic(103)
		}()
	})

	t.Run("promoted_method_wrappers", func(t *testing.T) {
		fnVal := outerHelper.M
		func() {
			defer mustRecoverVal("promoted-val")
			func() {
				defer fnVal(outerHelper{new(innerHelper)})
				panic("promoted-val")
			}()
		}()
		fnPtr := (*outerHelper).M
		func() {
			defer mustRecoverVal("promoted-ptr")
			func() {
				defer fnPtr(&outerHelper{new(innerHelper)})
				panic("promoted-ptr")
			}()
		}()
		fnDirect := outerDirect.M
		func() {
			defer fnDirect(outerDirect{new(innerDirect)})
			panic(104)
		}()
	})

	t.Run("big_stack_frame", func(t *testing.T) {
		func() {
			defer func() {
				var big [100000]int
				big[0] = 1
				big[99999] = 2
				_ = big
				if r := recover(); r != 105 {
					t.Fatalf("big frame recover = %v, want 105", r)
				}
			}()
			panic(105)
		}()
	})

	t.Run("loop_dynamic_defer", func(t *testing.T) {
		func() {
			for i := 0; i < 2; i++ {
				idx := i
				defer func() {
					if idx == 1 {
						if r := helperRecover(); r != nil {
							t.Fatalf("spurious helper recover in loop defer: %v", r)
						}
						if r := recover(); r != "loop" {
							t.Fatalf("loop defer recover = %v, want loop", r)
						}
					} else {
						if r := recover(); r != nil {
							t.Fatalf("second loop defer recover = %v, want nil", r)
						}
					}
				}()
			}
			panic("loop")
		}()
	})
}
