package cabi

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestAVRTargetClassification(t *testing.T) {
	for _, name := range []string{"atmega328p", "arduino"} {
		spec, err := target.Resolve("", "", name)
		if err != nil {
			t.Fatalf("target.Resolve(%q): %v", name, err)
		}
		ct := ResolveTarget(spec, spec.PtrSize())
		if ct.Family != FamilyAVR {
			t.Fatalf("%s: Family = %v, want %v", name, ct.Family, FamilyAVR)
		}
		if ct.AddrSize != 2 || ct.I64Align != 1 {
			t.Fatalf("%s: AddrSize=%d I64Align=%d, want 2/1", name, ct.AddrSize, ct.I64Align)
		}
		clf, ok := LookupClassifier(ct, lir.CCC)
		if !ok || clf.Name() != "avr" {
			t.Fatalf("%s: LookupClassifier = (%v, %v), want avr", name, clf, ok)
		}
		if ext := ScalarExtAttr(ct, lir.PhysI8, lir.SignSigned); ext != ExtSignExt {
			t.Fatalf("%s: i8 signed ext = %v, want signext", name, ext)
		}
		if ext := ScalarExtAttr(ct, lir.PhysI16, lir.SignSigned); ext != ExtNone {
			t.Fatalf("%s: i16 signed ext = %v, want none", name, ext)
		}
	}
}

func TestAVRAggregateParamReturnAndVariadicABI(t *testing.T) {
	spec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	ct := ResolveTarget(spec, spec.PtrSize())

	cgu := lir.NewCGU("avr_cabi", 2)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i16T := cgu.AddType(lir.PhysI16, 2, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 1)
	f32T := cgu.AddType(lir.PhysF32, 4, 1)

	// 1. 9-byte array struct: Clang AVR passes [9 x i8] directly in registers
	// (NEVER byval), and returns > 8B via sret.
	arr9 := cgu.AddArrayType(i8T, 9)
	s9 := cgu.AddStructType(9, 1, false, arr9)
	planS9, err := ComputePlan(ct, cgu, lir.FuncSig{
		CallConv: lir.CCC,
		Params:   []lir.ParamSpec{{TypeID: s9}},
		Results:  []lir.TypeID{s9},
	}, false)
	if err != nil {
		t.Fatalf("BuildPlan(s9): %v", err)
	}
	if planS9.Params[0].Kind != PassCoerce || len(planS9.Params[0].CoerceTypes) != 1 ||
		planS9.Params[0].CoerceTypes[0].LLVMString() != "[9 x i8]" {
		t.Fatalf("s9 param plan = %+v, want PassCoerce [9 x i8]", planS9.Params[0])
	}
	if planS9.Ret.Kind != RetSRet || !planS9.Ret.HiddenSRet {
		t.Fatalf("s9 ret plan = %+v, want RetSRet", planS9.Ret)
	}

	// 2. 5-byte mixed struct { u8, u32 }: Clang AVR expands top-level fields to (i8, i32)
	// and returns <= 8B in registers as [5 x i8].
	s5 := cgu.AddStructType(5, 1, false, i8T, i32T)
	planS5, err := ComputePlan(ct, cgu, lir.FuncSig{
		CallConv: lir.CCC,
		Params:   []lir.ParamSpec{{TypeID: s5}},
		Results:  []lir.TypeID{s5},
	}, false)
	if err != nil {
		t.Fatalf("BuildPlan(s5): %v", err)
	}
	if planS5.Params[0].Kind != PassCoerce || len(planS5.Params[0].CoerceTypes) != 2 ||
		planS5.Params[0].CoerceTypes[0].LLVMString() != "i8" ||
		planS5.Params[0].CoerceTypes[1].LLVMString() != "i32" {
		t.Fatalf("s5 param plan = %+v, want PassCoerce (i8, i32)", planS5.Params[0])
	}
	if planS5.Ret.Kind != RetCoerce || len(planS5.Ret.CoerceTypes) != 1 ||
		planS5.Ret.CoerceTypes[0].LLVMString() != "[5 x i8]" {
		t.Fatalf("s5 ret plan = %+v, want RetCoerce [5 x i8]", planS5.Ret)
	}

	// 3. 12-byte 3-field struct { u32, u32, u32 }: Clang AVR expands to (i32, i32, i32).
	s12 := cgu.AddStructType(12, 1, false, i32T, i32T, i32T)
	planS12, err := ComputePlan(ct, cgu, lir.FuncSig{
		CallConv: lir.CCC,
		Params:   []lir.ParamSpec{{TypeID: s12}},
		Results:  []lir.TypeID{i32T},
	}, false)
	if err != nil {
		t.Fatalf("BuildPlan(s12): %v", err)
	}
	if planS12.Params[0].Kind != PassCoerce || len(planS12.Params[0].CoerceTypes) != 3 {
		t.Fatalf("s12 param plan = %+v, want 3 coerced i32 params", planS12.Params[0])
	}
	for i, ctPiece := range planS12.Params[0].CoerceTypes {
		if ctPiece.LLVMString() != "i32" {
			t.Fatalf("s12 piece[%d] = %s, want i32", i, ctPiece.LLVMString())
		}
	}

	// 4. Variadic default promotions on AVR: float stays float (C double is 32-bit),
	// i1 promotes to i16 (C int is 16-bit), i16 stays i16.
	vaF32, err := ClassifyVariadicArg(ct, cgu, f32T, lir.SignUnknown)
	if err != nil {
		t.Fatalf("ClassifyVariadicArg(f32): %v", err)
	}
	if vaF32.Kind != PassDirect || vaF32.PromotedTo != CoerceNone || vaF32.Size != 4 {
		t.Fatalf("AVR variadic f32 = %+v, want unpromoted PassDirect 4B float", vaF32)
	}
	vaI1, err := ClassifyVariadicArg(ct, cgu, i1T, lir.SignUnsigned)
	if err != nil {
		t.Fatalf("ClassifyVariadicArg(i1): %v", err)
	}
	if vaI1.Kind != PassDirect || vaI1.PromotedTo != CoerceI16 || vaI1.Size != 2 {
		t.Fatalf("AVR variadic i1 = %+v, want PassDirect promoted to i16", vaI1)
	}
	vaI16, err := ClassifyVariadicArg(ct, cgu, i16T, lir.SignSigned)
	if err != nil {
		t.Fatalf("ClassifyVariadicArg(i16): %v", err)
	}
	if vaI16.Kind != PassDirect || vaI16.PromotedTo != CoerceNone || vaI16.Size != 2 {
		t.Fatalf("AVR variadic i16 = %+v, want unpromoted PassDirect i16", vaI16)
	}
}

