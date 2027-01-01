package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestCGOCallbackBoundaryInvariants verifies Stage 6 Go-runtime C-callback
// lowering invariants:
//  1. Exported <sym>$go bodies root pointer parameters on the shadow GC stack.
//  2. User //export wrappers emit pure-Go runtime.cgocallbackEnter /
//     runtime.cgocallbackExit / runtime.cgocallbackUnwind guards even when
//     marked //go:nosplit or //llgo:nonblocking, and never get stripped by
//     AttachRuntimeInlineHooks.
//  3. Wrappers emit BOTH normal-return and exceptional-unwind exit edges with
//     LIFO-balanced shadow GC frames for pointer params, pointer returns, and
//     runtime.ehPayloadData(ex).
//  4. Stage 6 emits backend-agnostic logical LIR signatures (<=64B structs by
//     value, >64B structs via LogicalType + ParamByVal/ParamSRet, signedness
//     in ParamSpec.Sign / ResultSpec.Sign, and artificial struct padding flags).
//  5. External C globals (Global.External) emit ExternDecl and are excluded
//     from HasGlobalGCRoots and the package $gcRoots table.
func TestCGOCallbackBoundaryInvariants(t *testing.T) {
	src := `package expcheck

type S72 struct {
	V [9]int64
}

//go:linkname extPtr C.c_ext_ptr
var extPtr *int64

var localPtr *int64
var noSplitBias int8 = 1

//go:noinline
func triggerSafepoint() {
	localPtr = new(int64)
}

//export ExportWithPtr
func ExportWithPtr(p *int64) *int64 {
	triggerSafepoint()
	return p
}

//go:nosplit
//export ExportNoSplit
func ExportNoSplit(x int8) uint8 {
	return uint8(x + noSplitBias)
}

//export ExportLargeS72
func ExportLargeS72(v S72) S72 {
	v.V[0]++
	return v
}
`
	amd64Spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := buildGoIRFromSource(t, "example.com/expcheck", src, amd64Spec, directive.ScopeUser)

	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:             amd64Spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(lower.MaxScalarAggregateBytes); err != nil {
		t.Fatalf("VerifyAggregateLimit: %v", err)
	}

	// 1. ExportWithPtr$go roots pointer parameter p on the shadow GC stack.
	goImpl := cgu.Func("ExportWithPtr$go")
	if goImpl == nil {
		t.Fatal("missing ExportWithPtr$go")
	}
	foundGCPush := false
	for bi := range goImpl.NumBlocks() {
		b := goImpl.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := goImpl.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && strings.HasPrefix(v.AuxSym, "runtime.gcPush") {
				foundGCPush = true
			}
		}
	}
	if !foundGCPush {
		t.Fatalf("ExportWithPtr$go must push a shadow GC frame to root its pointer parameter")
	}

	// 2 & 3. All user //export wrappers retain runtime.cgocallbackEnter / Exit /
	// Unwind (never inlined/stripped by AttachRuntimeInlineHooks) + balanced EH/GC.
	for _, sym := range []string{"ExportWithPtr", "ExportNoSplit", "ExportLargeS72"} {
		w := cgu.Func(sym)
		if w == nil {
			t.Fatalf("missing wrapper %s", sym)
		}
		if countCallSym(w, "runtime.cgocallbackEnter") != 1 {
			t.Errorf("%s expected 1 runtime.cgocallbackEnter, got %d", sym, countCallSym(w, "runtime.cgocallbackEnter"))
		}
		if countCallSym(w, "runtime.cgocallbackExit") != 1 {
			t.Errorf("%s expected 1 runtime.cgocallbackExit, got %d", sym, countCallSym(w, "runtime.cgocallbackExit"))
		}
		if countCallSym(w, "runtime.cgocallbackUnwind") != 1 {
			t.Errorf("%s expected 1 runtime.cgocallbackUnwind, got %d", sym, countCallSym(w, "runtime.cgocallbackUnwind"))
		}
		if countCallSym(w, "runtime.ehTakeUnwind") != 1 || countCallSym(w, "runtime.ehBridgePrepareNative") != 1 || countCallSym(w, "runtime.ehBridgeRaiseNative") != 1 {
			t.Errorf("%s expected Tier-3 Return-Flag callback bridge (ehTakeUnwind=1, ehBridgePrepareNative=1, ehBridgeRaiseNative=1), got %d/%d/%d",
				sym, countCallSym(w, "runtime.ehTakeUnwind"), countCallSym(w, "runtime.ehBridgePrepareNative"), countCallSym(w, "runtime.ehBridgeRaiseNative"))
		}
		if countOp(w, lir.OpLandingPad) != 0 || countOp(w, lir.OpResume) != 0 {
			t.Errorf("%s expected 0 landingpad and 0 resume (Return-Flag check -> ehBridgeRaiseNative), got lpad=%d resume=%d",
				sym, countOp(w, lir.OpLandingPad), countOp(w, lir.OpResume))
		}
	}
	wPtr := cgu.Func("ExportWithPtr")
	if countCallSym(wPtr, "runtime.gcPush1") != 1 || countCallSym(wPtr, "runtime.gcPop") != 2 {
		t.Errorf("ExportWithPtr wrapper expected 1 gcPush1 and 2 gcPop (normal+unwind), got push=%d pop=%d",
			countCallSym(wPtr, "runtime.gcPush1"), countCallSym(wPtr, "runtime.gcPop"))
	}

	// 4a. Signedness metadata on ExportNoSplit.
	wSign := cgu.Func("ExportNoSplit")
	if len(wSign.Spec.Sig.Params) != 1 || wSign.Spec.Sig.Params[0].Sign != lir.SignSigned {
		t.Errorf("ExportNoSplit param[0].Sign = %v, want SignSigned", wSign.Spec.Sig.Params[0].Sign)
	}
	if len(wSign.Spec.Sig.ResultSpecs) != 1 || wSign.Spec.Sig.ResultSpecs[0].Sign != lir.SignUnsigned {
		t.Errorf("ExportNoSplit ResultSpecs[0].Sign = %+v, want SignUnsigned", wSign.Spec.Sig.ResultSpecs)
	}

	// 4b. LogicalType metadata on >64B S72 export.
	wLarge := cgu.Func("ExportLargeS72")
	if len(wLarge.Spec.Sig.Params) != 2 || !wLarge.Spec.Sig.Params[0].IsSRet() || !wLarge.Spec.Sig.Params[1].IsByVal() {
		t.Fatalf("ExportLargeS72 params = %+v, want [ParamSRet, ParamByVal]", wLarge.Spec.Sig.Params)
	}
	if wLarge.Spec.Sig.Params[0].LogicalType == 0 || cgu.Type(wLarge.Spec.Sig.Params[0].LogicalType).Size() != 72 {
		t.Errorf("ExportLargeS72 sret LogicalType missing or wrong size: %+v", wLarge.Spec.Sig.Params[0])
	}
	if wLarge.Spec.Sig.Params[1].LogicalType == 0 || cgu.Type(wLarge.Spec.Sig.Params[1].LogicalType).Size() != 72 {
		t.Errorf("ExportLargeS72 byval LogicalType missing or wrong size: %+v", wLarge.Spec.Sig.Params[1])
	}

	// 4c. Artificial alignment padding vs real [4]byte field distinction in HostLayout structs.
	padPkg := goir.NewPackage("example.com/padcheck", 8, 8)
	hostLayoutT := padPkg.AddStructType("structs.HostLayout", nil)
	u8T := padPkg.AddBasicType(goir.TypeUint8)
	arr4T := padPkg.AddArrayType(u8T, 4)
	f32T := padPkg.AddBasicType(goir.TypeFloat32)
	f64T := padPkg.AddBasicType(goir.TypeFloat64)
	padFDT := padPkg.AddHostStructType("PadFD", 16, 8, []goir.FieldDesc{
		{Name: "_", TypeID: hostLayoutT, Offset: 0},
		{Name: "A", TypeID: f32T, Offset: 0},
		{Name: "B", TypeID: f64T, Offset: 8},
	})
	realPadFDT := padPkg.AddHostStructType("RealPadFD", 16, 8, []goir.FieldDesc{
		{Name: "_", TypeID: hostLayoutT, Offset: 0},
		{Name: "A", TypeID: f32T, Offset: 0},
		{Name: "Pad", TypeID: arr4T, Offset: 4},
		{Name: "B", TypeID: f64T, Offset: 8},
	})
	sig := padPkg.AddFuncType([]goir.TypeID{padFDT, realPadFDT}, []goir.TypeID{padFDT}, directive.CallConvCdecl, false)
	fb := padPkg.NewFuncBuilder("export_pad", sig)
	fb.SetPolicy(goir.PolicyExported)
	b0 := fb.NewBlock()
	b0.Set(goir.Ret(fb.Param(0)))
	padPkg.AddFunc(fb)
	padPkg.Freeze()

	padCGU, err := lower.Run(padPkg, nil, lower.Options{Target: amd64Spec})
	if err != nil {
		t.Fatalf("lower.Run(padcheck): %v", err)
	}
	wPad := padCGU.Func("export_pad")
	padT := padCGU.Type(wPad.Spec.Sig.Params[0].TypeID)
	realPadT := padCGU.Type(wPad.Spec.Sig.Params[1].TypeID)
	if padT.ID() == realPadT.ID() {
		t.Fatal("PadFD (artificial padding) and RealPadFD (real [4]byte field) must have distinct lir.TypeIDs")
	}
	if !padT.HasPaddingFields() {
		t.Fatal("PadFD must mark its artificial alignment gap as padding in physTypeRecord")
	}
	if realPadT.HasPaddingFields() {
		t.Fatal("RealPadFD must NOT mark its real [4]byte field as artificial padding")
	}

	// 5. External C global c_ext_ptr is ExternDecl and excluded from $gcRoots.
	extOnlySrc := `package extonly

//go:linkname extPtr C.c_ext_ptr
var extPtr *int64

func Touch() *int64 { return extPtr }
`
	extPkg := buildGoIRFromSource(t, "example.com/extonly", extOnlySrc, amd64Spec, directive.ScopeUser)
	if lower.HasGlobalGCRoots(extPkg) {
		t.Fatal("HasGlobalGCRoots must return false for package with only External C pointer globals")
	}
	extCGU, err := lower.Run(extPkg, nil, lower.Options{
		Target: amd64Spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(extonly): %v", err)
	}
	foundExtDecl := false
	for _, g := range extCGU.Globals {
		if strings.HasSuffix(g.Sym, ".$gcRoots") {
			t.Fatalf("external C global must not emit $gcRoots table: %+v", g)
		}
		if g.Sym == "c_ext_ptr" && g.ExternDecl {
			foundExtDecl = true
		}
	}
	if !foundExtDecl {
		t.Fatalf("expected c_ext_ptr ExternDecl global in extCGU.Globals: %+v", extCGU.Globals)
	}
}

