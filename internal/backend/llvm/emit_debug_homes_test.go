package llvm_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestEmitIRDebugO0AddrSymAddrCoroResumeAndRetainedTypes(t *testing.T) {
	cgu := lir.NewCGU("example.com/dbghomes", 8)
	fIdx := cgu.InternSrcFile("/src/main.go")
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)

	dtI64 := cgu.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypeBasic, Name: "int64", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATESigned,
	})
	dtCounter := cgu.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypeStruct, Name: "main.Counter", SizeBytes: 8, AlignBytes: 8,
		Fields: []lir.DebugField{{Name: "n", Type: dtI64, OffsetBytes: 0}},
	})
	dtCounterPtr := cgu.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypePointer, Name: "*main.Counter", SizeBytes: 8, AlignBytes: 8, Elem: dtCounter,
	})
	dtMap := cgu.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypeTypedef, Name: "map[int64]*main.Counter", SizeBytes: 8, AlignBytes: 8,
		Elem: cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypePointer, SizeBytes: 8, AlignBytes: 8}),
	})

	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym: "main.Plain$fval", TypeID: ptrT, Linkage: lir.LinkExternal, Align: 8,
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.gcAlloc", Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{ptrT}},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.tlsPtr", Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/dbghomes.Run",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}, Results: []lir.TypeID{i64T}},
	})
	b0 := fn.AddBlock()
	bReload := fn.AddBlock()
	bEntrySeg := fn.AddBlock()
	bMerge := fn.AddBlock()

	pRef := fn.AddValue(b0, lir.OpParam, ptrT, 0, "ptrRef")
	// Single-body coroutine entry: load tls.suspFrame at offset 8 and dispatch.
	tlsPtr := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
	suspSlot := fn.AddValue(b0, lir.OpFieldPtr, ptrT, 8, "", tlsPtr)
	inFrame := fn.AddValue(b0, lir.OpLoad, ptrT, 8, "", suspSlot)
	nullPtr := fn.AddValue(b0, lir.OpConstNull, ptrT, 0, "")
	cond := fn.AddValue(b0, lir.OpICmp, i1T, lir.ICmpNE, "", inFrame, nullPtr)
	cFalse := fn.AddValue(b0, lir.OpConstInt, i1T, 0, "")
	expCond := fn.AddValue(b0, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", cond, cFalse)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{expCond}, []ssa.BlockID{bReload, bEntrySeg})

	// Initial entry segment: heap-allocated object + SymAddr value.
	c8 := fn.AddValue(bEntrySeg, lir.OpConstInt, i64T, 8, "")
	heapObj := fn.AddValue(bEntrySeg, lir.OpCall, ptrT, 0, "runtime.gcAlloc", c8)
	fn.Value(heapObj).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 10})
	plainSym := fn.AddValue(bEntrySeg, lir.OpSymAddr, ptrT, 0, "main.Plain$fval")
	fn.SetBlock(bEntrySeg, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	// Synthetic coroutine frame reload block (derived from inFrame, no user SrcLoc).
	slotPtr := fn.AddValue(bReload, lir.OpFieldPtr, ptrT, 24, "", inFrame)
	reloaded := fn.AddValue(bReload, lir.OpLoad, ptrT, 8, "", slotPtr)
	fn.SetBlock(bReload, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	mergedObj := fn.AddValue(bMerge, lir.OpPhi, ptrT, 0, "", heapObj, reloaded)
	c9 := fn.AddValue(bMerge, lir.OpConstInt, i64T, 9, "")
	_ = fn.AddValue(bMerge, lir.OpStore, voidT, 8, "", mergedObj, c9)
	res := fn.AddValue(bMerge, lir.OpLoad, i64T, 8, "", mergedObj)
	fn.Value(res).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 15})
	fn.SetBlock(bMerge, lir.BlockRet, []ssa.ValueID{res}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, AddrSize: 8, DWARFVersion: 5,
		Files: append([]string(nil), cgu.SrcFiles...),
		Types: append([]lir.DebugType(nil), cgu.DebugTypes...),
		Subprograms: []lir.DebugSubprogram{{
			Sym: fn.Spec.Sym, Name: "Run", LinkageName: fn.Spec.Sym,
			IsDefined: true, Loc: lir.SrcLoc{FileIdx: fIdx, Line: 9}, Line: 9,
			Vars: []lir.DebugVar{
				{Name: "obj", TypeID: ptrT, DebugType: dtCounter, LocKind: lir.DebugLocAddr, ValueID: heapObj},
				{Name: "plain", TypeID: ptrT, DebugType: dtMap, LocKind: lir.DebugLocValue, ValueID: plainSym},
				{Name: "ptrRef", TypeID: ptrT, DebugType: dtCounterPtr, LocKind: lir.DebugLocValue, ValueID: pRef, ArgIdx: 1},
			},
		}},
	}

	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}
	irO0, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO0, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(-O0): %v", err)
	}
	wantInitStore := fmt.Sprintf("store ptr %%v%d, ptr %%dbg.a.%d, align 8", heapObj, heapObj)
	wantPhiStore := fmt.Sprintf("store ptr %%v%d, ptr %%dbg.a.%d, align 8", mergedObj, heapObj)
	assertContainsAll(t, irO0,
		fmt.Sprintf("%%dbg.a.%d = alloca ptr, align 8", heapObj),
		"!DIExpression(DW_OP_deref)",
		fmt.Sprintf(`store ptr @"main.Plain$fval", ptr %%dbg.l.%d`, plainSym),
		wantInitStore,
		wantPhiStore,
		`name: "*main.Counter"`,
		"retainedTypes: !",
	)
	if strings.Contains(irO0, "call void @llvm.dbg.declare(metadata ptr %v") {
		t.Fatalf("-O0 must not emit dbg.declare directly on non-alloca SSA pointer:\n%s", irO0)
	}

	irO2, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(-O2): %v", err)
	}
	assertContainsAll(t, irO2,
		"call void @llvm.dbg.value(metadata ptr %v",
		"!DIExpression(DW_OP_deref)",
		"retainedTypes: !",
	)
	if strings.Contains(irO2, "call void @llvm.dbg.declare(metadata ptr %v") {
		t.Fatalf("-O2 must emit dbg.value(DW_OP_deref), not dbg.declare, on non-alloca SSA pointer:\n%s", irO2)
	}
}

