//go:build windows

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	clitetime "github.com/xgo-dev/llgo/runtime/internal/clite/time"
)

//go:linkname c_windowsRandom C.llgo_windows_random
func c_windowsRandom(data unsafe.Pointer, size uintptr) c.Int

func windowsRandom(data unsafe.Pointer, size uintptr) bool {
	return c_windowsRandom(data, size) != 0
}

func newRandProcessSeed() uint64 {
	var seed uint64
	if windowsRandom(unsafe.Pointer(&seed), unsafe.Sizeof(seed)) {
		return seed
	}
	// Match Go's availability-first startup behavior: OS entropy is the
	// primary source, but a process must still start if it is unavailable.
	return uint64(clitetime.Time(nil))
}
