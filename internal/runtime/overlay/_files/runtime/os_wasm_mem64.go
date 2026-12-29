//go:build llgo && wasm && 64bit

package runtime

//go:linkname wasmMemoryGrow64 llvm.wasm.memory.grow.i64
func wasmMemoryGrow64(mem int32, delta int64) int64

//go:nosplit
func wasmGrowPages(pages uintptr) uintptr {
	if uint64(pages) > 0x7fffffffffffffff {
		return 0
	}
	old := wasmMemoryGrow64(0, int64(pages))
	if old <= 0 {
		return 0
	}
	return uintptr(old)
}
