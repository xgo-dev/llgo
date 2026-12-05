package llvmfmv

import "github.com/xgo-dev/llvm"

// X86VPCLMUL512Attribute marks the halves selected by CarrylessMultiply*
// under the Go AVX512VPCLMULQDQ predicate. The method signature gives its width.
const X86VPCLMUL512Attribute = "llgo.x86.vpclmul512"
const vpclmul512Query = "x86.avx512vpclmulqdq"

var pclmulIntrinsic = map[int]string{
	2: "llvm.x86.pclmulqdq",
	4: "llvm.x86.pclmulqdq.256",
	8: "llvm.x86.pclmulqdq.512",
}

func emitVPCLMUL(b llvm.Builder, x, y llvm.Value, selector uint64) llvm.Value {
	intrinsic := pclmulIntrinsic[x.Type().VectorSize()]
	return b.CreateIntrinsic(x.Type(), llvm.LookupIntrinsicID(intrinsic), []llvm.Value{
		x, y, llvm.ConstInt(x.Type().Context().Int8Type(), selector, false),
	}, "")
}
