package goir

import (
	"runtime"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestFuncViewExposesMemoryDependencies(t *testing.T) {
	rec := &funcData{
		sym: "demo.memEdges",
		blocks: []blockData{
			{id: 0, values: []ssa.ValueID{1, 2, 3, 4}},
		},
		args: []ssa.ValueID{1}, // shared operand slice [1]
		values: []valueData{
			{id: 0, op: OpInvalid},
			{id: 1, blockID: 0, op: OpParam},
			{id: 2, blockID: 0, op: OpInitMem},
			{id: 3, blockID: 0, op: OpLoad, mem: 2, argOff: 0, argLen: 1},
			{id: 4, blockID: 0, op: OpLoad, mem: 3, argOff: 0, argLen: 1},
		},
	}

	var view ssa.FuncView = Func{rec: rec}
	if got := view.ValueMem(3); got != 2 {
		t.Fatalf("ValueMem(3) = %d, want 2", got)
	}
	if got := view.ValueMem(4); got != 3 {
		t.Fatalf("ValueMem(4) = %d, want 3", got)
	}
	if view.ValueMem(3) == view.ValueMem(4) {
		t.Fatal("instructions with distinct memory predecessors must expose distinct ValueMem tokens")
	}
	if got := view.ValueMem(1); got != ssa.NoValue {
		t.Fatalf("pure op ValueMem(1) = %d, want NoValue", got)
	}
}

func TestRawSummaryDistinguishesAllocatingFromPureLeaf(t *testing.T) {
	sum := &RawSummary{
		PkgPath: "demo",
		Funcs: []FuncSummary{
			{
				Sym:            "demo.leaf",
				LocalSuspend:   false,
				LocalSafepoint: false,
				HasLoop:        false,
			},
			{
				Sym:               "demo.allocNonSuspending",
				LocalSuspend:      false,
				LocalSafepoint:    true,
				FactoryReturnType: "*demo.Impl",
				Escape: LocalEscape{
					NoEscapeParamMask: 0b1,
				},
			},
		},
		BoxedImpls: []IfaceImpl{
			{SlotKey: "Read([]u8->int,error,)#0", ConcreteMethod: "(*demo.Impl).Read"},
		},
	}

	leaf, ok := sum.Func("demo.leaf")
	if !ok || !leaf.IsLocallyPureLeaf() {
		t.Fatalf("expected demo.leaf to be locally pure leaf, got ok=%v leaf=%+v", ok, leaf)
	}

	allocFn, ok := sum.Func("demo.allocNonSuspending")
	if !ok {
		t.Fatal("missing demo.allocNonSuspending summary")
	}
	if allocFn.LocalSuspend {
		t.Fatal("expected allocNonSuspending.LocalSuspend == false")
	}
	if !allocFn.LocalSafepoint || allocFn.IsLocallyPureLeaf() {
		t.Fatalf("allocating function must NOT be classified as pure leaf: %+v", allocFn)
	}
	if allocFn.FactoryReturnType != "*demo.Impl" || allocFn.Escape.NoEscapeParamMask != 1 {
		t.Fatalf("unexpected factory/escape summary: %+v", allocFn)
	}
	if len(sum.BoxedImpls) != 1 {
		t.Fatalf("expected 1 BoxedImpl, got %d", len(sum.BoxedImpls))
	}
}

func TestRawSummaryIndirectFuncCallNotPureLeaf(t *testing.T) {
	// Models: func run(f func()) { f() }
	// Has neither DirectCalls nor IfaceCallSlots, yet invokes an unknown function value.
	sum := &RawSummary{
		PkgPath: "demo",
		Funcs: []FuncSummary{
			{
				Sym:             "demo.run",
				HasIndirectCall: true,
				LocalSuspend:    false,
				LocalSafepoint:  false,
				HasLoop:         false,
			},
		},
	}

	runFn, ok := sum.Func("demo.run")
	if !ok {
		t.Fatal("missing demo.run summary")
	}
	if !runFn.HasIndirectCall {
		t.Fatal("expected demo.run to record HasIndirectCall == true")
	}
	if runFn.IsLocallyPureLeaf() {
		t.Fatalf("indirect function-value call must NOT be classified as pure leaf: %+v", runFn)
	}
}

func TestArgIDBoundsCheckAndFuncCloneIsolation(t *testing.T) {
	src := NewPackage("demo", 8, 8)
	_ = src.AddBasicType(TypeVoid)
	i32 := src.AddBasicType(TypeInt32)
	i64 := src.AddBasicType(TypeInt64)
	origSig := src.AddFuncType([]TypeID{i32}, []TypeID{i32}, directive.CallConvGo, false)

	origRec := &funcData{
		sym:   "demo.twoOps",
		sigID: origSig,
		pkg:   src,
		blocks: []blockData{
			{id: 0, values: []ssa.ValueID{1, 2, 3}, kind: BlockRet, controls: []ssa.ValueID{2}},
		},
		args: []ssa.ValueID{1, 2}, // val2 owns args[0:1]={1}, val3 owns args[1:2]={2}
		values: []valueData{
			{id: 0, op: OpInvalid},
			{id: 1, blockID: 0, op: OpParam, typeID: i32, auxInt: 0},
			{id: 2, blockID: 0, op: OpNeg, typeID: i32, argOff: 0, argLen: 1},
			{id: 3, blockID: 0, op: OpNeg, typeID: i32, argOff: 1, argLen: 1},
		},
	}
	orig := src.AddFunc(&FuncBuilder{rec: origRec})

	// Verify ArgID bounds checking prevents reading into the next instruction's operands.
	if got := orig.Value(2).ArgID(0); got != 1 {
		t.Fatalf("val2.ArgID(0) = %d, want 1", got)
	}
	assertPanics := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic, did not panic", name)
			}
		}()
		f()
	}
	assertPanics("val2.ArgID(1)", func() { _ = orig.Value(2).ArgID(1) })
	assertPanics("val2.ArgID(-1)", func() { _ = orig.Value(2).ArgID(-1) })
	assertPanics("FuncView.ValueArg(2, 1)", func() {
		var view ssa.FuncView = orig
		_ = view.ValueArg(2, 1)
	})
	assertPanics("CloneInto(nil)", func() { _ = orig.CloneInto(nil) })

	dst := src.Derive()
	// Allocate a brand-new signature ONLY in dst (out of range in src.types!).
	newSigOnlyInDst := dst.AddFuncType([]TypeID{i64, i32}, []TypeID{i64}, directive.CallConvGo, false)
	if int(newSigOnlyInDst) < src.NumTypes() {
		t.Fatalf("newSigOnlyInDst (%d) must be out of range of src.NumTypes() (%d)", newSigOnlyInDst, src.NumTypes())
	}

	fb := orig.CloneInto(dst)
	fb.SetSigID(newSigOnlyInDst)
	// Mutate private cloned builder arenas before commit and confirm orig stays untouched.
	fb.rec.args[0] = 99
	fb.rec.blocks[0].values[0] = 77
	cloned := dst.ReplaceFunc(fb)

	if got := orig.Value(2).ArgID(0); got != 1 {
		t.Fatalf("mutating cloned.args affected original: orig.Value(2).ArgID(0) = %d, want 1", got)
	}
	if got := orig.Block(0).ValueID(0); got != 1 {
		t.Fatalf("mutating cloned.blocks affected original: orig.Block(0).ValueID(0) = %d, want 1", got)
	}
	if got := cloned.Value(2).ArgID(0); got != 99 {
		t.Fatalf("cloned.Value(2).ArgID(0) = %d, want 99", got)
	}

	if !dst.OwnsFunc(cloned) || dst.OwnsFunc(orig) || !src.OwnsFunc(orig) || src.OwnsFunc(cloned) {
		t.Fatalf("unexpected package ownership: dst.Owns(cloned)=%v src.Owns(orig)=%v",
			dst.OwnsFunc(cloned), src.OwnsFunc(orig))
	}
	if orig.Sig().Kind() != TypeFunc || orig.Sig().NumParams() != 1 || orig.Sig().ParamID(0) != i32 || orig.Sig().ResultID(0) != i32 {
		t.Fatalf("orig.Sig() corrupted after cloning into dst: kind=%v params=%d p0=%d r0=%d",
			orig.Sig().Kind(), orig.Sig().NumParams(), orig.Sig().ParamID(0), orig.Sig().ResultID(0))
	}
	if cloned.Sig().ID() != newSigOnlyInDst || cloned.Sig().NumParams() != 2 || cloned.Sig().ParamID(0) != i64 || cloned.Sig().ResultID(0) != i64 {
		t.Fatalf("expected cloned.Sig() to resolve newSigOnlyInDst=%d in dst, got id=%d params=%d p0=%d r0=%d",
			newSigOnlyInDst, cloned.Sig().ID(), cloned.Sig().NumParams(), cloned.Sig().ParamID(0), cloned.Sig().ResultID(0))
	}
}

