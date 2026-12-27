//go:build llgo

package runtime

// gcZeroSentinel gives runtime.gcZeroBase and runtime.zeroVal guaranteed
// 64-byte static alignment and an exact 64-byte Go/LLVM element footprint
// (recognized by types.isRuntimeGCZeroSentinel) so zero-sized SIMD allocations
// such as new([0]archsimd.Float32x4) and missing-key map lookups satisfy
// 16B/32B/64B vector alignment across the full abi.ZeroValSize buffer.
type gcZeroSentinel struct {
	_ [64]byte
}

// panicSimdImm panics with Go 1.27's canonical SIMD lane/immediate bounds error.
func panicSimdImm() {
	rtRuntimeErrorPanic("out-of-range immediate for simd intrinsic")
}
