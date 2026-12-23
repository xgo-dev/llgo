package coro_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func makeFacts(pkgPath string, funcs ...goir.FuncSummary) *ipa.ProgramFacts {
	sum := &goir.RawSummary{
		PkgPath: pkgPath,
		Funcs:   funcs,
	}
	return ipa.NewFactsFromSummaries([]*goir.RawSummary{sum}, [32]byte{1})
}

// countOp counts instructions with opcode op across all blocks of fn.
func countOp(fn goir.Func, op goir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for i := range b.NumValues() {
			if fn.Value(b.ValueID(i)).Op() == op {
				n++
			}
		}
	}
	return n
}

// countCallsTo counts OpCall instructions targeting sym across fn.
func countCallsTo(fn goir.Func, sym string) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for i := range b.NumValues() {
			v := fn.Value(b.ValueID(i))
			if v.Op() == goir.OpCall && v.SymName() == sym {
				n++
			}
		}
	}
	return n
}

// blockHasOp reports whether block b contains an instruction with opcode op.
func blockHasOp(fn goir.Func, b goir.Block, op goir.Op) bool {
	for i := range b.NumValues() {
		if fn.Value(b.ValueID(i)).Op() == op {
			return true
		}
	}
	return false
}

// findBlockWithOp returns the first block in fn containing an instruction with op.
func findBlockWithOp(fn goir.Func, op goir.Op) (goir.Block, bool) {
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		if blockHasOp(fn, b, op) {
			return b, true
		}
	}
	return goir.Block{}, false
}

func TestLowerNonSuspendingZeroCloneAndLowerInto(t *testing.T) {
	pkg := goir.NewPackage("example.com/basic", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	suspSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Pure non-suspending function: f(x) = x + 1
	fbPure := pkg.NewFuncBuilder("example.com/basic.Pure", sig)
	b0 := fbPure.NewBlock()
	_ = fbPure.InitMem()
	x := fbPure.Param(0)
	c1 := b0.AddConstInt(i64, 1)
	sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, x, c1.ID())
	b0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fbPure)

	// Suspending callee declaration
	pkg.NewFunc("example.com/basic.BlockOp", suspSig)
	symBlockOp := pkg.AddSymbol("example.com/basic.BlockOp")

	// Suspending caller: g(x) = x + BlockOp()
	fbSusp := pkg.NewFuncBuilder("example.com/basic.Susp", sig)
	sb0 := fbSusp.NewBlock()
	m0 := fbSusp.InitMem()
	sx := fbSusp.Param(0)
	res, _ := sb0.AddCall(m0, symBlockOp, []goir.TypeID{i64})
	ssum := sb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sx, res[0].ID())
	sb0.Set(goir.Ret(ssum.ID()))
	pkg.AddFunc(fbSusp)

	// Function with MaySuspend=true in facts yet 0 actual suspend sites -> zero clone!
	fbNoSite := pkg.NewFuncBuilder("example.com/basic.NoSite", sig)
	nb0 := fbNoSite.NewBlock()
	_ = fbNoSite.InitMem()
	nx := fbNoSite.Param(0)
	nb0.Set(goir.Ret(nx))
	pkg.AddFunc(fbNoSite)

	facts := makeFacts("example.com/basic",
		goir.FuncSummary{Sym: "example.com/basic.Pure"},
		goir.FuncSummary{Sym: "example.com/basic.BlockOp", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/basic.Susp", DirectCalls: []string{"example.com/basic.BlockOp"}},
		goir.FuncSummary{Sym: "example.com/basic.NoSite", LocalSuspend: true},
	)

	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{
		Mode:    coro.ModeStackless,
		Layouts: layouts,
	})
	if err != nil {
		t.Fatalf("coro.Lower failed: %v", err)
	}
	if !pkg.IsFrozen() || !out.IsFrozen() {
		t.Fatal("coro.Lower must freeze both input and output packages")
	}

	// Pure and NoSite MUST be shared zero-clone from pkg (not owned by out).
	outPure := out.Func("example.com/basic.Pure")
	if out.OwnsFunc(outPure) || !pkg.OwnsFunc(outPure) {
		t.Fatal("non-suspending Pure function was unexpectedly cloned")
	}
	if out.Func("example.com/basic.Pure$resume").Valid() {
		t.Fatal("non-suspending Pure function must not emit $resume")
	}
	outNoSite := out.Func("example.com/basic.NoSite")
	if out.OwnsFunc(outNoSite) || !pkg.OwnsFunc(outNoSite) {
		t.Fatal("0-suspend-site function was unexpectedly cloned")
	}
	if _, ok := layouts["example.com/basic.Pure"]; ok {
		t.Fatal("non-suspending function must not appear in Layouts")
	}

	// Susp MUST be rewritten in out and accompanied by Susp$resume.
	outSusp := out.Func("example.com/basic.Susp")
	if !out.OwnsFunc(outSusp) {
		t.Fatal("suspending function Susp must be cloned into output package")
	}
	if !out.Func("example.com/basic.Susp$resume").Valid() {
		t.Fatal("expected example.com/basic.Susp$resume to be emitted")
	}
	if layouts["example.com/basic.Susp"] == nil {
		t.Fatal("expected FrameLayout recorded for Susp")
	}

	// Also exercise LowerInto directly on a mutable derived workspace.
	work := pkg.Derive()
	recorded := 0
	if err := coro.LowerInto(work, facts, coro.Options{
		Mode: coro.ModeStackless,
		RecordLayout: func(sym string, fl *coro.FrameLayout) {
			if sym == "example.com/basic.Susp" && fl != nil {
				recorded++
			}
		},
	}); err != nil {
		t.Fatalf("coro.LowerInto failed: %v", err)
	}
	if recorded != 1 {
		t.Fatalf("RecordLayout called %d times, want 1", recorded)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify() after LowerInto failed: %v", err)
	}
}

func TestLowerStackfulAndPthreadPassThrough(t *testing.T) {
	for _, mode := range []coro.Mode{coro.ModeStackful, coro.ModePthread} {
		t.Run(mode.String(), func(t *testing.T) {
			pkg := goir.NewPackage("example.com/passthrough", 8, 8)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			sig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
			pkg.NewFunc("example.com/passthrough.Yield", sig)
			symYield := pkg.AddSymbol("example.com/passthrough.Yield")

			fb := pkg.NewFuncBuilder("example.com/passthrough.Work", sig)
			b0 := fb.NewBlock()
			m0 := fb.InitMem()
			res, _ := b0.AddCall(m0, symYield, []goir.TypeID{i64})
			b0.Set(goir.Ret(res[0].ID()))
			pkg.AddFunc(fb)

			facts := makeFacts("example.com/passthrough",
				goir.FuncSummary{Sym: "example.com/passthrough.Yield", LocalSuspend: true},
				goir.FuncSummary{Sym: "example.com/passthrough.Work", DirectCalls: []string{"example.com/passthrough.Yield"}},
			)
			layouts := make(map[string]*coro.FrameLayout)
			out, err := coro.Lower(pkg, facts, coro.Options{Mode: mode, Layouts: layouts})
			if err != nil {
				t.Fatalf("Lower(%s) failed: %v", mode, err)
			}
			if out.OwnsFunc(out.Func("example.com/passthrough.Work")) {
				t.Fatalf("%s mode unexpectedly cloned Work", mode)
			}
			if out.Func("example.com/passthrough.Work$resume").Valid() {
				t.Fatalf("%s mode must not emit $resume", mode)
			}
			if len(layouts) != 0 {
				t.Fatalf("%s mode unexpectedly recorded %d layouts", mode, len(layouts))
			}
		})
	}
}

