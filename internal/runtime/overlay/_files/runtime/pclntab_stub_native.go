//go:build llgo && freestanding && (darwin || linux || windows) && !embedded && !wasm

package runtime

//go:nosplit
func pclnScanRoots() {
	pclnScanSymRoots()
}

func rtPCLNLoadExternal() *rtPCLNTable { return nil }

func rtInitPCLNLoad(policy uint32) {
	rtAtomicStore32(&rtPCLNLoadPolicy, policy)
}
