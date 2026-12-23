package llvm_test

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func assertContainsAll(t *testing.T, ir string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(ir, want) {
			t.Errorf("emitted LLVM IR missing %q\n--- IR ---\n%s", want, ir)
		}
	}
}
func buildArithmeticAndCastsCGU(addrSize int64) *lir.CGU {
	cgu := lir.NewCGU("arith.cgu", addrSize)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	f32 := cgu.AddType(lir.PhysF32, 4, 4)
	f64 := cgu.AddType(lir.PhysF64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	intPtrT := i64
	if addrSize == 4 {
		intPtrT = i32
	}

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.Arith$all",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{
				{TypeID: i64}, {TypeID: i64}, {TypeID: f64}, {TypeID: ptrT},
			},
			Results: []lir.TypeID{i64},
		},
		Linkage: lir.LinkExternal,
	})
	b0 := fn.AddBlock()
	a := fn.AddValue(b0, lir.OpParam, i64, 0, "")
	b := fn.AddValue(b0, lir.OpParam, i64, 1, "")
	x := fn.AddValue(b0, lir.OpParam, f64, 2, "")
	p := fn.AddValue(b0, lir.OpParam, ptrT, 3, "")

	c3 := fn.AddValue(b0, lir.OpConstInt, i64, 3, "")
	cOne := fn.AddValue(b0, lir.OpConstInt, i64, 1, "")
	cf32 := fn.AddValue(b0, lir.OpConstFloat, f32, int64(math.Float32bits(1.5)), "")
	cf64 := fn.AddValue(b0, lir.OpConstFloat, f64, int64(math.Float64bits(2.25)), "")
	_ = fn.AddValue(b0, lir.OpConstNull, ptrT, 0, "")
	_ = fn.AddValue(b0, lir.OpConstZero, i64, 0, "")
	_ = fn.AddValue(b0, lir.OpUndef, i32, 0, "")

	vAdd := fn.AddValue(b0, lir.OpIAdd, i64, 0, "", a, b)
	vSub := fn.AddValue(b0, lir.OpISub, i64, 0, "", vAdd, c3)
	vMul := fn.AddValue(b0, lir.OpIMul, i64, 0, "", vSub, c3)
	vSDiv := fn.AddValue(b0, lir.OpSDiv, i64, 0, "", vMul, c3)
	vUDiv := fn.AddValue(b0, lir.OpUDiv, i64, 0, "", vSDiv, c3)
	vSRem := fn.AddValue(b0, lir.OpSRem, i64, 0, "", vUDiv, c3)
	vURem := fn.AddValue(b0, lir.OpURem, i64, 0, "", vSRem, c3)
	vAnd := fn.AddValue(b0, lir.OpAnd, i64, 0, "", vURem, a)
	vOr := fn.AddValue(b0, lir.OpOr, i64, 0, "", vAnd, b)
	vXor := fn.AddValue(b0, lir.OpXor, i64, 0, "", vOr, cOne)
	vShl := fn.AddValue(b0, lir.OpShl, i64, 0, "", vXor, cOne)
	vLShr := fn.AddValue(b0, lir.OpLShr, i64, 0, "", vShl, cOne)
	vAShr := fn.AddValue(b0, lir.OpAShr, i64, 0, "", vLShr, cOne)

	// Floats & casts.
	f1 := fn.AddValue(b0, lir.OpFAdd, f64, 0, "", x, cf64)
	f2 := fn.AddValue(b0, lir.OpFSub, f64, 0, "", f1, cf64)
	f3 := fn.AddValue(b0, lir.OpFMul, f64, 0, "", f2, cf64)
	f4 := fn.AddValue(b0, lir.OpFDiv, f64, 0, "", f3, cf64)
	f5 := fn.AddValue(b0, lir.OpFNeg, f64, 0, "", f4)
	fTrunc := fn.AddValue(b0, lir.OpFPTrunc, f32, 0, "", f5)
	fSum32 := fn.AddValue(b0, lir.OpFAdd, f32, 0, "", fTrunc, cf32)
	fExt := fn.AddValue(b0, lir.OpFPExt, f64, 0, "", fSum32)

	si := fn.AddValue(b0, lir.OpFPToSI, i32, 0, "", fExt)
	ui := fn.AddValue(b0, lir.OpFPToUI, i32, 0, "", fExt)
	fFromSI := fn.AddValue(b0, lir.OpSIToFP, f64, 0, "", si)
	fFromUI := fn.AddValue(b0, lir.OpUIToFP, f64, 0, "", ui)
	fCmp := fn.AddValue(b0, lir.OpFCmp, i1, int64(llvm.FCmpOLT), "", fFromSI, fFromUI)

	sExt := fn.AddValue(b0, lir.OpSExt, i64, 0, "", si)
	zExt := fn.AddValue(b0, lir.OpZExt, i64, 0, "", ui)
	tr := fn.AddValue(b0, lir.OpTrunc, i32, 0, "", vAShr)
	bc := fn.AddValue(b0, lir.OpBitCast, f32, 0, "", tr)
	bcBack := fn.AddValue(b0, lir.OpBitCast, i32, 0, "", bc)
	bcExt := fn.AddValue(b0, lir.OpZExt, i64, 0, "", bcBack)

	pInt := fn.AddValue(b0, lir.OpPtrToInt, intPtrT, 0, "", p)
	_ = fn.AddValue(b0, lir.OpIntToPtr, ptrT, 0, "", pInt)
	iCmp := fn.AddValue(b0, lir.OpICmp, i1, int64(llvm.ICmpSGT), "", sExt, zExt)
	cond := fn.AddValue(b0, lir.OpXor, i1, 0, "", iCmp, fCmp)
	sel := fn.AddValue(b0, lir.OpSelect, i64, 0, "", cond, bcExt, vAShr)

	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{sel}, nil)
	return cgu
}

