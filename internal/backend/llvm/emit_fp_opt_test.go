package llvm

import (
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildNestedHeavyFPLoopCGU(spec *target.Spec, useStackAlloc bool) *lir.CGU {
	addrSize := spec.PtrSize()
	cgu := lir.NewCGU("nestedfp.test", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	arrT := cgu.AddArrayType(f64T, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "nestedfp.Step",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, {TypeID: f64T}},
			Results:  []lir.TypeID{f64T},
		},
		Linkage: lir.LinkExternal,
	})
	b0 := fn.AddBlock()
	bOutHdr := fn.AddBlock()
	bInHdr := fn.AddBlock()
	bInBody := fn.AddBlock()
	bOutLatch := fn.AddBlock()
	bExit := fn.AddBlock()

	base := fn.AddValue(b0, lir.OpParam, ptrT, 0, "p")
	dt := fn.AddValue(b0, lir.OpParam, f64T, 1, "dt")
	if useStackAlloc {
		base = fn.AddValue(b0, lir.OpStackAlloc, ptrT, int64(arrT), "local")
	}
	c0 := fn.AddValue(b0, lir.OpConstInt, i64T, 0, "")
	c1 := fn.AddValue(b0, lir.OpConstInt, i64T, 1, "")
	c5 := fn.AddValue(b0, lir.OpConstInt, i64T, 5, "")
	fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bOutHdr})

	iv := fn.AddValue(bOutHdr, lir.OpPhi, i64T, 0, "i")
	outCond := fn.AddValue(bOutHdr, lir.OpICmp, i1T, lir.ICmpSLT, "", iv, c5)
	fn.SetBlock(bOutHdr, lir.BlockIf, []ssa.ValueID{outCond}, []ssa.BlockID{bInHdr, bExit})

	jv := fn.AddValue(bInHdr, lir.OpPhi, i64T, 0, "j")
	inCond := fn.AddValue(bInHdr, lir.OpICmp, i1T, lir.ICmpSLT, "", jv, c5)
	fn.SetBlock(bInHdr, lir.BlockIf, []ssa.ValueID{inCond}, []ssa.BlockID{bInBody, bOutLatch})

	pi := fn.AddValue(bInBody, lir.OpGEP, ptrT, 8, "", base, iv)
	pj := fn.AddValue(bInBody, lir.OpGEP, ptrT, 8, "", base, jv)
	xi := fn.AddValue(bInBody, lir.OpLoad, f64T, 8, "", pi)
	xj := fn.AddValue(bInBody, lir.OpLoad, f64T, 8, "", pj)
	dx := fn.AddValue(bInBody, lir.OpFSub, f64T, 0, "", xi, xj)
	d2 := fn.AddValue(bInBody, lir.OpFMul, f64T, 0, "", dx, dx)
	s := fn.AddValue(bInBody, lir.OpFAdd, f64T, 0, "", d2, dt)
	inv := fn.AddValue(bInBody, lir.OpFDiv, f64T, 0, "", dt, s)
	u1 := fn.AddValue(bInBody, lir.OpFMul, f64T, 0, "", dx, inv)
	u2 := fn.AddValue(bInBody, lir.OpFSub, f64T, 0, "", xi, u1)
	_ = fn.AddValue(bInBody, lir.OpStore, voidT, 8, "", pi, u2)
	jvNext := fn.AddValue(bInBody, lir.OpIAdd, i64T, 0, "", jv, c1)
	fn.SetBlock(bInBody, lir.BlockPlain, nil, []ssa.BlockID{bInHdr})
	fn.SetValueArgs(jv, c0, jvNext)

	ivNext := fn.AddValue(bOutLatch, lir.OpIAdd, i64T, 0, "", iv, c1)
	fn.SetBlock(bOutLatch, lir.BlockPlain, nil, []ssa.BlockID{bOutHdr})
	fn.SetValueArgs(iv, c0, ivNext)

	res := fn.AddValue(bExit, lir.OpLoad, f64T, 8, "", base)
	fn.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{res}, nil)

	cgu.Freeze()
	return cgu
}

