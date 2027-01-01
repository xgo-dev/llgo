package llvm

import (
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildComplexUnnamedSSACGU(spec *target.Spec) *lir.CGU {
	addrSize := spec.PtrSize()
	cgu := lir.NewCGU("unnamed.complex", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	lpadT := cgu.AddStructType(16, 8, false, ptrT, i32T)
	pairI64T := cgu.AddStructType(16, 8, false, i64T, i64T)
	bigStructT := cgu.AddStructType(24, 8, false, i64T, i64T, i64T)
	blobT := cgu.AddArrayType(i8T, 40)
	relocT := cgu.AddArrayType(i8T, 32)

	// Globals: binary/escaped + zero-padded + TLS + relocated packed struct.
	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     "unnamed.blob",
			TypeID:  blobT,
			Linkage: lir.LinkInternal,
			Const:   true,
			Align:   1,
			Data:    []byte("hi\"\\\x00\x01\xffok"),
		},
		lir.Global{
			Sym:        "unnamed.tls",
			TypeID:     i64T,
			Linkage:    lir.LinkExternal,
			TLSModel:   lir.TLSInitialExec,
			ExternDecl: true,
		},
		lir.Global{
			Sym:     "unnamed.reloc",
			TypeID:  relocT,
			Linkage: lir.LinkInternal,
			Const:   true,
			Align:   8,
			Data:    []byte{1, 2, 3, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xAB, 0xCD, 0, 0, 0, 0, 0, 0},
			Relocs: []lir.Reloc{
				{Offset: 8, Sym: "unnamed.blob", Addend: 2, Kind: lir.RelocAbsPtr},
				{Offset: 20, Sym: "unnamed.blob", Kind: lir.RelocBaseRel32},
			},
		},
	)

	// External helpers: non-void callee called with discarded void result, plus throwing callee, plus CABI struct callee.
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "ext.nonvoid",
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: ptrT}}, Results: []lir.TypeID{i32T}},
		Linkage: lir.LinkExternal,
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "ext.maythrow",
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
		Linkage: lir.LinkExternal,
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "ext.cabi_big",
		Sig:     lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{bigStructT}},
		Linkage: lir.LinkExternal,
	})

	// Complex function exercising loop Phis, switch, hoisted+dynamic allocas,
	// invoke+landingpad(PhysPtr)+resume, discarded non-void call, cmpxchg (void & i1),
	// indirect call, umul.full, CABI invoke split, and TLS OpSymAddr.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "unnamed.Complex",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i64T}, {TypeID: ptrT}},
			Results:  []lir.TypeID{i64T},
		},
		Linkage: lir.LinkExternal,
	})
	b0 := fn.AddBlock()      // entry -> switch
	bLoop := fn.AddBlock()   // loop with back-edge Phi
	bInvoke := fn.AddBlock() // Go invoke -> bJoin / bUnwPtr
	bCABI := fn.AddBlock()   // CABI struct invoke -> bJoin / bUnwStruct
	bJoin := fn.AddBlock()   // Phi join + return
	bUnwPtr := fn.AddBlock() // PhysPtr landingpad + resume
	bUnwStr := fn.AddBlock() // {ptr,i32} landingpad + resume

	pN := fn.AddValue(b0, lir.OpParam, i64T, 0, "n")
	pFn := fn.AddValue(b0, lir.OpParam, ptrT, 1, "fn")
	slot := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 8, "slot")
	c0 := fn.AddValue(b0, lir.OpConstInt, i64T, 0, "")
	c1 := fn.AddValue(b0, lir.OpConstInt, i64T, 1, "")
	c8 := fn.AddValue(b0, lir.OpConstInt, i64T, 8, "")
	dynSlot := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 0, "", c8)
	_ = fn.AddValue(b0, lir.OpStore, voidT, 8, "", slot, pN)
	blobPtr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "unnamed.blob")
	// Discard non-void return value (must consume implicit LLVM unnamed slot).
	_ = fn.AddValue(b0, lir.OpCall, voidT, int64(lir.CCGo), "ext.nonvoid", blobPtr)
	// Discarded void cmpxchg (must consume implicit LLVM unnamed slot) + i1 cmpxchg.
	_ = fn.AddValue(b0, lir.OpAtomicCmpXchg, voidT, lir.PackCmpXchgOrder(lir.OrderSeqCst, lir.OrderAcquire), "", slot, c0, c1)
	cxOK := fn.AddValue(b0, lir.OpAtomicCmpXchg, i1T, lir.PackCmpXchgOrder(lir.OrderAcqRel, lir.OrderAcquire), "", slot, c1, pN)
	cxExt := fn.AddValue(b0, lir.OpZExt, i64T, 0, "", cxOK)
	tlsAddr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 16, "unnamed.tls")
	_ = fn.AddValue(b0, lir.OpStore, voidT, 8, "", dynSlot, tlsAddr)
	fn.SetBlock(b0, lir.BlockSwitch, []ssa.ValueID{pN}, []ssa.BlockID{bLoop, bInvoke, bCABI}, 1, 2)

	// Loop block with back-edge Phi referencing later instructions & self block.
	loopPhi := fn.AddValue(bLoop, lir.OpPhi, i64T, 0, "")
	umul := fn.AddValue(bLoop, lir.OpHWIntrinsic, pairI64T, int64(lir.HWUMulFull), "", loopPhi, cxExt)
	loPart := fn.AddValue(bLoop, lir.OpSelectN, i64T, 1, "", umul)
	nextVal := fn.AddValue(bLoop, lir.OpIAdd, i64T, 0, "", loPart, c1)
	cond := fn.AddValue(bLoop, lir.OpICmp, i1T, lir.ICmpSLT, "", nextVal, pN)
	fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bLoop, bJoin})

	// Go invoke + indirect call.
	indRes := fn.AddValue(bInvoke, lir.OpCallIndirect, i64T, int64(lir.CCGo), "", pFn, pN)
	invRes := fn.AddValue(bInvoke, lir.OpCall, i64T, int64(lir.CCGo), "ext.maythrow", indRes)
	fn.SetBlock(bInvoke, lir.BlockInvoke, []ssa.ValueID{invRes}, []ssa.BlockID{bJoin, bUnwPtr})

	// CABI big-struct invoke (exercises split unmarshal block + unnamed Phi pred).
	cabiInv := fn.AddValue(bCABI, lir.OpCall, bigStructT, int64(lir.CCC), "ext.cabi_big", pN)
	fn.SetBlock(bCABI, lir.BlockInvoke, []ssa.ValueID{cabiInv}, []ssa.BlockID{bJoin, bUnwStr})

	// Join block.
	joinPhi := fn.AddValue(bJoin, lir.OpPhi, i64T, 0, "")
	fn.SetBlock(bJoin, lir.BlockRet, []ssa.ValueID{joinPhi}, nil)

	// Landingpad (PhysPtr) + resume.
	lpPtr := fn.AddValue(bUnwPtr, lir.OpLandingPad, ptrT, 0, "__gxx_personality_v0")
	_ = fn.AddValue(bUnwPtr, lir.OpResume, voidT, 0, "", lpPtr)
	fn.SetBlock(bUnwPtr, lir.BlockUnreachable, nil, nil)

	// Landingpad ({ptr, i32}) + resume.
	lpStr := fn.AddValue(bUnwStr, lir.OpLandingPad, lpadT, 0, "__gxx_personality_v0")
	_ = fn.AddValue(bUnwStr, lir.OpResume, voidT, 0, "", lpStr)
	fn.SetBlock(bUnwStr, lir.BlockUnreachable, nil, nil)

	// Wire Phis in exact predecessor order.
	fn.SetValueArgs(loopPhi, cxExt, nextVal)
	fn.SetValueArgs(joinPhi, nextVal, invRes, c1)

	fIdx := cgu.InternSrcFile("unnamed_complex.go")
	loc := lir.SrcLoc{FileIdx: fIdx, Line: 12, Col: 3}
	fn.SetValueLoc(invRes, loc)
	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     "unnamed.complex",
		Triple:       spec.Triple,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		AddrSize:     addrSize,
		DWARFVersion: 5,
		Files:        []string{"unnamed_complex.go"},
		Subprograms: []lir.DebugSubprogram{{
			Sym:         "unnamed.Complex",
			LinkageName: "unnamed.Complex",
			IsDefined:   true,
			Loc:         loc,
			Line:        10,
			Vars: []lir.DebugVar{
				{Name: "n", TypeID: i64T, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: pN},
				{Name: "slot", TypeID: ptrT, LocKind: lir.DebugLocAddr, ValueID: slot},
			},
		}},
	}

	cgu.Freeze()
	return cgu
}

