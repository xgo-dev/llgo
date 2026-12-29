//go:build llgo && !freestanding && !wasm

package runtime

func rtCallersFallback(skip int, pc []uintptr) int {
	_, _ = skip, pc
	return 0
}

func rtLookupFallbackVirtFrame(pc uintptr) *rtVirtFrame {
	_ = pc
	return nil
}