func TestAVRReducedTinyReturnCutoff(t *testing.T) {
	tinySpec := &target.Spec{
		Name:      "attiny10",
		Triple:    "avr-unknown-unknown",
		CPU:       "attiny10",
		BuildTags: []string{"avr", "avrtiny", "baremetal"},
	}
	tinySpec.Finalize()
	tinyCT := ResolveTarget(tinySpec, 2)
	if tinyCT.Family != FamilyAVR || !tinyCT.AVRReducedTiny {
		t.Fatalf("attiny10 cabi.Target = %+v, want FamilyAVR + AVRReducedTiny=true", tinyCT)
	}

	megaSpec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve(atmega328p): %v", err)
	}
	megaCT := ResolveTarget(megaSpec, 2)
	if megaCT.AVRReducedTiny {
		t.Fatalf("atmega328p must not set AVRReducedTiny")
	}

	cgu := lir.NewCGU("avrtiny_cabi", 2)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	s4 := cgu.AddStructType(4, 1, false, cgu.AddArrayType(i8T, 4))
	s5 := cgu.AddStructType(5, 1, false, cgu.AddArrayType(i8T, 5))

	// attiny10 (avrtiny): <= 4B returned in registers, >= 5B returned via sret.
	plan4, err := ComputePlan(tinyCT, cgu, lir.FuncSig{CallConv: lir.CCC, Results: []lir.TypeID{s4}}, false)
	if err != nil {
		t.Fatalf("ComputePlan(attiny10, s4): %v", err)
	}
	if plan4.Ret.Kind != RetCoerce || plan4.Ret.HiddenSRet {
		t.Fatalf("attiny10 4B return = %+v, want RetCoerce in regs", plan4.Ret)
	}

	plan5, err := ComputePlan(tinyCT, cgu, lir.FuncSig{CallConv: lir.CCC, Results: []lir.TypeID{s5}}, false)
	if err != nil {
		t.Fatalf("ComputePlan(attiny10, s5): %v", err)
	}
	if plan5.Ret.Kind != RetSRet || !plan5.Ret.HiddenSRet {
		t.Fatalf("attiny10 5B return = %+v, want RetSRet", plan5.Ret)
	}

	// Standard AVR (atmega328p): 5B still returns in registers.
	megaPlan5, err := ComputePlan(megaCT, cgu, lir.FuncSig{CallConv: lir.CCC, Results: []lir.TypeID{s5}}, false)
	if err != nil {
		t.Fatalf("ComputePlan(atmega328p, s5): %v", err)
	}
	if megaPlan5.Ret.Kind != RetCoerce || megaPlan5.Ret.HiddenSRet {
		t.Fatalf("atmega328p 5B return = %+v, want RetCoerce in regs", megaPlan5.Ret)
	}
}
