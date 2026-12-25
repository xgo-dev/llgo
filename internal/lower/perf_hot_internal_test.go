package lower

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestAttachRuntimeDeclAttrsAndLIRTypeEquality(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("example.com/declattrs", 8)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	arr4A := cgu.AddArrayType(i32T, 4)
	arr4B := cgu.AddArrayType(i32T, 4)
	arr2 := cgu.AddArrayType(i32T, 2)
	vec4 := cgu.AddVecType(i32T, 4)
	stA := cgu.AddStructType(16, 8, false, i64T, i64T)
	stB := cgu.AddStructType(16, 8, false, i64T, i64T)
	stPacked := cgu.AddStructType(16, 1, true, i64T, i64T)
	stDiff := cgu.AddStructType(16, 8, false, i64T, ptrT)

	// Exercise lirTypesEqual across equal/unequal primitives, arrays, vecs, structs.
	if !lirTypesEqual(cgu, arr4A, arr4B) || lirTypesEqual(cgu, arr4A, arr2) {
		t.Fatal("array equality mismatch")
	}
	if !lirTypesEqual(cgu, stA, stB) || lirTypesEqual(cgu, stA, stPacked) || lirTypesEqual(cgu, stA, stDiff) {
		t.Fatal("struct equality mismatch")
	}
	if lirTypesEqual(cgu, arr4A, vec4) || lirTypesEqual(cgu, i8T, i32T) {
		t.Fatal("kind/size inequality mismatch")
	}
	if !lirParamSpecsEqual(cgu,
		[]lir.ParamSpec{{TypeID: stA, Attr: lir.ParamNoCapture}},
		[]lir.ParamSpec{{TypeID: stB, Attr: lir.ParamNoCapture}},
	) {
		t.Fatal("identical ParamSpec slices must compare equal")
	}
	if lirParamSpecsEqual(cgu,
		[]lir.ParamSpec{{TypeID: stA}},
		[]lir.ParamSpec{{TypeID: stA, Attr: lir.ParamReadOnly}},
	) {
		t.Fatal("differing ParamAttr must compare unequal")
	}

	// Exercise attachRuntimeDeclAttrs with explicit CallSig (non-CCGo CallConv + Params)
	// and consistent second call site.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/declattrs.Caller",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: i64T}},
			Results:  []lir.TypeID{i8T},
		},
	})
	b := fn.AddBlock()
	p0 := fn.AddValue(b, lir.OpParam, ptrT, 0, "p0")
	p1 := fn.AddValue(b, lir.OpParam, ptrT, 1, "p1")
	n := fn.AddValue(b, lir.OpParam, i64T, 2, "n")
	c1 := fn.AddValue(b, lir.OpCall, i8T, int64(lir.CCGo), "runtime.memequal", p0, p1, n)
	fn.SetCallSig(c1, lir.FuncSig{
		CallConv: lir.CCC,
		Params: []lir.ParamSpec{
			{TypeID: ptrT, Attr: lir.ParamReadOnly},
			{TypeID: ptrT, Attr: lir.ParamReadOnly},
			{TypeID: i64T},
		},
		Results: []lir.TypeID{i8T},
	})
	c2 := fn.AddValue(b, lir.OpCall, i8T, int64(lir.CCGo), "runtime.memequal", p0, p1, n)
	fn.SetCallSig(c2, lir.FuncSig{
		CallConv: lir.CCC,
		Params: []lir.ParamSpec{
			{TypeID: ptrT, Attr: lir.ParamReadOnly},
			{TypeID: ptrT, Attr: lir.ParamReadOnly},
			{TypeID: i64T},
		},
		Results: []lir.TypeID{i8T},
	})
	fn.SetBlock(b, lir.BlockRet, []ssa.ValueID{c2}, nil)

	pl := &pkgLowerer{
		opts:      Options{Target: spec},
		seenFuncs: map[string]bool{"example.com/declattrs.Caller": true},
	}
	attachRuntimeDeclAttrs(cgu, pl)
	decl := cgu.Func("runtime.memequal")
	if decl == nil || decl.Spec.Sig.CallConv != lir.CCC || !decl.Spec.HasAttr(lir.AttrReadOnly) {
		t.Fatalf("expected CCC readonly runtime.memequal decl, got %+v", decl)
	}
}
