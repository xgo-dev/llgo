//go:build !nogc

package noescape_alloc_test

import (
	"reflect"
	"testing"
	"unsafe"
)

type boxVal struct {
	tag  uintptr
	ptr  unsafe.Pointer
	flag int64
}

//go:noinline
func mutatePtrNoEscape(p *unsafe.Pointer, next unsafe.Pointer) {
	*p = next
}

//go:noinline
func coldPostSuspendSplit(cold bool, ch <-chan int64, v boxVal, next unsafe.Pointer) (int64, unsafe.Pointer) {
	if cold {
		delta := <-ch
		v = boxVal{tag: v.tag + 1, ptr: v.ptr, flag: v.flag + delta}
		mutatePtrNoEscape(&v.ptr, next)
	}
	return v.flag, v.ptr
}

func TestPostSuspendColdAllocSplit(t *testing.T) {
	var a, b int64 = 10, 20
	in := boxVal{tag: 1, ptr: unsafe.Pointer(&a), flag: 5}
	ch := make(chan int64, 1)

	// Slow path: genuinely suspends via channel, mutates via &v.ptr, exits back to join.
	done := make(chan struct{})
	var gotFlag int64
	var gotPtr unsafe.Pointer
	go func() {
		gotFlag, gotPtr = coldPostSuspendSplit(true, ch, in, unsafe.Pointer(&b))
		close(done)
	}()
	ch <- 37
	<-done
	if gotFlag != 42 || gotPtr != unsafe.Pointer(&b) {
		t.Fatalf("slow path mismatch: got (%d, %p), want (42, %p)", gotFlag, gotPtr, &b)
	}

	// Fast path: entry OpAlloc is split off b0 so no heap allocation occurs.
	const batch = 256
	allocs := testing.AllocsPerRun(128, func() {
		var sum int64
		for range batch {
			fl, p := coldPostSuspendSplit(false, ch, in, unsafe.Pointer(&b))
			if p != unsafe.Pointer(&a) {
				t.Fatalf("fast path ptr = %p, want %p", p, &a)
			}
			sum += fl
		}
		if sum != batch*5 {
			t.Fatalf("fast path sum = %d, want %d", sum, batch*5)
		}
	}) / batch
	if allocs > 0.05 {
		t.Fatalf("coldPostSuspendSplit fast path: %.2f allocs/op, want <= 0.05", allocs)
	}
}

func TestReflectMapIndexAndSetMapIndexZeroBox(t *testing.T) {
	// Exercise interface key/elem conversion (assignTo slow path) correctness first.
	ifaceMap := map[any]any{}
	mvAny := reflect.ValueOf(ifaceMap)
	mvAny.SetMapIndex(reflect.ValueOf("k"), reflect.ValueOf(123))
	if got := mvAny.MapIndex(reflect.ValueOf("k")); !got.IsValid() || got.Interface() != 123 {
		t.Fatalf("iface map lookup = %v, want 123", got)
	}
	mvAny.SetMapIndex(reflect.ValueOf("k"), reflect.Value{})
	if got := mvAny.MapIndex(reflect.ValueOf("k")); got.IsValid() {
		t.Fatalf("iface map delete failed: still got %v", got)
	}

	// Exercise direct fast path allocation budgets.
	m := reflect.ValueOf(map[string]int{"hit": 42})
	hit := reflect.ValueOf("hit")
	miss := reflect.ValueOf("miss")
	val := reflect.ValueOf(42)
	delVal := reflect.Value{}

	const batch = 256
	for _, tc := range []struct {
		name     string
		maxAlloc float64
		step     func() int
	}{
		{
			name:     "miss",
			maxAlloc: 0.05,
			step: func() int {
				if m.MapIndex(miss).IsValid() {
					return 1
				}
				return 0
			},
		},
		{
			name:     "hit",
			maxAlloc: 1.05,
			step: func() int {
				if v := m.MapIndex(hit); v.IsValid() && v.Int() == 42 {
					return 1
				}
				return 0
			},
		},
		{
			name:     "overwrite",
			maxAlloc: 0.05,
			step: func() int {
				m.SetMapIndex(hit, val)
				return 0
			},
		},
		{
			name:     "delete_miss",
			maxAlloc: 0.05,
			step: func() int {
				m.SetMapIndex(miss, delVal)
				return 0
			},
		},
	} {
		allocs := testing.AllocsPerRun(128, func() {
			sum := 0
			for range batch {
				sum += tc.step()
			}
			if tc.name == "hit" && sum != batch {
				t.Fatalf("hit sum = %d, want %d", sum, batch)
			}
		}) / batch
		if allocs > tc.maxAlloc {
			t.Errorf("%s: %.2f allocs/op, want <= %.2f", tc.name, allocs, tc.maxAlloc)
		}
	}
}
