package opt_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// buildSuspendingReflectFuncLayoutPkg builds a realistic reflect.funcLayout
// GoIR package whose body has:
//   - a suspend-free cache-hit fast path returning a cached frametype, and
//   - a slow path calling a suspending helper reflect.storeLayout(t, rcvr)
//     (mirroring sync.Map.LoadOrStore) where t and rcvr are NOT otherwise used
//     after the suspend point.
func buildSuspendingReflectFuncLayoutPkg(wordSize, addrSize int64) (*goir.Package, *ipa.ProgramFacts) {
	pkg := goir.NewPackage("reflect", wordSize, addrSize)
	tPtr := pkg.AddBasicType(goir.TypeUnsafePtr)
	tBool := pkg.AddBasicType(goir.TypeBool)
	tUptr := pkg.AddBasicType(goir.TypeUintptr)

	sigStore := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr}, []goir.TypeID{tPtr}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("reflect.storeLayout", sigStore))
	symStore := pkg.InternSymbol("reflect.storeLayout")

	sigCheck := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr}, []goir.TypeID{tBool}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("reflect.checkFastHit", sigCheck))
	symCheck := pkg.InternSymbol("reflect.checkFastHit")

	// reflect.funcLayout(t, rcvr unsafe.Pointer) unsafe.Pointer
	sigLay := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr}, []goir.TypeID{tPtr}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("reflect.funcLayout", sigLay)
	bEntry := fb.NewBlock()
	bFast := fb.NewBlock()
	bSlow := fb.NewBlock()

	tParam := fb.Param(0)
	rcvrParam := fb.Param(1)
	m0 := fb.InitMem()

	hitRes, m1 := bEntry.AddCall(m0, symCheck, []goir.TypeID{tBool}, tParam, rcvrParam)
	bEntry.Set(goir.If(hitRes[0].ID(), bFast.BlockID(), bSlow.BlockID()))

	fastAddr := bFast.AddConstInt(tUptr, 0x2000).ID()
	fastFrame := bFast.AddOp(goir.OpConvert, tPtr, ssa.NoValue, 0, 0, tPtr, fastAddr).ID()
	bFast.Set(goir.Ret(fastFrame))

	// Slow path suspends in reflect.storeLayout(t, rcvr); neither t nor rcvr
	// is used after the call in the source IR.
	storedRes, _ := bSlow.AddCall(m1.ID(), symStore, []goir.TypeID{tPtr}, tParam, rcvrParam)
	bSlow.Set(goir.Ret(storedRes[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "reflect",
			Funcs: []goir.FuncSummary{
				{
					Sym:         "reflect.funcLayout",
					IsRoot:      true,
					DirectCalls: []string{"reflect.checkFastHit", "reflect.storeLayout"},
				},
				{Sym: "reflect.checkFastHit"},
				{Sym: "reflect.storeLayout", LocalSuspend: true},
			},
		},
		{
			PkgPath: "runtime",
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.rtRecordReflectFuncLayout", IsRoot: true},
				{Sym: "runtime.rtWasmRegisterFuncLayout", IsRoot: true},
			},
		},
	}, ipa.PlanOptions{EntryID: "reflect"})
	return pkg, facts
}

