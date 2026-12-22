//go:build !wasm || llgo.wasm.emscripten.memory64

package gc

import "unsafe"

// Native ILP32 (AddrSize=4), native LP64/LLP64 (AddrSize=8), and Wasm64 J64
// (-tags=llgo.wasm.emscripten.memory64, WordSize=8, AddrSize=8) all have
// physical address width equal to Go pointer storage width.
const hostPhysAddrSize = int64(unsafe.Sizeof(unsafe.Pointer(nil)))
