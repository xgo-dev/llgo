package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func TestNoInlinePureSelfRecAllowsTREAndOmitsDeadSwiftSelf(t *testing.T) {
	const src = `package main

//go:noinline
func pureFib(n int) int64 {
	if n < 2 {
		return int64(n)
	}
	return pureFib(n-1) + pureFib(n-2)
}

//go:noinline
func panicDeep(n int) int {
	if n == 0 {
		panic("boom")
	}
	return 1 + panicDeep(n-1)
}

//go:noinline
func callOther(n int) int64 {
	return pureFib(n) + 1
}

//go:noinline
func takenLeaf(n int) int {
	return n + 1
}

func internalHelper(x int) int {
	return x*3 + 1
}

var sinkFn func(int) int

func main() {
	sinkFn = takenLeaf
	println(pureFib(10), callOther(5), internalHelper(7), sinkFn(2), panicDeep(3))
}
`
	pkg, _ := buildLowerFromGoSrc(t, "main", src, gc.ProfilePrecise)
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	sum := pkg.Summary()
	facts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "main"})
	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target:              spec,
		GCCaps:              gc.ProfilePrecise.Caps(),
		HideInternalSymbols: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	hasSwiftSelf := func(fn *lir.Func) bool {
		for _, p := range fn.Spec.Sig.Params {
			if p.IsSwiftSelf() {
				return true
			}
		}
		return false
	}

	// pureFib: //go:noinline + nounwind + self-only + not address-taken:
	// keeps AttrNoInline and LinkExternal, omits AttrNoTailCalls (TRE) and swiftself (32B frame).
	fibFn := cgu.Func("main.pureFib")
	if fibFn == nil {
		t.Fatal("missing main.pureFib")
	}
	if !fibFn.Spec.HasAttr(lir.AttrNoInline) || !fibFn.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatalf("main.pureFib expected AttrNoInline|AttrNoUnwind, got %#x", fibFn.Spec.Attr)
	}
	if fibFn.Spec.HasAttr(lir.AttrNoTailCalls) {
		t.Fatalf("main.pureFib unexpectedly stamped with AttrNoTailCalls (blocks TRE)")
	}
	if fibFn.Spec.Linkage != lir.LinkExternal {
		t.Fatalf("main.pureFib linkage = %v, want LinkExternal (preserve //go:noinline ABI)", fibFn.Spec.Linkage)
	}
	if hasSwiftSelf(fibFn) {
		t.Fatalf("main.pureFib unexpectedly retained unused swiftself parameter")
	}

	// Soundness guards: unwinding or non-self //go:noinline functions retain AttrNoTailCalls,
	// and address-taken functions retain the swiftself ABI parameter.
	for _, sym := range []string{"main.panicDeep", "main.callOther"} {
		fn := cgu.Func(sym)
		if fn == nil || !fn.Spec.HasAttr(lir.AttrNoTailCalls) {
			t.Fatalf("%s must retain AttrNoTailCalls for traceback soundness", sym)
		}
	}
	if takenFn := cgu.Func("main.takenLeaf"); takenFn == nil || !hasSwiftSelf(takenFn) {
		t.Fatal("address-taken main.takenLeaf must retain swiftself ABI parameter")
	}

	// internalHelper: non-noinline PkgInternal unexported helper gets LinkInternal.
	if intFn := cgu.Func("main.internalHelper"); intFn == nil || intFn.Spec.Linkage != lir.LinkInternal {
		t.Fatalf("main.internalHelper must emit LinkInternal")
	}
}
