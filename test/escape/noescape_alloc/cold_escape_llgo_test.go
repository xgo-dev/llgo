//go:build llgo && !wasm && !baremetal && !nogc

package noescape_alloc_test

import (
	"testing"
	"unsafe"
)

var escapedBoxSink *boxVal

//go:noinline
func coldEscapeSplit(cold bool, v boxVal) int64 {
	if cold {
		v = boxVal{tag: v.tag, ptr: v.ptr, flag: v.flag + 7}
		escapedBoxSink = &v
		return v.flag
	}
	return v.flag
}

func TestColdEscapeSplitZeroFastPathAlloc(t *testing.T) {
	var x int64 = 99
	in := boxVal{tag: 3, ptr: unsafe.Pointer(&x), flag: 11}

	escapedBoxSink = nil
	if got := coldEscapeSplit(true, in); got != 18 {
		t.Fatalf("cold path returned %d, want 18", got)
	}
	if escapedBoxSink == nil || escapedBoxSink.flag != 18 || escapedBoxSink.ptr != unsafe.Pointer(&x) {
		t.Fatalf("cold path escaped sink mismatch: %+v", escapedBoxSink)
	}

	const batch = 256
	allocs := testing.AllocsPerRun(128, func() {
		var sum int64
		for range batch {
			sum += coldEscapeSplit(false, in)
		}
		if sum != batch*11 {
			t.Fatalf("fast path sum = %d, want %d", sum, batch*11)
		}
	}) / batch
	if allocs > 0.05 {
		t.Fatalf("coldEscapeSplit fast path: %.2f allocs/op, want <= 0.05", allocs)
	}
}
