package goir

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestFuncViewExposesMemoryDependencies(t *testing.T) {
	fn := &Func{
		Sym: "demo.memEdges",
		blocks: []Block{
			{id: 0, values: []ssa.ValueID{1, 2, 3, 4}},
		},
		args: []ssa.ValueID{1}, // shared operand slice [1]
	}
	fn.values = []Value{
		{ID: 0, Op: OpInvalid, fn: fn},
		{ID: 1, BlockID: 0, Op: OpParam, fn: fn},
		{ID: 2, BlockID: 0, Op: OpInitMem, fn: fn},
		{ID: 3, BlockID: 0, Op: OpLoad, Mem: 2, argOff: 0, argLen: 1, fn: fn},
		{ID: 4, BlockID: 0, Op: OpLoad, Mem: 3, argOff: 0, argLen: 1, fn: fn},
	}

	var view ssa.FuncView = fn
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
	orig := &Func{
		Sym: "demo.twoOps",
		blocks: []Block{
			{id: 0, values: []ssa.ValueID{1, 2, 3}, targets: []ssa.BlockID{0}},
		},
		args: []ssa.ValueID{1, 2}, // val2 owns args[0:1]={1}, val3 owns args[1:2]={2}
	}
	orig.values = []Value{
		{ID: 0, Op: OpInvalid, fn: orig},
		{ID: 1, BlockID: 0, Op: OpParam, fn: orig},
		{ID: 2, BlockID: 0, Op: OpNeg, argOff: 0, argLen: 1, fn: orig},
		{ID: 3, BlockID: 0, Op: OpNeg, argOff: 1, argLen: 1, fn: orig},
	}

	// Verify ArgID bounds checking prevents reading into the next instruction's operands.
	if got := orig.Value(2).ArgID(0); got != 1 {
		t.Fatalf("val2.ArgID(0) = %d, want 1", got)
	}
	assertPanics := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected out-of-range panic, did not panic", name)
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

	// Verify CloneInto binds an explicit derived target Package, keeps orig arenas
	// untouched, preserves sibling functions in dst, and supports rebinding SigID
	// to a signature that exists ONLY in dst.
	src := NewPackage("demo", 8, 8)
	_ = src.AddBasicType(TypeVoid)     // TypeID 0
	i32 := src.AddBasicType(TypeInt32) // TypeID 1
	i64 := src.AddBasicType(TypeInt64) // TypeID 2
	origSig := src.AddFuncType([]TypeID{i32}, []TypeID{i32}, directive.CallConvGo, false)
	orig.pkg = src
	orig.SigID = origSig
	src.AddFunc(orig)

	assertPanics("CloneInto(nil)", func() { _ = orig.CloneInto(nil) })

	dst := src.Derive()
	// Allocate a brand-new signature ONLY in dst (out of range in src.types!).
	newSigOnlyInDst := dst.AddFuncType([]TypeID{i64, i32}, []TypeID{i64}, directive.CallConvGo, false)
	if int(newSigOnlyInDst) < src.NumTypes() {
		t.Fatalf("newSigOnlyInDst (%d) must be out of range of src.NumTypes() (%d)", newSigOnlyInDst, src.NumTypes())
	}

	cloned := orig.CloneInto(dst)
	cloned.SigID = newSigOnlyInDst
	dst.ReplaceFunc(cloned)

	cloned.args[0] = 99
	cloned.blocks[0].values[0] = 77
	if got := orig.Value(2).ArgID(0); got != 1 {
		t.Fatalf("mutating cloned.args affected original: orig.Value(2).ArgID(0) = %d, want 1", got)
	}
	if got := orig.Block(0).ValueID(0); got != 1 {
		t.Fatalf("mutating cloned.blocks affected original: orig.Block(0).ValueID(0) = %d, want 1", got)
	}
	if got := cloned.Value(2).ArgID(0); got != 99 {
		t.Fatalf("cloned.Value(2).ArgID(0) = %d, want 99", got)
	}

	// Verify cloned.Sig() resolves against dst (never panicking on src's smaller type table)
	// and orig.Sig() remains bound to src and intact.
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

	// Reassigning a retrieved Type value handle cannot mutate src or dst type tables.
	sigCopy := cloned.Sig()
	sigCopy = dst.Type(0)
	_ = sigCopy
	if cloned.Sig().ID() != newSigOnlyInDst || cloned.Sig().ParamID(0) != i64 {
		t.Fatalf("reassigning local Type handle altered cloned.Sig(): id=%d", cloned.Sig().ID())
	}
}