func TestLowerSingleSuspendConverged2SymbolABI(t *testing.T) {
	// Cross-check all 3 LLGo target data models:
	//   - LP64 (8, 8) -> 24B header
	//   - Wasm32 W32/J32 (8, 4) -> 24B header
	//   - ILP32 (4, 4) -> 16B header
	targets := []struct {
		name         string
		wordSize     int64
		addrSize     int64
		wantHdrBytes int64
	}{
		{"lp64", 8, 8, 24},
		{"wasm32", 8, 4, 24},
		{"ilp32", 4, 4, 16},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("demo", tc.wordSize, tc.addrSize)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			ptrI64 := pkg.AddPointerType(i64)
			pairT := pkg.AddStructType("demo.Pair", []goir.FieldDesc{
				{Name: "a", TypeID: i64},
				{Name: "b", TypeID: i64},
			})
			ptrPair := pkg.AddPointerType(pairT)

			waitSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
			pkg.NewFunc("demo.Wait", waitSig)
			symWait := pkg.AddSymbol("demo.Wait")

			// func Fetch(p1 *int64, pair *Pair, n int64) int64
			//   pairB := &pair.b        // pure FieldAddr derived from live pair -> rematerialized!
			//   c42 := 42               // constant -> rematerialized!
			//   r := Wait(p1)           // suspend site #1 (p1 is DEAD across site #1!)
			//   return r + *pairB + pair.a + n + c42
			fetchSig := pkg.AddFuncType([]goir.TypeID{ptrI64, ptrPair, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
			fb := pkg.NewFuncBuilder("demo.Fetch", fetchSig)
			fb.SetPolicy(goir.PolicyExported)
			b0 := fb.NewBlock()
			m0 := fb.InitMem()
			p1 := fb.Param(0)
			pair := fb.Param(1)
			n := fb.Param(2)

			pairB := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, pair)
			c42 := b0.AddConstInt(i64, 42)
			waitRes, m1 := b0.AddCall(m0, symWait, []goir.TypeID{i64}, p1)
			bVal, m2 := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, pairB.ID())
			pairA := b0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, pair)
			aVal, _ := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, pairA.ID())
			t1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, waitRes[0].ID(), bVal[0].ID())
			t2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t1.ID(), aVal[0].ID())
			t3 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t2.ID(), n)
			t4 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t3.ID(), c42.ID())
			b0.Set(goir.Ret(t4.ID()))
			pkg.AddFunc(fb)

			facts := makeFacts("demo",
				goir.FuncSummary{Sym: "demo.Wait", LocalSuspend: true},
				goir.FuncSummary{Sym: "demo.Fetch", DirectCalls: []string{"demo.Wait"}},
			)

			layouts := make(map[string]*coro.FrameLayout)
			out, err := coro.Lower(pkg, facts, coro.Options{
				Mode:    coro.ModeStackless,
				Layouts: layouts,
			})
			if err != nil {
				t.Fatalf("Lower failed: %v", err)
			}

			fl := layouts["demo.Fetch"]
			if fl == nil {
				t.Fatal("missing FrameLayout for demo.Fetch")
			}

			// 1. FrameLayout matches gc.CoroFrameABIForTarget byte-for-byte.
			wantABI := gc.CoroFrameABIForTarget(tc.wordSize, tc.addrSize)
			if fl.ABI != wantABI || fl.HeaderBytes != tc.wantHdrBytes {
				t.Fatalf("ABI/Header mismatch: got %+v (%d), want %+v (%d)", fl.ABI, fl.HeaderBytes, wantABI, tc.wantHdrBytes)
			}
			// Only pair (*Pair) and n (int64) should be spilled (p1 is dead, pairB & c42 rematerialized!).
			if len(fl.Slots) != 2 {
				t.Fatalf("expected 2 spill slots (pair, n), got %d: %+v", len(fl.Slots), fl.Slots)
			}
			if !fl.Slots[0].HasPointers() || fl.Slots[1].HasPointers() {
				t.Fatalf("pointer-first packing violated: slot0.hasPtr=%v slot1.hasPtr=%v",
					fl.Slots[0].HasPointers(), fl.Slots[1].HasPointers())
			}
			if len(fl.PtrSlots()) != 1 {
				t.Fatalf("PtrSlots() len = %d, want 1", len(fl.PtrSlots()))
			}
			if !fl.HasPtrAtWord(0) || fl.HasPtrAtWord(1) || fl.HasPtrAtWord(2) {
				t.Fatalf("header PtrBitmap bits wrong: %08b", fl.PtrBitmap)
			}
			slot0Word := int(fl.Slots[0].Offset / tc.wordSize)
			slot1Word := int(fl.Slots[1].Offset / tc.wordSize)
			if !fl.HasPtrAtWord(slot0Word) {
				t.Fatalf("expected PtrBitmap bit %d set for pointer slot0", slot0Word)
			}
			if fl.HasPtrAtWord(slot1Word) {
				t.Fatalf("expected PtrBitmap bit %d UNSET for scalar slot1", slot1Word)
			}
			if fl.PtrData != int64(slot0Word+1)*tc.wordSize {
				t.Fatalf("PtrData = %d, want %d", fl.PtrData, int64(slot0Word+1)*tc.wordSize)
			}
			if !fl.UsesCFrame() {
				t.Fatalf("small frame (%dB) should be eligible for cframe", fl.Size)
			}

			// Verify GoIR frame struct matches FrameLayout offsets and size byte-for-byte!
			frameStruct := out.Type(fl.FrameTypeID())
			if frameStruct.Size() != fl.Size || frameStruct.Align() != fl.Align {
				t.Fatalf("GoIR frame struct size/align = (%d,%d), want (%d,%d)",
					frameStruct.Size(), frameStruct.Align(), fl.Size, fl.Align)
			}
			for i, sl := range fl.Slots {
				if got := frameStruct.Field(4 + i).Offset; got != sl.Offset {
					t.Fatalf("frame struct field %d offset = %d, want FrameLayout offset %d", 4+i, got, sl.Offset)
				}
			}

			// 2. Public initial entry demo.Fetch keeps exact Go signature, zero entry switch.
			fInit := out.Func("demo.Fetch")
			if !fInit.Sig().Identical(pkg.Func("demo.Fetch").Sig()) {
				t.Fatalf("demo.Fetch signature mutated: got %s, want %s", fInit.Sig(), pkg.Func("demo.Fetch").Sig())
			}
			if !fInit.IsExported() {
				t.Fatal("demo.Fetch lost PolicyExported")
			}
			if fInit.Block(0).Kind() == goir.BlockSwitch {
				t.Fatal("demo.Fetch must NOT have an entry dispatch switch")
			}
			if countOp(fInit, goir.OpCoroAllocFrame) != 1 || countOp(fInit, goir.OpCoroSuspend) != 1 {
				t.Fatalf("expected 1 OpCoroAllocFrame & 1 OpCoroSuspend in demo.Fetch, got %d / %d",
					countOp(fInit, goir.OpCoroAllocFrame), countOp(fInit, goir.OpCoroSuspend))
			}

			// Verify cold suspend block ordering:
			//   OpCoroAllocFrame -> Store(frame.Child) -> spills -> Store(tls.suspFrame) -> OpCoroSuspend -> Ret(Undef)
			coldBlk, ok := findBlockWithOp(fInit, goir.OpCoroAllocFrame)
			if !ok {
				t.Fatal("missing cold suspend block in demo.Fetch")
			}
			if coldBlk.BlockID() == 0 {
				t.Fatal("OpCoroAllocFrame must live in cold suspend block, NOT entry block b0")
			}
			if coldBlk.Kind() != goir.BlockRet {
				t.Fatalf("cold suspend block kind = %s, want Ret", coldBlk.Kind())
			}
			if fInit.Value(coldBlk.Control(0)).Op() != goir.OpUndef {
				t.Fatalf("cold suspend block return control = %s, want OpUndef", fInit.Value(coldBlk.Control(0)).Op())
			}
			allocIdx, childStoreIdx, pubStoreIdx, suspIdx := -1, -1, -1, -1
			for i := range coldBlk.NumValues() {
				v := fInit.Value(coldBlk.ValueID(i))
				switch v.Op() {
				case goir.OpCoroAllocFrame:
					allocIdx = i
				case goir.OpStore:
					dst := fInit.Value(v.ArgID(0))
					if dst.Op() == goir.OpFieldAddr && dst.AuxInt() == 0 && childStoreIdx < 0 {
						childStoreIdx = i
					}
					if dst.Op() == goir.OpFieldAddr && dst.AuxInt() == 1 && dst.Arg(0).Type().Elem().Name() == "runtime.tlsState" {
						pubStoreIdx = i
					}
				case goir.OpCoroSuspend:
					suspIdx = i
				}
			}
			if !(allocIdx >= 0 && childStoreIdx > allocIdx && pubStoreIdx > childStoreIdx && suspIdx > pubStoreIdx) {
				t.Fatalf("cold suspend ordering violated: alloc=%d childStore=%d publishTLS=%d coroSuspend=%d\n%s",
					allocIdx, childStoreIdx, pubStoreIdx, suspIdx, fInit.String())
			}

			// 3. Package-private demo.Fetch$resume(tls, frame, retOut) -> int32.
			fRes := out.Func("demo.Fetch$resume")
			if !fRes.Valid() {
				t.Fatal("missing demo.Fetch$resume")
			}
			if fRes.IsExported() {
				t.Fatal("demo.Fetch$resume must be package-private (PolicyExported cleared)")
			}
			rSig := fRes.Sig()
			if rSig.NumParams() != 3 || rSig.NumResults() != 1 ||
				rSig.Param(0).Kind() != goir.TypeUnsafePtr ||
				rSig.Param(1).Kind() != goir.TypeUnsafePtr ||
				rSig.Param(2).Kind() != goir.TypeUnsafePtr ||
				rSig.Result(0).Kind() != goir.TypeInt32 {
				t.Fatalf("unexpected $resume signature: %s", rSig)
			}
			if fRes.Block(0).Kind() != goir.BlockSwitch {
				t.Fatalf("$resume b0 kind = %s, want BlockSwitch", fRes.Block(0).Kind())
			}
			if countOp(fRes, goir.OpCallIndirect) != 1 {
				t.Fatalf("expected 1 OpCallIndirect driving child.ResumeFn, got %d", countOp(fRes, goir.OpCallIndirect))
			}

			// Verify Holder-Unlinks-Before-Free ordering in bChildDone:
			//   Store(frame.Child, nil) STRICTLY precedes Call(runtime.coroFreeFrame, child)
			//   in the SSA memory chain!
			verifyUnlinkBeforeFree(t, fRes)

			// Verify conditional retOut != nil store before returning 0 (CoroDone).
			verifyConditionalRetOutStore(t, fRes)

			// Verify $resume NEVER calls coroFreeFrame on its own frame param!
			if countCallsTo(fRes, coro.SymRuntimeCoroFreeFrame) != 1 {
				t.Fatalf("expected exactly 1 coroFreeFrame call (for child only, never self), got %d",
					countCallsTo(fRes, coro.SymRuntimeCoroFreeFrame))
			}
		})
	}
}

func verifyUnlinkBeforeFree(t *testing.T, fRes goir.Func) {
	t.Helper()
	foundFree := false
	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		unlinkMem := ssa.NoValue
		for i := range b.NumValues() {
			v := fRes.Value(b.ValueID(i))
			if v.Op() == goir.OpStore {
				dst := fRes.Value(v.ArgID(0))
				val := fRes.Value(v.ArgID(1))
				if dst.Op() == goir.OpFieldAddr && dst.AuxInt() == 0 && val.Op() == goir.OpConstNil {
					unlinkMem = v.ID()
				}
			}
			if v.Op() == goir.OpCall && v.SymName() == coro.SymRuntimeCoroFreeFrame {
				foundFree = true
				if unlinkMem == ssa.NoValue {
					t.Fatalf("coroFreeFrame in %s not preceded by frame.Child = nil unlink:\n%s", b, fRes.String())
				}
				if v.MemoryArg() != unlinkMem {
					t.Fatalf("coroFreeFrame in %s mem arg = %s, want direct unlink mem %s:\n%s",
						b, v.MemoryArg(), unlinkMem, fRes.String())
				}
			}
		}
	}
	if !foundFree {
		t.Fatalf("expected runtime.coroFreeFrame call in %s", fRes.Sym())
	}
}

func verifyConditionalRetOutStore(t *testing.T, fRes goir.Func) {
	t.Helper()
	// Find BlockIf testing Param(2) (retOut) != nil.
	pRetOut := ssa.NoValue
	b0 := fRes.Block(0)
	for i := range b0.NumValues() {
		v := fRes.Value(b0.ValueID(i))
		if v.Op() == goir.OpParam && v.AuxInt() == 2 {
			pRetOut = v.ID()
			break
		}
	}
	if pRetOut == ssa.NoValue {
		t.Fatalf("%s missing Param(2) retOut", fRes.Sym())
	}
	foundGuard := false
	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		if b.Kind() != goir.BlockIf {
			continue
		}
		cond := fRes.Value(b.Control(0))
		if cond.Op() != goir.OpCmpNE || cond.NumArgs() != 2 {
			continue
		}
		if (cond.ArgID(0) == pRetOut && cond.Arg(1).Op() == goir.OpConstNil) ||
			(cond.ArgID(1) == pRetOut && cond.Arg(0).Op() == goir.OpConstNil) {
			yesBlk := fRes.Block(b.Succ(0))
			noBlk := fRes.Block(b.Succ(1))
			if !blockHasOp(fRes, yesBlk, goir.OpStore) {
				t.Fatalf("retOut != nil yes-branch %s missing OpStore", yesBlk)
			}
			if noBlk.Kind() != goir.BlockRet {
				t.Fatalf("retOut == nil no-branch %s kind = %s, want BlockRet(0)", noBlk, noBlk.Kind())
			}
			if blockHasOp(fRes, noBlk, goir.OpPhi) {
				t.Fatalf("retOut == nil done block %s must not contain a dead memory OpPhi:\n%s", noBlk, fRes.String())
			}
			retVal := fRes.Value(noBlk.Control(0))
			if retVal.Op() != goir.OpConstInt || retVal.AuxInt() != int64(coro.CoroDone) {
				t.Fatalf("retOut == nil return value = %s, want ConstInt(0)", retVal.LongString())
			}
			foundGuard = true
		}
	}
	if !foundGuard {
		t.Fatalf("expected conditional retOut != nil store guard in %s:\n%s", fRes.Sym(), fRes.String())
	}
}