func TestArithmeticCastsComparisonsAndSatFPToUI(t *testing.T) {
	cgu := buildArithmeticAndCastsCGU(8)
	ir, err := llvm.EmitIR(cgu, backend.Options{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
	})
	if err != nil {
		t.Fatalf("EmitIR failed: %v", err)
	}
	assertContainsAll(t, ir,
		`define i64 @"pkg.Arith$all"(i64 %p0, i64 %p1, double %p2, ptr %p3)`,
		"add i64", "sub i64", "mul i64", "sdiv i64", "udiv i64", "srem i64", "urem i64",
		"and i64", "or i64", "xor i64", "shl i64", "lshr i64", "ashr i64",
		"fadd double", "fsub double", "fmul double", "fdiv double", "fneg double",
		"fptrunc double", "fpext float", "fptosi double", "fptoui double",
		"sitofp i32", "uitofp i32", "fcmp olt double", "icmp sgt i64",
		"sext i32", "zext i32", "trunc i64", "bitcast i32", "ptrtoint ptr", "inttoptr i64",
		"select i1",
		"0x3FF8000000000000", // float32(1.5) in LLVM double-hex syntax
		"0x4002000000000000", // float64(2.25)
	)

	// Verify FloatToUint32Sat lowers OpFPToUI to @llvm.fptoui.sat.i32.f64.
	irSat, err := llvm.EmitIR(cgu, backend.Options{
		Target:           &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		FloatToUint32Sat: true,
	})
	if err != nil {
		t.Fatalf("EmitIR(FloatToUint32Sat) failed: %v", err)
	}
	assertContainsAll(t, irSat,
		`call i32 @"llvm.fptoui.sat.i32.f64"(double`,
		`declare i32 @"llvm.fptoui.sat.i32.f64"(double)`,
	)
}

