//go:build llgo && embedded

package runtime

import "unsafe"

// Minimal zero-libcall uncaught panic value formatter for bare-metal embedded
// targets so panics never pull 64-bit float/decimal helpers (__aeabi_llsl,
// __aeabi_uldivmod, __udivdi3) into zero-libc MCU firmware.

//go:nosplit
//go:nowritebarrierrec
func ehWriteStr(s string) {
	if len(s) == 0 {
		return
	}
	osWriteFD(2, unsafe.Pointer(unsafe.StringData(s)), int32(len(s)))
}

//go:nosplit
//go:nowritebarrierrec
func ehPrintPanicVal(ef efaceWord) {
	if ef.typ == nil {
		ehWriteStr("nil")
		return
	}
	rt := (*rtABIType)(ef.typ)
	if (rt.kind&abiKindMask) == abiKindString && ef.data != nil {
		s := (*llgoString)(ef.data)
		if s.ptr != nil && s.len > 0 {
			osWriteFD(2, unsafe.Pointer(s.ptr), int32(s.len))
		}
		return
	}
	if name := rtTypeName(rt); name != "" {
		ehWriteStr(name)
		return
	}
	ehWriteStr("<value>")
}
