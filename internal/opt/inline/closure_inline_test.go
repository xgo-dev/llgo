package inline_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func countOpInFunc(fn goir.Func, op goir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == op {
				n++
			}
		}
	}
	return n
}

func TestInlineLocalClosureInLoopAndElideDeadMakeClosure(t *testing.T) {
	pkg := goir.NewPackage("example.com/cloinl", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64)
	envStruct := pkg.AddStructType("", []goir.FieldDesc{{Name: "bias", TypeID: ptrI64}})
	envPtr := pkg.AddPointerType(envStruct)
	cloSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Closure body: func(v int64) int64 { return v + *env.bias }
	cfb := pkg.NewFuncBuilder("example.com/cloinl.LoopSum$func1", cloSig)
	cb0 := cfb.NewBlock()
	env := cb0.AddOp(goir.OpClosureEnv, envPtr, ssa.NoValue, 0, 0, 0)
	fa := cb0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, env.ID())
	cellPtr := cb0.AddOp(goir.OpLoad, ptrI64, cfb.InitMem(), 0, 0, 0, fa.ID())
	biasVal := cb0.AddOp(goir.OpLoad, i64, cfb.InitMem(), 0, 0, 0, cellPtr.ID())
	sumVal := cb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, cfb.Param(0), biasVal.ID())
	cb0.Set(goir.Ret(sumVal.ID()))
	pkg.AddFunc(cfb)
	symClo := pkg.AddSymbol("example.com/cloinl.LoopSum$func1")

	// Caller:
	//   biasCell := heapAlloc(int64); *biasCell = bias
	//   fn := makeClosure(LoopSum$func1, biasCell)
	//   for i := 0; i < n; i++ { sum += fn(i) }
	//   return sum
	callerSig := pkg.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/cloinl.LoopSum", callerSig)
	b0 := fb.NewBlock()
	bHdr := fb.NewBlock()
	bBody := fb.NewBlock()
	bExit := fb.NewBlock()

	cellRes, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	m2 := b0.AddOp(goir.OpStore, goir.TypeID(0), m1.ID(), 0, 0, 0, cellRes[0].ID(), fb.Param(1))
	cloRes, m3 := b0.AddMemOp(goir.OpMakeClosure, m2.ID(), 0, symClo, 0, []goir.TypeID{cloSig}, cellRes[0].ID())
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	b0.Set(goir.Plain(bHdr.BlockID()))

	phiI := bHdr.AddPhi(i64, c0.ID())
	phiSum := bHdr.AddPhi(i64, c0.ID())
	phiMem := bHdr.AddPhi(goir.TypeID(0), m3.ID())
	cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, phiI.ID(), fb.Param(0))
	bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

	callRes, mBody := bBody.AddMemOp(goir.OpCallIndirect, phiMem.ID(), 0, 0, 0, []goir.TypeID{i64}, cloRes[0].ID(), phiI.ID())
	nextSum := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, phiSum.ID(), callRes[0].ID())
	nextI := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, phiI.ID(), c1.ID())
	bBody.Set(goir.Plain(bHdr.BlockID()).WithEdgePhis(0,
		goir.PhiIncoming{Phi: phiI.ID(), Value: nextI.ID()},
		goir.PhiIncoming{Phi: phiSum.ID(), Value: nextSum.ID()},
		goir.PhiIncoming{Phi: phiMem.ID(), Value: mBody.ID()},
	))
	bExit.Set(goir.Ret(phiSum.ID()))
	pkg.AddFunc(fb)

	if err := pkg.Verify(); err != nil {
		t.Fatalf("initial Verify failed: %v", err)
	}
	if err := inline.Run(pkg, nil, inline.Options{}); err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("post-inline Verify failed: %v", err)
	}
	fn := pkg.Func("example.com/cloinl.LoopSum")
	if got := countOpInFunc(fn, goir.OpCallIndirect); got != 0 {
		t.Fatalf("expected OpCallIndirect inlined, got %d:\n%s", got, fn.String())
	}
	if got := countOpInFunc(fn, goir.OpMakeClosure); got != 0 {
		t.Fatalf("expected dead OpMakeClosure elided, got %d:\n%s", got, fn.String())
	}

	// Post-inline escape analysis should now demote biasCell from OpHeapAlloc to OpAlloc.
	if err := escape.Run(pkg, nil, escape.Options{}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("post-escape Verify failed: %v", err)
	}
	fn = pkg.Func("example.com/cloinl.LoopSum")
	if got := countOpInFunc(fn, goir.OpHeapAlloc); got != 0 {
		t.Fatalf("expected 0 OpHeapAlloc after inlining local closure + escape, got %d:\n%s", got, fn.String())
	}
}