func buildControlFlowAndMultiRetCGU(addrSize int64) *lir.CGU {
	cgu := lir.NewCGU("cfg.cgu", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	pairT := cgu.AddStructType(16, 8, false, i64, i1)

	pairFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.DivModFlag",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64}},
			Results: []lir.TypeID{i64, i1},
		},
		Linkage: lir.LinkInternal,
	})
	pb0 := pairFn.AddBlock()
	px := pairFn.AddValue(pb0, lir.OpParam, i64, 0, "")
	pZero := pairFn.AddValue(pb0, lir.OpConstInt, i64, 0, "")
	pPos := pairFn.AddValue(pb0, lir.OpICmp, i1, int64(llvm.ICmpSGT), "", px, pZero)
	pairFn.SetBlock(pb0, lir.BlockRet, []ssa.ValueID{px, pPos}, nil)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.LoopSwitch$resume",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i32}, {TypeID: i64}},
			Results: []lir.TypeID{i64},
		},
	})
	bEntry := fn.AddBlock()
	bSwDef := fn.AddBlock()
	bSwCase1 := fn.AddBlock()
	bSwCase2 := fn.AddBlock()
	bMerge := fn.AddBlock()
	bLoop := fn.AddBlock()
	bLoopBody := fn.AddBlock()
	bDone := fn.AddBlock()
	bDead := fn.AddBlock()

	tag := fn.AddValue(bEntry, lir.OpParam, i32, 0, "")
	limit := fn.AddValue(bEntry, lir.OpParam, i64, 1, "")
	accSlot := fn.AddValue(bEntry, lir.OpStackAlloc, ptrT, 8, "")
	fn.SetBlock(bEntry, lir.BlockSwitch, []ssa.ValueID{tag}, []ssa.BlockID{bSwDef, bSwCase1, bSwCase2}, 1, 2)

	c0 := fn.AddValue(bSwDef, lir.OpConstInt, i64, 0, "")
	fn.SetBlock(bSwDef, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	c10 := fn.AddValue(bSwCase1, lir.OpConstInt, i64, 10, "")
	// Non-entry static OpStackAlloc MUST be hoisted to entry:.
	hoistSlot := fn.AddValue(bSwCase1, lir.OpStackAlloc, ptrT, 8, "")
	_ = fn.AddValue(bSwCase1, lir.OpStore, voidT, 8, "", hoistSlot, c10)
	loaded := fn.AddValue(bSwCase1, lir.OpLoad, i64, 8, "", hoistSlot)
	fn.SetBlock(bSwCase1, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	pairCall := fn.AddValue(bSwCase2, lir.OpCall, pairT, 0, "pkg.DivModFlag", limit)
	pairVal := fn.AddValue(bSwCase2, lir.OpSelectN, i64, 0, "", pairCall)
	pairFlag := fn.AddValue(bSwCase2, lir.OpSelectN, i1, 1, "", pairCall)
	rebuilt := fn.AddValue(bSwCase2, lir.OpInsertValue, pairT, 0, "", pairCall, pairVal)
	rebuilt = fn.AddValue(bSwCase2, lir.OpInsertValue, pairT, 1, "", rebuilt, pairFlag)
	pairVal2 := fn.AddValue(bSwCase2, lir.OpSelectN, i64, 0, "", rebuilt)
	fn.SetBlock(bSwCase2, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	// OpPhi strictly at start of bMerge.
	seed := fn.AddValue(bMerge, lir.OpPhi, i64, 0, "", c0, loaded, pairVal2)
	cOne := fn.AddValue(bMerge, lir.OpConstInt, i64, 1, "")
	_ = fn.AddValue(bMerge, lir.OpStore, voidT, 8, "", accSlot, seed)
	fn.SetBlock(bMerge, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

	// Wire loop back-edge before creating loop-header OpPhi (forward-referencing next).
	fn.SetBlock(bLoopBody, lir.BlockPlain, nil, []ssa.BlockID{bLoop})
	nextID := ssa.ValueID(fn.NumValues() + 2)
	cur := fn.AddValue(bLoop, lir.OpPhi, i64, 0, "", seed, nextID)
	lt := fn.AddValue(bLoop, lir.OpICmp, i1, int64(llvm.ICmpSLT), "", cur, limit)
	fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{lt}, []ssa.BlockID{bLoopBody, bDone})

	next := fn.AddValue(bLoopBody, lir.OpIAdd, i64, 0, "", cur, cOne)
	if next != nextID {
		panic("unexpected SSA ValueID layout in loop test fixture")
	}
	_ = fn.AddValue(bLoopBody, lir.OpStore, voidT, 8, "", accSlot, next)

	fn.SetBlock(bDone, lir.BlockRet, []ssa.ValueID{cur}, nil)
	fn.SetBlock(bDead, lir.BlockUnreachable, nil, nil)

	return cgu
}

func TestControlFlowSwitchPhiMultiRetAndHoistedAlloca(t *testing.T) {
	cgu := buildControlFlowAndMultiRetCGU(8)
	ir, err := llvm.EmitIR(cgu, backend.Options{
		Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
	})
	if err != nil {
		t.Fatalf("EmitIR failed: %v", err)
	}
	assertContainsAll(t, ir,
		`define internal { i64, i1 } @"pkg.DivModFlag"(i64 %p0)`,
		`insertvalue { i64, i1 } poison, i64 %p0, 0`,
		`ret { i64, i1 }`,
		`define i64 @"pkg.LoopSwitch$resume"(i32 %p0, i64 %p1)`,
		`switch i32 %p0, label %b1 [`,
		`i32 1, label %b2`,
		`i32 2, label %b3`,
		`extractvalue { i64, i1 }`,
		`phi i64 [ 0, %b1 ], [`,
		`unreachable`,
	)

	// Verify OpPhi appears immediately after b4: (before the add instruction in b4).
	b4Idx := strings.Index(ir, "b4:\n")
	if b4Idx < 0 {
		t.Fatalf("missing b4 label in IR:\n%s", ir)
	}
	afterB4 := ir[b4Idx+len("b4:\n"):]
	firstLine, _, _ := strings.Cut(afterB4, "\n")
	if !strings.Contains(firstLine, " = phi i64 ") {
		t.Fatalf("expected OpPhi to be first instruction in b4, got %q", firstLine)
	}

	// Verify loop-header OpPhi in b5 has forward reference to %v<next> from %b6.
	b5Idx := strings.Index(ir, "b5:\n")
	if b5Idx < 0 {
		t.Fatalf("missing b5 label in IR:\n%s", ir)
	}
	afterB5 := ir[b5Idx+len("b5:\n"):]
	firstB5Line, _, _ := strings.Cut(afterB5, "\n")
	if !strings.Contains(firstB5Line, " = phi i64 ") || !strings.Contains(firstB5Line, "%b6 ]") {
		t.Fatalf("expected loop-header OpPhi with back-edge %%b6 at start of b5, got %q", firstB5Line)
	}

	// Verify hoisted OpStackAlloc from b2 appears in entry: (before b1:).
	entryIdx := strings.Index(ir, "define i64 @\"pkg.LoopSwitch$resume\"")
	b1Idx := strings.Index(ir[entryIdx:], "\nb1:\n")
	entryBlock := ir[entryIdx : entryIdx+b1Idx]
	if strings.Count(entryBlock, "= alloca [8 x i8], align 8") != 2 {
		t.Fatalf("expected both static OpStackAlloc instructions hoisted into entry:, got:\n%s", entryBlock)
	}
}

func buildStructsGEPAndBulkMemCGU(addrSize int64) *lir.CGU {
	cgu := lir.NewCGU("mem.cgu", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	arr4 := cgu.AddArrayType(i64, 4)
	recT := cgu.AddStructType(16, 8, false, i32, i64)
	packedT := cgu.AddStructType(9, 1, true, i8, i64)
	_ = arr4
	_ = packedT

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.MemOps",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: i64}},
			Results: []lir.TypeID{i64},
		},
	})
	b0 := fn.AddBlock()
	dst := fn.AddValue(b0, lir.OpParam, ptrT, 0, "")
	src := fn.AddValue(b0, lir.OpParam, ptrT, 1, "")
	idx := fn.AddValue(b0, lir.OpParam, i64, 2, "")
	nBytes := fn.AddValue(b0, lir.OpConstInt, i64, 32, "")
	zero8 := fn.AddValue(b0, lir.OpConstInt, i8, 0, "")
	c0 := fn.AddValue(b0, lir.OpConstInt, i32, 0, "")
	c1 := fn.AddValue(b0, lir.OpConstInt, i32, 1, "")

	_ = fn.AddValue(b0, lir.OpMemcpy, voidT, 8, "", dst, src, nBytes)
	_ = fn.AddValue(b0, lir.OpMemmove, voidT, 8, "", dst, src, nBytes)
	_ = fn.AddValue(b0, lir.OpMemset, voidT, 8, "", src, zero8, nBytes)

	// Byte-stride GEP (stride 8) + volatile load.
	elemPtr := fn.AddValue(b0, lir.OpGEP, ptrT, 8, "", dst, idx)
	fn.Value(elemPtr).Flags = llvm.FlagInBounds
	vElem := fn.AddValue(b0, lir.OpLoad, i64, 8, "", elemPtr)
	fn.Value(vElem).Flags = llvm.FlagVolatile

	// Typed struct GEP to field 1 of recT.
	typedPtr := fn.AddValue(b0, lir.OpGEP, ptrT, int64(recT), "", dst, c0, c1)
	fn.Value(typedPtr).Flags = llvm.FlagInBounds | llvm.FlagTypedGEP
	vTyped := fn.AddValue(b0, lir.OpLoad, i64, 8, "", typedPtr)

	// FieldPtr by byte offset 8 + volatile store.
	fp := fn.AddValue(b0, lir.OpFieldPtr, ptrT, 8, "", dst)
	fn.Value(fp).Flags = llvm.FlagInBounds
	sum := fn.AddValue(b0, lir.OpIAdd, i64, 0, "", vElem, vTyped)
	st := fn.AddValue(b0, lir.OpStore, voidT, 8, "", fp, sum)
	fn.Value(st).Flags = llvm.FlagVolatile

	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{sum}, nil)
	return cgu
}

