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

	facts := ipa.Analyze([]*goir.RawSummary{{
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
	}}, ipa.PlanOptions{EntryID: "reflect"})
	return pkg, facts
}

func assertNoRecordCallOnSuspendExit(t *testing.T, fn goir.Func) {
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
			if v.Op() == goir.OpCall && v.SymName() == "runtime.rtRecordReflectFuncLayout" {
				t.Fatalf("%s %s: rtRecordReflectFuncLayout must not fire on coroutine suspend exit:\n%s",
					fn.Sym(), b, fn.String())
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
	ptrSlots := 0
	for i := range fl.Slots {
		sl := &fl.Slots[i]
		if !sl.HasPointers() {
			continue
		}
		wordIdx := sl.Offset / 8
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
// where t and rcvr are dead after the suspend call in source IR, verifying:
//  1. Dual-body mode (-O0 / FastO0+DisableInline): both reflect.funcLayout and
//     reflect.funcLayout$resume call runtime.rtRecordReflectFuncLayout with
//     valid spilled t/rcvr from the coroutine frame, and OpCoroSuspend exits
//     never call it.
//  2. Single-body mode (-Os / OptimizeSize): reflect.funcLayout$sb$resume
//     trampoline is emitted, the resumed path loads t/rcvr from the coroutine
//     frame (not b0's zeroed OpParam(0)/OpParam(1)) before calling
//     runtime.rtRecordReflectFuncLayout, and OpCoroSuspend exits never call it.
func TestReflectFuncLayoutHookSurvivesCoroDualAndSingleBody(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	t.Run("DualBody_O0", func(t *testing.T) {
		pkg, facts := buildSuspendingReflectFuncLayoutPkg(8, 8)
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
		if !hasTwoSpilledPtrSlots(fl) {
			t.Fatalf("expected t and rcvr spilled as GC pointer slots in dual-body frame, got slots=%+v", fl.Slots)
		}

		fnMain := coroPkg.Func("reflect.funcLayout")
		fnRes := coroPkg.Func("reflect.funcLayout$resume")
		if !fnMain.Valid() || !fnRes.Valid() {
			t.Fatalf("missing reflect.funcLayout (%v) or reflect.funcLayout$resume (%v)", fnMain.Valid(), fnRes.Valid())
		}
		assertNoRecordCallOnSuspendExit(t, fnMain)
		assertNoRecordCallOnSuspendExit(t, fnRes)

		mainCalls := findGoIRCalls(fnMain, "runtime.rtRecordReflectFuncLayout")
		resCalls := findGoIRCalls(fnRes, "runtime.rtRecordReflectFuncLayout")
		if len(mainCalls) < 1 {
			t.Fatalf("reflect.funcLayout missing fast/sync rtRecordReflectFuncLayout call:\n%s", fnMain.String())
		}
		if len(resCalls) != 1 {
			t.Fatalf("reflect.funcLayout$resume got %d rtRecordReflectFuncLayout calls, want 1:\n%s",
				len(resCalls), fnRes.String())
		}
		// In $resume, t and rcvr MUST come from frame loads (OpLoad/OpSelectN),
		// never nil/zero constants or OpParam of $resume(tls, frame, retOut).
		rc := resCalls[0]
		if rc.NumArgs() != 3 {
			t.Fatalf("$resume rtRecordReflectFuncLayout arg count = %d, want 3", rc.NumArgs())
		}
		for _, ai := range []int{1, 2} {
			arg := rc.Arg(ai)
			if arg.Op() == goir.OpConstNil || arg.Op() == goir.OpConstZero || arg.Op() == goir.OpParam || arg.Op() == goir.OpUndef {
				t.Fatalf("$resume rtRecordReflectFuncLayout arg %d has invalid op %s (must be frame-reloaded pointer):\n%s",
					ai, arg.Op(), fnRes.String())
			}
		}

		cgu, err := lower.Run(coroPkg, facts, lower.Options{Target: spec})
		if err != nil {
			t.Fatalf("lower.Run(DualBody): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify(DualBody): %v", err)
		}
		if len(findLIRCalls(cgu.Func("reflect.funcLayout"), "runtime.rtRecordReflectFuncLayout")) < 1 {
			t.Fatal("lowered reflect.funcLayout missing rtRecordReflectFuncLayout")
		}
		if len(findLIRCalls(cgu.Func("reflect.funcLayout$resume"), "runtime.rtRecordReflectFuncLayout")) != 1 {
			t.Fatal("lowered reflect.funcLayout$resume missing rtRecordReflectFuncLayout")
		}
	})

	t.Run("SingleBody_Os", func(t *testing.T) {
		pkg, facts := buildSuspendingReflectFuncLayoutPkg(8, 8)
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
		assertNoRecordCallOnSuspendExit(t, fnMain)

		calls := findGoIRCalls(fnMain, "runtime.rtRecordReflectFuncLayout")
		if len(calls) < 2 {
			t.Fatalf("single-body reflect.funcLayout expected >= 2 rtRecordReflectFuncLayout calls (fast + slow/resumed), got %d:\n%s",
				len(calls), fnMain.String())
		}
		// At least one rtRecordReflectFuncLayout call (the post-suspend return)
		// must pass frame-reloaded (Phi/SelectN/Load) values for BOTH t and rcvr,
		// NOT b0's raw OpParam(0)/OpParam(1) which $sb$resume zeroes to nil.
		foundReloaded := false
		for _, c := range calls {
			if c.NumArgs() != 3 {
				t.Fatalf("single-body rtRecordReflectFuncLayout arg count = %d, want 3", c.NumArgs())
			}
			a1, a2 := c.Arg(1), c.Arg(2)
			if a1.Op() != goir.OpParam && a2.Op() != goir.OpParam &&
				a1.Op() != goir.OpConstNil && a2.Op() != goir.OpConstNil &&
				a1.Op() != goir.OpUndef && a2.Op() != goir.OpUndef {
				foundReloaded = true
			}
		}
		if !foundReloaded {
			t.Fatalf("single-body reflect.funcLayout post-suspend rtRecordReflectFuncLayout still uses raw OpParam instead of frame-reloaded t/rcvr:\n%s",
				fnMain.String())
		}

		cgu, err := lower.Run(coroPkg, facts, lower.Options{Target: spec, OptimizeSize: true})
		if err != nil {
			t.Fatalf("lower.Run(SingleBody): %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify(SingleBody): %v", err)
		}
		if len(findLIRCalls(cgu.Func("reflect.funcLayout"), "runtime.rtRecordReflectFuncLayout")) < 2 {
			t.Fatal("lowered single-body reflect.funcLayout missing fast/resumed rtRecordReflectFuncLayout calls")
		}
	})
}

// TestReflectFuncLayoutHookGatedByTarget verifies hosted targets inject
// runtime.rtRecordReflectFuncLayout in Stage 4 opt while WebAssembly and
// bare-metal freestanding targets omit it.
func TestReflectFuncLayoutHookGatedByTarget(t *testing.T) {
	cases := []struct {
		name     string
		goos     string
		goarch   string
		board    string
		wordSize int64
		addrSize int64
		wantHook bool
	}{
		{"hosted_linux_amd64", "linux", "amd64", "", 8, 8, true},
		{"wasm_wasip1", "wasip1", "wasm", "", 8, 4, false},
		{"baremetal_atmega328p", "", "", "atmega328p", 4, 2, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.board)
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			pkg := goir.NewPackage("reflect", tc.wordSize, tc.addrSize)
			tPtr := pkg.AddBasicType(goir.TypeUnsafePtr)
			tUptr := pkg.AddBasicType(goir.TypeUintptr)
			sigLay := pkg.AddFuncType([]goir.TypeID{tPtr, tPtr}, []goir.TypeID{tPtr}, directive.CallConvGo, false)
			fb := pkg.NewFuncBuilder("reflect.funcLayout", sigLay)
			b0 := fb.NewBlock()
			_, _ = fb.Param(0), fb.Param(1)
			frameAddr := b0.AddConstInt(tUptr, 0x2000).ID()
			framePtr := b0.AddOp(goir.OpConvert, tPtr, ssa.NoValue, 0, 0, tPtr, frameAddr).ID()
			b0.Set(goir.Ret(framePtr))
			pkg.AddFunc(fb)
			pkg.Freeze()

			optPkg, err := opt.Run(pkg, nil, opt.Options{
				Target:  spec,
				CheckIR: true,
			})
			if err != nil {
				t.Fatalf("opt.Run(%s): %v", tc.name, err)
			}
			calls := findGoIRCalls(optPkg.Func("reflect.funcLayout"), "runtime.rtRecordReflectFuncLayout")
			if got := len(calls) > 0; got != tc.wantHook {
				t.Fatalf("%s: layoutHook=%v (calls=%d), want %v", tc.name, got, len(calls), tc.wantHook)
			}
			cgu, err := lower.Run(optPkg, nil, lower.Options{Target: spec})
			if err != nil {
				t.Fatalf("lower.Run(%s): %v", tc.name, err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(%s): %v", tc.name, err)
			}
			lirCalls := findLIRCalls(cgu.Func("reflect.funcLayout"), "runtime.rtRecordReflectFuncLayout")
			if got := len(lirCalls) > 0; got != tc.wantHook {
				t.Fatalf("%s: lowered layoutHook=%v, want %v", tc.name, got, tc.wantHook)
			}
		})
	}
}
