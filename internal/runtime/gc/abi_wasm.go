//go:build wasm

package gc

// Wasm32 (wasip1/wasm, js/wasm) uses 64-bit Go word/pointer storage (WordSize=8)
// with 32-bit physical Memory32 addresses (AddrSize=4).
const hostPhysAddrSize int64 = 4
