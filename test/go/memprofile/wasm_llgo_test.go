//go:build llgo && wasm

package memprofile

import (
	"runtime"
	"strings"
	"testing"
)

var wasmProfileAllocation *[32]byte

//go:noinline
func allocateForWasmProfile() {
	wasmProfileAllocation = new([32]byte)
}

func TestRuntimeMemProfileResolvesStackAcrossWasmGoroutines(t *testing.T) {
	oldRate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	defer func() {
		runtime.MemProfileRate = oldRate
		wasmProfileAllocation = nil
	}()

	done := make(chan struct{})
	go func() {
		allocateForWasmProfile()
		close(done)
	}()
	<-done

	for _, record := range readMemProfile(t) {
		frames := runtime.CallersFrames(record.Stack())
		for {
			frame, more := frames.Next()
			if strings.HasSuffix(frame.Function, ".allocateForWasmProfile") {
				return
			}
			if !more {
				break
			}
		}
	}
	t.Fatal("heap profile did not resolve the allocating goroutine's frame")
}
