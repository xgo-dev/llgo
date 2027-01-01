package lir

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func typeContainsPointer(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Slice, reflect.String,
		reflect.Map, reflect.Chan, reflect.Func, reflect.Interface:
		return true
	case reflect.Array:
		return typeContainsPointer(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			if typeContainsPointer(t.Field(i).Type) {
				return true
			}
		}
	}
	return false
}

func TestArenaTypesCompactNoScan(t *testing.T) {
	if sz := unsafe.Sizeof(valueData{}); sz > 56 {
		t.Fatalf("sizeof(lir.valueData) = %d, want <= 56", sz)
	}
	if typeContainsPointer(reflect.TypeOf(valueData{})) {
		t.Fatalf("lir.valueData must contain 0 pointers (Go GC noscan)")
	}
	if sz := unsafe.Sizeof(blockData{}); sz > 72 {
		t.Fatalf("sizeof(lir.blockData) = %d, want <= 72", sz)
	}
	if typeContainsPointer(reflect.TypeOf(blockData{})) {
		t.Fatalf("lir.blockData must contain 0 pointers (Go GC noscan)")
	}
	if sz := unsafe.Sizeof(callSigRef{}); sz != 8 {
		t.Fatalf("sizeof(lir.callSigRef) = %d, want 8", sz)
	}
	if typeContainsPointer(reflect.TypeOf(callSigRef{})) {
		t.Fatalf("lir.callSigRef must contain 0 pointers (Go GC noscan)")
	}
}

func TestCallSigInterningAndCodecRoundTrip(t *testing.T) {
	c := NewCGU("intern.test", 8)
	voidT := c.AddType(PhysVoid, 0, 1)
	i64T := c.AddType(PhysI64, 8, 8)
	ptrT := c.AddType(PhysPtr, 8, 8)

	sigA := FuncSig{
		CallConv: CCGo,
		Params:   []ParamSpec{{TypeID: i64T}, {TypeID: ptrT, Attr: ParamSwiftSelf | ParamNonNull, DerefBytes: 64}},
		Results:  []TypeID{i64T},
	}
	sigB := FuncSig{
		CallConv: CCC,
		Params:   []ParamSpec{{TypeID: ptrT, Attr: ParamNoCapture}},
		Results:  []TypeID{i64T},
	}
	sigC := FuncSig{
		CallConv: CCC,
		Variadic: true,
		Params:   []ParamSpec{{TypeID: ptrT}},
	}

	c.AddFunc(FuncSpec{Sym: "extA", Sig: sigA})
	c.AddFunc(FuncSpec{Sym: "extB", Sig: sigB})
	c.AddFunc(FuncSpec{Sym: "extC", Sig: sigC})

	fn := c.AddFunc(FuncSpec{
		Sym: "intern.caller",
		Sig: FuncSig{Params: []ParamSpec{{TypeID: ptrT}}, Results: []TypeID{i64T}},
	})
	b0 := fn.AddBlock()
	b1 := fn.AddBlock()
	p0 := fn.AddValue(b0, OpParam, ptrT, 0, "tls")
	acc := fn.AddValue(b0, OpConstInt, i64T, 0, "")

	const nCalls = 200
	var callIDs []ssa.ValueID
	for i := range nCalls {
		switch i % 3 {
		case 0:
			id := fn.AddValue(b0, OpCall, i64T, int64(CCGo), "extA", acc, p0)
			fn.SetCallSig(id, sigA)
			acc = id
			callIDs = append(callIDs, id)
		case 1:
			id := fn.AddValue(b1, OpCall, i64T, int64(CCC), "extB", p0)
			fn.SetCallSig(id, sigB)
			callIDs = append(callIDs, id)
		default:
			id := fn.AddValue(b1, OpCall, voidT, int64(CCC), "extC", p0, acc)
			fn.SetCallSig(id, sigC)
			callIDs = append(callIDs, id)
		}
	}
	// Exercise out-of-order overwrite and interleaved b0 append (relocation path).
	hoisted := fn.AddValue(b0, OpStackAlloc, ptrT, 16, "slot")
	fn.SetValueFlags(hoisted, EncodeAlignFlag(8))
	fn.SetCallSig(callIDs[0], sigA)

	fn.SetBlock(b0, BlockPlain, nil, []ssa.BlockID{b1})
	fn.SetBlock(b1, BlockRet, []ssa.ValueID{acc}, nil)

	if got, want := fn.NumCallSigs(), nCalls; got != want {
		t.Fatalf("NumCallSigs = %d, want %d", got, want)
	}
	if got, want := fn.NumUniqueCallSigs(), 3; got != want {
		t.Fatalf("NumUniqueCallSigs = %d, want %d (deduplication failed)", got, want)
	}
	if got, want := fn.NumUniqueSyms(), 5; got != want {
		t.Fatalf("NumUniqueSyms = %d, want %d", got, want)
	}

	c.Freeze()
	if fn.symIdx != nil || fn.callSigIdx != nil {
		t.Fatalf("Freeze must release transient interner maps")
	}

	raw, err := EncodeCGU(c)
	if err != nil {
		t.Fatalf("EncodeCGU: %v", err)
	}
	dec, err := DecodeCGU(raw)
	if err != nil {
		t.Fatalf("DecodeCGU: %v", err)
	}
	if !reflect.DeepEqual(dec, c) {
		t.Fatalf("DecodeCGU(EncodeCGU(c)) diverged from original frozen CGU")
	}
	decFn := dec.Func("intern.caller")
	if decFn.NumUniqueCallSigs() != 3 || decFn.NumCallSigs() != nCalls {
		t.Fatalf("decoded callSig counts = (%d unique, %d refs), want (3, %d)",
			decFn.NumUniqueCallSigs(), decFn.NumCallSigs(), nCalls)
	}

	// Verify ShardPlan content hash matches MaterializeShard bit-for-bit.
	VerifyMaterializedShardHash.Store(true)
	defer VerifyMaterializedShardHash.Store(false)
	other := c.CloneMutable()
	f2 := other.AddFunc(FuncSpec{Sym: "intern.other", Sig: FuncSig{}})
	f2.SetBlock(f2.AddBlock(), BlockRet, nil, nil)
	other.Freeze()
	plan, err := PlanShards(other, ShardOptions{SoloFuncWeight: 1})
	if err != nil {
		t.Fatalf("PlanShards: %v", err)
	}
	for i := range plan.NumShards() {
		sc, err := MaterializeShard(plan, i)
		if err != nil {
			t.Fatalf("MaterializeShard(%d): %v", i, err)
		}
		if sc.Hash != plan.ContentHash(i) {
			t.Fatalf("shard %d hash mismatch", i)
		}
	}
}