func TestO3NestedHeavyFPLoopNoUnroll(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	paramCGU := buildNestedHeavyFPLoopCGU(spec, false)
	if err := paramCGU.Verify(); err != nil {
		t.Fatalf("paramCGU.Verify: %v", err)
	}
	stackCGU := buildNestedHeavyFPLoopCGU(spec, true)
	if err := stackCGU.Verify(); err != nil {
		t.Fatalf("stackCGU.Verify: %v", err)
	}
	rt, err := resolveTarget(spec, paramCGU.AddrSize)
	if err != nil {
		t.Fatal(err)
	}

	// Non-alloca nested heavy-FP loop gets !llvm.loop unroll.disable at -O3 only.
	irO3, err := emitModuleIR(paramCGU, rt, backend.Options{Target: spec, OptLevel: backend.OptO3}, irCompat{}, nil)
	if err != nil {
		t.Fatalf("emitModuleIR O3: %v", err)
	}
	if !strings.Contains(irO3, `!llvm.loop !`) || !strings.Contains(irO3, `!"llvm.loop.unroll.disable"`) {
		t.Fatalf("expected !llvm.loop unroll.disable at -O3 for non-alloca nested heavy-FP loop:\n%s", irO3)
	}
	irO2, err := emitModuleIR(paramCGU, rt, backend.Options{Target: spec, OptLevel: backend.OptO2}, irCompat{}, nil)
	if err != nil {
		t.Fatalf("emitModuleIR O2: %v", err)
	}
	if strings.Contains(irO2, `llvm.loop.unroll.disable`) {
		t.Fatalf("did not expect llvm.loop.unroll.disable at -O2:\n%s", irO2)
	}

	// Stack-alloca nested heavy-FP loop must NOT disable unrolling (preserves SROA).
	irStackO3, err := emitModuleIR(stackCGU, rt, backend.Options{Target: spec, OptLevel: backend.OptO3}, irCompat{}, nil)
	if err != nil {
		t.Fatalf("emitModuleIR stack O3: %v", err)
	}
	if strings.Contains(irStackO3, `llvm.loop.unroll.disable`) {
		t.Fatalf("stack-alloca loop must remain unrollable for SROA:\n%s", irStackO3)
	}

	// Loop-carried pointer phi initialized from OpStackAlloc with cyclic GEP
	// back-edge must still detect stack origin and remain unrollable.
	phiStackCGU := buildNestedHeavyFPLoopStackPhiCGU(spec)
	if err := phiStackCGU.Verify(); err != nil {
		t.Fatalf("phiStackCGU.Verify: %v", err)
	}
	irPhiStackO3, err := emitModuleIR(phiStackCGU, rt, backend.Options{Target: spec, OptLevel: backend.OptO3}, irCompat{}, nil)
	if err != nil {
		t.Fatalf("emitModuleIR phiStack O3: %v", err)
	}
	if strings.Contains(irPhiStackO3, `llvm.loop.unroll.disable`) {
		t.Fatalf("stack-alloca pointer-phi loop must remain unrollable for SROA:\n%s", irPhiStackO3)
	}

	// Compile through clang (with and without DebugInfo) to confirm valid metadata.
	b, err := New(Config{TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if b.ClangPath() != "" {
		for _, dbg := range []bool{false, true} {
			if _, err := b.CompileCGU(paramCGU, backend.Options{
				Target:    spec,
				OptLevel:  backend.OptO3,
				DebugInfo: dbg,
			}); err != nil {
				t.Fatalf("CompileCGU(O3, debug=%v): %v", dbg, err)
			}
		}
	}
}

func buildNestedHeavyFPLoopStackPhiCGU(spec *target.Spec) *lir.CGU {
	addrSize := spec.PtrSize()
	cgu := lir.NewCGU("nestedfp.stackphi", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	arrT := cgu.AddArrayType(f64T, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "nestedfp.StackPhi",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: f64T}},
			Results:  []lir.TypeID{f64T},
		},
		Linkage: lir.LinkExternal,
	})
	b0 := fn.AddBlock()
	bOutHdr := fn.AddBlock()
	bInHdr := fn.AddBlock()
	bInBody := fn.AddBlock()
	bOutLatch := fn.AddBlock()
	bExit := fn.AddBlock()

	dt := fn.AddValue(b0, lir.OpParam, f64T, 0, "dt")
	local := fn.AddValue(b0, lir.OpStackAlloc, ptrT, int64(arrT), "local")
	c0 := fn.AddValue(b0, lir.OpConstInt, i64T, 0, "")
	c1 := fn.AddValue(b0, lir.OpConstInt, i64T, 1, "")
	c5 := fn.AddValue(b0, lir.OpConstInt, i64T, 5, "")
	fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bOutHdr})

	iv := fn.AddValue(bOutHdr, lir.OpPhi, i64T, 0, "i")
	outPtr := fn.AddValue(bOutHdr, lir.OpPhi, ptrT, 0, "pout")
	outCond := fn.AddValue(bOutHdr, lir.OpICmp, i1T, lir.ICmpSLT, "", iv, c5)
	fn.SetBlock(bOutHdr, lir.BlockIf, []ssa.ValueID{outCond}, []ssa.BlockID{bInHdr, bExit})

	jv := fn.AddValue(bInHdr, lir.OpPhi, i64T, 0, "j")
	inPtr := fn.AddValue(bInHdr, lir.OpPhi, ptrT, 0, "pin")
	inCond := fn.AddValue(bInHdr, lir.OpICmp, i1T, lir.ICmpSLT, "", jv, c5)
	fn.SetBlock(bInHdr, lir.BlockIf, []ssa.ValueID{inCond}, []ssa.BlockID{bInBody, bOutLatch})

	xi := fn.AddValue(bInBody, lir.OpLoad, f64T, 8, "", outPtr)
	xj := fn.AddValue(bInBody, lir.OpLoad, f64T, 8, "", inPtr)
	dx := fn.AddValue(bInBody, lir.OpFSub, f64T, 0, "", xi, xj)
	d2 := fn.AddValue(bInBody, lir.OpFMul, f64T, 0, "", dx, dx)
	s := fn.AddValue(bInBody, lir.OpFAdd, f64T, 0, "", d2, dt)
	inv := fn.AddValue(bInBody, lir.OpFDiv, f64T, 0, "", dt, s)
	u1 := fn.AddValue(bInBody, lir.OpFMul, f64T, 0, "", dx, inv)
	u2 := fn.AddValue(bInBody, lir.OpFSub, f64T, 0, "", xi, u1)
	_ = fn.AddValue(bInBody, lir.OpStore, voidT, 8, "", inPtr, u2)
	jvNext := fn.AddValue(bInBody, lir.OpIAdd, i64T, 0, "", jv, c1)
	inPtrNext := fn.AddValue(bInBody, lir.OpGEP, ptrT, 8, "", inPtr, c1)
	fn.SetBlock(bInBody, lir.BlockPlain, nil, []ssa.BlockID{bInHdr})
	fn.SetValueArgs(jv, c0, jvNext)
	fn.SetValueArgs(inPtr, outPtr, inPtrNext)

	ivNext := fn.AddValue(bOutLatch, lir.OpIAdd, i64T, 0, "", iv, c1)
	outPtrNext := fn.AddValue(bOutLatch, lir.OpGEP, ptrT, 8, "", outPtr, c1)
	fn.SetBlock(bOutLatch, lir.BlockPlain, nil, []ssa.BlockID{bOutHdr})
	fn.SetValueArgs(iv, c0, ivNext)
	fn.SetValueArgs(outPtr, local, outPtrNext)

	res := fn.AddValue(bExit, lir.OpLoad, f64T, 8, "", local)
	fn.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{res}, nil)

	cgu.Freeze()
	return cgu
}

