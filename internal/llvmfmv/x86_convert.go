package llvmfmv

import (
	"strings"

	"github.com/xgo-dev/llvm"
)

// The columns correspond to the integer result. LLVM names the narrow signed
// dword converters after SSE2/AVX; all unsigned and qword encodings are EVEX.
var x86CVTT = map[string][4]string{
	"Float32x4":  {"sse2.cvttps2dq", "avx512.mask.cvttps2udq.128", "avx512.mask.cvttps2qq.256", "avx512.mask.cvttps2uqq.256"},
	"Float32x8":  {"avx.cvtt.ps2dq.256", "avx512.mask.cvttps2udq.256", "avx512.mask.cvttps2qq.512", "avx512.mask.cvttps2uqq.512"},
	"Float32x16": {"avx512.mask.cvttps2dq.512", "avx512.mask.cvttps2udq.512", "", ""},
	"Float64x2":  {"sse2.cvttpd2dq", "avx512.mask.cvttpd2udq.128", "avx512.mask.cvttpd2qq.128", "avx512.mask.cvttpd2uqq.128"},
	"Float64x4":  {"avx.cvtt.pd2dq.256", "avx512.mask.cvttpd2udq.256", "avx512.mask.cvttpd2qq.256", "avx512.mask.cvttpd2uqq.256"},
	"Float64x8":  {"avx512.mask.cvttpd2dq.512", "avx512.mask.cvttpd2udq.512", "avx512.mask.cvttpd2qq.512", "avx512.mask.cvttpd2uqq.512"},
}

var x86CVTTColumn = map[string]int{"ConvertToInt32": 0, "ConvertToUint32": 1, "ConvertToInt64": 2, "ConvertToUint64": 3}

func x86FloatUnaryInstruction(result llvm.Type, tag string) (op x86GuardedMethod) {
	if tag == "Round" {
		lanes, kind := result.VectorSize(), result.ElementType().TypeKind()
		if kind == llvm.FloatTypeKind && (lanes == 4 || lanes == 8) ||
			kind == llvm.DoubleTypeKind && (lanes == 2 || lanes == 4) {
			op.feature, op.intrinsic = featureAVX, "llvm.roundeven"
		}
		return
	}
	recv, method, _ := strings.Cut(tag, ".")
	column, ok := x86CVTTColumn[method]
	if !ok {
		return
	}
	name := x86CVTT[recv][column]
	if name == "" {
		return
	}
	op.intrinsic = "llvm.x86." + name
	sig := result.Context().IntrinsicType(llvm.LookupIntrinsicID(op.intrinsic), nil)
	if sig.ReturnType() != result {
		return x86GuardedMethod{}
	}
	op.input = sig.ParamTypes()[0]
	op.feature = featureAVX
	if strings.HasPrefix(name, "avx512.") {
		op.feature, op.maskedConvert = predicateBits["x86.avx512"], true
	}
	return
}

// The unmasked x86 EVEX conversion is represented by LLVM with an all-ones
// mask. The 512-bit variant also takes the MXCSR rounding-control immediate.
func (op x86GuardedMethod) emitMaskedConvert(b llvm.Builder, x llvm.Value) llvm.Value {
	id := llvm.LookupIntrinsicID(op.intrinsic)
	params := op.vector.Context().IntrinsicType(id, nil).ParamTypes()
	args := []llvm.Value{x, llvm.ConstNull(op.vector), llvm.ConstAllOnes(params[2])}
	if len(params) == 4 {
		args = append(args, llvm.ConstInt(params[3], 4, false))
	}
	return b.CreateIntrinsic(op.vector, id, args, "")
}
