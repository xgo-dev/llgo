//go:build llgo && !freestanding && windows && (386 || arm64)

package runtime

//go:nosplit
func winProfTestFaultRecoveryArch() int32 {
	var stk [winProfMaxStack]uintptr
	stk[0] = 1
	n := winProfWalkFrames(&stk, 1, 1)
	if n != 1 {
		return int32(n)
	}
	return int32(winProfWalkFrames(&stk, 1, 0x1000))
}
