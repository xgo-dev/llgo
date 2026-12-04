//go:build !windows && !baremetal

package runtime

import (
	"unsafe"

	clitetime "github.com/xgo-dev/llgo/runtime/internal/clite/time"
)

var randSeedAnchor byte

func fallbackProcessSeed() uint64 {
	var stackAnchor uintptr
	seed := uint64(clitetime.Time(nil)) ^ uint64(uintptr(unsafe.Pointer(&stackAnchor))) ^ uint64(uintptr(unsafe.Pointer(&randSeedAnchor)))
	return mixFastrand(seed + fastrandIncrement)
}