// buildSuspendingWasmMakeFuncPkg builds a Wasm32 reflect package containing
// suspending reflect.MakeFunc and reflect.makeMethodValue returning the exact
// 3-field reflect.Value struct {typ_ *byte, ptr unsafe.Pointer, flag uintptr},
// plus reflect.callReflect and reflect.callMethod callback declarations.
func buildSuspendingWasmMakeFuncPkg(wordSize, addrSize int64, cbReachable bool) (*goir.Package, *ipa.ProgramFacts) {
	pkg := goir.NewPackage("reflect", wordSize, addrSize)
	tU8 := pkg.AddBasicType(goir.TypeUint8)
	tTypPtr := pkg.AddPointerType(tU8)
	tPtr := pkg.AddBasicType(goir.TypeUnsafePtr)
	tBool := pkg.AddBasicType(goir.TypeBool)
	tUptr := pkg.AddBasicType(goir.TypeUintptr)
	tValue := pkg.AddStructType("reflect.Value", []goir.FieldDesc{
		{Name: "typ_", TypeID: tTypPtr},
		{Name: "ptr", TypeID: tPtr},
		{Name: "flag", TypeID: tUptr},
	})
	tPtrValue := pkg.AddPointerType(tValue)

	sigCB := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr, tPtr, tPtr}, nil, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("reflect.callReflect", sigCB))
	pkg.AddFunc(pkg.NewFuncBuilder("reflect.callMethod", sigCB))

	sigCheck := pkg.AddFuncType([]goir.TypeID{tTypPtr}, []goir.TypeID{tBool}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("reflect.fastFlag", sigCheck))
	symCheck := pkg.InternSymbol("reflect.fastFlag")

	sigSusp := pkg.AddFuncType([]goir.TypeID{tTypPtr}, []goir.TypeID{tPtr}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("reflect.slowLayout", sigSusp))
	symSusp := pkg.InternSymbol("reflect.slowLayout")

	sigCheckRecv := pkg.AddFuncType([]goir.TypeID{tPtr}, nil, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("reflect.checkMethodReceiver", sigCheckRecv))
	symCheckRecv := pkg.InternSymbol("reflect.checkMethodReceiver")

	emitBuildRetValue := func(b goir.Block, mem ssa.ValueID, typVal, implVal ssa.ValueID) {
		allocRes, m1 := b.AddMemOp(goir.OpAlloc, mem, 0, 0, tValue, []goir.TypeID{tPtrValue})
		slot := allocRes[0].ID()
		f0 := b.AddOp(goir.OpFieldAddr, pkg.AddPointerType(tTypPtr), ssa.NoValue, 0, 0, 0, slot).ID()
		_, m2 := b.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, f0, typVal)
		f1 := b.AddOp(goir.OpFieldAddr, pkg.AddPointerType(tPtr), ssa.NoValue, 1, 0, 0, slot).ID()
		_, m3 := b.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, f1, implVal)
		f2 := b.AddOp(goir.OpFieldAddr, pkg.AddPointerType(tUptr), ssa.NoValue, 2, 0, 0, slot).ID()
		flagVal := b.AddConstInt(tUptr, 19).ID()
		_, m4 := b.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, f2, flagVal)
		loaded, _ := b.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{tValue}, slot)
		b.Set(goir.Ret(loaded[0].ID()))
	}

	// reflect.MakeFunc(typ *byte, fn unsafe.Pointer) reflect.Value
	sigMF := pkg.AddFuncType([]goir.TypeID{tTypPtr, tPtr}, []goir.TypeID{tValue}, directive.CallConvGo, false)
	fbMF := pkg.NewFuncBuilder("reflect.MakeFunc", sigMF)
	mfEntry := fbMF.NewBlock()
	mfFast := fbMF.NewBlock()
	mfSlow := fbMF.NewBlock()
	mfTyp := fbMF.Param(0)
	mfFn := fbMF.Param(1)
	mfM0 := fbMF.InitMem()
	mfHit, mfM1 := mfEntry.AddCall(mfM0, symCheck, []goir.TypeID{tBool}, mfTyp)
	mfEntry.Set(goir.If(mfHit[0].ID(), mfFast.BlockID(), mfSlow.BlockID()))
	emitBuildRetValue(mfFast, mfM1.ID(), mfTyp, mfFn)
	mfImpl, mfM2 := mfSlow.AddCall(mfM1.ID(), symSusp, []goir.TypeID{tPtr}, mfTyp)
	emitBuildRetValue(mfSlow, mfM2.ID(), mfTyp, mfImpl[0].ID())
	pkg.AddFunc(fbMF)

	// reflect.makeMethodValue(typ *byte, fv unsafe.Pointer) reflect.Value
	// Suspends inside checkMethodReceiver after fv is available so both typ
	// and fv must spill across the suspend point.
	sigMV := pkg.AddFuncType([]goir.TypeID{tTypPtr, tPtr}, []goir.TypeID{tValue}, directive.CallConvGo, false)
	fbMV := pkg.NewFuncBuilder("reflect.makeMethodValue", sigMV)
	mvEntry := fbMV.NewBlock()
	mvFast := fbMV.NewBlock()
	mvSlow := fbMV.NewBlock()
	mvTyp := fbMV.Param(0)
	mvFV := fbMV.Param(1)
	mvM0 := fbMV.InitMem()
	mvHit, mvM1 := mvEntry.AddCall(mvM0, symCheck, []goir.TypeID{tBool}, mvTyp)
	mvEntry.Set(goir.If(mvHit[0].ID(), mvFast.BlockID(), mvSlow.BlockID()))
	emitBuildRetValue(mvFast, mvM1.ID(), mvTyp, mvFV)
	_, mvM2 := mvSlow.AddCall(mvM1.ID(), symCheckRecv, nil, mvFV)
	emitBuildRetValue(mvSlow, mvM2.ID(), mvTyp, mvFV)
	pkg.AddFunc(fbMV)

	// reflect.funcLayout(t, rcvr unsafe.Pointer) unsafe.Pointer
	sigLay := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr}, []goir.TypeID{tPtr}, directive.CallConvGo, false)
	fbLay := pkg.NewFuncBuilder("reflect.funcLayout", sigLay)
	layB0 := fbLay.NewBlock()
	layT := fbLay.Param(0)
	_ = fbLay.Param(1)
	layB0.Set(goir.Ret(layT))
	pkg.AddFunc(fbLay)
	pkg.Freeze()

	funcs := []goir.FuncSummary{
		{
			Sym:         "reflect.MakeFunc",
			IsRoot:      true,
			DirectCalls: []string{"reflect.fastFlag", "reflect.slowLayout"},
		},
		{
			Sym:         "reflect.makeMethodValue",
			IsRoot:      true,
			DirectCalls: []string{"reflect.fastFlag", "reflect.checkMethodReceiver"},
		},
		{Sym: "reflect.funcLayout", IsRoot: true},
		{Sym: "reflect.fastFlag"},
		{Sym: "reflect.slowLayout", LocalSuspend: true},
		{Sym: "reflect.checkMethodReceiver", LocalSuspend: true},
		{Sym: "reflect.callReflect", IsRoot: cbReachable},
		{Sym: "reflect.callMethod", IsRoot: cbReachable},
	}
	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "reflect",
			Funcs:   funcs,
		},
		{
			PkgPath: "runtime",
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.rtWasmRegisterFuncLayout", IsRoot: true},
				{Sym: "runtime.rtWasmPatchMakeFunc", IsRoot: true},
				{Sym: "runtime.rtWasmPatchMethodValue", IsRoot: true},
			},
		},
	}, ipa.PlanOptions{EntryID: "reflect"})
	return pkg, facts
}