func TestLowerZeroEntryTLSLoadOnFastPath(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	slowSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.Slow", slowSig)
	symSlow := pkg.AddSymbol("demo.Slow")

	sig := pkg.AddFuncType([]goir.TypeID{boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.FastOrSlow", sig)
	b0 := fb.NewBlock()
	bFast := fb.NewBlock()
	bSlow := fb.NewBlock()
	m0 := fb.InitMem()
	fast := fb.Param(0)
	x := fb.Param(1)
	b0.Set(goir.If(fast, bFast.BlockID(), bSlow.BlockID()))

	bFast.Set(goir.Ret(x))

	res, _ := bSlow.AddCall(m0, symSlow, []goir.TypeID{i64})
	sum := bSlow.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, x, res[0].ID())
	bSlow.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.Slow", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.FastOrSlow", DirectCalls: []string{"demo.Slow"}},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	fInit := out.Func("demo.FastOrSlow")
	bEntry := fInit.Block(0)
	for i := range bEntry.NumValues() {
		v := fInit.Value(bEntry.ValueID(i))
		if v.Op() == goir.OpCall && v.SymName() == coro.SymRuntimeTLSPtr {
			t.Fatalf("entry block b0 must NOT emit runtime.tlsPtr when fast path never reaches a suspend site:\n%s", fInit.String())
		}
	}
	if countCallsTo(fInit, coro.SymRuntimeTLSPtr) != 1 {
		t.Fatalf("expected 1 lazy runtime.tlsPtr call on slow path, got %d", countCallsTo(fInit, coro.SymRuntimeTLSPtr))
	}
}

func TestLowerMultiSuspendColoringDeadPtrZeroAndLinearFallback(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrI64 := pkg.AddPointerType(i64)
	ptrStr := pkg.AddPointerType(strT)

	makePtrStrSig := pkg.AddFuncType(nil, []goir.TypeID{ptrStr}, directive.CallConvGo, false)
	suspI64Sig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.MakePtrStr", makePtrStrSig)
	pkg.NewFunc("demo.GetI64", suspI64Sig)
	symMakePtrStr := pkg.AddSymbol("demo.MakePtrStr")
	symGetI64 := pkg.AddSymbol("demo.GetI64")

	// func Multi(p1 *int64, p2 *int64) int64
	//   r1 := GetI64()        // site 1: p1, p2 live (2 ptr slots)
	//   x := *p1              // last use of p1! p1's SSA live range ends here.
	//   q := MakePtrStr()     // non-suspending; defines q (*string) strictly AFTER p1 dies!
	//   y := GetI64()         // site 2: p2, q, r1, x live -> q reuses p1's ptr slot (via unsafe.Pointer)!
	//   z := *p2 + len(*q) + r1 + x + y
	//   w := GetI64()         // site 3: ONLY scalar z live -> ALL ptr slots are DeadPtrSlot!
	//   return z + w
	sig := pkg.AddFuncType([]goir.TypeID{ptrI64, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.Multi", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	p1 := fb.Param(0)
	p2 := fb.Param(1)

	r1Res, m1 := b0.AddCall(m0, symGetI64, []goir.TypeID{i64})
	xRes, m2 := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, p1)
	qRes, m3 := b0.AddCall(m2.ID(), symMakePtrStr, []goir.TypeID{ptrStr})
	yRes, m4 := b0.AddCall(m3.ID(), symGetI64, []goir.TypeID{i64})
	p2Val, m5 := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, p2)
	sVal, m6 := b0.AddMemOp(goir.OpLoad, m5.ID(), 0, 0, 0, []goir.TypeID{strT}, qRes[0].ID())
	sLen := b0.AddOp(goir.OpStringLen, i64, ssa.NoValue, 0, 0, 0, sVal[0].ID())
	t0 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, p2Val[0].ID(), sLen.ID())
	t1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t0.ID(), r1Res[0].ID())
	t2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t1.ID(), xRes[0].ID())
	z := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t2.ID(), yRes[0].ID())
	wRes, _ := b0.AddCall(m6.ID(), symGetI64, []goir.TypeID{i64})
	outVal := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, z.ID(), wRes[0].ID())
	b0.Set(goir.Ret(outVal.ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.MakePtrStr"}, // non-suspending!
		goir.FuncSummary{Sym: "demo.GetI64", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.Multi", DirectCalls: []string{"demo.MakePtrStr", "demo.GetI64"}},
	)

	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{
		Mode:    coro.ModeStackless,
		Layouts: layouts,
	})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	fl := layouts["demo.Multi"]
	if fl == nil || len(fl.Sites) != 3 {
		t.Fatalf("expected 3 suspend sites, got %+v", fl)
	}
	if fl.UsedLinearSlotFallback() {
		t.Fatal("expected interference-graph coloring, not linear fallback")
	}

	// Interference coloring MUST merge non-overlapping p1 (*int64) and q (*string)
	// into the SAME single-word pointer slot -> only 2 pointer slots total (not 3)!
	if got := len(fl.PtrSlots()); got != 2 {
		t.Fatalf("expected 2 colored pointer slots (p1+q merged, p2 separate), got %d: %+v", got, fl.PtrSlots())
	}

	// Site 3 has ONLY scalar z live -> BOTH pointer slots [0, 1] must be in DeadPtrSlot!
	if !slices.Equal(fl.Sites[2].DeadPtrSlot, []int32{0, 1}) {
		t.Fatalf("site 3 DeadPtrSlot = %v, want [0 1]", fl.Sites[2].DeadPtrSlot)
	}

	// Verify in demo.Multi$resume: re-suspension at site 2/3 stores frame.Child = newChild
	// STRICTLY BEFORE clearing tls.suspFrame = nil!
	fRes := out.Func("demo.Multi$resume")
	if countOp(fRes, goir.OpCoroSuspend) != 2 {
		t.Fatalf("expected 2 re-suspend sites inside Multi$resume (site 2 and site 3), got %d",
			countOp(fRes, goir.OpCoroSuspend))
	}
	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		if !blockHasOp(fRes, b, goir.OpCoroSuspend) {
			continue
		}
		childIdx, clearTLSIdx, nilSlotZeroes := -1, -1, 0
		for i := range b.NumValues() {
			v := fRes.Value(b.ValueID(i))
			if v.Op() == goir.OpStore {
				dst := fRes.Value(v.ArgID(0))
				val := fRes.Value(v.ArgID(1))
				if dst.Op() == goir.OpFieldAddr {
					switch {
					case dst.AuxInt() == 0 && dst.Arg(0).Type().Elem().Name() == "demo.Multi$frame":
						childIdx = i
					case dst.AuxInt() == 1 && dst.Arg(0).Type().Elem().Name() == "runtime.tlsState" && val.Op() == goir.OpConstNil:
						clearTLSIdx = i
					case dst.AuxInt() >= 4 && val.Op() == goir.OpConstNil:
						nilSlotZeroes++
					}
				}
			}
		}
		if !(childIdx >= 0 && clearTLSIdx > childIdx) {
			t.Fatalf("resume re-suspend block %s must store frame.Child BEFORE clearing tls.suspFrame=nil (child=%d clear=%d):\n%s",
				b, childIdx, clearTLSIdx, fRes.String())
		}
		// Site 3's resuspend block zeroes both dead pointer slots!
		for i := range b.NumValues() {
			v := fRes.Value(b.ValueID(i))
			if v.Op() == goir.OpCoroSuspend && v.AuxInt() == 3 && nilSlotZeroes != 2 {
				t.Fatalf("site 3 re-suspend block zeroed %d dead ptr slots, want 2:\n%s", nilSlotZeroes, fRes.String())
			}
		}
	}

	// Verify bounded-memory linear fallback when MaxInterferenceValues is exceeded.
	linLayouts := make(map[string]*coro.FrameLayout)
	_, err = coro.Lower(pkg, facts, coro.Options{
		Mode:                  coro.ModeStackless,
		MaxInterferenceValues: 1,
		Layouts:               linLayouts,
	})
	if err != nil {
		t.Fatalf("Lower (linear fallback) failed: %v", err)
	}
	lfl := linLayouts["demo.Multi"]
	if !lfl.UsedLinearSlotFallback() {
		t.Fatal("expected linear slot fallback when MaxInterferenceValues=1")
	}
	if len(lfl.PtrSlots()) != 3 {
		t.Fatalf("linear fallback should assign 3 distinct pointer slots (p1, p2, q), got %d", len(lfl.PtrSlots()))
	}
}

