//go:build llgo && !wasm

package runtime

import "unsafe"

// Non-Wasm targets pass single-pointer direct-interface aggregates with the
// same 1-word register/memory ABI as bare pointers, so no dynamic wrapper is
// needed.

//go:nosplit
func rtWasmWrapDynIfaceMethodLocked(closurePtr unsafe.Pointer, ftyp *rtABIFuncType) unsafe.Pointer {
	_ = ftyp
	return closurePtr
}

//go:nosplit
func gcScanWasmDynIfaceWraps() {}