func TestLoopFPReductionFMADeterminism(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("fpopt.det", spec.PtrSize())
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "fpopt.SharedPhis",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i64T}, {TypeID: f64T}, {TypeID: f64T}},
			Results:  []lir.TypeID{f64T},
		},
		Linkage: lir.LinkExternal,
	})
	b0 := fn.AddBlock()
	bHdr := fn.AddBlock()
	bBody := fn.AddBlock()
	bExit := fn.AddBlock()

	n := fn.AddValue(b0, lir.OpParam, i64T, 0, "n")
	a := fn.AddValue(b0, lir.OpParam, f64T, 1, "a")
	bv := fn.AddValue(b0, lir.OpParam, f64T, 2, "b")
	c0 := fn.AddValue(b0, lir.OpConstInt, i64T, 0, "")
	c1 := fn.AddValue(b0, lir.OpConstInt, i64T, 1, "")
	f0 := fn.AddValue(b0, lir.OpConstFloat, f64T, 0, "")
	fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bHdr})

	iv := fn.AddValue(bHdr, lir.OpPhi, i64T, 0, "i")
	acc1 := fn.AddValue(bHdr, lir.OpPhi, f64T, 0, "acc1")
	acc2 := fn.AddValue(bHdr, lir.OpPhi, f64T, 0, "acc2")
	cond := fn.AddValue(bHdr, lir.OpICmp, i1T, lir.ICmpSLT, "", iv, n)
	fn.SetBlock(bHdr, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bBody, bExit})

	// Shared update node feeding both acc1 and acc2 back-edges.
	shared := fn.AddValue(bBody, lir.OpLLVMIntrinsic, f64T, 0, "llvm.fmuladd.f64", a, bv, acc1)
	acc2Next := fn.AddValue(bBody, lir.OpLLVMIntrinsic, f64T, 0, "llvm.fmuladd.f64", a, bv, shared)
	ivNext := fn.AddValue(bBody, lir.OpIAdd, i64T, 0, "", iv, c1)
	fn.SetBlock(bBody, lir.BlockPlain, nil, []ssa.BlockID{bHdr})
	fn.SetValueArgs(iv, c0, ivNext)
	fn.SetValueArgs(acc1, f0, shared)
	fn.SetValueArgs(acc2, f0, acc2Next)
	retVal := fn.AddValue(bExit, lir.OpFAdd, f64T, 0, "", acc1, acc2)
	fn.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{retVal}, nil)
	cgu.Freeze()
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	rt, err := resolveTarget(spec, cgu.AddrSize)
	if err != nil {
		t.Fatal(err)
	}
	wantIR, err := emitModuleIR(cgu, rt, backend.Options{Target: spec, OptLevel: backend.OptO2}, irCompat{}, nil)
	if err != nil {
		t.Fatalf("emitModuleIR: %v", err)
	}
	for i := range 20 {
		gotIR, err := emitModuleIR(cgu, rt, backend.Options{Target: spec, OptLevel: backend.OptO2}, irCompat{}, nil)
		if err != nil {
			t.Fatalf("emitModuleIR iter %d: %v", i, err)
		}
		if gotIR != wantIR {
			t.Fatalf("non-deterministic IR emission on iter %d", i)
		}
	}
}

