//go:build !wasm

package runtime

func memProfileFrameForPC(uintptr) (CallerFrame, bool) {
	return CallerFrame{}, false
}
