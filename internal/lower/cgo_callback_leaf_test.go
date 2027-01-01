package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func buildAndAnalyzePackage(t *testing.T, pkgPath, src string, spec *target.Spec, extraSums ...*goir.RawSummary) (*goir.Package, *ipa.ProgramFacts) {
	t.Helper()
	pkg := buildGoIRFromSource(t, pkgPath, src, spec, directive.ScopeUser)
	sums := append([]*goir.RawSummary{pkg.Summary()}, extraSums...)
	facts := ipa.Analyze(sums, ipa.PlanOptions{EntryID: pkgPath})
	return pkg, facts
}

func firstCGOCallbackEnterArg(t *testing.T, fn *lir.Func) (int64, bool) {
	t.Helper()
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.cgocallbackEnter" {
				if v.NumArgs() < 1 || v.Arg(0).Op != lir.OpConstInt {
					t.Fatalf("%s: cgocallbackEnter missing const int expectInC arg", fn.Spec.Sym)
				}
				return v.Arg(0).AuxInt, true
			}
		}
	}
	return 0, false
}

// TestCCallbackPureLeafZeroGuardAndDisqualification verifies:
//  1. Exported C-ABI wrappers (//export) always keep cgocallbackEnter(0) / Exit / Unwind.
//  2. Internal Go->C callback trampolines ($ctram.cdecl) use zero-guard direct calls
//     for panic-free pure leaves (and pure-leaf helper chains), and zero-guard cold-trap
//     cloning with out-of-line __llgo.ctrap.runtime.checkNil for *(*int32)(a) comparators.
//  3. Any allocating, GC-pointer-writing, panicking, suspending, indirect/interface,
//     external/runtime-calling, SetPanicOnFault, or open-world callback retains full
//     cgocallbackEnter(1) / Exit / Unwind guards.
func TestCCallbackPureLeafZeroGuardAndDisqualification(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	const src = `package main

import "unsafe"

//llgo:cdecl
type BinCmp func(a, b unsafe.Pointer) int32

//llgo:cdecl
type ScalarCb func(a, b int32) int32

//llgo:cdecl
type PtrStoreCb func(dst **int32, src *int32) int32

//go:linkname cQsort C.qsort
func cQsort(base unsafe.Pointer, n, sz uintptr, cmp BinCmp)

//go:linkname cTakeScalar C.c_take_scalar
func cTakeScalar(cb ScalarCb) int32

//go:linkname cTakePtrStore C.c_take_ptr_store
func cTakePtrStore(cb PtrStoreCb) int32

var globalPtr *int32
var globalBias int32 = 7
var globalCh chan int32

type adder interface {
	Add(int32) int32
}

var globalAdder adder

//export ExportPureAdd
func ExportPureAdd(a, b int32) int32 {
	return a + b
}

//export ExportReadsGlobal
func ExportReadsGlobal(a int32) int32 {
	return a + globalBias
}

//go:noinline
func pureDiffHelper(x, y int32) int32 {
	return x - y
}

//go:noinline
func trappingHelper(a, b unsafe.Pointer) int32 {
	return *(*int32)(a) - *(*int32)(b)
}

func pureScalarCb(a, b int32) int32 {
	return pureDiffHelper(a, b)
}

func pureQsortCmp(a, b unsafe.Pointer) int32 {
	return *(*int32)(a) - *(*int32)(b)
}

func pureQsortHelperCmp(a, b unsafe.Pointer) int32 {
	return pureDiffHelper(*(*int32)(a), *(*int32)(b))
}

func trappingHelperCmp(a, b unsafe.Pointer) int32 {
	return trappingHelper(a, b)
}

func allocCmp(a, b unsafe.Pointer) int32 {
	p := new(int32)
	*p = *(*int32)(a) - *(*int32)(b)
	return *p
}

func writeHeapPtrCb(dst **int32, src *int32) int32 {
	*dst = src
	return 1
}

func writeGlobalPtrCmp(a, b unsafe.Pointer) int32 {
	globalPtr = (*int32)(a)
	return *(*int32)(a) - *(*int32)(b)
}

func panicCmp(a, b unsafe.Pointer) int32 {
	if *(*int32)(a) < 0 {
		panic("neg")
	}
	return *(*int32)(a) - *(*int32)(b)
}

func suspendCmp(a, b unsafe.Pointer) int32 {
	v := <-globalCh
	return v + *(*int32)(a) - *(*int32)(b)
}

func ifaceCmp(a, b unsafe.Pointer) int32 {
	return globalAdder.Add(*(*int32)(a) - *(*int32)(b))
}

func main() {
	var vals [2]int32
	cQsort(unsafe.Pointer(&vals[0]), 2, 4, pureQsortCmp)
	cQsort(unsafe.Pointer(&vals[0]), 2, 4, pureQsortHelperCmp)
	cQsort(unsafe.Pointer(&vals[0]), 2, 4, func(a, b unsafe.Pointer) int32 {
		return *(*int32)(a) - *(*int32)(b)
	})
	_ = cTakeScalar(pureScalarCb)
	cQsort(unsafe.Pointer(&vals[0]), 2, 4, trappingHelperCmp)
	cQsort(unsafe.Pointer(&vals[0]), 2, 4, allocCmp)
	_ = cTakePtrStore(writeHeapPtrCb)
	cQsort(unsafe.Pointer(&vals[0]), 2, 4, writeGlobalPtrCmp)
	cQsort(unsafe.Pointer(&vals[0]), 2, 4, panicCmp)
	cQsort(unsafe.Pointer(&vals[0]), 2, 4, suspendCmp)
	cQsort(unsafe.Pointer(&vals[0]), 2, 4, ifaceCmp)
}
`
	pkg, facts := buildAndAnalyzePackage(t, "main", src, spec)
	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// 1a. Pure scalar leaf //export wrapper uses cbGuardZeroDirect (0 guards, AttrNoUnwind).
	expFn := cgu.Func("ExportPureAdd")
	if expFn == nil {
		t.Fatal("missing ExportPureAdd wrapper")
	}
	if !expFn.Spec.IsNoUnwind() || expFn.Spec.HasAttr(lir.AttrPreserveFP) {
		t.Fatalf("ExportPureAdd attrs = %v, want AttrNoUnwind without AttrPreserveFP", expFn.Spec.Attr)
	}
	for _, sym := range []string{"runtime.cgocallbackEnter", "runtime.cgocallbackExit", "runtime.cgocallbackUnwind", "runtime.tlsPtr"} {
		if countCallSym(expFn, sym) != 0 {
			t.Fatalf("ExportPureAdd unexpectedly called %s", sym)
		}
	}

	// 1b. Global-reading //export retains cgocallbackEnter(0) + Exit;
	//     ExportReadsGlobal is proven !MayPanic so it elides dead cgocallbackUnwind.
	ef := cgu.Func("ExportReadsGlobal")
	if ef == nil {
		t.Fatal("missing ExportReadsGlobal wrapper")
	}
	if arg, ok := firstCGOCallbackEnterArg(t, ef); !ok || arg != 0 {
		t.Fatalf("ExportReadsGlobal cgocallbackEnter arg = (%d, %v), want (0, true)", arg, ok)
	}
	if countCallSym(ef, "runtime.cgocallbackExit") != 1 || countCallSym(ef, "runtime.cgocallbackUnwind") != 0 {
		t.Fatalf("ExportReadsGlobal (!MayPanic) expected Exit=1 Unwind=0, got %d/%d",
			countCallSym(ef, "runtime.cgocallbackExit"), countCallSym(ef, "runtime.cgocallbackUnwind"))
	}

	// 2a. Strict panic-free pure-leaf callback calling pure-leaf helper:
	//     0 cgocallbackEnter/Exit/Unwind, 0 gcPush, 0 tlsPtr, 0 gTLS reload, AttrNoUnwind.
	scalarTramp := cgu.Func("main.pureScalarCb$ctram.cdecl")
	if scalarTramp == nil {
		t.Fatal("missing main.pureScalarCb$ctram.cdecl")
	}
	if !scalarTramp.Spec.IsNoUnwind() || scalarTramp.Spec.HasAttr(lir.AttrPreserveFP) {
		t.Fatalf("pureScalarCb$ctram.cdecl attrs = %v, want AttrNoUnwind without AttrPreserveFP", scalarTramp.Spec.Attr)
	}
	for _, sym := range []string{"runtime.cgocallbackEnter", "runtime.cgocallbackExit", "runtime.cgocallbackUnwind", "runtime.tlsPtr"} {
		if countCallSym(scalarTramp, sym) != 0 {
			t.Errorf("pureScalarCb$ctram.cdecl unexpectedly called %s", sym)
		}
	}
	if countCallPrefix(scalarTramp, "runtime.gcPush") != 0 || hasSymAddr(scalarTramp, "runtime.gTLS") {
		t.Errorf("pureScalarCb$ctram.cdecl unexpectedly touched GC shadow stack or runtime.gTLS")
	}

	// 2b. Cold-trap pure-leaf cQsort comparators (named, helper-calling, anonymous):
	//     0 cgocallbackEnter/Exit/Unwind, 0 gcPush, 0 tlsPtr, 0 gTLS reload,
	//     redirecting cold nil checks to __llgo.ctrap.runtime.panicNil.
	for _, sym := range []string{
		"main.pureQsortCmp$ctram.cdecl",
		"main.pureQsortHelperCmp$ctram.cdecl",
		"main.main$func1$ctram.cdecl",
	} {
		tr := cgu.Func(sym)
		if tr == nil {
			t.Fatalf("missing trampoline %s", sym)
		}
		if tr.Spec.HasAttr(lir.AttrPreserveFP) {
			t.Errorf("%s should omit AttrPreserveFP on zero-guard pure-leaf path", sym)
		}
		for _, forbidden := range []string{"runtime.cgocallbackEnter", "runtime.cgocallbackExit", "runtime.cgocallbackUnwind", "runtime.tlsPtr", "runtime.checkNil", "runtime.panicNil"} {
			if countCallSym(tr, forbidden) != 0 {
				t.Errorf("%s unexpectedly called %s", sym, forbidden)
			}
		}
		if countCallPrefix(tr, "runtime.gcPush") != 0 || hasSymAddr(tr, "runtime.gTLS") {
			t.Errorf("%s unexpectedly touched GC shadow stack or runtime.gTLS", sym)
		}
		if countCallSym(tr, "__llgo.ctrap.runtime.panicNil") == 0 {
			t.Errorf("%s expected out-of-line __llgo.ctrap.runtime.panicNil cold trap", sym)
		}
	}

	// Verify out-of-line cold trap thunk itself performs full cgocallbackEnter(1) + Unwind.
	trapThunk := cgu.Func("__llgo.ctrap.runtime.panicNil")
	if trapThunk == nil {
		t.Fatal("missing __llgo.ctrap.runtime.panicNil")
	}
	if arg, ok := firstCGOCallbackEnterArg(t, trapThunk); !ok || arg != 1 {
		t.Fatalf("__llgo.ctrap.runtime.panicNil cgocallbackEnter arg = (%d, %v), want (1, true)", arg, ok)
	}
	if countCallSym(trapThunk, "runtime.panicNil") != 1 || countCallSym(trapThunk, "runtime.cgocallbackUnwind") != 1 {
		t.Fatalf("__llgo.ctrap.runtime.panicNil missing panicNil/cgocallbackUnwind")
	}

	// 3. Disqualified callbacks MUST retain full cgocallbackEnter(1) + Exit + Unwind.
	for _, sym := range []string{
		"main.trappingHelperCmp$ctram.cdecl",
		"main.allocCmp$ctram.cdecl",
		"main.writeHeapPtrCb$ctram.cdecl",
		"main.writeGlobalPtrCmp$ctram.cdecl",
		"main.panicCmp$ctram.cdecl",
		"main.suspendCmp$ctram.cdecl",
		"main.ifaceCmp$ctram.cdecl",
	} {
		tr := cgu.Func(sym)
		if tr == nil {
			t.Fatalf("missing trampoline %s", sym)
		}
		if arg, ok := firstCGOCallbackEnterArg(t, tr); !ok || arg != 1 {
			t.Errorf("%s cgocallbackEnter arg = (%d, %v), want (1, true)", sym, arg, ok)
		}
		if countCallSym(tr, "runtime.cgocallbackExit") != 1 || countCallSym(tr, "runtime.cgocallbackUnwind") != 1 {
			t.Errorf("%s missing cgocallbackExit/Unwind guards", sym)
		}
	}

	// 4. Reachable SetPanicOnFault or open-world host disables zero-guard conservatively.
	faultMainSum := pkg.Summary().Clone()
	for i := range faultMainSum.Funcs {
		if faultMainSum.Funcs[i].Sym == "main.main" {
			faultMainSum.Funcs[i].DirectCalls = append(faultMainSum.Funcs[i].DirectCalls, "runtime/debug.SetPanicOnFault")
		}
	}
	faultFacts := ipa.Analyze([]*goir.RawSummary{
		faultMainSum,
		{
			PkgPath: "runtime/debug",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "runtime/debug.SetPanicOnFault"}},
		},
	}, ipa.PlanOptions{EntryID: "main"})
	if !faultFacts.HasPanicOnFault() {
		t.Fatal("expected faultFacts.HasPanicOnFault() == true")
	}
	faultCGU, err := lower.Run(pkg, faultFacts, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	})
	if err != nil {
		t.Fatalf("lower.Run(faultFacts): %v", err)
	}
	for _, sym := range []string{"main.pureScalarCb$ctram.cdecl", "main.pureQsortCmp$ctram.cdecl"} {
		if arg, ok := firstCGOCallbackEnterArg(t, faultCGU.Func(sym)); !ok || arg != 1 {
			t.Errorf("with SetPanicOnFault, %s must retain cgocallbackEnter(1), got (%d, %v)", sym, arg, ok)
		}
	}

	openFacts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{
		EntryID:             "main",
		PluginHostOpenWorld: true,
	})
	openCGU, err := lower.Run(pkg, openFacts, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	})
	if err != nil {
		t.Fatalf("lower.Run(openFacts): %v", err)
	}
	if arg, ok := firstCGOCallbackEnterArg(t, openCGU.Func("main.pureScalarCb$ctram.cdecl")); !ok || arg != 1 {
		t.Errorf("open-world host must retain cgocallbackEnter(1), got (%d, %v)", arg, ok)
	}
}
