//go:build darwin || linux

package faultrecover

import (
	"runtime"
	"runtime/debug"
	"syscall"
	"testing"
	"unsafe"
)

type addressableErr interface {
	error
	Addr() uintptr
}

//go:noinline
func writeThroughHelper(b []byte, idx int, v byte) {
	b[idx] = v
}

func memcopyFaultViaHelper(dst, src []byte) (n int, err error) {
	defer func() {
		if r, ok := recover().(error); ok {
			err = r
		}
	}()
	for i := 0; i < len(dst) && i < len(src); i++ {
		writeThroughHelper(dst, i, src[i])
		n++
	}
	return
}

func memcopyFaultDirect(dst, src []byte) (n int, err error) {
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

func TestSetPanicOnFaultHoleAndRepeatedRecovery(t *testing.T) {
	size := syscall.Getpagesize()
	data, err := syscall.Mmap(-1, 0, 8*size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatalf("Mmap PROT_READ|PROT_WRITE: %v", err)
	}
	defer syscall.Munmap(data)

	hole := data[len(data)/2 : 3*(len(data)/4)]
	if err := syscall.Mprotect(hole, syscall.PROT_NONE); err != nil {
		t.Fatalf("Mprotect PROT_NONE: %v", err)
	}

	prev := debug.SetPanicOnFault(true)
	if prev {
		t.Fatal("initial SetPanicOnFault should be false")
	}
	defer debug.SetPanicOnFault(prev)

	const offset = 5
	n, ferr := memcopyFaultViaHelper(data[offset:], make([]byte, len(data)))
	if ferr == nil {
		t.Fatal("expected fault error from memcopyFaultViaHelper")
	}
	if _, ok := ferr.(runtime.Error); !ok {
		t.Fatalf("fault error %T does not implement runtime.Error", ferr)
	}
	ae, ok := ferr.(addressableErr)
	if !ok {
		t.Fatalf("fault error %T does not implement Addr() uintptr", ferr)
	}
	wantHoleAddr := uintptr(unsafe.Pointer(&hole[0]))
	if got := ae.Addr(); got != wantHoleAddr {
		t.Fatalf("memcopy fault addr = %#x, want %#x", got, wantHoleAddr)
	}
	if expect := len(data)/2 - offset; n != expect {
		t.Fatalf("memcopyFaultViaHelper n = %d, want %d", n, expect)
	}

	nd, derr := memcopyFaultDirect(data[offset:], make([]byte, len(data)))
	if derr == nil {
		t.Fatal("expected fault error from memcopyFaultDirect")
	}
	dae, ok := derr.(addressableErr)
	if !ok {
		t.Fatalf("direct fault error %T does not implement Addr() uintptr", derr)
	}
	if got := dae.Addr(); got != wantHoleAddr {
		t.Fatalf("memcopyFaultDirect fault addr = %#x, want %#x", got, wantHoleAddr)
	}
	if expect := len(data)/2 - offset; nd != expect {
		t.Fatalf("memcopyFaultDirect n = %d, want %d", nd, expect)
	}

	ro, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatalf("Mmap PROT_READ: %v", err)
	}
	defer syscall.Munmap(ro)

	// Trigger two consecutive PROT_READ faults to verify signal unmasking
	// and exact low-bit address reporting across repeated recoveries.
	for attempt, lowBits := range []int{0x3e7, 0x125} {
		var gotAddr uintptr
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("attempt %d: PROT_READ write did not panic", attempt)
				}
				if _, ok := r.(runtime.Error); !ok {
					t.Fatalf("attempt %d: panic value %T does not implement runtime.Error", attempt, r)
				}
				gotAddr = r.(addressableErr).Addr()
			}()
			writeThroughHelper(ro, lowBits, 7)
		}()
		wantRO := uintptr(unsafe.Pointer(&ro[lowBits]))
		if gotAddr != wantRO {
			t.Fatalf("attempt %d: PROT_READ fault addr = %#x, want %#x", attempt, gotAddr, wantRO)
		}
	}
}
