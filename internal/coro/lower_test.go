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
			if fRes.Block(0).Kind() != goir.BlockIf {
				t.Fatalf("single-site $resume b0 kind = %s, want BlockIf (hoisted driveChild)", fRes.Block(0).Kind())
			}
			if countOp(fRes, goir.OpCallIndirect) != 1 {
				t.Fatalf("expected 1 OpCallIndirect driving child.ResumeFn, got %d", countOp(fRes, goir.OpCallIndirect))
			}
			for bi := range fRes.NumBlocks() {
				b := fRes.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := fRes.Value(b.ValueID(vi))
					if v.Op() == goir.OpCallIndirect && !v.HasFlag(goir.FlagDirectCall) {
						t.Fatalf("child $resume OpCallIndirect %s missing FlagDirectCall:\n%s", v.LongString(), fRes.String())
					}
				}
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
			if v.Op() == goir.OpCall && (v.SymName() == coro.SymRuntimeCoroFreeFrame || v.SymName() == coro.SymRuntimeFreeCoroChain) {
				foundFree = true
				if unlinkMem == ssa.NoValue {
					t.Fatalf("%s in %s not preceded by frame.Child = nil unlink:\n%s", v.SymName(), b, fRes.String())
				}
				if v.MemoryArg() != unlinkMem {
					t.Fatalf("%s in %s mem arg = %s, want direct unlink mem %s:\n%s",
						v.SymName(), b, v.MemoryArg(), unlinkMem, fRes.String())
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
	// Pointer spill slots are cleared eagerly right after reload in each
	// rnChildDone block so dead heap pointers are never pinned across
	// post-resume calls (such as runtime.GC()), allowing site 3's re-suspend
	// block to elide redundant dead-slot zeroes via alreadyZeroSlot.
	eagerClearBlocks := 0
	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		if blockHasOp(fRes, b, goir.OpCoroSuspend) {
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
			for i := range b.NumValues() {
				v := fRes.Value(b.ValueID(i))
				if v.Op() == goir.OpCoroSuspend && v.AuxInt() == 3 && nilSlotZeroes != 0 {
					t.Fatalf("site 3 re-suspend block should elide redundant dead ptr zeroes (already cleared on reload), got %d:\n%s", nilSlotZeroes, fRes.String())
				}
			}
			continue
		}
		nilClears := 0
		for i := range b.NumValues() {
			v := fRes.Value(b.ValueID(i))
			if v.Op() == goir.OpStore {
				dst := fRes.Value(v.ArgID(0))
				val := fRes.Value(v.ArgID(1))
				if dst.Op() == goir.OpFieldAddr && dst.AuxInt() >= 4 && val.Op() == goir.OpConstNil {
					nilClears++
				}
			}
		}
		if nilClears == 2 {
			eagerClearBlocks++
		}
	}
	if eagerClearBlocks != 2 {
		t.Fatalf("expected 2 resume reload blocks eagerly clearing both pointer slots, got %d:\n%s", eagerClearBlocks, fRes.String())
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
