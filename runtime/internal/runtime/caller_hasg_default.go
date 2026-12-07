//go:build !llgo || !wasm

package runtime

func wasmCallerHasG() bool { return true }
