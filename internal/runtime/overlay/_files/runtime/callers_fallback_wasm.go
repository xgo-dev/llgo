//go:build llgo && !freestanding && wasm

package runtime

import "unsafe"

var (
	rtWasmFrameFunc = Func{name: "wasm"}
	rtWasmFrameVirt = rtVirtFrame{
		file: "wasm",
		line: 1,
		fn:   &rtWasmFrameFunc,
	}
)

func rtLookupFallbackVirtFrame(pc uintptr) *rtVirtFrame {
	if pc == uintptr(unsafe.Pointer(&rtWasmFrameVirt)) {
		return &rtWasmFrameVirt
	}
	return nil
}

// rtCallersFallback supplies bounded virtual call frames on WebAssembly where
// native stack-pointer unwinding is unavailable, using the active goroutine's
// GC shadow-stack depth so stdlib runtime.Caller callers (such as
// testing/slogtest package init) succeed while skip loops always terminate.
func rtCallersFallback(skip int, pc []uintptr) int {
	if len(pc) == 0 {
		return 0
	}
	if skip < 0 {
		skip = 0
	}
	depth := 0
	for sf := gTLS.gcFrame; sf != nil && depth < 1024; sf = sf.prev {
		depth++
	}
	// At least 3 frames exist above Callers: Callers(0), Caller/direct(1),
	// and the caller of Caller(0) (2), plus every live shadow-stacked frame.
	total := depth + 3
	if skip >= total {
		return 0
	}
	n := total - skip
	if n > len(pc) {
		n = len(pc)
	}
	retPC := uintptr(unsafe.Pointer(&rtWasmFrameVirt)) + 1
	for i := 0; i < n; i++ {
		pc[i] = retPC
	}
	return n
}