func TestStructsArraysGEPAndBulkMemory(t *testing.T) {
	cgu := buildStructsGEPAndBulkMemCGU(8)
	ir, err := llvm.EmitIR(cgu, backend.Options{
		Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
	})
	if err != nil {
		t.Fatalf("EmitIR failed: %v", err)
	}
	assertContainsAll(t, ir,
		`call void @"llvm.memcpy.p0.p0.i64"(ptr align 8 %p0, ptr align 8 %p1, i64 32, i1 false)`,
		`call void @"llvm.memmove.p0.p0.i64"(ptr align 8 %p0, ptr align 8 %p1, i64 32, i1 false)`,
		`call void @"llvm.memset.p0.i64"(ptr align 8 %p1, i8 0, i64 32, i1 false)`,
		`getelementptr inbounds i64, ptr %p0, i64 %p2`,
		`load volatile i64, ptr`,
		`getelementptr inbounds { i32, i64 }, ptr %p0, i32 0, i32 1`,
		`getelementptr inbounds i8, ptr %p0, i64 8`,
		`store volatile i64`,
		`declare void @"llvm.memcpy.p0.p0.i64"(ptr, ptr, i64, i1 immarg)`,
		`declare void @"llvm.memmove.p0.p0.i64"(ptr, ptr, i64, i1 immarg)`,
		`declare void @"llvm.memset.p0.i64"(ptr, i8, i64, i1 immarg)`,
	)
}

