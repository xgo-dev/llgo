package llvmfmv

import "github.com/xgo-dev/llvm"

// X86VPCLMUL512Attribute marks the halves selected by CarrylessMultiply*
// under the Go AVX512VPCLMULQDQ predicate. The method signature gives its width.
const X86VPCLMUL512Attribute = "llgo.x86.vpclmul512"
const vpclmul512Query = "x86.avx512vpclmulqdq"

var pclmulIntrinsic = map[int]string{
	2: "llvm.x86.pclmulqdq.256",
	4: "llvm.x86.pclmulqdq.256",
	8: "llvm.x86.pclmulqdq.512",
}

func emitVPCLMUL(b llvm.Builder, x, y llvm.Value, selector uint64) llvm.Value {
	result := x.Type()
	offset := llvm.ConstInt(result.Context().Int64Type(), 0, false)
	if result.VectorSize() == 2 {
		// VEX.128 needs the separate PCLMULQDQ bit, and EVEX.128 needs AVX512VL.
		// VEX.256 is covered by the VPCLMULQDQ guard. Its halves are independent.
		wide := llvm.VectorType(result.ElementType(), 4)
		insert := llvm.LookupIntrinsicID("llvm.vector.insert")
		x = b.CreateIntrinsic(wide, insert, []llvm.Value{llvm.Undef(wide), x, offset}, "")
		y = b.CreateIntrinsic(wide, insert, []llvm.Value{llvm.Undef(wide), y, offset}, "")
	}
	intrinsic := pclmulIntrinsic[result.VectorSize()]
	product := b.CreateIntrinsic(x.Type(), llvm.LookupIntrinsicID(intrinsic), []llvm.Value{
		x, y, llvm.ConstInt(result.Context().Int8Type(), selector, false),
	}, "")
	if product.Type() != result {
		return b.CreateIntrinsic(result, llvm.LookupIntrinsicID("llvm.vector.extract"), []llvm.Value{product, offset}, "")
	}
	return product
}
