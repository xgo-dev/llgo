//go:build llgo && darwin && !freestanding

package runtime

//go:nosplit
func rtSaveLibcErrno() (int32, bool) {
	if p := darwinErrnoPtr(); p != nil {
		return *p, true
	}
	return 0, false
}

//go:nosplit
func rtRestoreLibcErrno(val int32) {
	if p := darwinErrnoPtr(); p != nil {
		*p = val
	}
}