func buildGlobalsTLSAndRelocsCGU(addrSize int64) *lir.CGU {
	cgu := lir.NewCGU("globals.cgu", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	str6 := cgu.AddArrayType(i8, 6)
	tbl24 := cgu.AddArrayType(i8, 4+4+addrSize)

	var num4 [4]byte
	binary.LittleEndian.PutUint32(num4[:], 0x11223344)

	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     "pkg.zeroCounter",
			TypeID:  i64,
			Linkage: lir.LinkInternal,
			Align:   8,
		},
		lir.Global{
			Sym:     "pkg.helloStr",
			TypeID:  str6,
			Linkage: lir.LinkPrivate,
			Const:   true,
			Align:   1,
			Data:    []byte("hello\x00"),
		},
		lir.Global{
			Sym:      "runtime.tlsGD",
			TypeID:   ptrT,
			Linkage:  lir.LinkExternal,
			Vis:      lir.VisHidden,
			TLSModel: lir.TLSGeneralDynamic,
			Align:    int32(addrSize),
		},
		lir.Global{
			Sym:      "runtime.tlsIE",
			TypeID:   i64,
			Linkage:  lir.LinkInternal,
			TLSModel: lir.TLSInitialExec,
			Align:    8,
		},
		lir.Global{
			Sym:      "runtime.tlsLE",
			TypeID:   i32,
			Linkage:  lir.LinkInternal,
			TLSModel: lir.TLSLocalExec,
			Align:    4,
		},
		lir.Global{
			Sym:     "pkg.magic32",
			TypeID:  i32,
			Linkage: lir.LinkOnceODR,
			Const:   true,
			Align:   4,
			Data:    num4[:],
		},
		lir.Global{
			Sym:     "pkg.relocTable",
			TypeID:  tbl24,
			Linkage: lir.LinkWeak,
			Const:   true,
			Align:   int32(addrSize),
			Data:    append([]byte("HDR!"), make([]byte, 4+addrSize)...),
			Relocs: []lir.Reloc{
				{Offset: 4, Sym: "pkg.zeroCounter", Addend: 0, Kind: llvm.RelocRel32},
				{Offset: 8, Sym: "pkg.helloStr", Addend: 2, Kind: llvm.RelocAbsPtr},
			},
		},
	)

	ctor := cgu.AddFunc(lir.FuncSpec{
		Sym:     "pkg.initCtor",
		Linkage: lir.LinkInternal,
		Section: lir.SectionAttr{Kind: 2, Priority: 65535},
	})
	cb0 := ctor.AddBlock()
	pTbl := ctor.AddValue(cb0, lir.OpSymAddr, ptrT, 0, "pkg.relocTable")
	pExt := ctor.AddValue(cb0, lir.OpSymAddr, ptrT, 0, "ext.ExternalGlobal")
	_ = ctor.AddValue(cb0, lir.OpStore, voidT, addrSize, "", pExt, pTbl)
	ctor.SetBlock(cb0, lir.BlockRet, nil, nil)

	return cgu
}

func TestGlobalsDataRelocsTLSAndCtors(t *testing.T) {
	cgu := buildGlobalsTLSAndRelocsCGU(8)
	ir1, err := llvm.EmitIR(cgu, backend.Options{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
	})
	if err != nil {
		t.Fatalf("EmitIR failed: %v", err)
	}
	ir2, err := llvm.EmitIR(cgu, backend.Options{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
	})
	if err != nil {
		t.Fatalf("EmitIR #2 failed: %v", err)
	}
	if ir1 != ir2 {
		t.Fatal("EmitIR output is not deterministic across identical invocations")
	}

	assertContainsAll(t, ir1,
		`@"pkg.zeroCounter" = internal global i64 zeroinitializer, align 8`,
		`@"pkg.helloStr" = private constant [6 x i8] c"hello\00", align 1`,
		`@"runtime.tlsGD" = hidden thread_local global ptr zeroinitializer, align 8`,
		`@"runtime.tlsIE" = internal thread_local(initialexec) global i64 zeroinitializer, align 8`,
		`@"runtime.tlsLE" = internal thread_local(localexec) global i32 zeroinitializer, align 4`,
		`@"pkg.magic32" = linkonce_odr constant i32 287454020, align 4`,
		`@"pkg.relocTable" = weak constant <{ [4 x i8], i32, ptr }> <{ [4 x i8] c"HDR!", i32 trunc (i64 sub (i64 ptrtoint (ptr @"pkg.zeroCounter" to i64), i64 ptrtoint (ptr getelementptr (i8, ptr @"pkg.relocTable", i64 4) to i64)) to i32), ptr getelementptr (i8, ptr @"pkg.helloStr", i64 2) }>, align 8`,
		`@llvm.global_ctors = appending global [1 x { i32, ptr, ptr }] [{ i32, ptr, ptr } { i32 65535, ptr @"pkg.initCtor", ptr null }]`,
		`@"ext.ExternalGlobal" = external global i8`,
	)
}

