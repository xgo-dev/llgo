package llvm_test

import (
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

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/dbghomes.Run",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}, Results: []lir.TypeID{i64T}},
	})
	b0 := fn.AddBlock()
	bReload := fn.AddBlock()
	bMerge := fn.AddBlock()

	pFrame := fn.AddValue(b0, lir.OpParam, ptrT, 0, "frame")
	c8 := fn.AddValue(b0, lir.OpConstInt, i64T, 8, "")
	heapObj := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.gcAlloc", c8)
	fn.Value(heapObj).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 10})
	plainSym := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "main.Plain$fval")
	cond := fn.AddValue(b0, lir.OpICmp, cgu.AddType(lir.PhysI1, 1, 1), lir.ICmpNE, "", pFrame, fn.AddValue(b0, lir.OpConstNull, ptrT, 0, ""))
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bReload, bMerge})

	// Synthetic coroutine frame reload block (no user SrcLoc on reload OpLoad).
	reloaded := fn.AddValue(bReload, lir.OpLoad, ptrT, 8, "", pFrame)
	fn.SetBlock(bReload, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	mergedObj := fn.AddValue(bMerge, lir.OpPhi, ptrT, 0, "", heapObj, reloaded)
	_ = fn.AddValue(bMerge, lir.OpStore, voidT, 8, "", mergedObj, c8)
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
				{Name: "ptrRef", TypeID: ptrT, DebugType: dtCounterPtr, LocKind: lir.DebugLocValue, ValueID: pFrame, ArgIdx: 1},
			},
		}},
	}

	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}
	irO0, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO0, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(-O0): %v", err)
	}
	assertContainsAll(t, irO0,
		"%dbg.a.", "= alloca ptr, align 8",
		"!DIExpression(DW_OP_deref)",
		`store ptr @"main.Plain$fval", ptr %dbg.l.`,
		"store ptr %v", // both initial heapObj store and post-resume OpPhi store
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