func TestLowerLoopSuspendAndHotColdResumePolicy(t *testing.T) {
	// Case A: Loop-suspending function:
	//   for i := 0; i < n; i++ { v := <-ch; sum += v }
	//   -> HasLoopSuspend() == true -> HOT (NEVER Cold/MinSize even under -Oz!)
	t.Run("LoopSuspend_AlwaysHot", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.LoopRecv", sig)
		b0 := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bHdr.BlockID()))

		// Populate header with initial forward edge from b0; back-edge wired via WithEdgePhis!
		mPhi := bHdr.AddPhi(pkg.MemType(), m0)
		iPhi := bHdr.AddPhi(i64, c0.ID())
		sumPhi := bHdr.AddPhi(i64, c0.ID())
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		recvRes, mAfter := bBody.AddMemOp(goir.OpChanRecv, mPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		sumNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sumPhi.ID(), recvRes[0].ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: mPhi.ID(), Value: mAfter.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: sumPhi.ID(), Value: sumNext.ID()},
		))

		bExit.Set(goir.Ret(sumPhi.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.LoopRecv", LocalSuspend: true})

		for _, optSize := range []bool{false, true} {
			layouts := make(map[string]*coro.FrameLayout)
			out, err := coro.Lower(pkg, facts, coro.Options{
				Mode:         coro.ModeStackless,
				OptimizeSize: optSize,
				Layouts:      layouts,
			})
			if err != nil {
				t.Fatalf("Lower(optSize=%v) failed: %v", optSize, err)
			}
			fl := layouts["demo.LoopRecv"]
			if !fl.HasLoopSuspend() {
				t.Fatal("expected HasLoopSuspend() == true")
			}
			if fl.ResumeCold() || fl.ResumeMinSize() || fl.ResumeOpt() != coro.ResumeOptHot {
				t.Fatalf("loop-suspending $resume must be HOT even when optSize=%v, got %s", optSize, fl.ResumeOpt())
			}
			if out.Func("demo.LoopRecv$resume").IsNoInline() {
				t.Fatal("hot loop-suspending $resume should not be tagged NoInline")
			}
			// Both pkg.F and pkg.F$resume MUST retain a reducible natural loop!
			if got := len(out.Func("demo.LoopRecv").Loops()); got != 1 {
				t.Fatalf("initial LoopRecv loop count = %d, want 1 (100%% reducible)", got)
			}
			if got := len(out.Func("demo.LoopRecv$resume").Loops()); got != 1 {
				t.Fatalf("LoopRecv$resume loop count = %d, want 1 (steady-state loop)", got)
			}
		}
	})

	// Case B: Small straight-line single-suspend -> Cold + MinSize!
	t.Run("SmallStraightLine_ColdMinSize", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.SmallCont", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		ch := fb.Param(0)
		x := fb.Param(1)
		recvRes, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, recvRes[0].ID(), x)
		b0.Set(goir.Ret(sum.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.SmallCont", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		fl := layouts["demo.SmallCont"]
		if fl.HasLoopSuspend() || fl.PostSuspendHasLoop() {
			t.Fatal("expected no loops for SmallCont")
		}
		if !fl.ResumeCold() || !fl.ResumeMinSize() || fl.ResumeOpt() != coro.ResumeOptColdMinSize {
			t.Fatalf("small straight-line $resume should be Cold+MinSize, got %s", fl.ResumeOpt())
		}
		if !out.Func("demo.SmallCont$resume").IsNoInline() {
			t.Fatal("cold $resume should carry PolicyNoInline")
		}
	})

	// Case C: Acyclic single entry suspend + post-suspend loop -> HOT under -O2, Cold under -Oz!
	t.Run("AcyclicSuspendWithPostLoop_HotUnderO2_ColdUnderOz", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.EntrySuspThenLoop", sig)
		b0 := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		// Single suspend BEFORE loop!
		vRes, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		b0.Set(goir.Plain(bHdr.BlockID()))

		iPhi := bHdr.AddPhi(i64, c0.ID())
		accPhi := bHdr.AddPhi(i64, vRes[0].ID())
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		accNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), iPhi.ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: accPhi.ID(), Value: accNext.ID()},
		))

		bExit.Set(goir.Ret(accPhi.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.EntrySuspThenLoop", LocalSuspend: true})

		// Under -O2: MUST be HOT (Proposal 03, section 3.1)!
		layoutsO2 := make(map[string]*coro.FrameLayout)
		outO2, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layoutsO2})
		if err != nil {
			t.Fatalf("Lower(-O2) failed: %v", err)
		}
		flO2 := layoutsO2["demo.EntrySuspThenLoop"]
		if flO2.HasLoopSuspend() {
			t.Fatal("suspend is before loop; HasLoopSuspend() must be false")
		}
		if !flO2.PostSuspendHasLoop() {
			t.Fatal("expected PostSuspendHasLoop() == true")
		}
		if flO2.ResumeCold() || flO2.ResumeMinSize() {
			t.Fatalf("acyclic suspend + post-suspend loop must be HOT under -O2, got %s", flO2.ResumeOpt())
		}
		if len(outO2.Func("demo.EntrySuspThenLoop$resume").Loops()) != 1 {
			t.Fatal("expected post-suspend natural loop preserved inside $resume")
		}

		// Under -Oz: acyclic function allowed to be Cold + MinSize.
		layoutsOz := make(map[string]*coro.FrameLayout)
		_, err = coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, OptimizeSize: true, Layouts: layoutsOz})
		if err != nil {
			t.Fatalf("Lower(-Oz) failed: %v", err)
		}
		if !layoutsOz["demo.EntrySuspThenLoop"].ResumeCold() {
			t.Fatal("expected Cold+MinSize under explicit -Oz for acyclic suspend")
		}
	})

	// Case D: Acyclic single suspend + heavy straight-line post-suspend body (> SmallBodyThreshold) -> HOT!
	t.Run("HeavyStraightLine_HotUnderO2", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.HeavyPost", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		ch := fb.Param(0)
		x := fb.Param(1)
		recvRes, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		cur := recvRes[0].ID()
		for range 20 {
			cur = b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, cur, x).ID()
		}
		b0.Set(goir.Ret(cur))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.HeavyPost", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		_, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		fl := layouts["demo.HeavyPost"]
		if fl.PostSuspendInsts() <= coro.DefaultSmallBodyThreshold {
			t.Fatalf("PostSuspendInsts() = %d, want > %d", fl.PostSuspendInsts(), coro.DefaultSmallBodyThreshold)
		}
		if fl.ResumeCold() || fl.ResumeMinSize() {
			t.Fatalf("heavy straight-line post-suspend body must be HOT under -O2, got %s", fl.ResumeOpt())
		}
	})
}

func TestLowerCrossSuspendAllocPromotion(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	// Recursive self-referential struct: type SelfNode struct { self *SelfNode; v int64 }
	selfNodeT := pkg.DeclareNamedType("demo.SelfNode")
	ptrSelfNode := pkg.AddPointerType(selfNodeT)
	pkg.CompleteStructType(selfNodeT, []goir.FieldDesc{
		{Name: "self", TypeID: ptrSelfNode},
		{Name: "v", TypeID: i64},
	})
	ptrPtrSelfNode := pkg.AddPointerType(ptrSelfNode)

	sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. Live cross-suspend OpAlloc + strictly post-suspend OpAlloc:
	//    preLoc survives across recv -> MUST promote to OpHeapAlloc!
	//    postLoc allocated AFTER recv -> MUST stay OpAlloc on native stack!
	fb1 := pkg.NewFuncBuilder("demo.PreAndPostAlloc", sig)
	b0 := fb1.NewBlock()
	m0 := fb1.InitMem()
	ch := fb1.Param(0)
	x := fb1.Param(1)
	preAlloc, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, preAlloc[0].ID(), x)
	recvRes, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	postAlloc, m4 := b0.AddMemOp(goir.OpAlloc, m3.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	_, m5 := b0.AddMemOp(goir.OpStore, m4.ID(), 0, 0, 0, nil, postAlloc[0].ID(), recvRes[0].ID())
	vPre, m6 := b0.AddMemOp(goir.OpLoad, m5.ID(), 0, 0, 0, []goir.TypeID{i64}, preAlloc[0].ID())
	vPost, _ := b0.AddMemOp(goir.OpLoad, m6.ID(), 0, 0, 0, []goir.TypeID{i64}, postAlloc[0].ID())
	sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, vPre[0].ID(), vPost[0].ID())
	b0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb1)

	// 2. Self-referential struct OpAlloc: s.self = &s before suspend -> MUST promote to OpHeapAlloc!
	fb2 := pkg.NewFuncBuilder("demo.SelfRefAlloc", sig)
	sb0 := fb2.NewBlock()
	sm0 := fb2.InitMem()
	sch := fb2.Param(0)
	sx := fb2.Param(1)
	nodeAlloc, sm1 := sb0.AddMemOp(goir.OpAlloc, sm0, 0, 0, selfNodeT, []goir.TypeID{ptrSelfNode})
	selfField := sb0.AddOp(goir.OpFieldAddr, ptrPtrSelfNode, ssa.NoValue, 0, 0, 0, nodeAlloc[0].ID())
	_, sm2 := sb0.AddMemOp(goir.OpStore, sm1.ID(), 0, 0, 0, nil, selfField.ID(), nodeAlloc[0].ID())
	vField := sb0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, nodeAlloc[0].ID())
	_, sm3 := sb0.AddMemOp(goir.OpStore, sm2.ID(), 0, 0, 0, nil, vField.ID(), sx)
	_, sm4 := sb0.AddMemOp(goir.OpChanRecv, sm3.ID(), 0, 0, 0, []goir.TypeID{i64}, sch)
	selfPtr, sm5 := sb0.AddMemOp(goir.OpLoad, sm4.ID(), 0, 0, 0, []goir.TypeID{ptrSelfNode}, selfField.ID())
	vPtrAfter := sb0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, selfPtr[0].ID())
	loadedV, _ := sb0.AddMemOp(goir.OpLoad, sm5.ID(), 0, 0, 0, []goir.TypeID{i64}, vPtrAfter.ID())
	sb0.Set(goir.Ret(loadedV[0].ID()))
	pkg.AddFunc(fb2)

	// 3. Loop-crossing OpAlloc inside a loop containing a suspend site -> promoted!
	fb3 := pkg.NewFuncBuilder("demo.LoopAlloc", sig)
	lb0 := fb3.NewBlock()
	lbHdr := fb3.NewBlock()
	lbBody := fb3.NewBlock()
	lbExit := fb3.NewBlock()
	lm0 := fb3.InitMem()
	lch := fb3.Param(0)
	ln := fb3.Param(1)
	lc0 := lb0.AddConstInt(i64, 0)
	lc1 := lb0.AddConstInt(i64, 1)
	lb0.Set(goir.Plain(lbHdr.BlockID()))

	lmPhi := lbHdr.AddPhi(pkg.MemType(), lm0)
	liPhi := lbHdr.AddPhi(i64, lc0.ID())
	lcond := lbHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, liPhi.ID(), ln)
	lbHdr.Set(goir.If(lcond.ID(), lbBody.BlockID(), lbExit.BlockID()))

	lLoc, lm1 := lbBody.AddMemOp(goir.OpAlloc, lmPhi.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	_, lm2 := lbBody.AddMemOp(goir.OpStore, lm1.ID(), 0, 0, 0, nil, lLoc[0].ID(), liPhi.ID())
	_, lm3 := lbBody.AddMemOp(goir.OpChanRecv, lm2.ID(), 0, 0, 0, []goir.TypeID{i64}, lch)
	lVal, lm4 := lbBody.AddMemOp(goir.OpLoad, lm3.ID(), 0, 0, 0, []goir.TypeID{i64}, lLoc[0].ID())
	liNext := lbBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, lVal[0].ID(), lc1.ID())
	lbBody.Set(goir.Plain(lbHdr.BlockID(),
		goir.PhiIncoming{Phi: lmPhi.ID(), Value: lm4.ID()},
		goir.PhiIncoming{Phi: liPhi.ID(), Value: liNext.ID()},
	))
	lbExit.Set(goir.Ret(liPhi.ID()))
	pkg.AddFunc(fb3)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.PreAndPostAlloc", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.SelfRefAlloc", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.LoopAlloc", LocalSuspend: true},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	// PreAndPostAlloc: exactly 1 OpAlloc promoted to OpHeapAlloc (preLoc), 1 stays OpAlloc (postLoc)!
	if got := len(layouts["demo.PreAndPostAlloc"].PromotedAllocs()); got != 1 {
		t.Fatalf("PreAndPostAlloc promoted %d allocs, want 1", got)
	}
	f1 := out.Func("demo.PreAndPostAlloc")
	if countOp(f1, goir.OpHeapAlloc) != 1 || countOp(f1, goir.OpAlloc) != 1 {
		t.Fatalf("PreAndPostAlloc: OpHeapAlloc=%d OpAlloc=%d, want 1/1\n%s",
			countOp(f1, goir.OpHeapAlloc), countOp(f1, goir.OpAlloc), f1.String())
	}
	// Promoted preLoc pointer MUST sit in a GC pointer slot of the coroutine frame!
	if len(layouts["demo.PreAndPostAlloc"].PtrSlots()) != 1 {
		t.Fatalf("expected 1 GC ptr slot for promoted preLoc, got %d", len(layouts["demo.PreAndPostAlloc"].PtrSlots()))
	}

	// SelfRefAlloc: promoted to OpHeapAlloc!
	if got := len(layouts["demo.SelfRefAlloc"].PromotedAllocs()); got != 1 {
		t.Fatalf("SelfRefAlloc promoted %d allocs, want 1", got)
	}
	if countOp(out.Func("demo.SelfRefAlloc"), goir.OpHeapAlloc) != 1 {
		t.Fatal("SelfRefAlloc must promote self-referential struct to OpHeapAlloc")
	}

	// LoopAlloc: promoted to OpHeapAlloc in BOTH pkg.F and pkg.F$resume!
	if got := len(layouts["demo.LoopAlloc"].PromotedAllocs()); got != 1 {
		t.Fatalf("LoopAlloc promoted %d allocs, want 1", got)
	}
	if countOp(out.Func("demo.LoopAlloc"), goir.OpHeapAlloc) != 1 ||
		countOp(out.Func("demo.LoopAlloc$resume"), goir.OpHeapAlloc) != 1 {
		t.Fatal("LoopAlloc must promote loop-crossing OpAlloc to OpHeapAlloc in both initial and $resume")
	}
}