func buildLoopFPReductionCGU(spec *target.Spec) *lir.CGU {
	addrSize := spec.PtrSize()
	cgu := lir.NewCGU("fpopt.test", addrSize)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)

	// 1. Loop-carried scalar FP phi reduction using llvm.fmuladd.f64 -> must split at O2/O3.
	fnLoop := cgu.AddFunc(lir.FuncSpec{
		Sym: "fpopt.LoopRed",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i64T}, {TypeID: f64T}, {TypeID: f64T}},
			Results:  []lir.TypeID{f64T},
		},
		Linkage: lir.LinkExternal,
	})
	b0 := fnLoop.AddBlock()
	bHdr := fnLoop.AddBlock()
	bBody := fnLoop.AddBlock()
	bExit := fnLoop.AddBlock()

	n := fnLoop.AddValue(b0, lir.OpParam, i64T, 0, "n")
	a := fnLoop.AddValue(b0, lir.OpParam, f64T, 1, "a")
	bv := fnLoop.AddValue(b0, lir.OpParam, f64T, 2, "b")
	c0 := fnLoop.AddValue(b0, lir.OpConstInt, i64T, 0, "")
	c1 := fnLoop.AddValue(b0, lir.OpConstInt, i64T, 1, "")
	f0 := fnLoop.AddValue(b0, lir.OpConstFloat, f64T, 0, "")
	fnLoop.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bHdr})

	iv := fnLoop.AddValue(bHdr, lir.OpPhi, i64T, 0, "i")
	acc := fnLoop.AddValue(bHdr, lir.OpPhi, f64T, 0, "acc")
	cond := fnLoop.AddValue(bHdr, lir.OpICmp, i1T, lir.ICmpSLT, "", iv, n)
	fnLoop.SetBlock(bHdr, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bBody, bExit})

	accNext := fnLoop.AddValue(bBody, lir.OpLLVMIntrinsic, f64T, 0, "llvm.fmuladd.f64", a, bv, acc)
	ivNext := fnLoop.AddValue(bBody, lir.OpIAdd, i64T, 0, "", iv, c1)
	fnLoop.SetBlock(bBody, lir.BlockPlain, nil, []ssa.BlockID{bHdr})
	fnLoop.SetValueArgs(iv, c0, ivNext)
	fnLoop.SetValueArgs(acc, f0, accNext)
	fnLoop.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{acc}, nil)

	// 2. Non-loop llvm.fmuladd.f64 -> must stay contracted as llvm.fmuladd.f64.
	fnStraight := cgu.AddFunc(lir.FuncSpec{
		Sym: "fpopt.StraightFMA",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: f64T}, {TypeID: f64T}, {TypeID: f64T}},
			Results:  []lir.TypeID{f64T},
		},
		Linkage: lir.LinkExternal,
	})
	sb0 := fnStraight.AddBlock()
	sa := fnStraight.AddValue(sb0, lir.OpParam, f64T, 0, "a")
	sb := fnStraight.AddValue(sb0, lir.OpParam, f64T, 1, "b")
	sc := fnStraight.AddValue(sb0, lir.OpParam, f64T, 2, "c")
	sres := fnStraight.AddValue(sb0, lir.OpLLVMIntrinsic, f64T, 0, "llvm.fmuladd.f64", sa, sb, sc)
	fnStraight.SetBlock(sb0, lir.BlockRet, []ssa.ValueID{sres}, nil)

	// 3. Loop-carried fmul+fadd with FlagContract -> must drop contract at O2/O3.
	fnContract := cgu.AddFunc(lir.FuncSpec{
		Sym: "fpopt.LoopContract",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i64T}, {TypeID: f64T}, {TypeID: f64T}},
			Results:  []lir.TypeID{f64T},
		},
		Linkage: lir.LinkExternal,
	})
	cb0 := fnContract.AddBlock()
	cbHdr := fnContract.AddBlock()
	cbBody := fnContract.AddBlock()
	cbExit := fnContract.AddBlock()

	cn := fnContract.AddValue(cb0, lir.OpParam, i64T, 0, "n")
	ca := fnContract.AddValue(cb0, lir.OpParam, f64T, 1, "a")
	cbv := fnContract.AddValue(cb0, lir.OpParam, f64T, 2, "b")
	cc0 := fnContract.AddValue(cb0, lir.OpConstInt, i64T, 0, "")
	cc1 := fnContract.AddValue(cb0, lir.OpConstInt, i64T, 1, "")
	cf0 := fnContract.AddValue(cb0, lir.OpConstFloat, f64T, 0, "")
	fnContract.SetBlock(cb0, lir.BlockPlain, nil, []ssa.BlockID{cbHdr})

	civ := fnContract.AddValue(cbHdr, lir.OpPhi, i64T, 0, "i")
	cacc := fnContract.AddValue(cbHdr, lir.OpPhi, f64T, 0, "acc")
	ccond := fnContract.AddValue(cbHdr, lir.OpICmp, i1T, lir.ICmpSLT, "", civ, cn)
	fnContract.SetBlock(cbHdr, lir.BlockIf, []ssa.ValueID{ccond}, []ssa.BlockID{cbBody, cbExit})

	cmul := fnContract.AddValue(cbBody, lir.OpFMul, f64T, 0, "", ca, cbv)
	fnContract.Value(cmul).AddFlags(FlagContract)
	caccNext := fnContract.AddValue(cbBody, lir.OpFAdd, f64T, 0, "", cacc, cmul)
	fnContract.Value(caccNext).AddFlags(FlagContract)
	civNext := fnContract.AddValue(cbBody, lir.OpIAdd, i64T, 0, "", civ, cc1)
	fnContract.SetBlock(cbBody, lir.BlockPlain, nil, []ssa.BlockID{cbHdr})
	fnContract.SetValueArgs(civ, cc0, civNext)
	fnContract.SetValueArgs(cacc, cf0, caccNext)
	fnContract.SetBlock(cbExit, lir.BlockRet, []ssa.ValueID{cacc}, nil)

	return cgu
}

