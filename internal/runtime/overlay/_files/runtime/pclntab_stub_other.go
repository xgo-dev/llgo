//go:build llgo && freestanding && (embedded || wasm || (!darwin && !linux && !windows))

package runtime

import "unsafe"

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

func rtInitPCLNLoad(policy uint32) { _ = policy }

func rtPCLNBackgroundPreload() {}

func rtInitPCLNBackground(fn unsafe.Pointer) { _ = fn }
