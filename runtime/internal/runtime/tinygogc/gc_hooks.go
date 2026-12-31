//go:build baremetal && !nogc

package tinygogc

import (
	"unsafe"
	_ "unsafe"
)

// LLGoFiles compiles the C shims that invoke the allocator hooks. The hooks
// are C function pointers; on Xtensa the Go register ABI differs from the
// windowed C ABI, so a func-value call from Go would pass the arguments in
// the wrong registers. Calling them from C keeps both sides on the C ABI.
const LLGoFiles = "_wrap/gc_hooks.c"

//go:linkname cHookMalloc C.llgo_gc_hook_malloc
func cHookMalloc(fn unsafe.Pointer, size uintptr) unsafe.Pointer

//go:linkname cHookCalloc C.llgo_gc_hook_calloc
func cHookCalloc(fn unsafe.Pointer, nmemb, size uintptr) unsafe.Pointer

//go:linkname cHookRealloc C.llgo_gc_hook_realloc
func cHookRealloc(fn unsafe.Pointer, ptr unsafe.Pointer, size uintptr) unsafe.Pointer

//go:linkname cHookFree C.llgo_gc_hook_free
func cHookFree(fn unsafe.Pointer, ptr unsafe.Pointer)