func TestLowerDiscardedResultVoidAndMultiReturn(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	retI64Sig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.GetVal", retI64Sig)
	symGetVal := pkg.AddSymbol("demo.GetVal")

	// 1. Void function discarding child's int64 return value -> passes nil retOut to child resume!
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	fbVoid := pkg.NewFuncBuilder("demo.DiscardAndVoid", voidSig)
	vb0 := fbVoid.NewBlock()
	vm0 := fbVoid.InitMem()
	_, _ = vb0.AddCall(vm0, symGetVal, []goir.TypeID{i64}) // return value completely unused!
	vb0.Set(goir.Ret())
	pkg.AddFunc(fbVoid)

	// 2. Multi-return function (int64, bool) receiving (int64, bool) from OpChanRecv.
	multiSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64, boolT}, directive.CallConvGo, false)
	fbMulti := pkg.NewFuncBuilder("demo.RecvOk", multiSig)
	mb0 := fbMulti.NewBlock()
	mm0 := fbMulti.InitMem()
	ch := fbMulti.Param(0)
	res, _ := mb0.AddMemOp(goir.OpChanRecv, mm0, 0, 0, 0, []goir.TypeID{i64, boolT}, ch)
	mb0.Set(goir.Ret(res[0].ID(), res[1].ID()))
	pkg.AddFunc(fbMulti)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.GetVal", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.DiscardAndVoid", DirectCalls: []string{"demo.GetVal"}},
		goir.FuncSummary{Sym: "demo.RecvOk", LocalSuspend: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	// DiscardAndVoid$resume must pass ConstNil as arg[3] (retOut) of OpCallIndirect
	// and allocate 0 retSlot OpAllocs!
	fVoidRes := out.Func("demo.DiscardAndVoid$resume")
	if countOp(fVoidRes, goir.OpAlloc) != 0 {
		t.Fatalf("DiscardAndVoid$resume should allocate 0 retSlots when result discarded, got %d:\n%s",
			countOp(fVoidRes, goir.OpAlloc), fVoidRes.String())
	}
	foundNilRetOut := false
	for bi := range fVoidRes.NumBlocks() {
		b := fVoidRes.Block(ssa.BlockID(bi))
		for i := range b.NumValues() {
			v := fVoidRes.Value(b.ValueID(i))
			if v.Op() == goir.OpCallIndirect && v.NumArgs() == 4 && v.Arg(3).Op() == goir.OpConstNil {
				foundNilRetOut = true
			}
		}
	}
	if !foundNilRetOut {
		t.Fatalf("DiscardAndVoid$resume must pass nil retSlotArg to child.ResumeFn:\n%s", fVoidRes.String())
	}

	// RecvOk$resume must guard retOut != nil and store BOTH fields on the non-nil branch!
	fMultiRes := out.Func("demo.RecvOk$resume")
	verifyConditionalRetOutStore(t, fMultiRes)
	verifyUnlinkBeforeFree(t, fMultiRes)
}

func TestLowerSuspendingVsNonSuspendingDefer(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	deferSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.SuspDefer", deferSig)
	pkg.NewFunc("demo.PureDefer", deferSig)
	symSuspDefer := pkg.AddSymbol("demo.SuspDefer")
	symPureDefer := pkg.AddSymbol("demo.PureDefer")

	fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. Suspending defer: OpDeferRun MUST become a suspend site and &found promoted to heap!
	fbSusp := pkg.NewFuncBuilder("demo.WithSuspDefer", fnSig)
	b0 := fbSusp.NewBlock()
	m0 := fbSusp.InitMem()
	x := fbSusp.Param(0)
	found, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, found[0].ID(), x)
	dp, m3 := b0.AddMemOp(goir.OpDeferPush, m2.ID(), 0, symSuspDefer, 0, []goir.TypeID{uptr}, found[0].ID())
	_, m4 := b0.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil, dp[0].ID())
	retVal, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, found[0].ID())
	b0.Set(goir.Ret(retVal[0].ID()))
	pkg.AddFunc(fbSusp)

	// 2. Non-suspending defer: 0 suspend sites -> untouched, zero-clone!
	fbPure := pkg.NewFuncBuilder("demo.WithPureDefer", fnSig)
	pb0 := fbPure.NewBlock()
	pm0 := fbPure.InitMem()
	px := fbPure.Param(0)
	pFound, pm1 := pb0.AddMemOp(goir.OpAlloc, pm0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, pm2 := pb0.AddMemOp(goir.OpStore, pm1.ID(), 0, 0, 0, nil, pFound[0].ID(), px)
	pdp, pm3 := pb0.AddMemOp(goir.OpDeferPush, pm2.ID(), 0, symPureDefer, 0, []goir.TypeID{uptr}, pFound[0].ID())
	_, pm4 := pb0.AddMemOp(goir.OpDeferRun, pm3.ID(), 0, 0, 0, nil, pdp[0].ID())
	pRetVal, _ := pb0.AddMemOp(goir.OpLoad, pm4.ID(), 0, 0, 0, []goir.TypeID{i64}, pFound[0].ID())
	pb0.Set(goir.Ret(pRetVal[0].ID()))
	pkg.AddFunc(fbPure)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.SuspDefer", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.PureDefer"},
		goir.FuncSummary{Sym: "demo.WithSuspDefer", DirectCalls: []string{"demo.SuspDefer"}},
		goir.FuncSummary{Sym: "demo.WithPureDefer", DirectCalls: []string{"demo.PureDefer"}},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	if !out.Func("demo.WithSuspDefer$resume").Valid() {
		t.Fatal("expected demo.WithSuspDefer$resume for suspending defer")
	}
	if len(layouts["demo.WithSuspDefer"].PromotedAllocs()) != 1 {
		t.Fatalf("expected named return alloc promoted across suspending defer, got %d",
			len(layouts["demo.WithSuspDefer"].PromotedAllocs()))
	}
	if out.Func("demo.WithPureDefer$resume").Valid() || out.OwnsFunc(out.Func("demo.WithPureDefer")) {
		t.Fatal("non-suspending defer must not split or clone WithPureDefer")
	}
}

func TestLowerCompositePtrBitmapAndCFrameLimit(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	strT := pkg.AddBasicType(goir.TypeString)
	sliceI64 := pkg.AddSliceType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	// Mixed struct: { p *int64 @0; n int64 @8; q *int64 @16 } -> ptrs at words 0 and 2, NOT word 1!
	mixedT := pkg.AddStructType("demo.Mixed", []goir.FieldDesc{
		{Name: "p", TypeID: ptrI64},
		{Name: "n", TypeID: i64},
		{Name: "q", TypeID: ptrI64},
	})

	// 1. Composite pointer bitmap test.
	sig1 := pkg.AddFuncType([]goir.TypeID{uptr, strT, sliceI64, mixedT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb1 := pkg.NewFuncBuilder("demo.CompositeBitmap", sig1)
	b0 := fb1.NewBlock()
	m0 := fb1.InitMem()
	ch := fb1.Param(0)
	s := fb1.Param(1)
	sl := fb1.Param(2)
	mx := fb1.Param(3)

	r, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
	sLen := b0.AddOp(goir.OpStringLen, i64, ssa.NoValue, 0, 0, 0, s)
	slLen := b0.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, sl)
	// Keep mx live via a dummy store to a post-suspend alloc.
	mxSlot, m2 := b0.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, mixedT, []goir.TypeID{pkg.AddPointerType(mixedT)})
	_, _ = b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, mxSlot[0].ID(), mx)
	t1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), sLen.ID())
	t2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t1.ID(), slLen.ID())
	b0.Set(goir.Ret(t2.ID()))
	pkg.AddFunc(fb1)

	// 2. Large frame (> 512B) -> UsesCFrame() MUST be false!
	bigArrT := pkg.AddArrayType(i64, 70) // 560 bytes > 512B CFrameMaxSize
	ptrBigArr := pkg.AddPointerType(bigArrT)
	sig2 := pkg.AddFuncType([]goir.TypeID{uptr, bigArrT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := pkg.NewFuncBuilder("demo.BigFrame", sig2)
	bb0 := fb2.NewBlock()
	bm0 := fb2.InitMem()
	bch := fb2.Param(0)
	big := fb2.Param(1)
	br, bm1 := bb0.AddMemOp(goir.OpChanRecv, bm0, 0, 0, 0, []goir.TypeID{i64}, bch)
	bSlot, bm2 := bb0.AddMemOp(goir.OpAlloc, bm1.ID(), 0, 0, bigArrT, []goir.TypeID{ptrBigArr})
	_, _ = bb0.AddMemOp(goir.OpStore, bm2.ID(), 0, 0, 0, nil, bSlot[0].ID(), big)
	bb0.Set(goir.Ret(br[0].ID()))
	pkg.AddFunc(fb2)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.CompositeBitmap", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.BigFrame", LocalSuspend: true},
	)
	layouts := make(map[string]*coro.FrameLayout)
	_, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	fl1 := layouts["demo.CompositeBitmap"]
	if !fl1.UsesCFrame() {
		t.Fatalf("CompositeBitmap (%dB) should use cframe", fl1.Size)
	}
	// Check EVERY slot's exact pointer word bits!
	for _, sl := range fl1.Slots {
		baseW := int(sl.Offset / 8)
		switch sl.Type.Kind() {
		case goir.TypeString:
			if !fl1.HasPtrAtWord(baseW) || fl1.HasPtrAtWord(baseW+1) {
				t.Fatalf("string slot @%d: got words (%v,%v), want (true,false)",
					sl.Offset, fl1.HasPtrAtWord(baseW), fl1.HasPtrAtWord(baseW+1))
			}
		case goir.TypeSlice:
			if !fl1.HasPtrAtWord(baseW) || fl1.HasPtrAtWord(baseW+1) || fl1.HasPtrAtWord(baseW+2) {
				t.Fatalf("slice slot @%d: got words (%v,%v,%v), want (true,false,false)",
					sl.Offset, fl1.HasPtrAtWord(baseW), fl1.HasPtrAtWord(baseW+1), fl1.HasPtrAtWord(baseW+2))
			}
		case goir.TypeStruct:
			if !fl1.HasPtrAtWord(baseW) || fl1.HasPtrAtWord(baseW+1) || !fl1.HasPtrAtWord(baseW+2) {
				t.Fatalf("Mixed struct slot @%d: got words (%v,%v,%v), want (true,false,true)",
					sl.Offset, fl1.HasPtrAtWord(baseW), fl1.HasPtrAtWord(baseW+1), fl1.HasPtrAtWord(baseW+2))
			}
		}
	}

	fl2 := layouts["demo.BigFrame"]
	if fl2.Size <= coro.CFrameMaxSize || fl2.UsesCFrame() {
		t.Fatalf("BigFrame (Size=%d) must exceed %dB and have UsesCFrame()==false", fl2.Size, coro.CFrameMaxSize)
	}
}

