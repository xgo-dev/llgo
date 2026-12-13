package llvmfmv

import (
	"strings"

	"github.com/xgo-dev/llvm"
)

// The VBMI2 query guarantees the ZMM instruction. Without VL, LLVM 22
// otherwise scalarizes narrow byte compress or changes the element size.
func useZMMCompress(fn llvm.Value, baseline string, enabled uint64) bool {
	return enabled&predicateBits["x86.avx512vbmi2"] != 0 && !hasAVX512VL(fn, baseline)
}

func hasAVX512VL(fn llvm.Value, baseline string) bool {
	vl := baseline == "v4"
	if cpu := stringAttribute(fn, "target-cpu"); cpu != "" {
		vl = cpu == "x86-64-v4"
	}
	// A local feature override follows the CPU floor. Fall back to the
	// ZMM encoding when VL or one of its prerequisites may be disabled.
	for feature := range strings.SplitSeq(stringAttribute(fn, "target-features"), ",") {
		if feature == "+avx512vl" {
			vl = true
		} else if strings.HasPrefix(feature, "-") {
			vl = false
		}
	}
	return vl
}

func narrowVBMI2Compress(fn llvm.Value) bool {
	if fn.IsNil() || !strings.HasPrefix(fn.Name(), "llvm.experimental.vector.compress.") {
		return false
	}
	t := fn.GlobalValueType().ReturnType()
	if t.TypeKind() != llvm.VectorTypeKind || t.ElementType().TypeKind() != llvm.IntegerTypeKind {
		return false
	}
	elem := t.ElementType().IntTypeWidth()
	width := t.VectorSize() * elem
	return (elem == 8 || elem == 16) && (width == 128 || width == 256)
}

func emitZMMCompress(b llvm.Builder, x, mask, passthru llvm.Value) llvm.Value {
	t := x.Type()
	lanes := 512 / t.ElementType().IntTypeWidth()
	wide := llvm.VectorType(t.ElementType(), lanes)
	maskType := llvm.VectorType(mask.Type().ElementType(), lanes)
	index := llvm.ConstInt(t.Context().Int64Type(), 0, false)
	insert := func(base, v llvm.Value) llvm.Value {
		return b.CreateIntrinsic(base.Type(), llvm.LookupIntrinsicID("llvm.vector.insert"), []llvm.Value{base, v, index}, "")
	}
	// Inactive high lanes cannot displace the low passthru elements.
	args := []llvm.Value{insert(llvm.Undef(wide), x), insert(llvm.ConstNull(maskType), mask), insert(llvm.ConstNull(wide), passthru)}
	v := b.CreateIntrinsic(wide, llvm.LookupIntrinsicID("llvm.experimental.vector.compress"), args, "")
	return b.CreateIntrinsic(t, llvm.LookupIntrinsicID("llvm.vector.extract"), []llvm.Value{v, index}, "")
}
