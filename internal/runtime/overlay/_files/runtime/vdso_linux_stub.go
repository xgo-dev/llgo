//go:build llgo && linux && (freestanding || !(amd64 || arm64))

package runtime

//go:nosplit
//go:nowritebarrierrec
func vdsoClockGettime(clkid uintptr, ts *linuxTimespec) bool {
	_, _ = clkid, ts
	return false
}
