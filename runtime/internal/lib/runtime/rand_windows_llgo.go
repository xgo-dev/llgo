//go:build windows

package runtime

import (
	_ "unsafe"

	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

// Keep the compatibility wrappers in this Windows-selected file parallel with
// rand.go. Moving the non-Windows functions into a new shared source file
// changes their recorded pclntab source ownership and therefore grows existing
// binaries even when the generated instructions are identical.
func fastrand() uint32 {
	return llruntime.Fastrand()
}

func rand() uint64 {
	return llruntime.Fastrand64()
}

// randn is a fast reduction of rand() to [0, n).
// Do not change signature: used via linkname from other packages.
func randn(n uint32) uint32 {
	return uint32((uint64(uint32(rand())) * uint64(n)) >> 32)
}

//go:linkname os_fastrand os.fastrand
func os_fastrand() uint32 {
	return fastrand()
}

//go:linkname rand_fastrand64 math/rand.fastrand64
func rand_fastrand64() uint64 {
	return rand()
}

// sync_fastrandn is used by older stdlib sync implementations (Go 1.21).
//
//go:linkname sync_fastrandn sync.fastrandn
func sync_fastrandn(n uint32) uint32 {
	return randn(n)
}

// net_fastrandu is used by older stdlib net implementations.
//
//go:linkname net_fastrandu net.fastrandu
func net_fastrandu() uint {
	return uint(fastrand())
}
