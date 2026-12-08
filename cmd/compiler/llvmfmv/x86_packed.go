package llvmfmv

import "github.com/xgo-dev/llvm"

const X86PackedAttribute = "llgo.x86.packed"

type packedShape struct {
	method string
	kind   llvm.TypeKind
	bits   int
}

// The columns are the LLVM intrinsics for 128, 256 and 512 bits. LLVM names
// its 128-bit intrinsics after the original SSE encoding. With +avx it emits
// their VEX forms, whose CPUID requirement is AVX.
var x86Packed = map[packedShape][3]string{
	{"SaturateToInt16Concat", llvm.IntegerTypeKind, 16}:         {"sse2.packssdw.128", "", ""},
	{"SaturateToUint16Concat", llvm.IntegerTypeKind, 16}:        {"sse41.packusdw", "", ""},
	{"SaturateToUint16ConcatGrouped", llvm.IntegerTypeKind, 16}: {"", "avx2.packusdw", "avx512.packusdw.512"},
	{"SaturateToInt16ConcatGrouped", llvm.IntegerTypeKind, 16}:  {"", "avx2.packssdw", "avx512.packssdw.512"},
	{"AddOddSubEven", llvm.FloatTypeKind, 32}:                   {"sse3.addsub.ps", "avx.addsub.ps.256", ""},
	{"AddOddSubEven", llvm.DoubleTypeKind, 64}:                  {"sse3.addsub.pd", "avx.addsub.pd.256", ""},
	{"ConcatAddPairs", llvm.FloatTypeKind, 32}:                  {"sse3.hadd.ps", "", ""},
	{"ConcatAddPairs", llvm.DoubleTypeKind, 64}:                 {"sse3.hadd.pd", "", ""},
	{"ConcatSubPairs", llvm.FloatTypeKind, 32}:                  {"sse3.hsub.ps", "", ""},
	{"ConcatSubPairs", llvm.DoubleTypeKind, 64}:                 {"sse3.hsub.pd", "", ""},
	{"ConcatAddPairs", llvm.IntegerTypeKind, 16}:                {"ssse3.phadd.w.128", "", ""},
	{"ConcatAddPairs", llvm.IntegerTypeKind, 32}:                {"ssse3.phadd.d.128", "", ""},
	{"ConcatSubPairs", llvm.IntegerTypeKind, 16}:                {"ssse3.phsub.w.128", "", ""},
	{"ConcatSubPairs", llvm.IntegerTypeKind, 32}:                {"ssse3.phsub.d.128", "", ""},
	{"ConcatAddPairsSaturated", llvm.IntegerTypeKind, 16}:       {"ssse3.phadd.sw.128", "", ""},
	{"ConcatSubPairsSaturated", llvm.IntegerTypeKind, 16}:       {"ssse3.phsub.sw.128", "", ""},
	{"DotProductPairsSaturated", llvm.IntegerTypeKind, 16}:      {"ssse3.pmadd.ub.sw.128", "avx2.pmadd.ub.sw", "avx512.pmaddubs.w.512"},
	{"PermuteOrZero", llvm.IntegerTypeKind, 8}:                  {"ssse3.pshuf.b.128", "", ""},
	{"PermuteOrZeroGrouped", llvm.IntegerTypeKind, 8}:           {"", "avx2.pshuf.b", "avx512.pshuf.b.512"},
	{"MulSign", llvm.IntegerTypeKind, 8}:                        {"ssse3.psign.b.128", "avx2.psign.b", ""},
	{"MulSign", llvm.IntegerTypeKind, 16}:                       {"ssse3.psign.w.128", "avx2.psign.w", ""},
	{"MulSign", llvm.IntegerTypeKind, 32}:                       {"ssse3.psign.d.128", "avx2.psign.d", ""},
}

func (a *wideABI) packedInstruction(result llvm.Type, method string) (op x86GuardedMethod) {
	elem := result.ElementType()
	bits := int(a.data.TypeSizeInBits(elem))
	width := result.VectorSize() * bits
	// A value already in a vector register needs no temporary expandload.
	if method == "Expand" && width == 512 && elem.TypeKind() == llvm.IntegerTypeKind && (bits == 8 || bits == 16) {
		op.feature, op.intrinsic = predicateBits["x86.avx512vbmi2"], "llvm.x86.avx512.mask.expand"
		return
	}
	names := x86Packed[packedShape{method, elem.TypeKind(), bits}]
	var name string
	switch width {
	case 128:
		op.feature, name = featureAVX, names[0]
	case 256:
		op.feature, name = featureAVX2, names[1]
		if method == "AddOddSubEven" {
			op.feature = featureAVX
		}
	case 512:
		op.feature, name = predicateBits["x86.avx512"], names[2]
	}
	if name != "" {
		op.intrinsic = "llvm.x86." + name
		switch method {
		case "DotProductPairsSaturated":
			op.input = llvm.VectorType(result.Context().Int8Type(), width/8)
		case "SaturateToInt16Concat", "SaturateToUint16Concat", "SaturateToUint16ConcatGrouped", "SaturateToInt16ConcatGrouped":
			op.input = llvm.VectorType(result.Context().Int32Type(), width/32)
		}
	}
	return
}

// AlternatingFloat selects even and odd lanes from two arithmetic results.
// With three arguments each selected lane retains fused, single-rounding arithmetic.
func AlternatingFloat(b llvm.Builder, args []llvm.Value, subtractOdd bool) llvm.Value {
	x, y := args[0], args[1]
	var sub, add llvm.Value
	if len(args) == 2 {
		sub, add = b.CreateFSub(x, y, ""), b.CreateFAdd(x, y, "")
	} else {
		fma := func(z llvm.Value) llvm.Value {
			return b.CreateIntrinsic(x.Type(), llvm.LookupIntrinsicID("llvm.fma"), []llvm.Value{x, y, z}, "")
		}
		sub, add = fma(b.CreateFNeg(args[2], "")), fma(args[2])
	}
	if subtractOdd {
		sub, add = add, sub
	}
	n := x.Type().VectorSize()
	mask := make([]llvm.Value, n)
	for i := range mask {
		mask[i] = llvm.ConstInt(x.Type().Context().Int32Type(), uint64(i+(i%2)*n), false)
	}
	return b.CreateShuffleVector(sub, add, llvm.ConstVector(mask, false), "")
}

func (a *wideABI) packedFMA(result llvm.Type, method string) (op x86GuardedMethod) {
	elem := result.ElementType().TypeKind()
	if elem != llvm.FloatTypeKind && elem != llvm.DoubleTypeKind {
		return
	}
	switch method {
	case "MulAddEvenSubOdd", "MulAddOddSubEven":
		op.alternatingFMA = method
	case "MulAdd":
	default:
		return
	}
	switch a.data.TypeSizeInBits(result) {
	case 128, 256:
		op.feature = predicateBits["x86.fma"]
	case 512:
		op.feature = predicateBits["x86.avx512"]
	default:
		return
	}
	op.intrinsic = "llvm.fma"
	return
}
