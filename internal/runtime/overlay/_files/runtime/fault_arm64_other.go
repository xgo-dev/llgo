//go:build llgo && !((darwin || linux) && arm64)

package runtime

//go:nosplit
//go:norace
func rtFaultArm64TrampolineCodePtr() uintptr { return 0 }

//go:nosplit
//go:nowritebarrierrec
func rtFaultArm64TrampolineRetPC() uintptr { return 0 }

//go:nosplit
//go:nowritebarrierrec
func rtIsFaultTrampolinePC(retPC, entry uintptr) bool {
	_ = retPC
	_ = entry
	return false
}
