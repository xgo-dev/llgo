package dyncall_test

import (
	"errors"
	"runtime"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/dyncall"
)

func expectErrUnsupported(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("%s did not panic under !llgo", name)
		}
		err, ok := r.(error)
		if !ok || !errors.Is(err, dyncall.ErrUnsupported) {
			t.Fatalf("%s panic = %v (%T), want ErrUnsupported", name, r, r)
		}
	}()
	fn()
}

func TestDyncallAPI(t *testing.T) {
	if !dyncall.Supported {
		var x int
		expectErrUnsupported(t, "AddReflectOff", func() {
			_ = dyncall.AddReflectOff(unsafe.Pointer(&x))
		})
		expectErrUnsupported(t, "ResolveReflectOff", func() {
			_ = dyncall.ResolveReflectOff(unsafe.Pointer(&x), 1)
		})
		expectErrUnsupported(t, "AddDynamicMethodOff", func() {
			_ = dyncall.AddDynamicMethodOff(func() {})
		})
		return
	}

	// Nil and zero-offset edge cases.
	if off := dyncall.AddReflectOff(nil); off != 0 {
		t.Fatalf("AddReflectOff(nil) = %d, want 0", off)
	}
	if p := dyncall.ResolveReflectOff(nil, 0); p != nil {
		t.Fatalf("ResolveReflectOff(nil, 0) = %p, want nil", p)
	}

	// Round-trip pointer registration across GC.
	box := new(uint64)
	*box = 0x1122334455667788
	wantPtr := unsafe.Pointer(box)
	off := dyncall.AddReflectOff(wantPtr)
	if off == 0 {
		t.Fatal("AddReflectOff returned 0 for valid pointer")
	}
	box = nil
	runtime.GC()
	gotPtr := dyncall.ResolveReflectOff(nil, off)
	if gotPtr != wantPtr {
		t.Fatalf("ResolveReflectOff(nil, %#x) = %p, want %p", off, gotPtr, wantPtr)
	}
	if *(*uint64)(gotPtr) != 0x1122334455667788 {
		t.Fatalf("GC corrupted registered pointer payload: got %#x", *(*uint64)(gotPtr))
	}

	// AddDynamicMethodOff validation: nil, typed-nil func, and non-func return 0.
	if moff := dyncall.AddDynamicMethodOff(nil); moff != 0 {
		t.Fatalf("AddDynamicMethodOff(nil) = %d, want 0", moff)
	}
	var nilFn func(int) int
	if moff := dyncall.AddDynamicMethodOff(nilFn); moff != 0 {
		t.Fatalf("AddDynamicMethodOff(nilFn) = %d, want 0", moff)
	}
	if moff := dyncall.AddDynamicMethodOff(42); moff != 0 {
		t.Fatalf("AddDynamicMethodOff(42) = %d, want 0", moff)
	}
	if moff := dyncall.AddDynamicMethodOff("not-a-func"); moff != 0 {
		t.Fatalf("AddDynamicMethodOff(string) = %d, want 0", moff)
	}

	// Valid closure registration resolves back and survives GC.
	bias := 17
	fn := func(v int) int { return v + bias }
	moff := dyncall.AddDynamicMethodOff(fn)
	if moff == 0 {
		t.Fatal("AddDynamicMethodOff returned 0 for valid closure")
	}
	fn = nil
	runtime.GC()
	resolved := dyncall.ResolveReflectOff(nil, moff)
	if resolved == nil {
		t.Fatalf("ResolveReflectOff(nil, %#x) = nil for dynamic method", moff)
	}
}