func assertNoHookCallOnSuspendExit(t *testing.T, fn goir.Func, hookSym string) {
	t.Helper()
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		isSuspendExit := false
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpCoroSuspend {
				isSuspendExit = true
				break
			}
		}
		if b.Kind() == goir.BlockRet && b.NumControls() > 0 && fn.Value(b.Control(0)).Op() == goir.OpUndef {
			isSuspendExit = true
		}
		if !isSuspendExit {
			continue
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == hookSym {
				t.Fatalf("%s %s: %s must not fire on coroutine suspend exit:\n%s",
					fn.Sym(), b, hookSym, fn.String())
			}
		}
	}
}

func findGoIRCalls(fn goir.Func, sym string) []goir.Value {
	var out []goir.Value
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == sym {
				out = append(out, v)
			}
		}
	}
	return out
}

func findLIRCalls(fn *lir.Func, sym string) []*lir.Value {
	var out []*lir.Value
	for vi := range fn.NumValues() {
		v := fn.Value(lir.ValueID(vi))
		if v.Op == lir.OpCall && v.AuxSym == sym {
			out = append(out, v)
		}
	}
	return out
}

func hasTwoSpilledPtrSlots(fl *coro.FrameLayout) bool {
	if fl == nil {
		return false
	}
	wordSize := fl.ABI.WordSize
	if wordSize <= 0 {
		wordSize = 8
	}
	ptrSlots := 0
	for i := range fl.Slots {
		sl := &fl.Slots[i]
		if !sl.HasPointers() {
			continue
		}
		wordIdx := sl.Offset / wordSize
		if wordIdx < 0 || int(wordIdx/8) >= len(fl.PtrBitmap) {
			return false
		}
		if fl.PtrBitmap[wordIdx/8]&(1<<uint(wordIdx%8)) == 0 {
			return false
		}
		ptrSlots++
	}
	return ptrSlots >= 2
}

