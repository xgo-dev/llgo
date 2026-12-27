//go:build !llgo && !linux && !windows && !wasm

package multicore

func gmpCurrentOSThreadID() uintptr {
	return 0
}
