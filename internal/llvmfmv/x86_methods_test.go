package llvmfmv

import (
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestGuardedX86MethodSignatures(t *testing.T) {
	m := parseModule(t, `target triple = "x86_64-unknown-linux-gnu"
declare <8 x float> @permute(<8 x float>, <8 x i32>) #0
declare <8 x float> @float_indices(<8 x float>, <8 x float>) #0
declare <8 x i32> @missing_table(<8 x i32>, <8 x i32>) #1
declare <4 x i32> @single_table_xmm(<4 x i32>, <4 x i32>) #0
declare <3 x i64> @nonstandard_width(<3 x i64>, <3 x i64>) #0
declare <2 x i128> @unsupported_integer(<2 x i128>, <2 x i128>) #0
declare <16 x half> @unsupported_float(<16 x half>, <16 x i16>) #0
declare <8 x i32> @product_with_dword_lanes(<8 x i32>, <8 x i32>) #2
attributes #0 = { "llgo.x86.permute"="Permute" }
attributes #1 = { "llgo.x86.permute"="ConcatPermute" }
attributes #2 = { "llgo.x86.vpclmul512"="00" }`)
	a := newWideABI(m)
	defer a.data.Dispose()
	for fn := m.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
		a.recordGuardedMethod(fn)
		op, ok := a.guardedMethods[fn]
		if fn.Name() == "permute" {
			if !ok || op.feature != featureAVX2 || op.intrinsic != "llvm.x86.avx2.permps" {
				t.Errorf("permute: registered=%t, feature=%#x, intrinsic=%q; want AVX2 permps", ok, op.feature, op.intrinsic)
			}
		} else if ok {
			t.Errorf("unsupported signature registered for %s", fn.Name())
		}
	}
}
