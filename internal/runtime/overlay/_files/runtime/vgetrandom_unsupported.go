//go:build llgo && !(linux && (amd64 || arm64) && !freestanding)

package runtime

func vgetrandom(p []byte, flags uint32) (ret int, supported bool) {
	_, _ = p, flags
	return 0, false
}

//go:nosplit
func vgetrandomDestroy(mp *mState) {
	_ = mp
}