func TestInlineLocalClosureKeepsEscapingMakeClosure(t *testing.T) {
	pkg := goir.NewPackage("example.com/clokeep", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	envStruct := pkg.AddStructType("", []goir.FieldDesc{{Name: "k", TypeID: ptrI64}})
	envPtr := pkg.AddPointerType(envStruct)
	cloSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	cfb := pkg.NewFuncBuilder("example.com/clokeep.CallAndReturn$func1", cloSig)
	cb0 := cfb.NewBlock()
	env := cb0.AddOp(goir.OpClosureEnv, envPtr, ssa.NoValue, 0, 0, 0)
	fa := cb0.AddOp(goir.OpFieldAddr, pkg.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, env.ID())
	cellPtr := cb0.AddOp(goir.OpLoad, ptrI64, cfb.InitMem(), 0, 0, 0, fa.ID())
	kVal := cb0.AddOp(goir.OpLoad, i64, cfb.InitMem(), 0, 0, 0, cellPtr.ID())
	sum := cb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, cfb.Param(0), kVal.ID())
	cb0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(cfb)
	symClo := pkg.AddSymbol("example.com/clokeep.CallAndReturn$func1")

	callerSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64, cloSig}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/clokeep.CallAndReturn", callerSig)
	b0 := fb.NewBlock()
	cellRes, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	m2 := b0.AddOp(goir.OpStore, goir.TypeID(0), m1.ID(), 0, 0, 0, cellRes[0].ID(), fb.Param(0))
	cloRes, m3 := b0.AddMemOp(goir.OpMakeClosure, m2.ID(), 0, symClo, 0, []goir.TypeID{cloSig}, cellRes[0].ID())
	callRes, _ := b0.AddMemOp(goir.OpCallIndirect, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, cloRes[0].ID(), fb.Param(0))
	b0.Set(goir.Ret(callRes[0].ID(), cloRes[0].ID()))
	pkg.AddFunc(fb)

	if err := inline.Run(pkg, nil, inline.Options{}); err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	fn := pkg.Func("example.com/clokeep.CallAndReturn")
	if got := countOpInFunc(fn, goir.OpCallIndirect); got != 0 {
		t.Fatalf("expected OpCallIndirect inlined, got %d", got)
	}
	if got := countOpInFunc(fn, goir.OpMakeClosure); got != 1 {
		t.Fatalf("escaping OpMakeClosure MUST be preserved, got %d:\n%s", got, fn.String())
	}
}