func extractLLVMFuncBody(ir, sym string) string {
	marker := `@"` + sym + `"`
	idx := strings.Index(ir, marker)
	if idx < 0 {
		return ""
	}
	sub := ir[idx:]
	end := strings.Index(sub, "\n}\n")
	if end < 0 {
		return sub
	}
	return sub[:end+3]
}

func TestLoopFPReductionFMASplit(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := buildLoopFPReductionCGU(spec)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	rt, err := resolveTarget(spec, cgu.AddrSize)
	if err != nil {
		t.Fatal(err)
	}

	// At -O2, loop-carried FP reductions split fmuladd and drop contract;
	// straight-line fmuladd stays intact.
	irO2, err := emitModuleIR(cgu, rt, backend.Options{Target: spec, OptLevel: backend.OptO2}, irCompat{}, nil)
	if err != nil {
		t.Fatalf("emitModuleIR O2: %v", err)
	}
	loopBody := extractLLVMFuncBody(irO2, "fpopt.LoopRed")
	if strings.Contains(loopBody, "llvm.fmuladd.f64") {
		t.Errorf("fpopt.LoopRed at O2 should split llvm.fmuladd.f64:\n%s", loopBody)
	}
	if !strings.Contains(loopBody, " = fmul double ") || !strings.Contains(loopBody, " = fadd double ") {
		t.Errorf("fpopt.LoopRed at O2 expected plain fmul+fadd:\n%s", loopBody)
	}
	straightBody := extractLLVMFuncBody(irO2, "fpopt.StraightFMA")
	if !strings.Contains(straightBody, "llvm.fmuladd.f64") {
		t.Errorf("fpopt.StraightFMA at O2 should retain llvm.fmuladd.f64:\n%s", straightBody)
	}
	contractBody := extractLLVMFuncBody(irO2, "fpopt.LoopContract")
	if strings.Contains(contractBody, "contract") {
		t.Errorf("fpopt.LoopContract at O2 should drop contract on loop reduction:\n%s", contractBody)
	}

	// At -O0, loop reduction retains llvm.fmuladd.f64 untouched.
	irO0, err := emitModuleIR(cgu, rt, backend.Options{Target: spec, OptLevel: backend.OptO0}, irCompat{}, nil)
	if err != nil {
		t.Fatalf("emitModuleIR O0: %v", err)
	}
	loopBodyO0 := extractLLVMFuncBody(irO0, "fpopt.LoopRed")
	if !strings.Contains(loopBodyO0, "llvm.fmuladd.f64") {
		t.Errorf("fpopt.LoopRed at O0 should keep llvm.fmuladd.f64:\n%s", loopBodyO0)
	}
}