func TestEmitIRDebugO0NonCoroAndUnrelatedLoadPhiDoNotReuseHome(t *testing.T) {
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}

	buildAndEmit := func(t *testing.T, usesCoroFrame bool) (string, ssa.ValueID, ssa.ValueID) {
		t.Helper()
		cgu := lir.NewCGU("example.com/dbghomesneg", 8)
		fIdx := cgu.InternSrcFile("/src/neg.go")
		i1T := cgu.AddType(lir.PhysI1, 1, 1)
		i64T := cgu.AddType(lir.PhysI64, 8, 8)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		dtI64 := cgu.AddDebugType(lir.DebugType{
			Kind: lir.DebugTypeBasic, Name: "int64", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATESigned,
		})
		cgu.AddFunc(lir.FuncSpec{
			Sym: "runtime.gcAlloc", Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{ptrT}},
		})

		sym := "example.com/dbghomesneg.Regular"
		if usesCoroFrame {
			sym = "example.com/dbghomesneg.Coro$resume"
		}
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}},
				Results: []lir.TypeID{i64T},
			},
		})
		b0 := fn.AddBlock()
		bOther := fn.AddBlock()
		bMerge := fn.AddBlock()

		_ = fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
		_ = fn.AddValue(b0, lir.OpParam, ptrT, 1, "frame")
		otherPtr := fn.AddValue(b0, lir.OpParam, ptrT, 2, "other")
		c8 := fn.AddValue(b0, lir.OpConstInt, i64T, 8, "")
		heapObj := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.gcAlloc", c8)
		fn.Value(heapObj).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 10})
		cond := fn.AddValue(b0, lir.OpICmp, i1T, lir.ICmpNE, "", otherPtr, fn.AddValue(b0, lir.OpConstNull, ptrT, 0, ""))
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bOther, bMerge})

		// Synthetic OpLoad with no SrcLoc from unrelated non-frame pointer otherPtr.
		unrelatedLoad := fn.AddValue(bOther, lir.OpLoad, ptrT, 8, "", otherPtr)
		fn.SetBlock(bOther, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

		mergedObj := fn.AddValue(bMerge, lir.OpPhi, ptrT, 0, "", heapObj, unrelatedLoad)
		res := fn.AddValue(bMerge, lir.OpLoad, i64T, 8, "", mergedObj)
		fn.Value(res).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 15})
		fn.SetBlock(bMerge, lir.BlockRet, []ssa.ValueID{res}, nil)

		cgu.Debug = &lir.DebugInfo{
			Producer: "LLGo", UnitName: cgu.ID, AddrSize: 8, DWARFVersion: 5,
			Files: append([]string(nil), cgu.SrcFiles...),
			Types: append([]lir.DebugType(nil), cgu.DebugTypes...),
			Subprograms: []lir.DebugSubprogram{{
				Sym: fn.Spec.Sym, Name: sym, LinkageName: fn.Spec.Sym,
				IsDefined: true, UsesCoroFrame: usesCoroFrame,
				Loc: lir.SrcLoc{FileIdx: fIdx, Line: 9}, Line: 9,
				Vars: []lir.DebugVar{
					{Name: "obj", TypeID: ptrT, DebugType: dtI64, LocKind: lir.DebugLocAddr, ValueID: heapObj},
				},
			}},
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO0, DebugInfo: true})
		if err != nil {
			t.Fatalf("EmitIR: %v", err)
		}
		return ir, heapObj, mergedObj
	}

	for _, tc := range []struct {
		name          string
		usesCoroFrame bool
	}{
		{"non_coro_func", false},
		{"coro_unrelated_load", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ir, heapObj, mergedObj := buildAndEmit(t, tc.usesCoroFrame)
			wantInit := fmt.Sprintf("store ptr %%v%d, ptr %%dbg.a.%d, align 8", heapObj, heapObj)
			forbidPhi := fmt.Sprintf("store ptr %%v%d, ptr %%dbg.a.%d, align 8", mergedObj, heapObj)
			if !strings.Contains(ir, wantInit) {
				t.Fatalf("expected initial home store %q:\n%s", wantInit, ir)
			}
			if strings.Contains(ir, forbidPhi) {
				t.Fatalf("unrelated non-frame OpLoad PHI must NOT overwrite debug home %q:\n%s", forbidPhi, ir)
			}
		})
	}
}