func TestLowerIfaceCallChanSelectAndSwitchPostCFG(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	ifaceT := pkg.AddInterfaceType("demo.Worker", nil)
	symSlot := pkg.AddSymbol("Worker.Do")

	sig := pkg.AddFuncType([]goir.TypeID{ifaceT, uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.DispatchWork", sig)
	b0 := fb.NewBlock()
	bDef := fb.NewBlock()
	bC1 := fb.NewBlock()
	bC2 := fb.NewBlock()
	bJoin := fb.NewBlock()

	m0 := fb.InitMem()
	w := fb.Param(0)
	ch := fb.Param(1)
	tag := fb.Param(2)

	// Site 1: unresolved OpIfaceCall (conservatively suspends!)
	r1, m1 := b0.AddMemOp(goir.OpIfaceCall, m0, 0, symSlot, 0, []goir.TypeID{i64}, w)
	b0.Set(goir.Switch(tag, bDef.BlockID(),
		goir.SwitchCase{Value: 1, Target: bC1.BlockID()},
		goir.SwitchCase{Value: 2, Target: bC2.BlockID()},
	))

	// Default: no suspend
	c0 := bDef.AddConstInt(i64, 0)
	bDef.Set(goir.Plain(bJoin.BlockID()))

	// Case 1: OpChanSend (site 2)
	_, mC1 := bC1.AddMemOp(goir.OpChanSend, m1.ID(), 0, 0, 0, nil, ch, r1[0].ID())
	c10 := bC1.AddConstInt(i64, 10)
	bC1.Set(goir.Plain(bJoin.BlockID()))

	// Case 2: OpChanSelect (site 3)
	selRes, mC2 := bC2.AddMemOp(goir.OpChanSelect, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	bC2.Set(goir.Plain(bJoin.BlockID()))

	_ = bJoin.AddPhi(pkg.MemType(), m1.ID(), mC1.ID(), mC2.ID())
	vPhi := bJoin.AddPhi(i64, c0.ID(), c10.ID(), selRes[0].ID())
	res := bJoin.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, vPhi.ID(), r1[0].ID())
	bJoin.Set(goir.Ret(res.ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo", goir.FuncSummary{
		Sym:            "demo.DispatchWork",
		IfaceCallSlots: []string{"Worker.Do"},
		LocalSuspend:   true,
	})
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	fl := layouts["demo.DispatchWork"]
	if fl == nil || len(fl.Sites) != 3 {
		t.Fatalf("expected 3 suspend sites (IfaceCall, ChanSend, ChanSelect), got %+v", fl)
	}
	fRes := out.Func("demo.DispatchWork$resume")
	if !fRes.Valid() {
		t.Fatal("missing DispatchWork$resume")
	}
	verifyUnlinkBeforeFree(t, fRes)
	verifyConditionalRetOutStore(t, fRes)
}

func TestLowerRealFrameLayoutScannedByFormalBitmapScanner(t *testing.T) {
	// Bridge real Stage 5 coro.Lower FrameLayout output directly into
	// scanFrameChainByBitmap from corosplit_formal_test.go!
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64, ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.ParentScan", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	ch := fb.Param(0)
	p1 := fb.Param(1)
	p2 := fb.Param(2)
	k := fb.Param(3)

	r, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
	v1, m2 := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, p1)
	v2, _ := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, p2)
	s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), v1[0].ID())
	s2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), v2[0].ID())
	s3 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s2.ID(), k)
	b0.Set(goir.Ret(s3.ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.ParentScan", LocalSuspend: true})
	layouts := make(map[string]*coro.FrameLayout)
	if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts}); err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	fl := layouts["demo.ParentScan"]
	if fl == nil || len(fl.PtrSlots()) != 2 || len(fl.Slots) != 3 {
		t.Fatalf("unexpected layout: slots=%d ptrSlots=%d", len(fl.Slots), len(fl.PtrSlots()))
	}

	childFL := coro.NewFrameLayout(8, 8)
	parentWords := make([]uint64, fl.Size/fl.ABI.WordSize)
	parentWords[0] = 0x2000 // Child link @ word 0
	parentWords[fl.Slots[0].Offset/8] = 0xAAA1
	parentWords[fl.Slots[1].Offset/8] = 0xBBB2
	parentWords[fl.Slots[2].Offset/8] = 0xDEAD // scalar k -> MUST NOT be scanned as GC root!

	heap := map[uint64]*rawCoroFrame{
		0x1000: {layout: fl, words: parentWords},
		0x2000: {layout: childFL, words: make([]uint64, childFL.Size/childFL.ABI.WordSize)},
	}
	roots, err := scanFrameChainByBitmap(heap, 0x1000)
	if err != nil {
		t.Fatalf("scanFrameChainByBitmap failed on real coro.Lower FrameLayout: %v", err)
	}
	slices.Sort(roots)
	if !slices.Equal(roots, []uint64{0xAAA1, 0xBBB2}) {
		t.Fatalf("bitmap-scanned roots = %#x, want [0xaaa1 0xbbb2]", roots)
	}
}

func TestLowerEdgeCasesErrorsAndPanicExit(t *testing.T) {
	if _, err := coro.Lower(nil, nil, coro.Options{}); err == nil {
		t.Fatal("Lower(nil) should return an error")
	}
	if err := coro.LowerInto(nil, nil, coro.Options{}); err == nil {
		t.Fatal("LowerInto(nil) should return an error")
	}

	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr, boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Function with BlockExit (panic) after suspend + OpPreemptCheck!
	fb := pkg.NewFuncBuilder("demo.MayPanic", sig)
	b0 := fb.NewBlock()
	bPanic := fb.NewBlock()
	bOk := fb.NewBlock()
	m0 := fb.InitMem()
	ch := fb.Param(0)
	bad := fb.Param(1)
	x := fb.Param(2)

	r, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
	_, _ = b0.AddMemOp(goir.OpPreemptCheck, m1.ID(), 0, 0, 0, nil)
	b0.Set(goir.If(bad, bPanic.BlockID(), bOk.BlockID()))

	bPanic.Set(goir.Exit(x))
	sum := bOk.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), x)
	bOk.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb)

	// Invalid mode rejected cleanly.
	workBad := pkg.Derive()
	if err := coro.LowerInto(workBad, nil, coro.Options{Mode: coro.Mode(99)}); err == nil {
		t.Fatal("expected error for invalid Mode(99)")
	}
	// Frozen package rejected by LowerInto.
	if err := coro.LowerInto(pkg, nil, coro.Options{}); err == nil {
		t.Fatal("expected error calling LowerInto on frozen package")
	}

	// Nil facts conservatively lowers MayPanic (2 suspend sites: ChanRecv + PreemptCheck)
	// and preserves BlockExit in $resume cleanly!
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower(facts=nil) failed: %v", err)
	}
	fl := layouts["demo.MayPanic"]
	if fl == nil || len(fl.Sites) != 2 {
		t.Fatalf("expected 2 suspend sites (ChanRecv + PreemptCheck), got %+v", fl)
	}
	fRes := out.Func("demo.MayPanic$resume")
	hasExit := false
	for bi := range fRes.NumBlocks() {
		if fRes.Block(ssa.BlockID(bi)).Kind() == goir.BlockExit {
			hasExit = true
			break
		}
	}
	if !hasExit {
		t.Fatalf("expected BlockExit preserved in %s:\n%s", fRes.Sym(), fRes.String())
	}

	// AnalyzeFrame read-only helper matches Lower's computed layout.
	flReadOnly, err := coro.AnalyzeFrame(pkg, pkg.Func("demo.MayPanic"), nil, coro.Options{Mode: coro.ModeStackless})
	if err != nil || flReadOnly == nil || flReadOnly.Size != fl.Size || len(flReadOnly.Sites) != len(fl.Sites) {
		t.Fatalf("AnalyzeFrame mismatch: err=%v ro=%+v lower=%+v", err, flReadOnly, fl)
	}
}

