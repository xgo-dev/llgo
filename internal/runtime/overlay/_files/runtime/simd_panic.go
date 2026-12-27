//go:build llgo

package runtime

// gcZeroSentinel gives runtime.gcZeroBase guaranteed 64-byte static alignment
// (recognized by types.isRuntimeGCZeroSentinel) so zero-sized SIMD allocations
// such as new([0]archsimd.Float32x4) satisfy 16B/32B/64B vector alignment.
type gcZeroSentinel struct {
	v uintptr
}

// panicSimdImm panics with Go 1.27's canonical SIMD lane/immediate bounds error.
func panicSimdImm() {
	rtRuntimeErrorPanic("out-of-range immediate for simd intrinsic")
}
