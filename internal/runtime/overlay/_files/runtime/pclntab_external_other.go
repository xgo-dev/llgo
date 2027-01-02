//go:build llgo && !freestanding && !wasm && !darwin && !(linux && (amd64 || arm64))

package runtime

import "unsafe"

func rtExtExePath(dst *byte, capLen int) int {
	_, _ = dst, capLen
	return -1
}

func rtExtOpenNonBlock(path *byte) int32 {
	_ = path
	return -1
}

func rtExtRead(fd int32, buf unsafe.Pointer, n uintptr) int {
	_, _, _ = fd, buf, n
	return -1
}

func rtExtClose(fd int32) { _ = fd }

func rtExtFstatRegMeta(fd int32) (int64, uint32, uint32, bool) {
	_ = fd
	return 0, 0, 0, false
}

func rtExtReadBinaryBuildID(fd int32, fpKind uint32, out *[32]byte) bool {
	_, _, _ = fd, fpKind, out
	return false
}