// TestLexicalBlockAndReassignedParamDebugHomes verifies:
//   - DILexicalBlock metadata is emitted for scoped variables and instructions.
//   - At -O0 -g, a reassigned parameter uses a dedicated debug-only %dbg.v.N
//     home (NOT reloading executable uses of OpParam from %dbg.v.N, so reading
//     the original entry parameter value after reassignment cannot miscompile).
//   - At -O2 -g, updates emit llvm.dbg.value without allocating %dbg.v.N homes.
//   - With DebugInfo=false, zero debug metadata or allocas are emitted.
func TestLexicalBlockAndReassignedParamDebugHomes(t *testing.T) {
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}
	cgu := lir.NewCGU("example.com/reassigndbg", 8)
	fIdx := cgu.InternSrcFile("/src/reassigndbg/main.go")
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	dtI64 := cgu.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypeBasic, Name: "int64", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATESigned,
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/reassigndbg.Update",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	b0 := fn.AddBlock()
	px := fn.AddValue(b0, lir.OpParam, i64T, 0, "x")
	c99 := fn.AddValue(b0, lir.OpConstInt, i64T, 99, "")
	// Executable body reads BOTH original px and 99 AFTER x=99 update anchor.
	res := fn.AddValue(b0, lir.OpIAdd, i64T, 0, "", px, c99)
	fn.Value(res).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 14, Col: 2})
	fn.Value(res).SetScope(1)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{res}, nil)
	fn.Block(b0).SetTermLoc(lir.SrcLoc{FileIdx: fIdx, Line: 14, Col: 2})
	fn.Block(b0).SetTermScope(1)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, AddrSize: 8, DWARFVersion: 5,
		Files: append([]string(nil), cgu.SrcFiles...),
		Types: append([]lir.DebugType(nil), cgu.DebugTypes...),
		Subprograms: []lir.DebugSubprogram{{
			Sym: fn.Spec.Sym, Name: fn.Spec.Sym, LinkageName: fn.Spec.Sym,
			IsDefined: true, Loc: lir.SrcLoc{FileIdx: fIdx, Line: 10, Col: 1}, Line: 10,
			Scopes: []lir.DebugLexicalScope{
				{Parent: 0, Loc: lir.SrcLoc{FileIdx: fIdx, Line: 12, Col: 2}},
			},
			Vars: []lir.DebugVar{
				{
					Name: "x", TypeID: i64T, DebugType: dtI64, ArgIdx: 1,
					Loc: lir.SrcLoc{FileIdx: fIdx, Line: 10, Col: 13}, LocKind: lir.DebugLocValue, ValueID: px,
					Updates: []lir.DebugVarUpdate{
						{ValueID: c99, AnchorID: c99, Before: false, Loc: lir.SrcLoc{FileIdx: fIdx, Line: 13, Col: 2}, Scope: 1},
					},
				},
				{
					Name: "scoped", TypeID: i64T, DebugType: dtI64, ArgIdx: 0,
					Loc: lir.SrcLoc{FileIdx: fIdx, Line: 12, Col: 3}, Scope: 1, LocKind: lir.DebugLocValue, ValueID: c99,
				},
			},
		}},
	}

	irO0, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO0, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(-O0 -g): %v", err)
	}
	for _, want := range []string{
		"distinct !DILexicalBlock(",
		"%dbg.v.0 = alloca i64, align 8",
		"store i64 %p0, ptr %dbg.v.0, align 8",
		"store i64 99, ptr %dbg.v.0, align 8",
		"add i64 %p0, 99",
	} {
		if !strings.Contains(irO0, want) {
			t.Fatalf("-O0 -g IR missing %q:\n%s", want, irO0)
		}
	}
	if strings.Contains(irO0, "load i64, ptr %dbg.v.0") {
		t.Fatalf("-O0 -g must not reload original OpParam from mutated debug-only home %%dbg.v.0:\n%s", irO0)
	}

	irO2, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(-O2 -g): %v", err)
	}
	for _, want := range []string{
		"distinct !DILexicalBlock(",
		"call void @llvm.dbg.value(metadata i64 99,",
	} {
		if !strings.Contains(irO2, want) {
			t.Fatalf("-O2 -g IR missing %q:\n%s", want, irO2)
		}
	}
	if strings.Contains(irO2, "%dbg.v.0") {
		t.Fatalf("-O2 -g must not allocate %%dbg.v.0 stack home:\n%s", irO2)
	}

	irNoDbg, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, DebugInfo: false})
	if err != nil {
		t.Fatalf("EmitIR(-O2 no debug): %v", err)
	}
	if strings.Contains(irNoDbg, "!DILexicalBlock") || strings.Contains(irNoDbg, "@llvm.dbg.") || strings.Contains(irNoDbg, "%dbg.") {
		t.Fatalf("DebugInfo=false leaked debug metadata or homes:\n%s", irNoDbg)
	}
}