func buildExpF32FoldCGU(spec *target.Spec) *lir.CGU {
	addrSize := spec.PtrSize()
	cgu := lir.NewCGU("expfold.test", addrSize)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)

	cgu.AddFunc(lir.FuncSpec{
		Sym: "math.archExp",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: f64T}, {TypeID: ptrT}},
			Results:  []lir.TypeID{f64T},
		},
		Linkage: lir.LinkExternal,
	})

	// 1. Single-use float32(math.archExp(float64(x))) -> folds to __llgo.exp.f32.
	fnFold := cgu.AddFunc(lir.FuncSpec{
		Sym: "expfold.SingleUse",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: f32T}},
			Results:  []lir.TypeID{f32T},
		},
		Linkage: lir.LinkExternal,
	})
	b0 := fnFold.AddBlock()
	x := fnFold.AddValue(b0, lir.OpParam, f32T, 0, "x")
	ext := fnFold.AddValue(b0, lir.OpFPExt, f64T, 0, "", x)
	env := fnFold.AddValue(b0, lir.OpConstNull, ptrT, 0, "")
	call := fnFold.AddValue(b0, lir.OpCall, f64T, int64(lir.CCGo), "math.archExp", ext, env)
	trunc := fnFold.AddValue(b0, lir.OpFPTrunc, f32T, 0, "", call)
	fnFold.SetBlock(b0, lir.BlockRet, []ssa.ValueID{trunc}, nil)

	// 2. Multi-use math.archExp result -> must NOT fold.
	fnMulti := cgu.AddFunc(lir.FuncSpec{
		Sym: "expfold.MultiUse",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: f32T}},
			Results:  []lir.TypeID{f64T},
		},
		Linkage: lir.LinkExternal,
	})
	mb0 := fnMulti.AddBlock()
	mx := fnMulti.AddValue(mb0, lir.OpParam, f32T, 0, "x")
	mext := fnMulti.AddValue(mb0, lir.OpFPExt, f64T, 0, "", mx)
	menv := fnMulti.AddValue(mb0, lir.OpConstNull, ptrT, 0, "")
	mcall := fnMulti.AddValue(mb0, lir.OpCall, f64T, int64(lir.CCGo), "math.archExp", mext, menv)
	mtrunc := fnMulti.AddValue(mb0, lir.OpFPTrunc, f32T, 0, "", mcall)
	mext2 := fnMulti.AddValue(mb0, lir.OpFPExt, f64T, 0, "", mtrunc)
	msum := fnMulti.AddValue(mb0, lir.OpFAdd, f64T, 0, "", mcall, mext2)
	fnMulti.SetBlock(mb0, lir.BlockRet, []ssa.ValueID{msum}, nil)

	cgu.Freeze()
	return cgu
}

