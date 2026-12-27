//go:build llgo && freestanding && (darwin || linux || windows) && !embedded && !wasm

package runtime

import "unsafe"

//go:nosplit
func pclnScanRoots() {
	pclnScanSymRoots()
}

func rtPCLNLoadExternal() *rtPCLNTable { return nil }

func rtInitPCLNLoad(policy uint32) {
	rtAtomicStore32(&rtPCLNLoadPolicy, policy)
}

func rtPCLNBackgroundPreload() {}

func rtInitPCLNBackground(fn unsafe.Pointer) {
	_ = fn
	rtAtomicStore32(&rtPCLNLoadPolicy, pclnLoadPolicyBackground)
}
