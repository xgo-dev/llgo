package lower_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildDynamicIfaceTestPkgs(spec *target.Spec, enableDyn bool) (*goir.Package, *goir.Package, *goir.Package) {
	ws, ps := spec.WordSize(), spec.PtrSize()

	// Simulated stdlib package ("io") containing a generic OpIfaceCall on a
	// two-method interface (Close + Read).
	ioPkg := goir.NewPackage("io", ws, ps)
	tInt := ioPkg.AddBasicType(goir.TypeInt)
	closeSig := ioPkg.AddFuncType(nil, []goir.TypeID{tInt}, directive.CallConvGo, false)
	readSig := ioPkg.AddFuncType([]goir.TypeID{tInt}, []goir.TypeID{tInt}, directive.CallConvGo, false)
	rcT := ioPkg.AddInterfaceType("io.ReadCloser", []goir.MethodDesc{
		{Name: "Close", SigID: closeSig},
		{Name: "Read", SigID: readSig},
	})
	callSig := ioPkg.AddFuncType([]goir.TypeID{rcT, tInt}, []goir.TypeID{tInt}, directive.CallConvGo, false)
	fb := ioPkg.NewFuncBuilder("io.DoRead", callSig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	slotSym := ioPkg.AddSymbol("io.ReadCloser.Read")
	res, _ := b0.AddMemOp(goir.OpIfaceCall, m0, 0, slotSym, 0, []goir.TypeID{tInt}, fb.Param(0), fb.Param(1))
	b0.Set(goir.Ret(res[0].ID()))
	ioPkg.AddFunc(fb)
	ioPkg.Freeze()

	// Ordinary non-stdlib package with a closed-world non-suspending OpIfaceCall.
	libPkg := goir.NewPackage("example.com/lib", ws, ps)
	lInt := libPkg.AddBasicType(goir.TypeInt)
	lCloseSig := libPkg.AddFuncType(nil, []goir.TypeID{lInt}, directive.CallConvGo, false)
	lReadSig := libPkg.AddFuncType([]goir.TypeID{lInt}, []goir.TypeID{lInt}, directive.CallConvGo, false)
	lRCT := libPkg.AddInterfaceType("io.ReadCloser", []goir.MethodDesc{
		{Name: "Close", SigID: lCloseSig},
		{Name: "Read", SigID: lReadSig},
	})
	lCallSig := libPkg.AddFuncType([]goir.TypeID{lRCT, lInt}, []goir.TypeID{lInt}, directive.CallConvGo, false)
	lfb := libPkg.NewFuncBuilder("example.com/lib.DoRead", lCallSig)
	lb0 := lfb.NewBlock()
	lm0 := lfb.InitMem()
	lSlotSym := libPkg.AddSymbol("io.ReadCloser.Read")
	lRes, _ := lb0.AddMemOp(goir.OpIfaceCall, lm0, 0, lSlotSym, 0, []goir.TypeID{lInt}, lfb.Param(0), lfb.Param(1))
	lb0.Set(goir.Ret(lRes[0].ID()))
	libPkg.AddFunc(lfb)
	libPkg.Freeze()

	// Entry package calling both io.DoRead and example.com/lib.DoRead with a
	// nil/non-suspending interface value, and optionally calling
	// runtime.rtReflectAddDynamicMethodOff.
	mainPkg := goir.NewPackage("main", ws, ps)
	mInt := mainPkg.AddBasicType(goir.TypeInt)
	mI32 := mainPkg.AddBasicType(goir.TypeInt32)
	mAny := mainPkg.AddInterfaceType("", nil)
	mCloseSig := mainPkg.AddFuncType(nil, []goir.TypeID{mInt}, directive.CallConvGo, false)
	mReadSig := mainPkg.AddFuncType([]goir.TypeID{mInt}, []goir.TypeID{mInt}, directive.CallConvGo, false)
	mRCT := mainPkg.AddInterfaceType("io.ReadCloser", []goir.MethodDesc{
		{Name: "Close", SigID: mCloseSig},
		{Name: "Read", SigID: mReadSig},
	})
	mDoReadSig := mainPkg.AddFuncType([]goir.TypeID{mRCT, mInt}, []goir.TypeID{mInt}, directive.CallConvGo, false)
	mainPkg.NewFunc("io.DoRead", mDoReadSig)
	symDoRead := mainPkg.AddSymbol("io.DoRead")
	mainPkg.NewFunc("example.com/lib.DoRead", mDoReadSig)
	symLibDoRead := mainPkg.AddSymbol("example.com/lib.DoRead")
	mRCTPtr := mainPkg.AddPointerType(mRCT)
	mainPkg.AddGlobal(goir.Global{Sym: "main.DynRC", TypeID: mRCT})
	symDynRC := mainPkg.AddSymbol("main.DynRC")

	mainSig := mainPkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	mfb := mainPkg.NewFuncBuilder("main.main", mainSig)
	mb0 := mfb.NewBlock()
	mm := mfb.InitMem()
	if enableDyn {
		dynSig := mainPkg.AddFuncType([]goir.TypeID{mAny}, []goir.TypeID{mI32}, directive.CallConvGo, false)
		mainPkg.NewFunc("runtime.rtReflectAddDynamicMethodOff", dynSig)
		symDyn := mainPkg.AddSymbol("runtime.rtReflectAddDynamicMethodOff")
		nilAny := mb0.AddOp(goir.OpConstZero, mAny, 0, 0, 0, 0)
		_, mmVal := mb0.AddCall(mm, symDyn, []goir.TypeID{mI32}, nilAny.ID())
		mm = mmVal.ID()
	}
	rcAddr := mb0.AddOp(goir.OpGlobalAddr, mRCTPtr, ssa.NoValue, 0, symDynRC, 0)
	rcLoaded, mmLoad := mb0.AddMemOp(goir.OpLoad, mm, 0, 0, 0, []goir.TypeID{mRCT}, rcAddr.ID())
	cOne := mb0.AddConstInt(mInt, 1)
	_, mm2 := mb0.AddCall(mmLoad.ID(), symDoRead, []goir.TypeID{mInt}, rcLoaded[0].ID(), cOne.ID())
	_, _ = mb0.AddCall(mm2.ID(), symLibDoRead, []goir.TypeID{mInt}, rcLoaded[0].ID(), cOne.ID())
	mb0.Set(goir.Ret())
	mainPkg.AddFunc(mfb)
	mainPkg.Freeze()

	return ioPkg, libPkg, mainPkg
}

func hasFieldPtrAux(fn *lir.Func, wantSym string, wantOff int64) bool {
	for bi := range fn.NumBlocks() {
		blk := fn.Block(fn.EntryBlock() + lir.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpFieldPtr && v.AuxSym == wantSym && (wantOff < 0 || v.AuxInt == wantOff) {
				return true
			}
		}
	}
	return false
}

func hasDynSymAddr(fn *lir.Func, wantSym string) bool {
	for bi := range fn.NumBlocks() {
		blk := fn.Block(fn.EntryBlock() + lir.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpSymAddr && v.AuxSym == wantSym {
				return true
			}
		}
	}
	return false
}

// TestDynamicIfaceMethodZeroOverheadGate verifies that ordinary Go programs
// without runtime.rtReflectAddDynamicMethodOff incur zero extra instructions in
// OpIfaceCall, zero MaySuspend widening, and unchanged stdlib SliceHash, while
// programs calling rtReflectAddDynamicMethodOff enable dynamic closure-context
// propagation across all packages (including shared stdlib) and invalidate
// shared stdlib slice hashes cleanly.
func TestDynamicIfaceMethodZeroOverheadGate(t *testing.T) {
	targets := []struct {
		name           string
		goos, goarch   string
		hasInlineFlags bool
	}{
		{"darwin_arm64", "darwin", "arm64", true},
		{"linux_amd64", "linux", "amd64", true},
		{"wasip1_wasm", "wasip1", "wasm", true},
		{"linux_386", "linux", "386", false},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}

			ioOff, libOff, mainOff := buildDynamicIfaceTestPkgs(spec, false)
			ioOffSum := goir.ComputeSummary(ioOff)
			libOffSum := goir.ComputeSummary(libOff)
			mainOffSum := goir.ComputeSummary(mainOff)
			factsOff := ipa.Analyze([]*goir.RawSummary{ioOffSum, libOffSum, mainOffSum}, ipa.PlanOptions{
				EntryID: "main",
			})
			if factsOff.UsesDynamicIfaceMethod() {
				t.Fatal("closed program unexpectedly enabled UsesDynamicIfaceMethod")
			}
			if factsOff.Func("example.com/lib.DoRead").MaySuspend() {
				t.Fatalf("closed program unexpectedly marked example.com/lib.DoRead MaySuspend (reach=%v closed=%v)",
					factsOff.Func("example.com/lib.DoRead").Reachable(),
					factsOff.ClosedTypeDomain())
			}
			var salt [32]byte
			hashOff := factsOff.ComputeSliceHash(ioOffSum, salt)

			cguOff, err := lower.Run(ioOff, factsOff, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run(off): %v", err)
			}
			fnOff := cguOff.Func("io.DoRead")
			if fnOff == nil {
				t.Fatal("missing io.DoRead in closed-world CGU")
			}
			if hasFieldPtrAux(fnOff, "itab.flags", -1) || hasFieldPtrAux(fnOff, "itab.ctx", -1) {
				t.Fatal("closed-world OpIfaceCall emitted itab.flags/itab.ctx instructions")
			}
			if hasDynSymAddr(fnOff, "runtime.rtDynItabCount") || countCallSym(fnOff, "runtime.rtLookupDynItabCtx") != 0 {
				t.Fatal("closed-world OpIfaceCall emitted 32-bit dynamic itab lookup")
			}
			if countCallSym(fnOff, "runtime.setClosureCtx") != 0 || hasFieldPtrAux(fnOff, "tls.closureCtx", -1) {
				t.Fatal("closed-world OpIfaceCall emitted closureCtx store")
			}

			// Now enable dynamic interface methods via rtReflectAddDynamicMethodOff.
			ioOn, libOn, mainOn := buildDynamicIfaceTestPkgs(spec, true)
			ioOnSum := goir.ComputeSummary(ioOn)
			libOnSum := goir.ComputeSummary(libOn)
			mainOnSum := goir.ComputeSummary(mainOn)
			factsOn := ipa.Analyze([]*goir.RawSummary{ioOnSum, libOnSum, mainOnSum}, ipa.PlanOptions{
				EntryID: "main",
			})
			if !factsOn.UsesDynamicIfaceMethod() {
				t.Fatal("program calling rtReflectAddDynamicMethodOff did not enable UsesDynamicIfaceMethod")
			}
			if !factsOn.Func("example.com/lib.DoRead").MaySuspend() {
				t.Fatal("dynamic-iface program did not mark example.com/lib.DoRead MaySuspend")
			}
			hashOn := factsOn.ComputeSliceHash(ioOnSum, salt)
			if bytes.Equal(hashOff[:], hashOn[:]) {
				t.Fatal("shared stdlib SliceHash did not change when UsesDynamicIfaceMethod toggled")
			}

			cguOn, err := lower.Run(ioOn, factsOn, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run(on): %v", err)
			}
			fnOn := cguOn.Func("io.DoRead")
			if fnOn == nil {
				t.Fatal("missing io.DoRead in dynamic-iface CGU")
			}

			if tc.hasInlineFlags {
				wantFlagsOff := 2*spec.WordSize() + 4
				// 2-method interface (Close=0, Read=1): ctx[1] sits at funOff + (2+1)*wordSize.
				funOff := (2*spec.WordSize() + 4 + spec.WordSize() - 1) &^ (spec.WordSize() - 1)
				wantCtxOff := funOff + 3*spec.WordSize()
				if !hasFieldPtrAux(fnOn, "itab.flags", wantFlagsOff) {
					t.Fatalf("missing inline itab.flags load at offset %d", wantFlagsOff)
				}
				if !hasFieldPtrAux(fnOn, "itab.ctx", wantCtxOff) {
					t.Fatalf("missing inline itab.ctx load at offset %d", wantCtxOff)
				}
				if hasDynSymAddr(fnOn, "runtime.rtDynItabCount") {
					t.Fatal("inline-flags target unexpectedly referenced rtDynItabCount")
				}
			} else {
				if !hasDynSymAddr(fnOn, "runtime.rtDynItabCount") {
					t.Fatal("32-bit target missing rtDynItabCount guard")
				}
				if countCallSym(fnOn, "runtime.rtLookupDynItabCtx") != 1 {
					t.Fatalf("32-bit target expected 1 rtLookupDynItabCtx call, got %d", countCallSym(fnOn, "runtime.rtLookupDynItabCtx"))
				}
			}
			if countCallSym(fnOn, "runtime.setClosureCtx") == 0 && !hasFieldPtrAux(fnOn, "tls.closureCtx", -1) {
				t.Fatal("dynamic-iface OpIfaceCall missing closureCtx handoff")
			}

			ir, err := llvm.EmitIR(cguOn, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR(%s): %v", tc.name, err)
			}
			if !strings.Contains(ir, `define `) || !strings.Contains(ir, `@"io.DoRead"`) {
				t.Fatalf("llvm.EmitIR(%s) missing io.DoRead definition", tc.name)
			}
		})
	}
}

