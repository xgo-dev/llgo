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

func hasTailCallSym(fn *lir.Func, sym string) bool {
	if fn == nil {
		return false
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == sym && v.HasFlag(lir.FlagTail) {
				return true
			}
		}
	}
	return false
}

func hasNoUnwindCallSym(fn *lir.Func, sym string) bool {
	if fn == nil {
		return false
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == sym && v.HasFlag(lir.FlagNoUnwind) {
				return true
			}
		}
	}
	return false
}

// TestCCallbackLeafCCallZeroGuardAndDisqualification verifies the Color-0
// zero-guard direct C-call trampoline path for Scenario-2 C callbacks:
//  1. Pure-leaf callbacks calling opaque C functions emit zero cgocallbackEnter/
//     Exit/Unwind, zero $cfence, zero gTLS/gcPush, preserve DWARF unwind pass-
//     through (no AttrNoUnwind on trampoline or FlagNoUnwind on opaque call),
//     and mark stack-free direct tail C calls with FlagTail.
//  2. Callbacks calling allowlisted non-blocking C functions (e.g. abs) mark
//     both the trampoline and the C call nounwind.
//  3. Callbacks with stack allocas passing stack pointers to C omit FlagTail.
//  4. Callbacks loading/returning Go pointers across opaque C calls, writing
//     heap pointers, or passing unrooted pointers retain full cgocallbackEnter(1)
//     guards; SetPanicOnFault and open-world host also disable the fast path.
func TestCCallbackLeafCCallZeroGuardAndDisqualification(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	const src = `package main

import "unsafe"

//llgo:cdecl
type ReentryCb func(x uint64) uint64

//llgo:cdecl
type PtrCb func(p *int32) int32

//go:linkname cRunReentry C.c_run_reentry
func cRunReentry(cb ReentryCb, x uint64) uint64

//go:linkname cRunPtr C.c_run_ptr
func cRunPtr(cb PtrCb, p *int32) int32

//go:linkname cLeafStep C.bench_cffi_leaf_step
func cLeafStep(x uint64) uint64

//go:linkname cTouchPtr C.bench_cffi_touch_ptr
func cTouchPtr(p *int32) int32

//go:linkname cAbs C.abs
func cAbs(x int32) int32

var globalIntPtr *int32
var globalScalar int64 = 11

//go:noinline
func pureScalarHelper(x uint64) uint64 {
	return (x + 1) ^ (x >> 3)
}

//go:noinline
func returnGlobalPtrHelper() *int32 {
	return globalIntPtr
}

// Eligible: pure scalar math + direct opaque C call in tail position.
func leafTailCCallCb(x uint64) uint64 {
	return cLeafStep(pureScalarHelper(x) + uint64(globalScalar))
}

// Eligible: allowlisted non-blocking C call (C.abs).
func leafNonBlockCCallCb(x uint64) uint64 {
	return uint64(cAbs(int32(x)))
}

// Eligible: rooted parameter pointer passed to opaque C call, plus local
// non-pointer stack variable passed to C (must omit FlagTail).
func leafStackPtrCCallCb(p *int32) int32 {
	var tmp int32 = *p + 1
	return cTouchPtr(&tmp)
}

// Disqualified: loads Go global pointer across opaque C call.
func badLoadGlobalPtrCCallCb(x uint64) uint64 {
	p := globalIntPtr
	r := cLeafStep(x)
	if p != nil {
		return r + uint64(*p)
	}
	return r
}

// Disqualified: calls pure-leaf Go helper returning a pointer across opaque C call.
func badHelperPtrCCallCb(x uint64) uint64 {
	p := returnGlobalPtrHelper()
	r := cLeafStep(x)
	if p != nil {
		return r + uint64(*p)
	}
	return r
}

// Disqualified: writes a Go pointer to global memory before opaque C call.
func badStoreGlobalPtrCCallCb(p *int32) int32 {
	globalIntPtr = p
	return cTouchPtr(p)
}

func main() {
	var v int32 = 5
	_ = cRunReentry(leafTailCCallCb, 1)
	_ = cRunReentry(leafNonBlockCCallCb, 2)
	_ = cRunPtr(leafStackPtrCCallCb, &v)
	_ = cRunReentry(badLoadGlobalPtrCCallCb, 3)
	_ = cRunReentry(badHelperPtrCCallCb, 4)
	_ = cRunPtr(badStoreGlobalPtrCCallCb, &v)
	_ = unsafe.Pointer(&v)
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

	// 1. leafTailCCallCb: zero-guard direct tail call with unwind pass-through.
	tailTramp := cgu.Func("main.leafTailCCallCb$ctram.cdecl")
	if tailTramp == nil {
		t.Fatal("missing main.leafTailCCallCb$ctram.cdecl")
	}
	if tailTramp.Spec.IsNoUnwind() || tailTramp.Spec.HasAttr(lir.AttrPreserveFP) {
		t.Errorf("leafTailCCallCb$ctram.cdecl attrs = %v, want neither AttrNoUnwind nor AttrPreserveFP", tailTramp.Spec.Attr)
	}
	for _, sym := range []string{"runtime.cgocallbackEnter", "runtime.cgocallbackExit", "runtime.cgocallbackUnwind", "runtime.tlsPtr"} {
		if countCallSym(tailTramp, sym) != 0 {
			t.Errorf("leafTailCCallCb$ctram.cdecl unexpectedly called %s", sym)
		}
	}
	if countCallPrefix(tailTramp, "runtime.gcPush") != 0 || hasSymAddr(tailTramp, "runtime.gTLS") {
		t.Errorf("leafTailCCallCb$ctram.cdecl unexpectedly touched GC shadow stack or runtime.gTLS")
	}
	if countCallSym(tailTramp, "bench_cffi_leaf_step") != 1 {
		t.Errorf("leafTailCCallCb$ctram.cdecl expected 1 direct call to bench_cffi_leaf_step, got %d", countCallSym(tailTramp, "bench_cffi_leaf_step"))
	}
	if !hasTailCallSym(tailTramp, "bench_cffi_leaf_step") {
		t.Errorf("leafTailCCallCb$ctram.cdecl expected FlagTail on bench_cffi_leaf_step")
	}
	if hasNoUnwindCallSym(tailTramp, "bench_cffi_leaf_step") {
		t.Errorf("leafTailCCallCb$ctram.cdecl opaque C call must not set FlagNoUnwind")
	}

	// 2. leafNonBlockCCallCb: allowlisted C.abs gets AttrNoUnwind + FlagNoUnwind.
	nbTramp := cgu.Func("main.leafNonBlockCCallCb$ctram.cdecl")
	if nbTramp == nil {
		t.Fatal("missing main.leafNonBlockCCallCb$ctram.cdecl")
	}
	if !nbTramp.Spec.IsNoUnwind() || nbTramp.Spec.HasAttr(lir.AttrPreserveFP) {
		t.Errorf("leafNonBlockCCallCb$ctram.cdecl attrs = %v, want AttrNoUnwind without AttrPreserveFP", nbTramp.Spec.Attr)
	}
	if countCallSym(nbTramp, "runtime.cgocallbackEnter") != 0 || countCallSym(nbTramp, "abs") != 1 {
		t.Errorf("leafNonBlockCCallCb$ctram.cdecl expected zero-guard direct abs call")
	}
	if !hasNoUnwindCallSym(nbTramp, "abs") {
		t.Errorf("leafNonBlockCCallCb$ctram.cdecl allowlisted C.abs should set FlagNoUnwind")
	}

	// 3. leafStackPtrCCallCb: zero-guard direct call, but stack alloca disables FlagTail.
	stkTramp := cgu.Func("main.leafStackPtrCCallCb$ctram.cdecl")
	if stkTramp == nil {
		t.Fatal("missing main.leafStackPtrCCallCb$ctram.cdecl")
	}
	if countCallSym(stkTramp, "runtime.cgocallbackEnter") != 0 || countCallSym(stkTramp, "bench_cffi_touch_ptr") != 1 {
		t.Errorf("leafStackPtrCCallCb$ctram.cdecl expected zero-guard direct bench_cffi_touch_ptr call")
	}
	if hasTailCallSym(stkTramp, "bench_cffi_touch_ptr") {
		t.Errorf("leafStackPtrCCallCb$ctram.cdecl passes stack alloca pointer so must NOT set FlagTail")
	}
	if countCallSym(stkTramp, "__llgo.ctrap.runtime.panicNil") == 0 {
		t.Errorf("leafStackPtrCCallCb$ctram.cdecl expected cold trap redirect for *p dereference")
	}

	// 4. Disqualified callbacks MUST retain full cgocallbackEnter(1) + Exit + Unwind.
	for _, sym := range []string{
		"main.badLoadGlobalPtrCCallCb$ctram.cdecl",
		"main.badHelperPtrCCallCb$ctram.cdecl",
		"main.badStoreGlobalPtrCCallCb$ctram.cdecl",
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

	// 5. Open-world host disables zero-guard C-call fast path conservatively.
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
	if arg, ok := firstCGOCallbackEnterArg(t, openCGU.Func("main.leafTailCCallCb$ctram.cdecl")); !ok || arg != 1 {
		t.Errorf("open-world host must retain cgocallbackEnter(1), got (%d, %v)", arg, ok)
	}

	// 6. DebugInfo builds preserve source locations on cloned instructions and terminators.
	dbgCGU, err := lower.Run(pkg, facts, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
		DebugInfo:          true,
	})
	if err != nil {
		t.Fatalf("lower.Run(DebugInfo): %v", err)
	}
	if err := dbgCGU.Verify(); err != nil {
		t.Fatalf("dbgCGU.Verify: %v", err)
	}
	dbgTramp := dbgCGU.Func("main.leafTailCCallCb$ctram.cdecl")
	if dbgTramp == nil {
		t.Fatal("missing main.leafTailCCallCb$ctram.cdecl with DebugInfo")
	}
	foundCallLoc := false
	foundTermLoc := false
	for bi := range dbgTramp.NumBlocks() {
		b := dbgTramp.BlockAt(bi)
		if b.TermLoc().IsValid() {
			foundTermLoc = true
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "bench_cffi_leaf_step" && v.Loc.IsValid() {
				foundCallLoc = true
			}
		}
	}
	if !foundCallLoc {
		t.Errorf("cloned direct C call in %s lost source location under DebugInfo", dbgTramp.Spec.Sym)
	}
	if !foundTermLoc {
		t.Errorf("cloned block terminator in %s lost source location under DebugInfo", dbgTramp.Spec.Sym)
	}
	foundSubprog := false
	if dbgCGU.Debug != nil {
		for _, sp := range dbgCGU.Debug.Subprograms {
			if sp.Sym == dbgTramp.Spec.Sym {
				foundSubprog = true
				if !sp.IsArtificial || !sp.Loc.IsValid() {
					t.Errorf("%s DWARF subprogram = %+v, want IsArtificial=true and valid Loc", dbgTramp.Spec.Sym, sp)
				}
				break
			}
		}
	}
	if !foundSubprog {
		t.Errorf("missing DWARF subprogram entry for %s", dbgTramp.Spec.Sym)
	}
}