// TestReflectFuncLayoutHookSurvivesCoroDualAndSingleBody runs the real
// opt.Run -> coro.Lower -> lower.Run pipeline on a suspending reflect.funcLayout
// where t and rcvr are dead after the suspend call in source IR, across both
// hosted (darwin/arm64) and WebAssembly (wasip1/wasm, WordSize=8, AddrSize=4):
//  1. Dual-body mode (-O0 / FastO0+DisableInline): both reflect.funcLayout and
//     reflect.funcLayout$resume call the target layout hook with valid spilled
//     t/rcvr from the coroutine frame, and OpCoroSuspend exits never call it.
//  2. Single-body mode (-Os / OptimizeSize): reflect.funcLayout$sb$resume
//     trampoline is emitted, the resumed path loads t/rcvr from the coroutine
//     frame (not b0's zeroed OpParam(0)/OpParam(1)) before calling the hook,
//     and OpCoroSuspend exits never call it.
func TestReflectFuncLayoutHookSurvivesCoroDualAndSingleBody(t *testing.T) {
	targets := []struct {
		name         string
		goos         string
		goarch       string
		wordSize     int64
		addrSize     int64
		hookSym      string
		wantNoUnwind bool
	}{
		{"Hosted_darwin_arm64", "darwin", "arm64", 8, 8, "runtime.rtRecordReflectFuncLayout", false},
		{"Wasm32_wasip1", "wasip1", "wasm", 8, 4, "runtime.rtWasmRegisterFuncLayout", true},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}

			t.Run("DualBody_O0", func(t *testing.T) {
				pkg, facts := buildSuspendingReflectFuncLayoutPkg(tc.wordSize, tc.addrSize)
				optPkg, err := opt.Run(pkg, facts, opt.Options{
					Target:        spec,
					FastO0:        true,
					DisableInline: true,
					CheckIR:       true,
				})
				if err != nil {
					t.Fatalf("opt.Run(DualBody): %v", err)
				}
				layouts := make(map[string]*coro.FrameLayout)
				coroPkg, err := coro.Lower(optPkg, facts, coro.Options{
					Mode:       coro.ModeStackless,
					DisableOpt: true,
					Layouts:    layouts,
				})
				if err != nil {
					t.Fatalf("coro.Lower(DualBody): %v", err)
				}
				fl := layouts["reflect.funcLayout"]
				if fl == nil || fl.IsSingleBody() {
					t.Fatalf("expected dual-body FrameLayout for reflect.funcLayout, got %+v", fl)
				}
				if len(fl.Sites) != 1 {
					t.Fatalf("expected 1 suspend site (storeLayout only), got %d: %+v", len(fl.Sites), fl.Sites)
				}
				if !hasTwoSpilledPtrSlots(fl) {
					t.Fatalf("expected t and rcvr spilled as GC pointer slots in dual-body frame, got slots=%+v", fl.Slots)
				}

				fnMain := coroPkg.Func("reflect.funcLayout")
				fnRes := coroPkg.Func("reflect.funcLayout$resume")
				if !fnMain.Valid() || !fnRes.Valid() {
					t.Fatalf("missing reflect.funcLayout (%v) or reflect.funcLayout$resume (%v)", fnMain.Valid(), fnRes.Valid())
				}
				assertNoHookCallOnSuspendExit(t, fnMain, tc.hookSym)
				assertNoHookCallOnSuspendExit(t, fnRes, tc.hookSym)

				mainCalls := findGoIRCalls(fnMain, tc.hookSym)
				resCalls := findGoIRCalls(fnRes, tc.hookSym)
				if len(mainCalls) < 1 {
					t.Fatalf("reflect.funcLayout missing fast/sync %s call:\n%s", tc.hookSym, fnMain.String())
				}
				if len(resCalls) != 1 {
					t.Fatalf("reflect.funcLayout$resume got %d %s calls, want 1:\n%s",
						len(resCalls), tc.hookSym, fnRes.String())
				}
				rc := resCalls[0]
				if rc.NumArgs() != 3 {
					t.Fatalf("$resume %s arg count = %d, want 3", tc.hookSym, rc.NumArgs())
				}
				for _, ai := range []int{1, 2} {
					arg := rc.Arg(ai)
					if arg.Op() == goir.OpConstNil || arg.Op() == goir.OpConstZero || arg.Op() == goir.OpParam || arg.Op() == goir.OpUndef {
						t.Fatalf("$resume %s arg %d has invalid op %s (must be frame-reloaded pointer):\n%s",
							tc.hookSym, ai, arg.Op(), fnRes.String())
					}
				}

				cgu, err := lower.Run(coroPkg, facts, lower.Options{Target: spec})
				if err != nil {
					t.Fatalf("lower.Run(DualBody): %v", err)
				}
				if err := cgu.Verify(); err != nil {
					t.Fatalf("cgu.Verify(DualBody): %v", err)
				}
				mainLIR := findLIRCalls(cgu.Func("reflect.funcLayout"), tc.hookSym)
				resLIR := findLIRCalls(cgu.Func("reflect.funcLayout$resume"), tc.hookSym)
				if len(mainLIR) < 1 {
					t.Fatalf("lowered reflect.funcLayout missing %s", tc.hookSym)
				}
				if len(resLIR) != 1 {
					t.Fatalf("lowered reflect.funcLayout$resume missing %s", tc.hookSym)
				}
				if tc.wantNoUnwind {
					for _, cv := range append(mainLIR, resLIR...) {
						if !cv.HasFlag(lir.FlagNoUnwind) {
							t.Fatalf("lowered %s call missing FlagNoUnwind", tc.hookSym)
						}
					}
				}
			})

			t.Run("SingleBody_Os", func(t *testing.T) {
				pkg, facts := buildSuspendingReflectFuncLayoutPkg(tc.wordSize, tc.addrSize)
				optPkg, err := opt.Run(pkg, facts, opt.Options{
					Target:       spec,
					OptimizeSize: true,
					CheckIR:      true,
				})
				if err != nil {
					t.Fatalf("opt.Run(SingleBody): %v", err)
				}
				layouts := make(map[string]*coro.FrameLayout)
				coroPkg, err := coro.Lower(optPkg, facts, coro.Options{
					Mode:         coro.ModeStackless,
					OptimizeSize: true,
					Layouts:      layouts,
				})
				if err != nil {
					t.Fatalf("coro.Lower(SingleBody): %v", err)
				}
				fl := layouts["reflect.funcLayout"]
				if fl == nil || !fl.IsSingleBody() {
					t.Fatalf("expected single-body FrameLayout for reflect.funcLayout under OptimizeSize, got %+v", fl)
				}
				if !hasTwoSpilledPtrSlots(fl) {
					t.Fatalf("expected t and rcvr spilled as GC pointer slots in single-body frame, got slots=%+v", fl.Slots)
				}

				fnMain := coroPkg.Func("reflect.funcLayout")
				fnSB := coroPkg.Func("reflect.funcLayout$sb$resume")
				if !fnMain.Valid() || !fnSB.Valid() {
					t.Fatalf("missing reflect.funcLayout (%v) or reflect.funcLayout$sb$resume (%v)", fnMain.Valid(), fnSB.Valid())
				}
				assertNoHookCallOnSuspendExit(t, fnMain, tc.hookSym)

				calls := findGoIRCalls(fnMain, tc.hookSym)
				if len(calls) < 2 {
					t.Fatalf("single-body reflect.funcLayout expected >= 2 %s calls (fast + slow/resumed), got %d:\n%s",
						tc.hookSym, len(calls), fnMain.String())
				}
				foundReloaded := false
				for _, c := range calls {
					if c.NumArgs() != 3 {
						t.Fatalf("single-body %s arg count = %d, want 3", tc.hookSym, c.NumArgs())
					}
					a1, a2 := c.Arg(1), c.Arg(2)
					if a1.Op() != goir.OpParam && a2.Op() != goir.OpParam &&
						a1.Op() != goir.OpConstNil && a2.Op() != goir.OpConstNil &&
						a1.Op() != goir.OpUndef && a2.Op() != goir.OpUndef {
						foundReloaded = true
					}
				}
				if !foundReloaded {
					t.Fatalf("single-body reflect.funcLayout post-suspend %s still uses raw OpParam instead of frame-reloaded t/rcvr:\n%s",
						tc.hookSym, fnMain.String())
				}

				cgu, err := lower.Run(coroPkg, facts, lower.Options{Target: spec, OptimizeSize: true})
				if err != nil {
					t.Fatalf("lower.Run(SingleBody): %v", err)
				}
				if err := cgu.Verify(); err != nil {
					t.Fatalf("cgu.Verify(SingleBody): %v", err)
				}
				lirCalls := findLIRCalls(cgu.Func("reflect.funcLayout"), tc.hookSym)
				if len(lirCalls) < 2 {
					t.Fatalf("lowered single-body reflect.funcLayout missing fast/resumed %s calls", tc.hookSym)
				}
				if tc.wantNoUnwind {
					for _, cv := range lirCalls {
						if !cv.HasFlag(lir.FlagNoUnwind) {
							t.Fatalf("lowered single-body %s call missing FlagNoUnwind", tc.hookSym)
						}
					}
				}
			})
		})
	}
}