func TestUnnamedSSAStreamingAndClangCompile(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu := buildComplexUnnamedSSACGU(spec)
	rt, err := resolveTarget(spec, cgu.AddrSize)
	if err != nil {
		t.Fatalf("resolveTarget: %v", err)
	}

	namedValDefRe := regexp.MustCompile(`(?m)^  %v[0-9]+ = `)
	namedBlkRe := regexp.MustCompile(`(?m)^(entry|b[0-9]+):$`)

	for _, tc := range []struct {
		name          string
		opt           backend.OptLevel
		debug         bool
		lineTableOnly bool
	}{
		{"O0_nodbg", backend.OptO0, false, false},
		{"O2_nodbg", backend.OptO2, false, false},
		{"O0_dbg", backend.OptO0, true, false},
		{"O2_dbg", backend.OptO2, true, false},
		{"O2_linetable", backend.OptO2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := backend.Options{
				Target:    spec,
				OptLevel:  tc.opt,
				DebugInfo: tc.debug,
			}
			unnamedIR, err := emitModuleIRUnnamed(cgu, rt, opts, irCompat{}, tc.lineTableOnly, nil)
			if err != nil {
				t.Fatalf("emitModuleIRUnnamed: %v", err)
			}
			if namedValDefRe.MatchString(unnamedIR) {
				t.Fatalf("unnamed IR still defines %%vN values:\n%s", unnamedIR)
			}
			if namedBlkRe.MatchString(unnamedIR) {
				t.Fatalf("unnamed IR still defines named entry/bN blocks:\n%s", unnamedIR)
			}
			if !strings.Contains(unnamedIR, "\n0:\n") {
				t.Fatalf("expected unnamed entry block `0:` in IR:\n%s", unnamedIR)
			}
			// Verify readable named EmitIR remains unchanged.
			namedIR, err := emitModuleIR(cgu, rt, opts, irCompat{}, nil)
			if err != nil {
				t.Fatalf("emitModuleIR: %v", err)
			}
			if !namedValDefRe.MatchString(namedIR) || !strings.Contains(namedIR, "\nentry:\n") {
				t.Fatalf("EmitIR must keep readable %%vN and entry: labels")
			}
		})
	}

	be, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("clang not available on PATH")
	}

	for _, tc := range []struct {
		name  string
		opt   backend.OptLevel
		debug bool
	}{
		{"stream_O0", backend.OptO0, false},
		{"stream_O2", backend.OptO2, false},
		{"stream_O0_dbg", backend.OptO0, true},
		{"stream_O2_dbg", backend.OptO2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := be.CompileCGU(cgu, backend.Options{
				Target:     spec,
				OptLevel:   tc.opt,
				DebugInfo:  tc.debug,
				EmitObject: true,
				EmitIR:     false,
			})
			if err != nil {
				t.Fatalf("CompileCGU(%s) failed: %v", tc.name, err)
			}
			if len(out.Object) == 0 || out.IR != "" {
				t.Fatalf("unexpected output: obj=%d ir=%d", len(out.Object), len(out.IR))
			}
		})
	}
}
