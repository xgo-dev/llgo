//go:build llgo && !baremetal && wasip1 && wasm && llgo.wasi_threads

package runtime

import "unsafe"

func wasmCallerHasG() bool {
	gp := (*g)(unsafe.Pointer(currentG))
	return gp != nil && gp.context != nil
}
