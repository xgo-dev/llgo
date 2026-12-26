//go:build llgo && darwin && amd64 && !freestanding

package runtime

import "unsafe"

//go:noescape
//llgo:nonblocking
//go:linkname darwinExtFstat C.fstat$INODE64
func darwinExtFstat(fd int32, st unsafe.Pointer) int32