func buildCallingConvAttrsAndEHCGU(addrSize int64) *lir.CGU {
	cgu := lir.NewCGU("eh.cgu", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)

	// External throwing declaration.
	_ = cgu.AddFunc(lir.FuncSpec{
		Sym: "ext.MayThrow",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64}},
			Results: []lir.TypeID{i64},
		},
		Linkage: lir.LinkExternal,
	})

	// PreserveMost cold helper with parameter attributes.
	slow := cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.slowPath",
		Sig: lir.FuncSig{
			CallConv: lir.CCPreserveMost,
			Params: []lir.ParamSpec{
				{TypeID: ptrT, Attr: lir.ParamSRet},
				{TypeID: ptrT, Attr: lir.ParamByVal, ByValSize: 16},
				{TypeID: ptrT, Attr: lir.ParamNoCapture | lir.ParamReadOnly},
				{TypeID: ptrT, Attr: lir.ParamSwiftSelf},
			},
		},
		Linkage: lir.LinkInternal,
		Attr:    lir.AttrCold | lir.AttrNoInline | lir.AttrNoUnwind | lir.AttrPreserveFP,
	})
	sb0 := slow.AddBlock()
	slow.SetBlock(sb0, lir.BlockRet, nil, nil)

	// Function with BlockInvoke + OpLandingPad (PhysPtr form) + OpResume + OpCallIndirect.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.WithEH",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
		Platform: lir.PlatformAttr{
			WasmExportName: "with_eh",
		},
	})
	b0 := fn.AddBlock()
	bNorm := fn.AddBlock()
	bUnw := fn.AddBlock()

	x := fn.AddValue(b0, lir.OpParam, i64, 0, "")
	cb := fn.AddValue(b0, lir.OpParam, ptrT, 1, "")
	inv := fn.AddValue(b0, lir.OpCall, i64, 0, "ext.MayThrow", x)
	fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bUnw})

	ind := fn.AddValue(bNorm, lir.OpCallIndirect, i64, int64(lir.CCC), "", cb, inv)
	fn.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{ind}, nil)

	lp := fn.AddValue(bUnw, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
	_ = fn.AddValue(bUnw, lir.OpResume, voidT, 0, "", lp)
	fn.SetBlock(bUnw, lir.BlockUnreachable, nil, nil)

	// Second EH function using explicit { ptr, i32 } landingpad + FlagCleanup + variadic call.
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	lpPairT := cgu.AddStructType(16, 8, false, ptrT, i32)
	_ = cgu.AddFunc(lir.FuncSpec{
		Sym: "ext.LogFmt",
		Sig: lir.FuncSig{
			Variadic: true,
			Params:   []lir.ParamSpec{{TypeID: ptrT}},
			Results:  []lir.TypeID{i32},
		},
		Linkage: lir.LinkExternal,
	})
	fn2 := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.WithCleanupEH",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i64}},
		},
	})
	c0 := fn2.AddBlock()
	cNorm := fn2.AddBlock()
	cUnw := fn2.AddBlock()
	fmtPtr := fn2.AddValue(c0, lir.OpParam, ptrT, 0, "")
	arg64 := fn2.AddValue(c0, lir.OpParam, i64, 1, "")
	inv2 := fn2.AddValue(c0, lir.OpCall, i32, 0, "ext.LogFmt", fmtPtr, arg64)
	fn2.SetBlock(c0, lir.BlockInvoke, []ssa.ValueID{inv2}, []ssa.BlockID{cNorm, cUnw})
	fn2.SetBlock(cNorm, lir.BlockRet, nil, nil)
	lp2 := fn2.AddValue(cUnw, lir.OpLandingPad, lpPairT, 0, "")
	fn2.Value(lp2).Flags = llvm.FlagCleanup
	_ = fn2.AddValue(cUnw, lir.OpResume, voidT, 0, "", lp2)
	fn2.SetBlock(cUnw, lir.BlockUnreachable, nil, nil)

	return cgu
}

func TestCallingConventionsAttributesAndEH(t *testing.T) {
	cgu := buildCallingConvAttrsAndEHCGU(8)
	ir, err := llvm.EmitIR(cgu, backend.Options{
		Target:   &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		OptLevel: backend.OptOz,
		Race:     true,
	})
	if err != nil {
		t.Fatalf("EmitIR failed: %v", err)
	}
	assertContainsAll(t, ir,
		`define internal preserve_mostcc void @"runtime.slowPath"(ptr sret(i8) %p0, ptr byval([16 x i8]) %p1, ptr captures(none) readonly %p2, ptr swiftself %p3)`,
		`define i64 @"pkg.WithEH"(i64 %p0, ptr %p1)`,
		`personality ptr @__llgo_eh_personality`,
		`invoke i64 @"ext.MayThrow"(i64 %p0)`,
		`to label %b1 unwind label %b2`,
		`call i64 (i64) %p1(i64`,
		`landingpad { ptr, i32 }`,
		`catch ptr null`,
		`extractvalue { ptr, i32 }`,
		`resume { ptr, i32 }`,
		`declare i32 @__llgo_eh_personality(...)`,
		`declare i32 @"ext.LogFmt"(ptr, ...)`,
		`invoke i32 (ptr, ...) @"ext.LogFmt"(ptr %p0, i64 %p1)`,
		`cleanup`,
		`cold`,
		`noinline`,
		`nounwind`,
		`minsize`,
		`sanitize_thread`,
		`"frame-pointer"="all"`,
		`"wasm-export-name"="with_eh"`,
	)
	// Ensure OpResume terminated b2 without a stray unreachable instruction.
	b2Idx := strings.Index(ir, "b2:\n")
	if b2Idx < 0 {
		t.Fatalf("missing b2:\n%s", ir)
	}
	b2Body := ir[b2Idx:]
	if endIdx := strings.Index(b2Body, "\n}\n"); endIdx > 0 {
		b2Body = b2Body[:endIdx]
	}
	if strings.Contains(b2Body, "unreachable") {
		t.Fatalf("unwind block terminated by OpResume must not also emit unreachable:\n%s", b2Body)
	}
}