func TestInPlaceMutateEliminateAndMoveShardParity(t *testing.T) {
	c := NewCGU("mut.move", 8)
	voidT := c.AddType(PhysVoid, 0, 1)
	i64T := c.AddType(PhysI64, 8, 8)
	ptrT := c.AddType(PhysPtr, 8, 8)

	sigA := FuncSig{CallConv: CCGo, Params: []ParamSpec{{TypeID: ptrT}}, Results: []TypeID{i64T}}
	sigB := FuncSig{CallConv: CCGo, Params: []ParamSpec{{TypeID: i64T}, {TypeID: ptrT}}, Results: []TypeID{i64T}}
	c.AddFunc(FuncSpec{Sym: "ext.a", Sig: sigA, Linkage: LinkExternal})
	c.AddFunc(FuncSpec{Sym: "ext.b", Sig: sigB, Linkage: LinkExternal})

	fn := c.AddFunc(FuncSpec{
		Sym:     "mut.f",
		Sig:     FuncSig{CallConv: CCGo, Params: []ParamSpec{{TypeID: ptrT}}, Results: []TypeID{i64T}},
		Linkage: LinkExternal,
	})
	b0 := fn.AddBlock()
	b1 := fn.AddBlock()
	b2 := fn.AddBlock()
	p0 := fn.AddValue(b0, OpParam, ptrT, 0, "p0")
	deadCall := fn.AddValue(b0, OpCall, i64T, int64(CCGo), "ext.a", p0)
	fn.SetCallSig(deadCall, sigA)
	mutCall := fn.AddValue(b0, OpCall, voidT, int64(CCGo), "ext.a", p0)
	fn.SetCallSig(mutCall, sigA)
	fn.SetBlock(b0, BlockPlain, nil, []ssa.BlockID{b2})

	fn.SetBlock(b1, BlockPlain, nil, []ssa.BlockID{b2})
	c1 := fn.AddValue(b1, OpConstInt, i64T, 1, "")
	phi := fn.AddValue(b2, OpPhi, i64T, 0, "", deadCall, c1)
	liveCall := fn.AddValue(b2, OpCall, i64T, int64(CCGo), "ext.b", phi, p0)
	fn.SetCallSig(liveCall, sigB)
	fn.SetBlock(b2, BlockRet, []ssa.ValueID{liveCall}, nil)

	// Exercise M1 in-place helpers directly on M2's noscan arenas.
	ins := fn.InsertValueAt(b0, 1, OpConstInt, i64T, 42, "")
	fn.MutateValue(mutCall, OpStore, voidT, 8, "", p0, ins)
	fn.EliminateValues(map[ssa.ValueID]ssa.ValueID{deadCall: ins})
	fn.NormalizePredOrder()

	other := c.AddFunc(FuncSpec{Sym: "mut.other", Sig: FuncSig{}, Linkage: LinkExternal})
	other.SetBlock(other.AddBlock(), BlockRet, nil, nil)

	c.Freeze()
	if got := fn.NumUniqueCallSigs(); got != 1 {
		t.Fatalf("expected compactCallSigPool to drop dead sigA, got %d unique sigs", got)
	}
	if fn.BlockValueID(b0, 1) != ins {
		t.Fatalf("InsertValueAt did not place value at index 1")
	}

	VerifyMaterializedShardHash.Store(true)
	defer VerifyMaterializedShardHash.Store(false)
	plan, err := PlanShards(c, ShardOptions{SoloFuncWeight: 1})
	if err != nil {
		t.Fatalf("PlanShards: %v", err)
	}
	for i := range plan.NumShards() {
		sc, err := MaterializeShardMove(plan, i)
		if err != nil {
			t.Fatalf("MaterializeShardMove(%d): %v", i, err)
		}
		if sc.Hash != plan.ContentHash(i) {
			t.Fatalf("moved shard %d hash mismatch", i)
		}
	}
}