func TestExpF32FoldAndUnnamedSSA(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := buildExpF32FoldCGU(spec)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	rt, err := resolveTarget(spec, cgu.AddrSize)
	if err != nil {
		t.Fatal(err)
	}

	// O2/O3 (both named and unnamed SSA) fold SingleUse and keep MultiUse intact.
	for _, tc := range []struct {
		name    string
		lvl     backend.OptLevel
		unnamed bool
	}{
		{"O2_named", backend.OptO2, false},
		{"O2_unnamed", backend.OptO2, true},
		{"O3_unnamed", backend.OptO3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := backend.Options{Target: spec, OptLevel: tc.lvl}
			var ir string
			if tc.unnamed {
				ir, err = emitModuleIRUnnamed(cgu, rt, opts, irCompat{}, false, nil)
			} else {
				ir, err = emitModuleIR(cgu, rt, opts, irCompat{}, nil)
			}
			if err != nil {
				t.Fatalf("emitModuleIR: %v", err)
			}
			singleBody := extractLLVMFuncBody(ir, "expfold.SingleUse")
			if !strings.Contains(singleBody, `call float @"__llgo.exp.f32"`) {
				t.Errorf("SingleUse did not fold to __llgo.exp.f32:\n%s", singleBody)
			}
			if strings.Contains(singleBody, `math.archExp`) {
				t.Errorf("SingleUse still calls math.archExp:\n%s", singleBody)
			}
			multiBody := extractLLVMFuncBody(ir, "expfold.MultiUse")
			if !strings.Contains(multiBody, `math.archExp`) {
				t.Errorf("MultiUse should retain math.archExp:\n%s", multiBody)
			}
			if !strings.Contains(ir, `define private float @"__llgo.exp.f32"`) {
				t.Errorf("missing private __llgo.exp.f32 helper definition")
			}
			if !strings.Contains(ir, `%qnan = fadd float %x, %x`) {
				t.Errorf("__llgo.exp.f32 missing signaling-NaN quieting fadd")
			}
		})
	}

	// O0, Os, Oz must NOT fold.
	for _, lvl := range []backend.OptLevel{backend.OptO0, backend.OptOs, backend.OptOz} {
		ir, err := emitModuleIR(cgu, rt, backend.Options{Target: spec, OptLevel: lvl}, irCompat{}, nil)
		if err != nil {
			t.Fatalf("emitModuleIR %v: %v", lvl, err)
		}
		if strings.Contains(ir, `__llgo.exp.f32`) {
			t.Errorf("OptLevel %v should not emit __llgo.exp.f32", lvl)
		}
	}

	// Compile unnamed-SSA folded IR through clang if available to confirm valid LLVM IR.
	b, err := New(Config{TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if b.ClangPath() != "" {
		if _, err := b.CompileCGU(cgu, backend.Options{
			Target:   spec,
			OptLevel: backend.OptO3,
		}); err != nil {
			t.Fatalf("CompileCGU folded exp_f32 at O3: %v", err)
		}
	}
}
