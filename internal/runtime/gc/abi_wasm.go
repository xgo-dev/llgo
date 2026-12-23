//go:build wasm && !llgo.wasm.emscripten.memory64

package gc

// Wasm32 W32 (wasip1/wasm) and J32 (js/wasm without memory64) use 64-bit Go
// word/pointer storage (WordSize=8) with 32-bit physical Memory32 addresses (AddrSize=4).
// J64 (js/wasm with -tags=llgo.wasm.emscripten.memory64) selects abi_default.go (AddrSize=8).
const hostPhysAddrSize int64 = 4