func assertLoweredWasmPatchCall(t *testing.T, cgu *lir.CGU, fn *lir.Func, patchSym, wantCBSym string, wantMin int) {
	t.Helper()
	if fn == nil {
		t.Fatalf("missing lowered function for %s", patchSym)
	}
	calls := findLIRCalls(fn, patchSym)
	if len(calls) < wantMin {
		t.Fatalf("%s: got %d lowered %s calls, want >= %d", fn.Spec.Sym, len(calls), patchSym, wantMin)
	}
	for _, cv := range calls {
		if !cv.HasFlag(lir.FlagNoUnwind) {
			t.Fatalf("%s: %s call missing FlagNoUnwind", fn.Spec.Sym, patchSym)
		}
		if cv.NumArgs() != 3 {
			t.Fatalf("%s: %s arg count = %d, want 3", fn.Spec.Sym, patchSym, cv.NumArgs())
		}
		for i := range 3 {
			if kind := cgu.Type(cv.Arg(i).TypeID).Kind(); kind != lir.PhysPtr {
				t.Fatalf("%s: %s arg %d has phys kind %v, want PhysPtr", fn.Spec.Sym, patchSym, i, kind)
			}
		}
		cbVal := cv.Arg(2)
		if cbVal.Op != lir.OpSymAddr || cbVal.AuxSym != wantCBSym || !cbVal.HasFlag(lir.FlagFuncSym) {
			t.Fatalf("%s: %s cbAddr = (op=%v sym=%q funcSym=%v), want (OpSymAddr %q true)",
				fn.Spec.Sym, patchSym, cbVal.Op, cbVal.AuxSym, cbVal.HasFlag(lir.FlagFuncSym), wantCBSym)
		}
	}
}

