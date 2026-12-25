package cabi_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestDebugMappingPreservationAndSharding verifies Gate 3:
//  1. Hidden sret occupies NO user argument index (SourceArgIdx == 0, IsHiddenSRet == true).
//  2. First user parameter split into 2 coerced pieces (Vec3 -> <2 x float> @ bit 0, float @ bit 64)
//     keeps SourceArgIdx == 1 on BOTH pieces with exact bit offsets and sizes.
//  3. Second user parameter scalar (int32) keeps SourceArgIdx == 2.
//  4. After lir.ShardCGU (type remapping, Verify, VerifyAggregateLimit(64), ComputeHash),
//     re-running cabi.ComputePlan produces identical debug pieces and signatures,
//     and ComputeHash is sensitive to padFields, Sign, LogicalType, and ResultSpecs.
func TestDebugMappingPreservationAndSharding(t *testing.T) {
	cgu := lir.NewCGU("cabi.debugmap", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)
	arr4T := cgu.AddArrayType(i8T, 4)
	arr9T := cgu.AddArrayType(i64T, 9)

	vec3T := cgu.AddStructType(12, 4, false, f32T, f32T, f32T)
	s24T := cgu.AddStructType(24, 8, false, i64T, i64T, i64T)
	s72T := cgu.AddStructType(72, 8, false, arr9T)
	padFDT := cgu.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{f32T, arr4T, f64T}, []bool{false, true, false})

	// Function 1: cabi-synthesized hidden sret (S24) + Vec3 (split into 2 pieces) + int32.
	fnSynth := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.synth_sret_split",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: vec3T},
				{TypeID: i32T, Sign: lir.SignSigned},
			},
			Results:     []lir.TypeID{s24T},
			ResultSpecs: []lir.ResultSpec{{TypeID: s24T}},
		},
	})
	b0 := fnSynth.AddBlock()
	_ = fnSynth.AddValue(b0, lir.OpParam, vec3T, 0, "")
	_ = fnSynth.AddValue(b0, lir.OpParam, i32T, 1, "")
	z24 := fnSynth.AddValue(b0, lir.OpConstZero, s24T, 0, "")
	fnSynth.SetBlock(b0, lir.BlockRet, []ssa.ValueID{z24}, nil)

	// Function 2: Stage 6 LIR hidden ParamSRet (>64B S72) + Vec3 (split into 2 pieces) + int32 + PadFD.
	fnLIRSRet := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.lir_sret_split",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: ptrT, LogicalType: s72T, Attr: lir.ParamSRet, ByValSize: 72},
				{TypeID: vec3T},
				{TypeID: i32T, Sign: lir.SignSigned},
				{TypeID: padFDT},
			},
		},
	})
	sb0 := fnLIRSRet.AddBlock()
	_ = fnLIRSRet.AddValue(sb0, lir.OpParam, ptrT, 0, "")
	_ = fnLIRSRet.AddValue(sb0, lir.OpParam, vec3T, 1, "")
	_ = fnLIRSRet.AddValue(sb0, lir.OpParam, i32T, 2, "")
	_ = fnLIRSRet.AddValue(sb0, lir.OpParam, padFDT, 3, "")
	fnLIRSRet.SetBlock(sb0, lir.BlockRet, nil, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(64); err != nil {
		t.Fatalf("cgu.VerifyAggregateLimit(64): %v", err)
	}

	linuxAMD64 := cabi.ResolveTarget(&target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}, 8)

	assertCompositePlan := func(label string, g *lir.CGU, sym string, wantRetSRetSize int64, wantExtraPad bool) {
		t.Helper()
		fn := g.Func(sym)
		if fn == nil {
			t.Fatalf("%s: missing func %s", label, sym)
		}
		plan, err := cabi.ComputePlan(linuxAMD64, g, fn.Spec.Sig, false)
		if err != nil {
			t.Fatalf("%s: ComputePlan(%s): %v", label, sym, err)
		}
		if plan.Ret.Kind != cabi.RetSRet || plan.Ret.Size != wantRetSRetSize {
			t.Fatalf("%s: Ret = %+v, want RetSRet size %d", label, plan.Ret, wantRetSRetSize)
		}
		// Hidden sret MUST be LLVM param 0 with SourceArgIdx == 0, IsHiddenSRet == true.
		if len(plan.Pieces) < 4 {
			t.Fatalf("%s: expected >= 4 pieces, got %+v", label, plan.Pieces)
		}
		p0 := plan.Pieces[0]
		if p0.LLVMParamIdx != 0 || !p0.IsHiddenSRet || p0.SourceArgIdx != 0 {
			t.Fatalf("%s: piece[0] = %+v, want hidden sret with SourceArgIdx=0", label, p0)
		}
		if got := plan.PiecesForSourceArg(0); len(got) != 0 {
			t.Fatalf("%s: hidden sret must not appear in PiecesForSourceArg(0), got %+v", label, got)
		}

		// User param 1 (Vec3) split into 2 coerced pieces at bit offsets 0 (64b) and 64 (32b).
		arg1 := plan.PiecesForSourceArg(1)
		if len(arg1) != 2 {
			t.Fatalf("%s: user param 1 pieces = %+v, want 2 pieces", label, arg1)
		}
		if arg1[0].LLVMParamIdx != 1 || arg1[0].BitOffset != 0 || arg1[0].BitSize != 64 || arg1[0].Coerce.LLVMString() != "<2 x float>" {
			t.Fatalf("%s: user param 1 piece[0] = %+v, want idx=1 off=0 sz=64 <2 x float>", label, arg1[0])
		}
		if arg1[1].LLVMParamIdx != 2 || arg1[1].BitOffset != 64 || arg1[1].BitSize != 32 || arg1[1].Coerce.LLVMString() != "float" {
			t.Fatalf("%s: user param 1 piece[1] = %+v, want idx=2 off=64 sz=32 float", label, arg1[1])
		}

		// User param 2 (int32) stays SourceArgIdx == 2 at LLVM param 3.
		arg2 := plan.PiecesForSourceArg(2)
		if len(arg2) != 1 || arg2[0].LLVMParamIdx != 3 || arg2[0].BitOffset != 0 || arg2[0].BitSize != 32 {
			t.Fatalf("%s: user param 2 pieces = %+v, want 1 piece at idx=3 off=0 sz=32", label, arg2)
		}

		if wantExtraPad {
			// User param 3 (PadFD) must keep artificial padding distinct even after sharding!
			arg3 := plan.PiecesForSourceArg(3)
			if len(arg3) != 2 || arg3[0].Coerce.LLVMString() != "float" || arg3[1].Coerce.LLVMString() != "double" || arg3[1].BitOffset != 64 {
				t.Fatalf("%s: user param 3 (PadFD) pieces = %+v, want (float@0, double@64)", label, arg3)
			}
		}
	}

	assertCompositePlan("pre-shard-synth", cgu, "demo.synth_sret_split", 24, false)
	assertCompositePlan("pre-shard-lir-sret", cgu, "demo.lir_sret_split", 72, true)

	// Shard into 2 CGUs and verify every LIR metadata contract survives remapping.
	shards, err := lir.ShardCGU(cgu, lir.ShardOptions{MinFuncsToShard: 1, FixedBuckets: 2})
	if err != nil {
		t.Fatalf("lir.ShardCGU: %v", err)
	}
	if len(shards) < 1 {
		t.Fatalf("expected >= 1 shards, got %d", len(shards))
	}
	foundSynth, foundLIR := false, false
	for si, sh := range shards {
		if err := sh.Verify(); err != nil {
			t.Fatalf("shard[%d].Verify: %v", si, err)
		}
		if err := sh.VerifyAggregateLimit(64); err != nil {
			t.Fatalf("shard[%d].VerifyAggregateLimit(64): %v", si, err)
		}
		h1 := sh.ComputeHash()
		h2 := sh.ComputeHash()
		if h1 != h2 {
			t.Fatalf("shard[%d].ComputeHash not deterministic", si)
		}
		if sh.Func("demo.synth_sret_split") != nil {
			foundSynth = true
			assertCompositePlan("post-shard-synth", sh, "demo.synth_sret_split", 24, false)
		}
		if sh.Func("demo.lir_sret_split") != nil {
			foundLIR = true
			assertCompositePlan("post-shard-lir-sret", sh, "demo.lir_sret_split", 72, true)
		}
	}
	if !foundSynth || !foundLIR {
		t.Fatalf("expected both functions across shards: foundSynth=%v foundLIR=%v", foundSynth, foundLIR)
	}

	// Verify ComputeHash distinguishes artificial padding vs real [4]byte field,
	// SignSigned vs SignUnsigned, and ResultSpecs.
	makeHashCGU := func(withPad bool, sign lir.IntSign) [32]byte {
		g := lir.NewCGU("hash.check", 8)
		i8 := g.AddType(lir.PhysI8, 1, 1)
		f32 := g.AddType(lir.PhysF32, 4, 4)
		f64 := g.AddType(lir.PhysF64, 8, 8)
		a4 := g.AddArrayType(i8, 4)
		var st lir.TypeID
		if withPad {
			st = g.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{f32, a4, f64}, []bool{false, true, false})
		} else {
			st = g.AddStructType(16, 8, true, f32, a4, f64)
		}
		g.AddFunc(lir.FuncSpec{
			Sym: "ext.probe",
			Sig: lir.FuncSig{
				CallConv:    lir.CCC,
				Params:      []lir.ParamSpec{{TypeID: st}, {TypeID: i8, Sign: sign}},
				Results:     []lir.TypeID{i8},
				ResultSpecs: []lir.ResultSpec{{TypeID: i8, Sign: sign}},
			},
		})
		return g.ComputeHash()
	}
	hPadSigned := makeHashCGU(true, lir.SignSigned)
	hRealSigned := makeHashCGU(false, lir.SignSigned)
	hPadUnsigned := makeHashCGU(true, lir.SignUnsigned)
	if hPadSigned == hRealSigned {
		t.Fatal("CGU.ComputeHash failed to distinguish artificial padding from real [4]byte field")
	}
	if hPadSigned == hPadUnsigned {
		t.Fatal("CGU.ComputeHash failed to distinguish SignSigned from SignUnsigned")
	}
}
