//go:build windows

package faultrecover

import (
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

const (
	winMemCommit     = 0x1000
	winMemReserve    = 0x2000
	winMemRelease    = 0x8000
	winPageNoAccess  = 0x01
	winPageReadOnly  = 0x02
	winPageReadWrite = 0x04

	nonNilFaultEnv = "LLGO_FAULTRECOVER_WIN_NONNIL_CRASH"
)

type addressableErr interface {
	error
	Addr() uintptr
}

func winVirtualAlloc(t *testing.T, size uintptr, protect uint32) ([]byte, func()) {
	t.Helper()
	k32 := syscall.MustLoadDLL("kernel32.dll")
	valloc := k32.MustFindProc("VirtualAlloc")
	vfree := k32.MustFindProc("VirtualFree")
	addr, _, err := valloc.Call(0, size, winMemCommit|winMemReserve, uintptr(protect))
	if addr == 0 {
		t.Fatalf("VirtualAlloc(%d, %#x): %v", size, protect, err)
	}
	cleanup := func() {
		_, _, _ = vfree.Call(addr, 0, winMemRelease)
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(addr)), size), cleanup
}

func winVirtualProtect(t *testing.T, buf []byte, protect uint32) {
	t.Helper()
	k32 := syscall.MustLoadDLL("kernel32.dll")
	vprot := k32.MustFindProc("VirtualProtect")
	var oldProt uint32
	ok, _, err := vprot.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(protect), uintptr(unsafe.Pointer(&oldProt)))
	if ok == 0 {
		t.Fatalf("VirtualProtect(%#x): %v", protect, err)
	}
}

//go:noinline
func writeThroughHelper(b []byte, idx int, v byte) {
	b[idx] = v
}

//go:noinline
func readByteLeaf(p *byte) byte {
	return *p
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
	pageSize := syscall.Getpagesize()
	data, freeData := winVirtualAlloc(t, uintptr(8*pageSize), winPageReadWrite)
	defer freeData()

	hole := data[len(data)/2 : 3*(len(data)/4)]
	winVirtualProtect(t, hole, winPageNoAccess)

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

	// Verify pure leaf read fault and traceback capture inside defer/recover.
	var leafErr error
	var sawLeafFrame bool
	func() {
		defer func() {
			if r, ok := recover().(error); ok {
				leafErr = r
			}
			var pcs [32]uintptr
			cnt := runtime.Callers(0, pcs[:])
			frames := runtime.CallersFrames(pcs[:cnt])
			for {
				fr, more := frames.Next()
				if strings.Contains(fr.Function, "readByteLeaf") {
					sawLeafFrame = true
					break
				}
				if !more {
					break
				}
			}
		}()
		_ = readByteLeaf(&hole[0x2a])
	}()
	if leafErr == nil {
		t.Fatal("expected fault error from readByteLeaf")
	}
	wantLeafAddr := uintptr(unsafe.Pointer(&hole[0x2a]))
	if got := leafErr.(addressableErr).Addr(); got != wantLeafAddr {
		t.Fatalf("readByteLeaf fault addr = %#x, want %#x", got, wantLeafAddr)
	}
	if !sawLeafFrame {
		t.Fatal("runtime.Callers during recovered leaf fault missing readByteLeaf")
	}

	ro, freeRO := winVirtualAlloc(t, uintptr(pageSize), winPageReadOnly)
	defer freeRO()

	// Trigger two consecutive PAGE_READONLY write faults to verify repeated
	// VEH recovery and exact low-bit address reporting.
	for attempt, lowBits := range []int{0x3e7, 0x125} {
		var gotAddr uintptr
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("attempt %d: PAGE_READONLY write did not panic", attempt)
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
			t.Fatalf("attempt %d: PAGE_READONLY fault addr = %#x, want %#x", attempt, gotAddr, wantRO)
		}
	}
}

func TestLowPageFaultWithoutPanicOnFaultRecovers(t *testing.T) {
	// Even with SetPanicOnFault(false), a hardware fault in the null page
	// (< 0x1000) must convert into a recoverable runtime.Error panic.
	prev := debug.SetPanicOnFault(false)
	defer debug.SetPanicOnFault(prev)

	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		p := (*byte)(unsafe.Pointer(uintptr(0x40)))
		_ = readByteLeaf(p)
	}()
	if recovered == nil {
		t.Fatal("low-page dereference did not panic")
	}
	if _, ok := recovered.(runtime.Error); !ok {
		t.Fatalf("low-page panic %T does not implement runtime.Error", recovered)
	}
}

func TestNonNilFaultWithoutPanicOnFaultTerminatesProcess(t *testing.T) {
	if os.Getenv(nonNilFaultEnv) == "1" {
		prev := debug.SetPanicOnFault(false)
		defer debug.SetPanicOnFault(prev)
		pageSize := syscall.Getpagesize()
		page, freePage := winVirtualAlloc(t, uintptr(pageSize), winPageNoAccess)
		defer freePage()
		func() {
			defer func() { _ = recover() }()
			_ = readByteLeaf(&page[0])
		}()
		// Reaching here means the runtime wrongly turned a non-nil fault into
		// a recoverable panic when SetPanicOnFault is false.
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestNonNilFaultWithoutPanicOnFaultTerminatesProcess$")
	cmd.Env = append(os.Environ(), nonNilFaultEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("non-nil fault with SetPanicOnFault(false) unexpectedly exited 0:\n%s", out)
	}
	if _, ok := err.(*exec.ExitError); !ok {
		t.Fatalf("unexpected error launching child: %v", err)
	}
}