// TestWasmReflectMakeFuncAndMethodValueHooksSurviveCoro verifies that on Wasm32
// (wasip1/wasm, WordSize=8, AddrSize=4), reflect.MakeFunc and
// reflect.makeMethodValue return patch hooks are injected pre-coroutine so:
//  1. Dual-body (-O0) invokes rtWasmPatchMakeFunc / rtWasmPatchMethodValue on
//     both the main body and $resume, never on OpCoroSuspend + OpUndef exits.
//  2. Single-body (-Os) invokes them on both fast and post-suspend returns,
//     never on OpCoroSuspend + OpUndef exits.
//  3. Lowered LIR passes unwrapped PhysPtr typ/impl arguments, raw FlagFuncSym
//     callback symbol addresses (reflect.callReflect / reflect.callMethod), and
//     FlagNoUnwind.
//  4. IPA reachability gating omits the hooks when callReflect / callMethod are
//     unreachable.
func TestWasmReflectMakeFuncAndMethodValueHooksSurviveCoro(t *testing.T) {
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}

	hookSpecs := []struct {
		fnSym    string
		patchSym string
		cbSym    string
	}{
		{"reflect.MakeFunc", "runtime.rtWasmPatchMakeFunc", "reflect.callReflect"},
		{"reflect.makeMethodValue", "runtime.rtWasmPatchMethodValue", "reflect.callMethod"},
	}

	t.Run("DualBody_O0", func(t *testing.T) {
		pkg, facts := buildSuspendingWasmMakeFuncPkg(8, 4, true)
		optPkg, err := opt.Run(pkg, facts, opt.Options{
			Target:        spec,
			FastO0:        true,
			DisableInline: true,
			CheckIR:       true,
		})
		if err != nil {
			t.Fatalf("opt.Run(DualBody): %v", err)
		}
		layouts := make(map[string]*coro.FrameLayout)
		coroPkg, err := coro.Lower(optPkg, facts, coro.Options{
			Mode:       coro.ModeStackless,
			DisableOpt: true,
			Layouts:    layouts,
		})
		if err != nil {
			t.Fatalf("coro.Lower(DualBody): %v", err)
		}
		cgu, err := lower.Run(coroPkg, facts, lower.Options{Target: spec})
		if err != nil {
			t.Fatalf("lower.Run(DualBody): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify(DualBody): %v", err)
		}

		for _, hs := range hookSpecs {
			fl := layouts[hs.fnSym]
			if fl == nil || fl.IsSingleBody() {
				t.Fatalf("%s: expected dual-body FrameLayout, got %+v", hs.fnSym, fl)
			}
			if len(fl.Sites) != 1 {
				t.Fatalf("%s: expected 1 suspend site, got %d: %+v", hs.fnSym, len(fl.Sites), fl.Sites)
			}
			fnMain := coroPkg.Func(hs.fnSym)
			fnRes := coroPkg.Func(hs.fnSym + "$resume")
			if !fnMain.Valid() || !fnRes.Valid() {
				t.Fatalf("%s: missing main (%v) or $resume (%v)", hs.fnSym, fnMain.Valid(), fnRes.Valid())
			}
			assertNoHookCallOnSuspendExit(t, fnMain, hs.patchSym)
			assertNoHookCallOnSuspendExit(t, fnRes, hs.patchSym)
			if len(findGoIRCalls(fnMain, hs.patchSym)) < 1 {
				t.Fatalf("%s missing %s call:\n%s", hs.fnSym, hs.patchSym, fnMain.String())
			}
			resCalls := findGoIRCalls(fnRes, hs.patchSym)
			if len(resCalls) != 1 {
				t.Fatalf("%s$resume got %d %s calls, want 1:\n%s", hs.fnSym, len(resCalls), hs.patchSym, fnRes.String())
			}
			rc := resCalls[0]
			for _, ai := range []int{0, 1} {
				if op := rc.Arg(ai).Op(); op == goir.OpConstNil || op == goir.OpConstZero || op == goir.OpParam || op == goir.OpUndef {
					t.Fatalf("%s$resume %s arg %d has invalid op %s:\n%s", hs.fnSym, hs.patchSym, ai, op, fnRes.String())
				}
			}
			if cb := rc.Arg(2); cb.Op() != goir.OpFuncAddr || cb.SymName() != hs.cbSym {
				t.Fatalf("%s$resume %s cbArg = (%s %q), want (FuncAddr %q)", hs.fnSym, hs.patchSym, cb.Op(), cb.SymName(), hs.cbSym)
			}
			assertLoweredWasmPatchCall(t, cgu, cgu.Func(hs.fnSym), hs.patchSym, hs.cbSym, 1)
			assertLoweredWasmPatchCall(t, cgu, cgu.Func(hs.fnSym+"$resume"), hs.patchSym, hs.cbSym, 1)
		}
	})

	t.Run("SingleBody_Os", func(t *testing.T) {
		pkg, facts := buildSuspendingWasmMakeFuncPkg(8, 4, true)
		optPkg, err := opt.Run(pkg, facts, opt.Options{
			Target:       spec,
			OptimizeSize: true,
			CheckIR:      true,
		})
		if err != nil {
			t.Fatalf("opt.Run(SingleBody): %v", err)
		}
		layouts := make(map[string]*coro.FrameLayout)
		coroPkg, err := coro.Lower(optPkg, facts, coro.Options{
			Mode:         coro.ModeStackless,
			OptimizeSize: true,
			Layouts:      layouts,
		})
		if err != nil {
			t.Fatalf("coro.Lower(SingleBody): %v", err)
		}
		cgu, err := lower.Run(coroPkg, facts, lower.Options{Target: spec, OptimizeSize: true})
		if err != nil {
			t.Fatalf("lower.Run(SingleBody): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify(SingleBody): %v", err)
		}

		for _, hs := range hookSpecs {
			fl := layouts[hs.fnSym]
			if fl == nil || !fl.IsSingleBody() {
				t.Fatalf("%s: expected single-body FrameLayout, got %+v", hs.fnSym, fl)
			}
			if len(fl.Sites) != 1 {
				t.Fatalf("%s: expected 1 suspend site, got %d: %+v", hs.fnSym, len(fl.Sites), fl.Sites)
			}
			fnMain := coroPkg.Func(hs.fnSym)
			fnSB := coroPkg.Func(hs.fnSym + "$sb$resume")
			if !fnMain.Valid() || !fnSB.Valid() {
				t.Fatalf("%s: missing main (%v) or $sb$resume (%v)", hs.fnSym, fnMain.Valid(), fnSB.Valid())
			}
			assertNoHookCallOnSuspendExit(t, fnMain, hs.patchSym)
			if len(findGoIRCalls(fnMain, hs.patchSym)) < 2 {
				t.Fatalf("single-body %s expected >= 2 %s calls (fast + post-suspend):\n%s",
					hs.fnSym, hs.patchSym, fnMain.String())
			}
			assertLoweredWasmPatchCall(t, cgu, cgu.Func(hs.fnSym), hs.patchSym, hs.cbSym, 2)
		}
	})

	t.Run("UnreachableCallbacksPruned", func(t *testing.T) {
		pkg, facts := buildSuspendingWasmMakeFuncPkg(8, 4, false)
		optPkg, err := opt.Run(pkg, facts, opt.Options{
			Target:  spec,
			CheckIR: true,
		})
		if err != nil {
			t.Fatalf("opt.Run(UnreachableCallbacks): %v", err)
		}
		if got := len(findGoIRCalls(optPkg.Func("reflect.funcLayout"), "runtime.rtWasmRegisterFuncLayout")); got != 1 {
			t.Fatalf("reflect.funcLayout got %d rtWasmRegisterFuncLayout calls, want 1", got)
		}
		for _, hs := range hookSpecs {
			if got := len(findGoIRCalls(optPkg.Func(hs.fnSym), hs.patchSym)); got != 0 {
				t.Fatalf("%s should omit %s when %s is unreachable, got %d calls",
					hs.fnSym, hs.patchSym, hs.cbSym, got)
			}
		}
	})
}

