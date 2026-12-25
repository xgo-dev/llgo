package lir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestCABIStructPaddingLogicalTypeSignAndResultSpecs(t *testing.T) {
	cgu := lir.NewCGU("lir.cabimeta", 8)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	arr4T := cgu.AddArrayType(i8T, 4)
	arr9T := cgu.AddArrayType(i64T, 9)

	// Packed struct with artificial padding vs real [4]byte field.
	padPacked := cgu.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{f32T, arr4T, f64T}, []bool{false, true, false})
	realPacked := cgu.AddStructType(16, 8, true, f32T, arr4T, f64T)
	// Unpacked struct { float, double } -> FieldOffset aligns field 1 to offset 8.
	unpackedFD := cgu.AddStructType(16, 8, false, f32T, f64T)
	s72T := cgu.AddStructType(72, 8, false, arr9T)

	ptPad := cgu.Type(padPacked)
	if !ptPad.HasPaddingFields() || ptPad.IsPaddingField(0) || !ptPad.IsPaddingField(1) || ptPad.IsPaddingField(2) || ptPad.IsPaddingField(-1) || ptPad.IsPaddingField(9) {
		t.Fatalf("unexpected padFields queries on padPacked")
	}
	if ptPad.FieldOffset(0) != 0 || ptPad.FieldOffset(1) != 4 || ptPad.FieldOffset(2) != 8 || ptPad.FieldOffset(-1) != 0 || ptPad.FieldOffset(9) != 0 {
		t.Fatalf("unexpected packed FieldOffsets: %d, %d, %d", ptPad.FieldOffset(0), ptPad.FieldOffset(1), ptPad.FieldOffset(2))
	}
	ptReal := cgu.Type(realPacked)
	if ptReal.HasPaddingFields() {
		t.Fatal("realPacked must not report HasPaddingFields")
	}
	ptUnpacked := cgu.Type(unpackedFD)
	if ptUnpacked.FieldOffset(0) != 0 || ptUnpacked.FieldOffset(1) != 8 {
		t.Fatalf("unpackedFD FieldOffsets = (%d, %d), want (0, 8)", ptUnpacked.FieldOffset(0), ptUnpacked.FieldOffset(1))
	}
	if cgu.Type(i32T).FieldOffset(0) != 0 {
		t.Fatal("non-struct FieldOffset must be 0")
	}

	// ParamSpec.EffectiveType, ResultSpec.EffectiveType, FuncSig.ResultSpecAt.
	psDirect := lir.ParamSpec{TypeID: i8T, Sign: lir.SignSigned}
	if psDirect.EffectiveType() != i8T {
		t.Fatalf("psDirect.EffectiveType = %d, want %d", psDirect.EffectiveType(), i8T)
	}
	psLogical := lir.ParamSpec{TypeID: ptrT, LogicalType: s72T, Attr: lir.ParamByVal, ByValSize: 72}
	if psLogical.EffectiveType() != s72T {
		t.Fatalf("psLogical.EffectiveType = %d, want %d", psLogical.EffectiveType(), s72T)
	}
	rsDirect := lir.ResultSpec{TypeID: i8T, Sign: lir.SignUnsigned}
	if rsDirect.EffectiveType() != i8T {
		t.Fatalf("rsDirect.EffectiveType = %d, want %d", rsDirect.EffectiveType(), i8T)
	}
	rsLogical := lir.ResultSpec{TypeID: ptrT, LogicalType: s72T}
	if rsLogical.EffectiveType() != s72T {
		t.Fatalf("rsLogical.EffectiveType = %d, want %d", rsLogical.EffectiveType(), s72T)
	}
	sigWithSpecs := lir.FuncSig{
		CallConv:    lir.CCC,
		Params:      []lir.ParamSpec{psDirect, psLogical},
		Results:     []lir.TypeID{i8T},
		ResultSpecs: []lir.ResultSpec{rsDirect},
	}
	if got := sigWithSpecs.ResultSpecAt(0); got != rsDirect {
		t.Fatalf("ResultSpecAt(0) = %+v, want %+v", got, rsDirect)
	}
	sigWithoutSpecs := lir.FuncSig{Results: []lir.TypeID{i32T}}
	if got := sigWithoutSpecs.ResultSpecAt(0); got.TypeID != i32T || got.Sign != lir.SignUnknown {
		t.Fatalf("fallback ResultSpecAt(0) = %+v, want {TypeID:%d}", got, i32T)
	}
	if got := sigWithoutSpecs.ResultSpecAt(5); got != (lir.ResultSpec{}) {
		t.Fatalf("out-of-range ResultSpecAt(5) = %+v, want zero", got)
	}

	// Valid CGU with LogicalType (>64B), Sign, ResultSpecs, and padFields verifies & shards cleanly.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.valid",
		Sig: lir.FuncSig{
			CallConv:    lir.CCC,
			Params:      []lir.ParamSpec{{TypeID: padPacked}, psDirect, psLogical},
			Results:     []lir.TypeID{i8T},
			ResultSpecs: []lir.ResultSpec{{TypeID: i8T, Sign: lir.SignUnsigned}},
		},
	})
	b0 := fn.AddBlock()
	_ = fn.AddValue(b0, lir.OpParam, padPacked, 0, "")
	p1 := fn.AddValue(b0, lir.OpParam, i8T, 1, "")
	_ = fn.AddValue(b0, lir.OpParam, ptrT, 2, "")
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{p1}, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(64); err != nil {
		t.Fatalf("cgu.VerifyAggregateLimit(64): %v", err)
	}
	shards, err := lir.ShardCGU(cgu, lir.ShardOptions{MinFuncsToShard: 1, FixedBuckets: 2})
	if err != nil || len(shards) == 0 {
		t.Fatalf("ShardCGU: %v", err)
	}
	for _, sh := range shards {
		if err := sh.Verify(); err != nil {
			t.Fatalf("shard.Verify: %v", err)
		}
		if err := sh.VerifyAggregateLimit(64); err != nil {
			t.Fatalf("shard.VerifyAggregateLimit(64): %v", err)
		}
		_ = sh.ComputeHash()
	}

	// Negative verifier checks: invalid LogicalType, invalid Sign, mismatched ResultSpecs.
	checkBadSig := func(name string, sig lir.FuncSig) {
		t.Helper()
		bad := lir.NewCGU("bad."+name, 8)
		bi8 := bad.AddType(lir.PhysI8, 1, 1)
		bi32 := bad.AddType(lir.PhysI32, 4, 4)
		_ = bi8
		_ = bi32
		bad.AddFunc(lir.FuncSpec{Sym: "bad.fn", Sig: sig})
		if err := bad.Verify(); err == nil {
			t.Errorf("%s: expected Verify error, got nil", name)
		}
	}
	checkBadSig("bad_param_logical_type", lir.FuncSig{Params: []lir.ParamSpec{{TypeID: 1, LogicalType: 99}}})
	checkBadSig("bad_param_sign", lir.FuncSig{Params: []lir.ParamSpec{{TypeID: 1, Sign: lir.IntSign(9)}}})
	checkBadSig("result_specs_len_mismatch", lir.FuncSig{Results: []lir.TypeID{1}, ResultSpecs: []lir.ResultSpec{{TypeID: 1}, {TypeID: 1}}})
	checkBadSig("result_specs_type_mismatch", lir.FuncSig{Results: []lir.TypeID{1}, ResultSpecs: []lir.ResultSpec{{TypeID: 2}}})
	checkBadSig("result_specs_bad_logical", lir.FuncSig{Results: []lir.TypeID{1}, ResultSpecs: []lir.ResultSpec{{TypeID: 1, LogicalType: 99}}})
	checkBadSig("result_specs_bad_sign", lir.FuncSig{Results: []lir.TypeID{1}, ResultSpecs: []lir.ResultSpec{{TypeID: 1, Sign: lir.IntSign(9)}}})
}
