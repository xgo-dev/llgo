//go:build !baremetal && !wasm

package runtime

func pcSymbolIsWrapper(sym pcSymbol) bool {
	return uint32(sym.startLine)&runtimeFuncInfoLineWrapper != 0
}

// The live FP walk needs only one flag per physical frame. Resolve a name
// only for the callee of an actual wrapper (the panic-helper exception).
func elideWrapperPC(pc, callee uintptr) bool {
	i := runtimeFuncPCFrameIndex(pc)
	if i < 0 {
		return false
	}
	var index uint32
	if runtimeFuncPCFramesPrebuilt || funcInfoPrebuiltOnly() {
		index = prebuiltFrame(i).funcIndex
	} else {
		index = runtimeFuncPCFrames[i].funcIndex
	}
	var scratch runtimeFuncInfoRecord
	if index == 0 || uintptr(index) > runtimeFuncInfoCount || funcInfoAt(uintptr(index)-1, &scratch).line&runtimeFuncInfoLineWrapper == 0 {
		return false
	}
	return elideWrapperCalling(frameSymbol(callee).function)
}

// Leave the interrupted instruction visible. Only callers of inner frames can
// represent forwarding wrappers. FaultPCs retain their original machine order
// for native symbolization, so skip wrappers when consuming that snapshot.
func elideFaultWrapper(pcs []uintptr, i int) bool {
	return i > 0 && prebuiltTextContains(pcs[i]-1) && elideWrapperPC(pcs[i]-1, pcs[i-1]-1)
}
