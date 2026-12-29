//go:build llgo && wasm && 32bit

package runtime

//go:linkname wasmMemoryGrow32 llvm.wasm.memory.grow.i32
func wasmMemoryGrow32(mem int32, delta int32) int32

//go:nosplit
func wasmGrowPages(pages uintptr) uintptr {
	if pages > 0x7fffffff {
		return 0
	}
	old := wasmMemoryGrow32(0, int32(pages))
	if old <= 0 {
		return 0
	}
	return uintptr(old)
}