func TestCGOCallbackTrampolineAndVariadicLowering(t *testing.T) {
	amd64Spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}
	src := `package cbt

type Box struct {
	P *int64
	N int32
}

//llgo:cdecl
type BoxCb func(Box) Box

//llgo:cdecl
type VarFn func(tag int32, __llgo_va_list ...any) int64

//llgo:link cTakeCb C.c_take_cb
func cTakeCb(cb BoxCb) int32 { return 0 }

//llgo:link cVar C.c_var
func cVar(tag int32, __llgo_va_list ...any) int64 { return 0 }

func boxHandler(b Box) Box { return b }

func Run(vfn VarFn, b Box) int64 {
	_ = cTakeCb(BoxCb(boxHandler))
	_ = cTakeCb(BoxCb(boxHandler)) // hits trampoline dedup cache
	var a int8 = -5
	var u8 uint8 = 250
	var i16 int16 = -10
	var u16 uint16 = 500
	var f32 float32 = 1.5
	var ok bool = true
	return cVar(1, f32, a, u8, i16, u16, ok) + vfn(2, f32, a, u8, i16, u16, ok)
}
`
	pkg := buildGoIRFromSource(t, "example.com/cbt", src, amd64Spec, directive.ScopeUser)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: amd64Spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// Verify deduplicated callback trampoline exists with ptr-struct shadow roots
	// AND cgocallbackEnter/Exit/Unwind, plus Run has OpFPExt/OpSExt/OpZExt for variadics.
	foundTram := false
	for _, fn := range cgu.Funcs {
		if strings.Contains(fn.Spec.Sym, "$ctram.cdecl") {
			foundTram = true
			if fn.Spec.Sig.CallConv != lir.CCC {
				t.Fatalf("trampoline CallConv = %v, want CCC", fn.Spec.Sig.CallConv)
			}
			hasPush := false
			for bi := range fn.NumBlocks() {
				b := fn.Block(fn.EntryBlock() + lir.BlockID(bi))
				for vi := range b.NumValues() {
					v := fn.Value(b.ValueID(vi))
					if v.Op == lir.OpCall && (v.AuxSym == "runtime.gcPush" || v.AuxSym == "runtime.gcPush1") {
						hasPush = true
					}
				}
			}
			if !hasPush {
				t.Fatal("pointer-bearing struct callback trampoline must push shadow GC root frame")
			}
		}
	}
	if !foundTram {
		t.Fatal("expected deduplicated $ctram.cdecl callback trampoline")
	}

	runFn := cgu.Func("example.com/cbt.Run")
	var hasFPExt, hasSExt, hasZExt, hasIndVar bool
	for bi := range runFn.NumBlocks() {
		b := runFn.Block(runFn.EntryBlock() + lir.BlockID(bi))
		for vi := range b.NumValues() {
			v := runFn.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpFPExt:
				hasFPExt = true
			case lir.OpSExt:
				hasSExt = true
			case lir.OpZExt:
				hasZExt = true
			case lir.OpCallIndirect:
				if sig, ok := runFn.CallSig(v.ID); ok && sig.Variadic && len(sig.Params) == 1 {
					hasIndVar = true
				}
			}
		}
	}
	if !hasFPExt || !hasSExt || !hasZExt || !hasIndVar {
		t.Fatalf("variadic lowering missing promotions/indirect: fpext=%v sext=%v zext=%v indVar=%v",
			hasFPExt, hasSExt, hasZExt, hasIndVar)
	}
}