func TestDyncallPublicAPIGatesUsesDynamicIfaceMethod(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	ws, ps := spec.WordSize(), spec.PtrSize()

	buildCaller := func(callSym string) *goir.Package {
		p := goir.NewPackage("main", ws, ps)
		tI32 := p.AddBasicType(goir.TypeInt32)
		tAny := p.AddInterfaceType("", nil)
		tPtr := p.AddBasicType(goir.TypeUnsafePtr)
		if callSym == "github.com/xgo-dev/llgo/dyncall.AddDynamicMethodOff" {
			sig := p.AddFuncType([]goir.TypeID{tAny}, []goir.TypeID{tI32}, directive.CallConvGo, false)
			p.NewFunc(callSym, sig)
		} else {
			sig := p.AddFuncType([]goir.TypeID{tPtr}, []goir.TypeID{tI32}, directive.CallConvGo, false)
			p.NewFunc(callSym, sig)
		}
		sym := p.AddSymbol(callSym)
		mainSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("main.main", mainSig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		var arg goir.Value
		if callSym == "github.com/xgo-dev/llgo/dyncall.AddDynamicMethodOff" {
			arg = b0.AddOp(goir.OpConstZero, tAny, 0, 0, 0, 0)
		} else {
			arg = b0.AddOp(goir.OpConstZero, tPtr, 0, 0, 0, 0)
		}
		_, _ = b0.AddCall(m0, sym, []goir.TypeID{tI32}, arg.ID())
		b0.Set(goir.Ret())
		p.AddFunc(fb)
		p.Freeze()
		return p
	}

	offPkg := buildCaller("github.com/xgo-dev/llgo/dyncall.AddReflectOff")
	factsOff := ipa.Analyze([]*goir.RawSummary{goir.ComputeSummary(offPkg)}, ipa.PlanOptions{EntryID: "main"})
	if factsOff.UsesDynamicIfaceMethod() {
		t.Fatal("dyncall.AddReflectOff alone must NOT enable UsesDynamicIfaceMethod")
	}

	onPkg := buildCaller("github.com/xgo-dev/llgo/dyncall.AddDynamicMethodOff")
	factsOn := ipa.Analyze([]*goir.RawSummary{goir.ComputeSummary(onPkg)}, ipa.PlanOptions{EntryID: "main"})
	if !factsOn.UsesDynamicIfaceMethod() {
		t.Fatal("dyncall.AddDynamicMethodOff must enable UsesDynamicIfaceMethod")
	}
}