// TestKeepSuccHighFanInSwitchNoQuadraticArenaBloat directly tests Round 13 P2 #4:
// folding a 1,024-edge switch targeting one block with a Phi compacts predecessors
// and Phi operands in place (0 extra arena entries, vs 524,800 previously), and
// CloneInto packs only the single surviving operand (arena len == 1).
func TestKeepSuccHighFanInSwitchNoQuadraticArenaBloat(t *testing.T) {
	const totalEdges = 1024
	const keepIdx = 777

	pkg := NewPackage("example.com/fanin", 8, 8)
	i64 := pkg.AddBasicType(TypeInt64)
	sig := pkg.AddFuncType([]TypeID{i64}, []TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("example.com/fanin.BigSwitch", sig)
	b0 := fb.AddBlock()
	bJoin := fb.AddBlock()
	tag := fb.Param(0)

	cases := make([]SwitchCase, totalEdges-1)
	phiArgs := make([]ssa.ValueID, totalEdges)
	for i := range totalEdges {
		phiArgs[i] = fb.AddConstInt(b0, i64, int64(1000+i))
	}
	for i := range cases {
		cases[i] = SwitchCase{Value: int64(i + 1), Target: bJoin}
	}

	fb.SetBlock(b0, Switch(tag, bJoin, cases...))
	phi := fb.AddPhi(bJoin, i64, phiArgs...)
	fb.SetBlock(bJoin, Ret(phi))

	arenaBefore := len(fb.rec.args)
	if arenaBefore != totalEdges {
		t.Fatalf("arenaBefore = %d, want %d", arenaBefore, totalEdges)
	}

	fb.KeepSucc(b0, keepIdx)

	arenaAfter := len(fb.rec.args)
	if arenaAfter != arenaBefore {
		t.Fatalf("KeepSucc bloated operand arena: before=%d after=%d (want 0 growth)", arenaBefore, arenaAfter)
	}
	fn := pkg.AddFunc(fb)
	pkg.Freeze()

	if fn.Block(bJoin).NumPreds() != 1 || fn.Value(phi).NumArgs() != 1 {
		t.Fatalf("unexpected join shape: preds=%d phiArgs=%d", fn.Block(bJoin).NumPreds(), fn.Value(phi).NumArgs())
	}
	if got := fn.Value(phi).ArgID(0); got != phiArgs[keepIdx] {
		t.Fatalf("KeepSucc(%d) selected phi arg v%d, want v%d", keepIdx, got, phiArgs[keepIdx])
	}
	// Verify cross-linked Edge invariants directly after KeepSucc.
	se := fn.Block(b0).SuccEdge(0)
	pe := fn.Block(bJoin).PredEdge(0)
	if se.Block() != bJoin || se.Index() != 0 || pe.Block() != b0 || pe.Index() != 0 {
		t.Fatalf("broken Edge cross-link after KeepSucc: succ=%s pred=%s", se, pe)
	}

	// Cloning into a derived package packs ONLY the single live Phi operand!
	dst := pkg.Derive()
	clonedFB := fn.CloneInto(dst)
	if got := len(clonedFB.rec.args); got != 1 {
		t.Fatalf("CloneInto copied dead arena slots: len(args)=%d, want 1", got)
	}
	clonedFn := dst.ReplaceFunc(clonedFB)
	dst.Freeze()
	if got := clonedFn.Value(phi).ArgID(0); got != phiArgs[keepIdx] {
		t.Fatalf("cloned phi arg = v%d, want v%d", got, phiArgs[keepIdx])
	}
}

// TestVerifyAndFreezeRejectsMalformedUnreachableCallWithoutPanic verifies that
// VerifyAndFreeze (via Verify -> VerifyCalls) returns a clean error and leaves
// the package mutable — never panicking with index out of range — when an
// OpCall in an unreachable block carries an out-of-range arg ID, memory token
// ID, or operand slice window.
func TestVerifyAndFreezeRejectsMalformedUnreachableCallWithoutPanic(t *testing.T) {
	makePkgWithUnreachableCall := func() (*Package, *funcData, ssa.ValueID) {
		p := NewPackage("example.com/malformedcall", 8, 8)
		i64 := p.AddBasicType(TypeInt64)
		voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
		calleeSig := p.AddFuncType([]TypeID{i64}, nil, directive.CallConvGo, false)
		p.NewFunc("example.com/malformedcall.Callee", calleeSig)
		symCallee := p.AddSymbol("example.com/malformedcall.Callee")

		fb := p.NewFuncBuilder("example.com/malformedcall.Entry", voidSig)
		b0 := fb.AddBlock()
		bDead := fb.AddBlock() // unreachable block
		m0 := fb.InitMem()
		c1 := fb.AddConstInt(b0, i64, 1)
		fb.SetBlock(b0, Ret())

		_, callMem := fb.AddCall(bDead, m0, symCallee, nil, c1)
		fb.SetBlock(bDead, Unreachable())
		fn := p.AddFunc(fb)
		return p, fn.rec, callMem
	}

	t.Run("InvalidArgID", func(t *testing.T) {
		p, rec, callID := makePkgWithUnreachableCall()
		vd := &rec.values[callID]
		rec.args[vd.argOff] = ssa.ValueID(99)
		if err := p.VerifyAndFreeze(); err == nil {
			t.Fatal("VerifyAndFreeze accepted OpCall with out-of-range arg ValueID(99)")
		}
		if p.IsFrozen() {
			t.Fatal("failed VerifyAndFreeze must leave Package mutable")
		}
	})

	t.Run("InvalidMemTokenID", func(t *testing.T) {
		p, rec, callID := makePkgWithUnreachableCall()
		rec.values[callID].mem = ssa.ValueID(99)
		if err := p.VerifyAndFreeze(); err == nil {
			t.Fatal("VerifyAndFreeze accepted OpCall with out-of-range mem ValueID(99)")
		}
		if p.IsFrozen() {
			t.Fatal("failed VerifyAndFreeze must leave Package mutable")
		}
	})

	t.Run("InvalidOperandWindow", func(t *testing.T) {
		p, rec, callID := makePkgWithUnreachableCall()
		rec.values[callID].argOff = uint32(len(rec.args) + 10)
		if err := p.VerifyAndFreeze(); err == nil {
			t.Fatal("VerifyAndFreeze accepted OpCall with out-of-range argOff")
		}
		if p.IsFrozen() {
			t.Fatal("failed VerifyAndFreeze must leave Package mutable")
		}
	})
}

func TestOOPBlockAndValueMutatorsAndImmutabilityGuard(t *testing.T) {
	p := NewPackage("example.com/builders", 8, 8)
	i64 := p.AddBasicType(TypeInt64)
	boolT := p.AddBasicType(TypeBool)
	ptrI64 := p.AddPointerType(i64)
	ifaceT := p.AddInterfaceType("example.com/builders.I", nil)

	calleeSig := p.AddFuncType([]TypeID{ptrI64}, []TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("example.com/builders.Target", calleeSig)
	symSlot := p.AddSymbol("I.M")
	symTarget := p.AddSymbol("example.com/builders.Target")

	sig := p.AddFuncType([]TypeID{boolT, ifaceT}, []TypeID{i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/builders.Run", sig)
	b0 := fb.NewBlock()
	bLeft := fb.NewBlock()
	bRight := fb.NewBlock()
	bJoin := fb.NewBlock()

	mem0 := fb.Value(fb.InitMem())
	cond := fb.Param(0)
	ifc := fb.Param(1)
	b0.Set(If(cond, bLeft.BlockID(), bRight.BlockID()))

	// Left branch: OOP Block.AddMemOp + Value.Rewrite / SetFlags / AddFlags / ClearFlags / InsertBefore / SetArg.
	allocRes, memL1 := bLeft.AddMemOp(OpHeapAlloc, mem0.ID(), 0, 0, i64, []TypeID{ptrI64})
	callRes, memL2 := bLeft.AddMemOp(OpIfaceCall, memL1.ID(), 0, symSlot, 0, []TypeID{i64}, ifc)

	alloc := allocRes[0].Arg(0)
	alloc.Rewrite(OpAlloc, 0, false)
	alloc.SetFlags(FlagNoScan | FlagGuardedWPD)
	alloc.ClearFlags(FlagGuardedWPD)
	alloc.AddFlags(FlagDStack)

	call := callRes[0].Arg(0)
	recvPtr := call.InsertBefore(OpIfaceData, ptrI64, 0, 0, 0, ifc)
	call.Rewrite(OpCall, symTarget, false)
	call.SetArg(0, recvPtr.ID())
	bLeft.Set(Plain(bJoin.BlockID()))

	cZero := bRight.AddConstInt(i64, 0)
	bRight.Set(Plain(bJoin.BlockID()))

	// Join merges memory and result via OOP Block.AddPhi; Value.InsertMemAfter rewires both cleanly.
	_ = bJoin.AddPhi(p.MemType(), memL2.ID(), mem0.ID())
	joinVal := bJoin.AddPhi(i64, callRes[0].ID(), cZero.ID())
	bJoin.Set(Ret(joinVal.ID()))

	_ = mem0.InsertMemAfter(OpCoroAllocFrame, 32, 0, 0)
	_ = memL2.InsertMemAfter(OpCoroSuspend, 1, 0, 0, callRes[0].ID())

	fn := p.AddFunc(fb)
	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze failed after OOP Block/Value mutations: %v\n%s", err, fn.String())
	}
	if fn.BlockAt(0).BlockID() != b0.BlockID() || fn.BlockAt(3).BlockID() != bJoin.BlockID() {
		t.Fatal("Func.BlockAt returned unexpected block")
	}
	gotAlloc := fn.Value(alloc.ID())
	if !gotAlloc.IsNoScan() || !gotAlloc.UsesDStack() || gotAlloc.HasFlag(FlagGuardedWPD) {
		t.Fatalf("unexpected Value flags after SetFlags/ClearFlags/AddFlags: %#x", gotAlloc.Flags())
	}
	if gotAlloc.Block().BlockID() != bLeft.BlockID() {
		t.Fatalf("Value.Block() = %s, want %s", gotAlloc.Block(), bLeft)
	}

	// Committed/frozen Func's Value & Block handles MUST panic on any mutation attempt.
	assertPanics := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic on committed/frozen Func", name)
			}
		}()
		f()
	}
	assertPanics("Value.SetFlags", func() { gotAlloc.SetFlags(0) })
	assertPanics("Value.SetArg", func() { fn.Value(call.ID()).SetArg(0, recvPtr.ID()) })
	assertPanics("Block.Set", func() { fn.Block(bRight.BlockID()).Set(Ret(cZero.ID())) })
	// Even stale Value/Block handles saved BEFORE AddFunc MUST panic once committed!
	assertPanics("stale Value.AddFlags", func() { alloc.AddFlags(FlagNonNil) })
	assertPanics("stale Block.AddConstInt", func() { bRight.AddConstInt(i64, 1) })
}

