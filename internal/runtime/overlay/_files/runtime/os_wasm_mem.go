//go:build llgo && wasm

package runtime

import "unsafe"

// Dynamic linear-memory page allocator for WebAssembly targets (wasip1/wasm
// and js/wasm) backed directly by memory.grow (64 KiB Wasm pages), avoiding
// fixed static BSS heap caps and keeping GC spans 16 KiB-aligned.

const wasmLinearPageSize = 65536

var (
	wasmBumpCur uintptr
	wasmBumpEnd uintptr
)

//go:nosplit
func wasmAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	align := uintptr(16)
	if size >= 16384 {
		align = 16384
	}
	cur := (wasmBumpCur + align - 1) &^ (align - 1)
	if cur >= wasmBumpCur && cur+size >= cur && cur+size <= wasmBumpEnd {
		wasmBumpCur = cur + size
		return unsafe.Pointer(cur)
	}
	pages := (size + wasmLinearPageSize - 1) / wasmLinearPageSize
	if pages == 0 {
		pages = 1
	}
	oldPages := wasmGrowPages(pages)
	if oldPages == 0 {
		return nil
	}
	osOnWasmMemoryGrow()
	base := oldPages * wasmLinearPageSize
	end := (oldPages + pages) * wasmLinearPageSize
	wasmBumpCur = base + size
	wasmBumpEnd = end
	return unsafe.Pointer(base)
}
