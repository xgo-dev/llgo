package llvm_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

type customWinVectorClassifier struct{}

func (customWinVectorClassifier) Name() string { return "custom-win-vectorcall" }

func (customWinVectorClassifier) Matches(t cabi.Target, cc lir.CallConv) bool {
	return t.Family == cabi.FamilyWin64 && cc == lir.CCC
}

func (customWinVectorClassifier) ScalarExt(_ cabi.Target, kind lir.PhysKind, _ lir.IntSign) cabi.ExtAttr {
	if kind == lir.PhysI1 {
		return cabi.ExtZeroExt
	}
	return cabi.ExtNone
}

func (customWinVectorClassifier) ClassifyReturn(_ cabi.Target, ty cabi.Type) cabi.RetPlan {
	if elem, cnt, ok := cabi.ClassifyHFA(ty, 4); ok {
		return cabi.RetPlan{
			Kind:          cabi.RetCoerce,
			CoerceTypes:   []cabi.CoerceType{cabi.CoerceArrayOf(elem, int64(cnt))},
			CoerceOffsets: []int64{0},
			Size:          ty.Size,
			Align:         max(ty.Align, 1),
		}
	}
	return cabi.RetPlan{Kind: cabi.RetSRet, Size: ty.Size, Align: max(ty.Align, 1)}
}

func (customWinVectorClassifier) NewState(_ cabi.Target, _ bool) cabi.CallState { return nil }

func (customWinVectorClassifier) ClassifyParam(_ cabi.Target, ty cabi.Type, _ cabi.CallState) cabi.ParamPlan {
	if elem, cnt, ok := cabi.ClassifyHFA(ty, 4); ok {
		return cabi.ParamPlan{
			Kind:          cabi.PassCoerce,
			CoerceTypes:   []cabi.CoerceType{cabi.CoerceArrayOf(elem, int64(cnt))},
			CoerceOffsets: []int64{0},
			Size:          ty.Size,
			Align:         max(ty.Align, 1),
		}
	}
	return cabi.ParamPlan{Kind: cabi.PassIndirect, Size: ty.Size, Align: max(ty.Align, 1)}
}

func TestEmitIRWithCustomCABIRegistryAndStdcallSpecRules(t *testing.T) {
	cgu := lir.NewCGU("demo.customreg", 8)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	vec3T := cgu.AddStructType(12, 4, false, f32T, f32T, f32T)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.EchoVec3",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: vec3T}},
			Results:  []lir.TypeID{vec3T},
		},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, vec3T, 0, "")
	res := fn.AddValue(b0, lir.OpCall, vec3T, int64(lir.CCC), "ext.vec_helper", p0)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{res}, nil)

	// Stdcall function + tail-flagged call on Win64:
	//   - Win64 maps CCStdcall to default LLVM CC (not x86_stdcallcc).
	//   - CCStdcall.Spec().AllowTailCall == false suppresses tail call emission.
	fnStd := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.StdWin64",
		Sig: lir.FuncSig{
			CallConv: lir.CCStdcall,
			Params:   []lir.ParamSpec{{TypeID: i32T}},
			Results:  []lir.TypeID{i32T},
		},
	})
	sb0 := fnStd.AddBlock()
	sp0 := fnStd.AddValue(sb0, lir.OpParam, i32T, 0, "")
	stdCall := fnStd.AddValue(sb0, lir.OpCall, i32T, int64(lir.CCStdcall), "ext.std_helper", sp0)
	fnStd.Value(stdCall).AddFlags(llvm.FlagTail)
	fnStd.SetBlock(sb0, lir.BlockRet, []ssa.ValueID{stdCall}, nil)

	win64 := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}

	// Default registry: Win64 passes 12B vec3 via hidden sret + indirect ptr.
	defaultIR, err := llvm.EmitIR(cgu, backend.Options{Target: win64})
	if err != nil {
		t.Fatalf("EmitIR(default): %v", err)
	}
	assertContainsAll(t, defaultIR,
		`define void @"demo.EchoVec3"(ptr sret([12 x i8]) align 4 %p0, ptr %p1)`,
		`declare void @"ext.vec_helper"(ptr sret([12 x i8]) align 4, ptr)`,
		`define i32 @"demo.StdWin64"(i32 %p0)`,
		`  %v2 = call i32 @"ext.std_helper"(i32 %p0)`,
	)
	if strings.Contains(defaultIR, "x86_stdcallcc") {
		t.Fatalf("Win64 must not emit x86_stdcallcc:\n%s", defaultIR)
	}
	if strings.Contains(defaultIR, "tail call i32 @\"ext.std_helper\"") {
		t.Fatalf("CCStdcall (AllowTailCall=false) must not emit tail call:\n%s", defaultIR)
	}

	// Custom isolated registry: registers x86_vectorcallcc + HFA coercion for CCC on Win64.
	customReg := cabi.DefaultRegistry().Clone()
	customReg.RegisterLLVMCallConv(cabi.LLVMCallConvRule{
		CallConv:       lir.CCC,
		DefaultKeyword: "x86_vectorcallcc",
	})
	customReg.RegisterClassifier(customWinVectorClassifier{})

	customIR, err := llvm.EmitIRWithCABIRegistry(cgu, backend.Options{Target: win64}, customReg)
	if err != nil {
		t.Fatalf("EmitIRWithCABIRegistry(custom): %v", err)
	}
	assertContainsAll(t, customIR,
		`define x86_vectorcallcc [3 x float] @"demo.EchoVec3"([3 x float] %p0)`,
		`declare x86_vectorcallcc [3 x float] @"ext.vec_helper"([3 x float])`,
		`call x86_vectorcallcc [3 x float] @"ext.vec_helper"([3 x float]`,
	)
}