func TestPackageVerifyDoesNotEagerlyPopulateDomCache(t *testing.T) {
	p := NewPackage("example.com/lazydom", 8, 8)
	i64 := p.AddBasicType(TypeInt64)
	sig := p.AddFuncType([]TypeID{i64}, []TypeID{i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/lazydom.Id", sig)
	b0 := fb.NewBlock()
	b0.Set(Ret(fb.Param(0)))
	fn := p.AddFunc(fb)

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze failed: %v", err)
	}
	if got := fn.rec.cachedDomTree(); got != nil {
		t.Fatalf("Package.VerifyAndFreeze eagerly populated domCache (%p); expected nil until DomTree() is queried", got)
	}
	dt1 := fn.DomTree()
	if dt1 == nil || fn.rec.cachedDomTree() != dt1 {
		t.Fatalf("first DomTree() call did not populate domCache")
	}
	if dt2 := fn.DomTree(); dt2 != dt1 {
		t.Fatalf("second DomTree() call returned %p, want cached %p", dt2, dt1)
	}
	// Release strong references so GC reclaims weak domCache/loopCache on frozen packages.
	_ = fn.Loops()
	dt1 = nil
	for range 4 {
		runtime.GC()
		if fn.rec.cachedDomTree() == nil && fn.rec.cachedLoops() == nil {
			break
		}
	}
	if fn.rec.cachedDomTree() != nil || fn.rec.cachedLoops() != nil {
		t.Fatalf("expected GC to reclaim weak dom/loop caches on idle frozen package")
	}
	if len(fn.DomTree().RPO()) != 1 {
		t.Fatalf("DomTree recomputation after GC reclamation failed")
	}

	// SummaryView returns the internal RawSummary without cloning.
	sumPkg := NewPackage("example.com/sumview", 8, 8)
	sumPkg.SetSummary(&RawSummary{PkgPath: "example.com/sumview"})
	sumPkg.Freeze()
	if sumPkg.SummaryView() == nil || sumPkg.SummaryView() != sumPkg.SummaryView() {
		t.Fatalf("SummaryView must return stable non-nil pointer without cloning")
	}
}
