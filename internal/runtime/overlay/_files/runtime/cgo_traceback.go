//go:build llgo

package runtime

import "unsafe"

var (
	rtCgoTraceback  unsafe.Pointer
	rtCgoContext    unsafe.Pointer
	rtCgoSymbolizer unsafe.Pointer
)

// SetCgoTraceback records three C functions to use to gather traceback
// information from C code and to convert that traceback information into
// symbolic information. In non-cgo / LLGo builds it validates its arguments
// and stores the pointers without invoking C traceback hooks.
func SetCgoTraceback(version int, traceback, context, symbolizer unsafe.Pointer) {
	if version != 0 {
		panic("unsupported version")
	}
	if rtCgoTraceback != nil && rtCgoTraceback != traceback ||
		rtCgoContext != nil && rtCgoContext != context ||
		rtCgoSymbolizer != nil && rtCgoSymbolizer != symbolizer {
		panic("call SetCgoTraceback only once")
	}
	rtCgoTraceback = traceback
	rtCgoContext = context
	rtCgoSymbolizer = symbolizer
}