func TestLowerTortureCFGs(t *testing.T) {
	// 1. Nested loops with suspend sites in BOTH outer loop and inner loop!
	t.Run("NestedLoopsDualSuspend", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.NestedLoops", sig)
		b0 := fb.NewBlock()
		bOutHdr := fb.NewBlock()
		bOutBody := fb.NewBlock()
		bInHdr := fb.NewBlock()
		bInBody := fb.NewBlock()
		bOutLatch := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		m := fb.Param(2)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bOutHdr.BlockID()))

		mOutPhi := bOutHdr.AddPhi(pkg.MemType(), m0)
		iPhi := bOutHdr.AddPhi(i64, c0.ID())
		sumOutPhi := bOutHdr.AddPhi(i64, c0.ID())
		outCond := bOutHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bOutHdr.Set(goir.If(outCond.ID(), bOutBody.BlockID(), bExit.BlockID()))

		// Outer suspend (site 1)
		rOut, mAfterOut := bOutBody.AddMemOp(goir.OpChanRecv, mOutPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		sumAfterOut := bOutBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sumOutPhi.ID(), rOut[0].ID())
		bOutBody.Set(goir.Plain(bInHdr.BlockID()))

		mInPhi := bInHdr.AddPhi(pkg.MemType(), mAfterOut.ID())
		jPhi := bInHdr.AddPhi(i64, c0.ID())
		sumInPhi := bInHdr.AddPhi(i64, sumAfterOut.ID())
		inCond := bInHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, jPhi.ID(), m)
		bInHdr.Set(goir.If(inCond.ID(), bInBody.BlockID(), bOutLatch.BlockID()))

		// Inner suspend (site 2)
		rIn, mAfterIn := bInBody.AddMemOp(goir.OpChanRecv, mInPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		sumInNext := bInBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sumInPhi.ID(), rIn[0].ID())
		jNext := bInBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, jPhi.ID(), c1.ID())
		bInBody.Set(goir.Plain(bInHdr.BlockID(),
			goir.PhiIncoming{Phi: mInPhi.ID(), Value: mAfterIn.ID()},
			goir.PhiIncoming{Phi: jPhi.ID(), Value: jNext.ID()},
			goir.PhiIncoming{Phi: sumInPhi.ID(), Value: sumInNext.ID()},
		))

		iNext := bOutLatch.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bOutLatch.Set(goir.Plain(bOutHdr.BlockID(),
			goir.PhiIncoming{Phi: mOutPhi.ID(), Value: mInPhi.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: sumOutPhi.ID(), Value: sumInPhi.ID()},
		))

		bExit.Set(goir.Ret(sumOutPhi.ID()))
		pkg.AddFunc(fb)

		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("NestedLoops Lower failed: %v", err)
		}
		fl := layouts["demo.NestedLoops"]
		if !fl.HasLoopSuspend() || fl.ResumeCold() || len(fl.Sites) != 2 {
			t.Fatalf("unexpected NestedLoops layout: hasLoop=%v cold=%v sites=%d",
				fl.HasLoopSuspend(), fl.ResumeCold(), len(fl.Sites))
		}
		if len(out.Func("demo.NestedLoops").Loops()) != 2 {
			t.Fatalf("initial NestedLoops lost nested loop structure: got %d loops",
				len(out.Func("demo.NestedLoops").Loops()))
		}
	})

	// 2. Single-block self-loop with parallel Phi swap (a, b = b, a + v) across suspend!
	t.Run("SelfLoopParallelPhiSwap", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.SelfLoopSwap", sig)
		b0 := fb.NewBlock()
		bLoop := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		a0 := fb.Param(1)
		bInit := fb.Param(2)
		n := fb.Param(3)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bLoop.BlockID()))

		mPhi := bLoop.AddPhi(pkg.MemType(), m0)
		iPhi := bLoop.AddPhi(i64, c0.ID())
		aPhi := bLoop.AddPhi(i64, a0)
		bPhi := bLoop.AddPhi(i64, bInit)

		// Two suspends inside the same self-loop block!
		r1, m1 := bLoop.AddMemOp(goir.OpChanRecv, mPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		r2, m2 := bLoop.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		tmp := bLoop.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, aPhi.ID(), r1[0].ID())
		nextB := bLoop.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, tmp.ID(), r2[0].ID())
		iNext := bLoop.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		cond := bLoop.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iNext.ID(), n)
		// Self-loop edge swaps (a <- bPhi, b <- nextB)!
		bLoop.Set(goir.If(cond.ID(), bLoop.BlockID(), bExit.BlockID()).WithEdgePhis(0,
			goir.PhiIncoming{Phi: mPhi.ID(), Value: m2.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: aPhi.ID(), Value: bPhi.ID()},
			goir.PhiIncoming{Phi: bPhi.ID(), Value: nextB.ID()},
		))

		bExit.Set(goir.Ret(nextB.ID()))
		pkg.AddFunc(fb)

		out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("SelfLoopSwap Lower failed: %v", err)
		}
		if !out.Func("demo.SelfLoopSwap$resume").Valid() {
			t.Fatal("missing SelfLoopSwap$resume")
		}
	})

	// 3. Unreachable dead block + dead Phi + zero-sized struct{} + pre-suspend non-escaping alloc vs address-escaped alloc.
	t.Run("UnreachableDeadPhiZeroSizedAndAllocPrecision", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		ptrPtrI64 := pkg.AddPointerType(ptrI64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		emptyStruct := pkg.AddStructType("demo.Empty", nil)

		sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrPtrI64, i64, emptyStruct}, []goir.TypeID{i64, emptyStruct}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.EdgeMix", sig)
		b0 := fb.NewBlock()
		bDead := fb.NewBlock()
		bJoin := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		outSlot := fb.Param(1)
		x := fb.Param(2)
		emptyVal := fb.Param(3)

		// Safe pre-suspend-only OpAlloc (loaded before suspend, address never escapes or survives) -> NOT promoted!
		preOnly, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, preOnly[0].ID(), x)
		preLoaded, m3 := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, preOnly[0].ID())

		// Escaped OpAlloc: *outSlot = &escLoc BEFORE suspend (&escLoc not used again in SSA) -> MUST promote!
		escLoc, m4 := b0.AddMemOp(goir.OpAlloc, m3.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
		_, m5 := b0.AddMemOp(goir.OpStore, m4.ID(), 0, 0, 0, nil, outSlot, escLoc[0].ID())

		// Suspend site #1
		r, m6 := b0.AddMemOp(goir.OpChanRecv, m5.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		b0.Set(goir.Plain(bJoin.BlockID()))

		// Unreachable block jumping to bJoin
		cDead := bDead.AddConstInt(i64, 999)
		bDead.Set(goir.Plain(bJoin.BlockID()))

		_ = bJoin.AddPhi(pkg.MemType(), m6.ID(), m0)
		_ = bJoin.AddPhi(i64, x, cDead.ID()) // dead Phi never used!
		livePhi := bJoin.AddPhi(i64, preLoaded[0].ID(), cDead.ID())
		sum := bJoin.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, livePhi.ID(), r[0].ID())
		bJoin.Set(goir.Ret(sum.ID(), emptyVal))
		pkg.AddFunc(fb)

		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("EdgeMix Lower failed: %v", err)
		}
		fl := layouts["demo.EdgeMix"]
		// Exactly 1 promoted alloc (escLoc), NOT preOnly!
		if len(fl.PromotedAllocs()) != 1 {
			t.Fatalf("expected 1 promoted alloc (escLoc only), got %d", len(fl.PromotedAllocs()))
		}
		fInit := out.Func("demo.EdgeMix")
		if countOp(fInit, goir.OpHeapAlloc) != 1 || countOp(fInit, goir.OpAlloc) != 1 {
			t.Fatalf("expected 1 OpHeapAlloc + 1 OpAlloc in EdgeMix, got %d / %d",
				countOp(fInit, goir.OpHeapAlloc), countOp(fInit, goir.OpAlloc))
		}
		// Zero-sized struct{} MUST NOT consume any FrameSlot!
		for _, sl := range fl.Slots {
			if sl.Size == 0 {
				t.Fatalf("zero-sized value must not be spilled into FrameLayout: %+v", sl)
			}
		}
	})

	// 4. Closed-world ipa.Analyze monomorphic non-suspending OpIfaceCall vs shared stdlib conservative OpIfaceCall.
	t.Run("MonomorphicNonSuspendingIfaceVsSharedStd", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ifaceT := pkg.AddInterfaceType("demo.Getter", nil)
		symSlot := pkg.AddSymbol("Getter.Get")

		sig := pkg.AddFuncType([]goir.TypeID{ifaceT}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.UseGetter", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		g := fb.Param(0)
		res, _ := b0.AddMemOp(goir.OpIfaceCall, m0, 0, symSlot, 0, []goir.TypeID{i64}, g)
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)

		sum := &goir.RawSummary{
			PkgPath: "demo",
			Funcs: []goir.FuncSummary{
				{Sym: "demo.UseGetter", IfaceCallSlots: []string{"Getter.Get"}, IsRoot: true},
				{Sym: "(*demo.Impl).Get"}, // pure non-suspending implementation!
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "Getter.Get", ConcreteMethod: "(*demo.Impl).Get"},
			},
		}

		// Closed-world: mono target (*demo.Impl).Get is non-suspending -> UseGetter NOT split!
		closedFacts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{})
		outClosed, err := coro.Lower(pkg, closedFacts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower(closedFacts) failed: %v", err)
		}
		if outClosed.Func("demo.UseGetter$resume").Valid() || outClosed.OwnsFunc(outClosed.Func("demo.UseGetter")) {
			t.Fatal("closed-world monomorphic non-suspending OpIfaceCall should not split UseGetter")
		}

		// Shared stdlib (KeepAllSafeStd): IfaceSlotForPkg is conservative -> UseGetter MUST split!
		sharedFacts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{KeepAllSafeStd: []string{"demo"}})
		outShared, err := coro.Lower(pkg, sharedFacts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower(sharedFacts) failed: %v", err)
		}
		if !outShared.Func("demo.UseGetter$resume").Valid() {
			t.Fatal("shared-stdlib OpIfaceCall must conservatively split UseGetter")
		}
	})
}