// TestReflectHooksGatedByTarget verifies target dispatch for pre-coroutine
// reflect return hooks across hosted, WebAssembly (wasip1/wasm and js/wasm),
// and bare-metal freestanding targets.
func TestReflectHooksGatedByTarget(t *testing.T) {
	cases := []struct {
		name           string
		goos           string
		goarch         string
		board          string
		wordSize       int64
		addrSize       int64
		wantHostedHook bool
		wantWasmHooks  bool
	}{
		{"hosted_linux_amd64", "linux", "amd64", "", 8, 8, true, false},
		{"wasm_wasip1", "wasip1", "wasm", "", 8, 4, false, true},
		{"wasm_js", "js", "wasm", "", 8, 4, false, true},
		{"baremetal_atmega328p", "", "", "atmega328p", 4, 2, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.board)
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg, _ := buildSuspendingWasmMakeFuncPkg(tc.wordSize, tc.addrSize, true)
			optPkg, err := opt.Run(pkg, nil, opt.Options{
				Target:  spec,
				CheckIR: true,
			})
			if err != nil {
				t.Fatalf("opt.Run(%s): %v", tc.name, err)
			}
			cgu, err := lower.Run(optPkg, nil, lower.Options{Target: spec})
			if err != nil {
				t.Fatalf("lower.Run(%s): %v", tc.name, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s): %v", tc.name, err)
			}

			checkHook := func(fnSym, hookSym string, want bool) {
				t.Helper()
				goCalls := findGoIRCalls(optPkg.Func(fnSym), hookSym)
				if got := len(goCalls) > 0; got != want {
					t.Fatalf("%s %s GoIR %s = %v (calls=%d), want %v", tc.name, fnSym, hookSym, got, len(goCalls), want)
				}
				lirCalls := findLIRCalls(cgu.Func(fnSym), hookSym)
				if got := len(lirCalls) > 0; got != want {
					t.Fatalf("%s %s LIR %s = %v (calls=%d), want %v", tc.name, fnSym, hookSym, got, len(lirCalls), want)
				}
			}

			checkHook("reflect.funcLayout", "runtime.rtRecordReflectFuncLayout", tc.wantHostedHook)
			checkHook("reflect.funcLayout", "runtime.rtWasmRegisterFuncLayout", tc.wantWasmHooks)
			checkHook("reflect.MakeFunc", "runtime.rtWasmPatchMakeFunc", tc.wantWasmHooks)
			checkHook("reflect.makeMethodValue", "runtime.rtWasmPatchMethodValue", tc.wantWasmHooks)
		})
	}
}
