//go:build linux || darwin || windows

// This test uses platform-specific protected-memory helpers.
package gotest

import (
	"runtime/debug"
	"testing"
	"unsafe"
)

func faultCopy(dst, src []byte) (n int, err error) {
	defer func() {
		if r, ok := recover().(error); ok {
			err = r
		}
	}()

	for i := 0; i < len(dst) && i < len(src); i++ {
		dst[i] = src[i]
		n++
	}
	return
}

func TestRecoverAfterFaultPreservesNamedResult(t *testing.T) {
	if !enterRecoverableFaultTest(t) {
		return
	}

	// Automatic GC is orthogonal to this test and can perturb the host's
	// signal/exception recovery path while the fault is being converted into
	// a panic. Disable it only around the intentional fault so Go and LLGo run
	// the same deterministic recovery check.
	oldGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldGCPercent)
	ensureWindowsExceptionStackHeadroom()

	old := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(old)

	data, _ := protectedMemory(t, 16, 8, 4)

	const offset = 5
	n, err := faultCopy(data[offset:], make([]byte, len(data)))
	if err == nil {
		t.Fatal("no error from copy across memory hole")
	}
	checkRecoveredFaultAddress(t, err, &data[len(data)/2])
	if want := len(data)/2 - offset; n != want {
		t.Fatalf("copy returned %d, want %d", n, want)
	}
}

//go:noinline
func guardedReadWithDefer(p *byte, ran *bool) byte {
	defer func() { *ran = true }()
	if p == nil {
		return 0
	}
	return *p
}

func TestRecoverableFaultRunsGuardedReadDefer(t *testing.T) {
	if !enterRecoverableFaultTest(t) {
		return
	}
	oldGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldGCPercent)
	ensureWindowsExceptionStackHeadroom()
	old := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(old)

	data, pageSize := protectedMemory(t, 16, 8, 4)
	addr := &data[8*pageSize]
	var ran bool
	var value byte
	var fault any
	func() {
		defer func() { fault = recover() }()
		value = guardedReadWithDefer(addr, &ran)
	}()
	if fault == nil {
		t.Fatalf("protected read returned %d without panicking", value)
	}
	if !ran {
		t.Fatal("defer did not run before recovering from the protected read")
	}
}

//go:noinline
func compareProtectedStringsWithDefer(a, b string, ran *bool) bool {
	defer func() { *ran = true }()
	return a == b
}

func TestRecoverableFaultRunsStringCompareDefer(t *testing.T) {
	if !enterRecoverableFaultTest(t) {
		return
	}
	oldGCPercent := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldGCPercent)
	ensureWindowsExceptionStackHeadroom()
	old := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(old)

	data, pageSize := protectedMemory(t, 16, 8, 4)
	const want = "12345678123456781234567812345678"
	mapped := unsafe.String(&data[8*pageSize], len(want))
	var ran, equal bool
	var fault any
	func() {
		defer func() { fault = recover() }()
		equal = compareProtectedStringsWithDefer(mapped, want, &ran)
	}()
	if fault == nil {
		t.Fatalf("protected comparison returned %t without panicking", equal)
	}
	if !ran {
		t.Fatal("defer did not run before recovering from the protected comparison")
	}
}