func TestLowerAllocPromotionParamAliasesReturn(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	ptrPtrI64 := pkg.AddPointerType(ptrI64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	idSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	splitSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{ptrI64, i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.Id", idSig)
	pkg.NewFunc("demo.Split", splitSig)
	symId := pkg.AddSymbol("demo.Id")
	symSplit := pkg.AddSymbol("demo.Split")

	// 1. q := Id(&local) where Id is !ParamEscapes(0) && ParamAliasesReturn(0):
	//    q survives across <-ch -> MUST promote local OpAlloc to OpHeapAlloc!
	sig1 := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb1 := pkg.NewFuncBuilder("demo.AliasAcrossSuspend", sig1)
	b0 := fb1.NewBlock()
	m0 := fb1.InitMem()
	ch := fb1.Param(0)
	x := fb1.Param(1)
	loc, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, loc[0].ID(), x)
	q, m3 := b0.AddCall(m2.ID(), symId, []goir.TypeID{ptrI64}, loc[0].ID())
	r, m4 := b0.AddMemOp(goir.OpChanRecv, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	v, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, q[0].ID())
	sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, v[0].ID(), r[0].ID())
	b0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb1)

	// 2. q := Id(&local); *out = q; <-ch -> q escapes via store before suspend -> MUST promote!
	sig2 := pkg.AddFuncType([]goir.TypeID{uptr, ptrPtrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := pkg.NewFuncBuilder("demo.AliasStoredBeforeSuspend", sig2)
	b2 := fb2.NewBlock()
	m20 := fb2.InitMem()
	ch2 := fb2.Param(0)
	outSlot := fb2.Param(1)
	x2 := fb2.Param(2)
	loc2, m21 := b2.AddMemOp(goir.OpAlloc, m20, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m22 := b2.AddMemOp(goir.OpStore, m21.ID(), 0, 0, 0, nil, loc2[0].ID(), x2)
	q2, m23 := b2.AddCall(m22.ID(), symId, []goir.TypeID{ptrI64}, loc2[0].ID())
	_, m24 := b2.AddMemOp(goir.OpStore, m23.ID(), 0, 0, 0, nil, outSlot, q2[0].ID())
	r2, _ := b2.AddMemOp(goir.OpChanRecv, m24.ID(), 0, 0, 0, []goir.TypeID{i64}, ch2)
	b2.Set(goir.Ret(r2[0].ID()))
	pkg.AddFunc(fb2)

	// 3. pAlias, scalar := Split(&local) where only return slot 0 aliases param 0:
	//    pAlias is used strictly before suspend and only scalar survives -> stays on native stack!
	fb3 := pkg.NewFuncBuilder("demo.AliasNonAliasingSlotOnly", sig1)
	b3 := fb3.NewBlock()
	m30 := fb3.InitMem()
	ch3 := fb3.Param(0)
	x3 := fb3.Param(1)
	loc3, m31 := b3.AddMemOp(goir.OpAlloc, m30, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m32 := b3.AddMemOp(goir.OpStore, m31.ID(), 0, 0, 0, nil, loc3[0].ID(), x3)
	spRes, m33 := b3.AddCall(m32.ID(), symSplit, []goir.TypeID{ptrI64, i64}, loc3[0].ID())
	preV, m34 := b3.AddMemOp(goir.OpLoad, m33.ID(), 0, 0, 0, []goir.TypeID{i64}, spRes[0].ID())
	r3, _ := b3.AddMemOp(goir.OpChanRecv, m34.ID(), 0, 0, 0, []goir.TypeID{i64}, ch3)
	t1 := b3.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, preV[0].ID(), spRes[1].ID())
	t2 := b3.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t1.ID(), r3[0].ID())
	b3.Set(goir.Ret(t2.ID()))
	pkg.AddFunc(fb3)

	facts := makeFacts("demo",
		goir.FuncSummary{
			Sym: "demo.Id",
			Escape: goir.LocalEscape{
				NoEscapeParamMask: 1,
				RetAliasParamMask: 1,
				RetSlotParamMasks: []uint64{1},
			},
		},
		goir.FuncSummary{
			Sym: "demo.Split",
			Escape: goir.LocalEscape{
				NoEscapeParamMask: 1,
				RetAliasParamMask: 1,
				RetSlotParamMasks: []uint64{1, 0},
			},
		},
		goir.FuncSummary{Sym: "demo.AliasAcrossSuspend", LocalSuspend: true, DirectCalls: []string{"demo.Id"}},
		goir.FuncSummary{Sym: "demo.AliasStoredBeforeSuspend", LocalSuspend: true, DirectCalls: []string{"demo.Id"}},
		goir.FuncSummary{Sym: "demo.AliasNonAliasingSlotOnly", LocalSuspend: true, DirectCalls: []string{"demo.Split"}},
	)

	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	if got := len(layouts["demo.AliasAcrossSuspend"].PromotedAllocs()); got != 1 {
		t.Fatalf("AliasAcrossSuspend promoted %d allocs, want 1", got)
	}
	if countOp(out.Func("demo.AliasAcrossSuspend"), goir.OpHeapAlloc) != 1 {
		t.Fatal("AliasAcrossSuspend must promote OpAlloc returned via Id across suspend")
	}

	if got := len(layouts["demo.AliasStoredBeforeSuspend"].PromotedAllocs()); got != 1 {
		t.Fatalf("AliasStoredBeforeSuspend promoted %d allocs, want 1", got)
	}
	if countOp(out.Func("demo.AliasStoredBeforeSuspend"), goir.OpHeapAlloc) != 1 {
		t.Fatal("AliasStoredBeforeSuspend must promote OpAlloc whose Id return was stored to memory")
	}

	if got := len(layouts["demo.AliasNonAliasingSlotOnly"].PromotedAllocs()); got != 0 {
		t.Fatalf("AliasNonAliasingSlotOnly promoted %d allocs, want 0 (non-aliasing slot only)", got)
	}
	if countOp(out.Func("demo.AliasNonAliasingSlotOnly"), goir.OpAlloc) != 1 {
		t.Fatal("AliasNonAliasingSlotOnly should keep OpAlloc on native stack")
	}
}

func TestLowerAllocPromotionDerivedProjectionsAndConservativeDefault(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	sliceI64 := pkg.AddSliceType(i64)
	ifaceT := pkg.AddInterfaceType("demo.Any", nil)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	symIntr := pkg.AddSymbol("runtime.customIntr")

	sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. OpAlloc -> OpSliceMake -> OpSlicePtr live across suspend -> MUST promote!
	fbSlice := pkg.NewFuncBuilder("demo.SlicePtrAcrossSuspend", sig)
	b0 := fbSlice.NewBlock()
	m0 := fbSlice.InitMem()
	ch0 := fbSlice.Param(0)
	x0 := fbSlice.Param(1)
	c1 := b0.AddConstInt(i64, 1)
	loc0, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, loc0[0].ID(), x0)
	sl := b0.AddOp(goir.OpSliceMake, sliceI64, ssa.NoValue, 0, 0, i64, loc0[0].ID(), c1.ID(), c1.ID())
	sp := b0.AddOp(goir.OpSlicePtr, ptrI64, ssa.NoValue, 0, 0, 0, sl.ID())
	r0, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch0)
	v0, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, sp.ID())
	sum0 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, v0[0].ID(), r0[0].ID())
	b0.Set(goir.Ret(sum0.ID()))
	pkg.AddFunc(fbSlice)

	// 2. OpAlloc -> OpMakeIface -> OpIfaceData live across suspend -> MUST promote!
	fbIface := pkg.NewFuncBuilder("demo.IfaceDataAcrossSuspend", sig)
	bi0 := fbIface.NewBlock()
	mi0 := fbIface.InitMem()
	chi := fbIface.Param(0)
	xi := fbIface.Param(1)
	loci, mi1 := bi0.AddMemOp(goir.OpAlloc, mi0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, mi2 := bi0.AddMemOp(goir.OpStore, mi1.ID(), 0, 0, 0, nil, loci[0].ID(), xi)
	ifc := bi0.AddOp(goir.OpMakeIface, ifaceT, ssa.NoValue, 0, 0, ptrI64, loci[0].ID())
	dp := bi0.AddOp(goir.OpIfaceData, ptrI64, ssa.NoValue, 0, 0, 0, ifc.ID())
	ri, mi3 := bi0.AddMemOp(goir.OpChanRecv, mi2.ID(), 0, 0, 0, []goir.TypeID{i64}, chi)
	vi, _ := bi0.AddMemOp(goir.OpLoad, mi3.ID(), 0, 0, 0, []goir.TypeID{i64}, dp.ID())
	sumi := bi0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, vi[0].ID(), ri[0].ID())
	bi0.Set(goir.Ret(sumi.ID()))
	pkg.AddFunc(fbIface)

	// 3. OpAlloc passed to OpAtomic before suspend -> conservative default MUST promote!
	fbAtomic := pkg.NewFuncBuilder("demo.AtomicBeforeSuspend", sig)
	ba0 := fbAtomic.NewBlock()
	ma0 := fbAtomic.InitMem()
	cha := fbAtomic.Param(0)
	xa := fbAtomic.Param(1)
	loca, ma1 := ba0.AddMemOp(goir.OpAlloc, ma0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, ma2 := ba0.AddMemOp(goir.OpAtomic, ma1.ID(), 1, 0, 0, []goir.TypeID{i64}, loca[0].ID(), xa)
	ra, _ := ba0.AddMemOp(goir.OpChanRecv, ma2.ID(), 0, 0, 0, []goir.TypeID{i64}, cha)
	ba0.Set(goir.Ret(ra[0].ID()))
	pkg.AddFunc(fbAtomic)

	// 4. OpAlloc passed to OpIntrinsic before suspend -> conservative default MUST promote!
	fbIntr := pkg.NewFuncBuilder("demo.IntrinsicBeforeSuspend", sig)
	bn0 := fbIntr.NewBlock()
	mn0 := fbIntr.InitMem()
	chn := fbIntr.Param(0)
	locn, mn1 := bn0.AddMemOp(goir.OpAlloc, mn0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, mn2 := bn0.AddMemOp(goir.OpIntrinsic, mn1.ID(), 0, symIntr, 0, []goir.TypeID{i64}, locn[0].ID())
	rn, _ := bn0.AddMemOp(goir.OpChanRecv, mn2.ID(), 0, 0, 0, []goir.TypeID{i64}, chn)
	bn0.Set(goir.Ret(rn[0].ID()))
	pkg.AddFunc(fbIntr)

	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	for _, sym := range []string{
		"demo.SlicePtrAcrossSuspend",
		"demo.IfaceDataAcrossSuspend",
		"demo.AtomicBeforeSuspend",
		"demo.IntrinsicBeforeSuspend",
	} {
		if got := len(layouts[sym].PromotedAllocs()); got != 1 {
			t.Fatalf("%s promoted %d allocs, want 1", sym, got)
		}
		if countOp(out.Func(sym), goir.OpHeapAlloc) != 1 {
			t.Fatalf("%s must promote unsafe OpAlloc to OpHeapAlloc", sym)
		}
	}
}

func TestLowerDeepSinglePredChainAndErrorOnMalformedIR(t *testing.T) {
	// 1. Deep single-predecessor post-suspend chain exercises O(1) parent-linked
	//    valScope and O(1) memoized dominating TLS reuse across 64 blocks.
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("demo.DeepChain", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	ch := fb.Param(0)
	x := fb.Param(1)
	c1 := b0.AddConstInt(i64, 1)
	r0, mCur := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
	curBlk := b0
	curVal := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r0[0].ID(), x).ID()
	for step := range 64 {
		next := fb.NewBlock()
		curBlk.Set(goir.Plain(next.BlockID()))
		curVal = next.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, curVal, c1.ID()).ID()
		if step == 32 {
			// Second suspend site dominated by b0 -> reuses b0's dominating %tls in O(1)!
			r2, mNext := next.AddMemOp(goir.OpChanRecv, mCur.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
			mCur = mNext
			curVal = next.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, curVal, r2[0].ID()).ID()
		}
		curBlk = next
	}
	curBlk.Set(goir.Ret(curVal))
	pkg.AddFunc(fb)

	out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("DeepChain Lower failed: %v", err)
	}
	if got := countCallsTo(out.Func("demo.DeepChain"), coro.SymRuntimeTLSPtr); got != 1 {
		t.Fatalf("DeepChain emitted %d runtime.tlsPtr calls, want 1 (reused via O(1) IDom memoization)", got)
	}

	// 2. Malformed unterminated block returns a clean error instead of panicking.
	badPkg := goir.NewPackage("demo", 8, 8)
	bi64 := badPkg.AddBasicType(goir.TypeInt64)
	buptr := badPkg.AddBasicType(goir.TypeUnsafePtr)
	bSig := badPkg.AddFuncType([]goir.TypeID{buptr}, []goir.TypeID{bi64}, directive.CallConvGo, false)
	badFB := badPkg.NewFuncBuilder("demo.Malformed", bSig)
	bb0 := badFB.NewBlock()
	bm0 := badFB.InitMem()
	bch := badFB.Param(0)
	_, _ = bb0.AddMemOp(goir.OpChanRecv, bm0, 0, 0, 0, []goir.TypeID{bi64}, bch)
	// Deliberately omit bb0.Set(...) so bb0.Kind() == BlockInvalid!
	badPkg.AddFunc(badFB)

	if err := coro.LowerInto(badPkg, nil, coro.Options{Mode: coro.ModeStackless}); err == nil {
		t.Fatal("expected clean error on BlockInvalid terminator, got nil")
	}
}
