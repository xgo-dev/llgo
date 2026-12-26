//go:build llgo && freestanding

package runtime

import "unsafe"

//go:linkname rtCapturePanicStack __llgo_rt_capture_panic_stack
//go:nosplit
func rtCapturePanicStack(ex unsafe.Pointer) { _ = ex }

//go:nosplit
func rtClearPanicTrace(ex unsafe.Pointer) { _ = ex }

//go:nosplit
func pclnScanRoots() {}

//go:nosplit
func rtPCLNSymName(pc uintptr) string {
	_ = pc
	return ""
}

//go:nosplit
func rtPCLNEntryAddrNoAlloc(pc uintptr) uintptr {
	_ = pc
	return 0
}
