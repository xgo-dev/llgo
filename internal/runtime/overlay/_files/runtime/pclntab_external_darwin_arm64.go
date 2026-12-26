//go:build llgo && darwin && arm64 && !freestanding

package runtime

import "unsafe"

//go:noescape
//llgo:nonblocking
//go:linkname darwinExtFstat C.fstat
func darwinExtFstat(fd int32, st unsafe.Pointer) int32
