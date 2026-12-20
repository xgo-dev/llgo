//go:build (darwin || linux || wasm) && !baremetal

package runtime

import "unsafe"

// getentropy is backed by the host RNG on Linux, Darwin, WASI and Emscripten.
//
//go:linkname getRandEntropy C.getentropy
//go:noescape
func getRandEntropy(data unsafe.Pointer, size uintptr) int32

func newRandProcessSeed() uint64 {
	var seed uint64
	if getRandEntropy(unsafe.Pointer(&seed), unsafe.Sizeof(seed)) == 0 {
		return seed
	}
	return fallbackProcessSeed()
}