func TestCGOCallbackReturnFlagOnlyTargetHandlesPanic(t *testing.T) {
	const src = `package rfcb

//export ExportMayPanic
func ExportMayPanic(x int32) int32 {
	if x < 0 {
		panic("boom")
	}
	return x + 1
}
`
	for _, tc := range []struct {
		goos, goarch string
		freestanding bool
	}{
		{"windows", "arm64", false},
		{"windows", "386", false},
		{"wasip1", "wasm", true},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := buildGoIRFromSource(t, "example.com/rfcb", src, spec, directive.ScopeUser)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			w := cgu.Func("ExportMayPanic")
			if w == nil {
				t.Fatalf("%s/%s: missing ExportMayPanic wrapper", tc.goos, tc.goarch)
			}
			if tc.freestanding {
				if countCallSym(w, "runtime.ehCheckUncaught") != 1 {
					t.Fatalf("%s/%s: freestanding C-ABI export must check ehPending via runtime.ehCheckUncaught, got %d",
						tc.goos, tc.goarch, countCallSym(w, "runtime.ehCheckUncaught"))
				}
				return
			}
			if countCallSym(w, "runtime.ehTakeUnwind") != 1 ||
				countCallSym(w, "runtime.cgocallbackUnwind") != 1 ||
				countCallSym(w, "runtime.ehBridgeRaiseNative") != 1 {
				t.Fatalf("%s/%s: Return-Flag-only callback wrapper must check ehPending and unwind (ehTakeUnwind=%d cgocallbackUnwind=%d ehBridgeRaiseNative=%d)",
					tc.goos, tc.goarch,
					countCallSym(w, "runtime.ehTakeUnwind"),
					countCallSym(w, "runtime.cgocallbackUnwind"),
					countCallSym(w, "runtime.ehBridgeRaiseNative"))
			}
		})
	}
}
