//go:build !wasm

package memprofile

import (
	"runtime"
	"strings"
	"testing"
)

var mixedSizeSink [][]byte
var memProfileWarmup []byte

func TestRuntimeMemProfileSeparatesSizesAtOneStack(t *testing.T) {
	oldRate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	defer func() {
		runtime.MemProfileRate = oldRate
	}()

	// gc caches the active rate in each mcache. Allocate enough to force the
	// current cache to observe the change before checking the interesting
	// allocation stacks (the Go runtime's own profiler tests do the same).
	for range 1024 {
		memProfileWarmup = make([]byte, 1024)
	}

	mixedSizeSink = make([][]byte, 128)
	mixedSizeProfileAlloc(mixedSizeSink)
	// The gc runtime publishes heap profile samples up to two GC cycles
	// after allocation. Materialize both sizes before reading them.
	runtime.GC()
	runtime.GC()
	sizes := make(map[int64]bool)
	for _, record := range readMemProfile(t) {
		if record.AllocObjects == 0 {
			continue
		}
		frames := runtime.CallersFrames(record.Stack())
		for {
			frame, more := frames.Next()
			if strings.HasSuffix(frame.Function, ".mixedSizeProfileAlloc") {
				sizes[record.AllocBytes/record.AllocObjects] = true
				break
			}
			if !more {
				break
			}
		}
	}
	if !sizes[64] || !sizes[256] {
		t.Fatalf("same-stack memory profile sizes = %v, want 64 and 256", sizes)
	}
}

//go:noinline
func mixedSizeProfileAlloc(dst [][]byte) {
	for i := range dst {
		size := 64
		if i&1 != 0 {
			size = 256
		}
		dst[i] = make([]byte, size)
	}
}