// TestBottomUpOrderIgnoresNonCalledFuncAddr ensures taking OpFuncAddr of a
// caller inside a callee (e.g. registering a callback) does not introduce a
// spurious cycle in bottomUpFuncOrder that breaks bottom-up transitive
// inlining (regression for runtime.gcCollect -> rtCurrentM -> tlsPtr).
func TestBottomUpOrderIgnoresNonCalledFuncAddr(t *testing.T) {
	pkg := goir.NewPackage("example.com/fnaddrorder", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	sinkSig := pkg.AddFuncType([]goir.TypeID{sig}, nil, directive.CallConvGo, false)

	// External sink that receives a function pointer.
	sfb := pkg.NewFuncBuilder("example.com/ext.Register", sinkSig)
	pkg.AddFunc(sfb)
	symRegister := pkg.AddSymbol("example.com/ext.Register")

	// Define Mid (0) -> Leaf (1) -> Caller (2) where Leaf takes OpFuncAddr(Caller).
	// If bottomUpFuncOrder wrongly adds an edge for non-called OpFuncAddr, DFS
	// from Mid visits Leaf -> Caller -> (cycle to Mid), placing Caller BEFORE Mid
	// in postorder so Caller inlines Mid before Mid inlines Leaf, leaving a live
	// call to Leaf inside Caller.
	symCaller := pkg.AddSymbol("example.com/fnaddrorder.Caller")
	symMid := pkg.AddSymbol("example.com/fnaddrorder.Mid")
	symLeaf := pkg.AddSymbol("example.com/fnaddrorder.Leaf")

	midFB := pkg.NewFuncBuilder("example.com/fnaddrorder.Mid", sig)
	mb0 := midFB.NewBlock()
	mRes, _ := mb0.AddMemOp(goir.OpCall, midFB.InitMem(), 0, symLeaf, 0, []goir.TypeID{i64}, midFB.Param(0))
	mb0.Set(goir.Ret(mRes[0].ID()))
	pkg.AddFunc(midFB)

	// Leaf takes OpFuncAddr(Caller) and passes it to ext.Register (never called
	// directly), then returns x + 1.
	leafFB := pkg.NewFuncBuilder("example.com/fnaddrorder.Leaf", sig)
	lb0 := leafFB.NewBlock()
	fa := lb0.AddOp(goir.OpFuncAddr, sig, ssa.NoValue, 0, symCaller, 0)
	_, _ = lb0.AddMemOp(goir.OpCall, leafFB.InitMem(), 0, symRegister, 0, nil, fa.ID())
	one := lb0.AddConstInt(i64, 1)
	inc := lb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, leafFB.Param(0), one.ID())
	lb0.Set(goir.Ret(inc.ID()))
	pkg.AddFunc(leafFB)

	callerFB := pkg.NewFuncBuilder("example.com/fnaddrorder.Caller", sig)
	cb0 := callerFB.NewBlock()
	cRes, _ := cb0.AddMemOp(goir.OpCall, callerFB.InitMem(), 0, symMid, 0, []goir.TypeID{i64}, callerFB.Param(0))
	cb0.Set(goir.Ret(cRes[0].ID()))
	pkg.AddFunc(callerFB)

	if err := pkg.Verify(); err != nil {
		t.Fatalf("initial Verify failed: %v", err)
	}
	if err := inline.Run(pkg, nil, inline.Options{}); err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("post-inline Verify failed: %v", err)
	}
	fn := pkg.Func("example.com/fnaddrorder.Caller")
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && (v.SymName() == "example.com/fnaddrorder.Leaf" || v.SymName() == "example.com/fnaddrorder.Mid") {
				t.Fatalf("Caller still has un-inlined call to %s:\n%s", v.SymName(), fn.String())
			}
		}
	}
}

// TestInlineClosureThroughNamedFuncConvert verifies that an indirect call to a
// local closure wrapped in a same-ABI named-func OpConvert (e.g. an iter.Seq[T]
// factory returning a closure) is unwrapped and inlined completely.
func TestInlineClosureThroughNamedFuncConvert(t *testing.T) {
	pkg := goir.NewPackage("example.com/namedconv", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	rawFnT := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	envT := pkg.AddStructType("", []goir.FieldDesc{{Name: "k", TypeID: i64}})
	envPtrT := pkg.AddPointerType(envT)
	i64PtrT := pkg.AddPointerType(i64)
	callerSig := pkg.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	symClo := pkg.AddSymbol("example.com/namedconv.Caller$func1")
	cloFB := pkg.NewFuncBuilder("example.com/namedconv.Caller$func1", rawFnT)
	cb0 := cloFB.NewBlock()
	env := cb0.AddOp(goir.OpClosureEnv, envPtrT, ssa.NoValue, 0, 0, 0)
	fAddr := cb0.AddOp(goir.OpFieldAddr, i64PtrT, ssa.NoValue, 0, 0, 0, env.ID())
	kVal := cb0.AddOp(goir.OpLoad, i64, cloFB.InitMem(), 0, 0, 0, fAddr.ID())
	sum := cb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, cloFB.Param(0), kVal.ID())
	cb0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(cloFB)

	callerFB := pkg.NewFuncBuilder("example.com/namedconv.Caller", callerSig)
	b0 := callerFB.NewBlock()
	clo, m1 := b0.AddMemOp(goir.OpMakeClosure, callerFB.InitMem(), 0, symClo, 0, []goir.TypeID{rawFnT}, callerFB.Param(1))
	conv := b0.AddOp(goir.OpConvert, rawFnT, ssa.NoValue, 0, 0, rawFnT, clo[0].ID())
	res, _ := b0.AddMemOp(goir.OpCallIndirect, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, conv.ID(), callerFB.Param(0))
	b0.Set(goir.Ret(res[0].ID()))
	pkg.AddFunc(callerFB)

	if err := pkg.Verify(); err != nil {
		t.Fatalf("initial Verify failed: %v", err)
	}
	if err := inline.Run(pkg, nil, inline.Options{}); err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("post-inline Verify failed: %v", err)
	}
	fn := pkg.Func("example.com/namedconv.Caller")
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpCallIndirect {
				t.Fatalf("Caller still has un-inlined OpCallIndirect through named func OpConvert:\n%s", fn.String())
			}
		}
	}
}