func buildAtomicsSIMDIntrinsicsAsmCGU(addrSize int64) *lir.CGU {
	cgu := lir.NewCGU("hw.cgu", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	f64 := cgu.AddType(lir.PhysF64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	cxPairT := cgu.AddStructType(8, 4, false, i32, i1)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.AtomicsAndIntrinsics",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i64}, {TypeID: f64}},
			Results: []lir.TypeID{i64},
		},
	})
	b0 := fn.AddBlock()
	p := fn.AddValue(b0, lir.OpParam, ptrT, 0, "")
	x := fn.AddValue(b0, lir.OpParam, i64, 1, "")
	fx := fn.AddValue(b0, lir.OpParam, f64, 2, "")

	c1_32 := fn.AddValue(b0, lir.OpConstInt, i32, 1, "")
	c2_32 := fn.AddValue(b0, lir.OpConstInt, i32, 2, "")
	c7_64 := fn.AddValue(b0, lir.OpConstInt, i64, 7, "")

	// Atomics & fence.
	_ = fn.AddValue(b0, lir.OpFence, voidT, int64(llvm.OrderSeqCst), "")
	al := fn.AddValue(b0, lir.OpAtomicLoad, i64, int64(llvm.OrderAcquire), "", p)
	_ = fn.AddValue(b0, lir.OpAtomicStore, voidT, int64(llvm.OrderRelease), "", p, al)
	rmw := fn.AddValue(b0, lir.OpAtomicRMW, i64, llvm.PackAtomicRMW(llvm.RMWAdd, llvm.OrderAcqRel), "", p, x)
	cxBool := fn.AddValue(b0, lir.OpAtomicCmpXchg, i1, llvm.PackCmpXchgOrder(llvm.OrderSeqCst, llvm.OrderAcquire), "", p, c1_32, c2_32)
	fn.Value(cxBool).Flags = llvm.FlagWeakCmpXchg
	cxPair := fn.AddValue(b0, lir.OpAtomicCmpXchg, cxPairT, int64(llvm.OrderSeqCst), "", p, c1_32, c2_32)
	_ = fn.AddValue(b0, lir.OpSelectN, i32, 0, "", cxPair)

	// HW & dynamic LLVM intrinsics.
	pop := fn.AddValue(b0, lir.OpHWIntrinsic, i64, int64(llvm.HWCtpop), "", rmw)
	lz := fn.AddValue(b0, lir.OpHWIntrinsic, i64, int64(llvm.HWCtlz), "", pop)
	bs := fn.AddValue(b0, lir.OpHWIntrinsic, i64, int64(llvm.HWBswap), "", lz)
	rot := fn.AddValue(b0, lir.OpLLVMIntrinsic, i64, 0, "llvm.fshl.i64", bs, bs, c7_64)
	sq := fn.AddValue(b0, lir.OpHWIntrinsic, f64, int64(llvm.HWSqrt), "", fx)
	_ = fn.AddValue(b0, lir.OpHWIntrinsic, f64, int64(llvm.HWFMA), "", sq, fx, fx)

	// Inline asm nop (portable across arm64 and x86_64!).
	_ = fn.AddValue(b0, lir.OpInlineAsm, voidT, 0, llvm.EncodeInlineAsm("nop", ""))

	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{rot}, nil)
	return cgu
}

