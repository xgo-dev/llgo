//go:build llgo

package gotest

import (
	"runtime"
	"testing"
	"unsafe"
)

var (
	cgoTracebackDummyA int
	cgoTracebackDummyB int
)

func TestRuntimeSetCgoTracebackLLGo(t *testing.T) {
	pa := unsafe.Pointer(&cgoTracebackDummyA)
	pb := unsafe.Pointer(&cgoTracebackDummyB)

	// Registration with stable package-global pointer succeeds and is idempotent
	// (including across repeated -count=N test runs).
	runtime.SetCgoTraceback(0, pa, nil, nil)
	runtime.SetCgoTraceback(0, pa, nil, nil)

	// Conflicting registration (non-nil or nil once set) must panic.
	for _, bad := range []unsafe.Pointer{pb, nil} {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			runtime.SetCgoTraceback(0, bad, nil, nil)
		}()
		if !panicked {
			t.Fatalf("SetCgoTraceback(0, %p, nil, nil) after setting %p did not panic", bad, pa)
		}
	}

	// Runtime stack/frame helpers remain safe after SetCgoTraceback.
	var pcs [8]uintptr
	n := runtime.Callers(1, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		_, more := frames.Next()
		if !more {
			break
		}
	}
}