func TestAtomicsFencesIntrinsicsAndInlineAsm(t *testing.T) {
	cgu := buildAtomicsSIMDIntrinsicsAsmCGU(8)
	ir, err := llvm.EmitIR(cgu, backend.Options{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
	})
	if err != nil {
		t.Fatalf("EmitIR failed: %v", err)
	}
	assertContainsAll(t, ir,
		`fence seq_cst`,
		`load atomic i64, ptr %p0 acquire, align 8`,
		`store atomic i64`,
		`atomicrmw add ptr %p0, i64 %p1 acq_rel, align 8`,
		`cmpxchg weak ptr %p0, i32 1, i32 2 seq_cst acquire, align 4`,
		`extractvalue { i32, i1 }`,
		`cmpxchg ptr %p0, i32 1, i32 2 seq_cst seq_cst, align 4`,
		`call i64 @"llvm.ctpop.i64"(i64`,
		`call i64 @"llvm.ctlz.i64"(i64`,
		`i1 false)`,
		`call i64 @"llvm.bswap.i64"(i64`,
		`call i64 @"llvm.fshl.i64"(i64`,
		`call double @"llvm.sqrt.f64"(double`,
		`call double @"llvm.fma.f64"(double`,
		`call void asm sideeffect "nop", ""()`,
		`declare i64 @"llvm.ctlz.i64"(i64, i1 immarg)`,
	)
}
func TestAutoDeclaredCalls32BitRelocsAndMiscOps(t *testing.T) {
	// 1. 32-bit target (linux/386) Rel32 + AbsPtr + Global.Section + Function SectionAttr.
	cgu32 := lir.NewCGU("reloc32.cgu", 4)
	i8 := cgu32.AddType(lir.PhysI8, 1, 1)
	i32 := cgu32.AddType(lir.PhysI32, 4, 4)
	ptrT := cgu32.AddType(lir.PhysPtr, 4, 4)
	arr8 := cgu32.AddArrayType(i8, 8)
	cgu32.Globals = append(cgu32.Globals,
		lir.Global{
			Sym:     "g32.target",
			TypeID:  i32,
			Linkage: lir.LinkInternal,
			Align:   4,
		},
		lir.Global{
			Sym:     "g32.table",
			TypeID:  arr8,
			Linkage: lir.LinkInternal,
			Const:   true,
			Align:   4,
			Section: ".rodata.llgo",
			Data:    make([]byte, 8),
			Relocs: []lir.Reloc{
				{Offset: 0, Sym: "g32.target", Kind: llvm.RelocRel32},
				{Offset: 4, Sym: "g32.target", Addend: 2, Kind: llvm.RelocAbsPtr},
			},
		},
	)
	fn32 := cgu32.AddFunc(lir.FuncSpec{
		Sym:     "g32.fn",
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i32}}, Results: []lir.TypeID{ptrT}},
		Section: lir.SectionAttr{Kind: 3, Name: ".text.custom"},
	})
	b32 := fn32.AddBlock()
	n32 := fn32.AddValue(b32, lir.OpParam, i32, 0, "")
	dynAlloc := fn32.AddValue(b32, lir.OpStackAlloc, ptrT, 0, "", n32)
	fn32.Value(dynAlloc).Flags = llvm.EncodeAlignFlag(16)
	fn32.SetBlock(b32, lir.BlockRet, []ssa.ValueID{dynAlloc}, nil)

	ir32, err := llvm.EmitIR(cgu32, backend.Options{
		Target: &target.Spec{GOOS: "linux", GOARCH: "386"},
	})
	if err != nil {
		t.Fatalf("EmitIR(32-bit) failed: %v", err)
	}
	assertContainsAll(t, ir32,
		`i32 sub (i32 ptrtoint (ptr @"g32.target" to i32), i32 ptrtoint (ptr @"g32.table" to i32))`,
		`ptr getelementptr (i8, ptr @"g32.target", i32 2)`,
		`section ".rodata.llgo"`,
		`section ".text.custom"`,
		`alloca i8, i32 %p0, align 16`,
	)

	// 2. Undeclared external calls (fixed + variadic mismatch), tail/nounwind call flags,
	//    overflow + trap HW intrinsics, and OpResume from non-landingpad ptr.
	cgu := lir.NewCGU("auto.cgu", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptr64 := cgu.AddType(lir.PhysPtr, 8, 8)
	ovPair := cgu.AddStructType(16, 8, false, i64, i1)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.AutoAndMisc",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64}, {TypeID: ptr64}},
			Results: []lir.TypeID{i64},
		},
	})
	b0 := fn.AddBlock()
	bTrap := fn.AddBlock()
	bOk := fn.AddBlock()

	x := fn.AddValue(b0, lir.OpParam, i64, 0, "")
	p := fn.AddValue(b0, lir.OpParam, ptr64, 1, "")
	ov := fn.AddValue(b0, lir.OpHWIntrinsic, ovPair, int64(llvm.HWSAddOverflow), "", x, x)
	sum := fn.AddValue(b0, lir.OpSelectN, i64, 0, "", ov)
	flag := fn.AddValue(b0, lir.OpSelectN, i1, 1, "", ov)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{flag}, []ssa.BlockID{bTrap, bOk})

	_ = fn.AddValue(bTrap, lir.OpHWIntrinsic, voidT, int64(llvm.HWTrap), "")
	_ = fn.AddValue(bTrap, lir.OpResume, voidT, 0, "", p)
	fn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)

	_ = fn.AddValue(bOk, lir.OpCall, voidT, 0, "ext.AutoVar", p)
	_ = fn.AddValue(bOk, lir.OpCall, voidT, 0, "ext.AutoVar", p, sum)
	res := fn.AddValue(bOk, lir.OpCall, i64, 0, "ext.AutoFixed", sum)
	fn.Value(res).Flags = llvm.FlagTail | llvm.FlagNoUnwind
	fn.SetBlock(bOk, lir.BlockRet, []ssa.ValueID{res}, nil)

	ir, err := llvm.EmitIR(cgu, backend.Options{
		Target: hostTargetSpec(),
	})
	if err != nil {
		t.Fatalf("EmitIR(auto/misc) failed: %v", err)
	}
	assertContainsAll(t, ir,
		`call { i64, i1 } @"llvm.sadd.with.overflow.i64"(i64 %p0, i64 %p0)`,
		`call void @"llvm.trap"()`,
		`insertvalue { ptr, i32 } poison, ptr %p1, 0`,
		`resume { ptr, i32 }`,
		`call void (...) @"ext.AutoVar"(ptr %p1)`,
		`call void (...) @"ext.AutoVar"(ptr %p1, i64`,
		`tail call i64 @"ext.AutoFixed"(i64`,
		`nounwind`,
		`declare i64 @"ext.AutoFixed"(i64)`,
		`declare void @"ext.AutoVar"(...)`,
	)

	// Compile with real clang when available to verify LLVM 22 accepts all of it!
	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() != "" && (b.ClangMajorVersion() == 0 || b.ClangMajorVersion() >= 16) {
		if _, err := b.CompileCGU(cgu, backend.Options{
			Target:     hostTargetSpec(),
			OptLevel:   backend.OptO1,
			EmitObject: true,
		}); err != nil {
			t.Fatalf("clang rejected auto/misc IR: %v\n--- IR ---\n%s", err, ir)
		}
	}
}
