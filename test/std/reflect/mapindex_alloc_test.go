package reflect_test

import (
	"reflect"
	"runtime"
	"testing"
)

func TestMapIndexAndSetMapIndexNoIndirectEntryBox(t *testing.T) {
	// 1. Indirect map[string]string keys/values (flagIndir != 0) must not heap-box
	//    key or elem parameters on entry (matching standard Go).
	m := reflect.ValueOf(map[string]string{"hit": "value"})
	hit := reflect.ValueOf("hit")
	miss := reflect.ValueOf("miss")
	val := reflect.ValueOf("value")
	delVal := reflect.Value{}

	runOps := func(op string, n int) int {
		sum := 0
		for i := 0; i < n; i++ {
			switch op {
			case "miss":
				if m.MapIndex(miss).IsValid() {
					sum++
				}
			case "hit":
				if got := m.MapIndex(hit); got.IsValid() && got.String() == "value" {
					sum++
				}
			case "overwrite":
				m.SetMapIndex(hit, val)
			case "delete_miss":
				m.SetMapIndex(miss, delVal)
			}
		}
		return sum
	}

	const N = 2000
	for _, tc := range []struct {
		op       string
		wantSum  int
		maxAlloc float64
	}{
		{"miss", 0, 0.05},
		{"hit", N, 1.05},
		{"overwrite", 0, 0.05},
		{"delete_miss", 0, 0.05},
	} {
		// Warmup.
		_ = runOps(tc.op, 100)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		sum := runOps(tc.op, N)
		runtime.ReadMemStats(&after)
		if sum != tc.wantSum {
			t.Fatalf("%s: sum=%d, want %d", tc.op, sum, tc.wantSum)
		}
		allocsPerOp := float64(after.Mallocs-before.Mallocs) / float64(N)
		if allocsPerOp > tc.maxAlloc {
			t.Fatalf("%s: %.2f allocs/op, want <= %.2f", tc.op, allocsPerOp, tc.maxAlloc)
		}
	}

	// 2. Direct pointer-sized keys/values (flagIndir == 0) must remain functionally exact.
	k1, k2 := new(int), new(int)
	v1, v2 := new(int), new(int)
	*k1, *k2, *v1, *v2 = 11, 22, 101, 202
	pm := map[*int]*int{k1: v1}
	pmv := reflect.ValueOf(pm)
	if got := pmv.MapIndex(reflect.ValueOf(k1)); !got.IsValid() || got.Interface().(*int) != v1 {
		t.Fatalf("direct MapIndex(k1) = %v, want %p", got, v1)
	}
	if got := pmv.MapIndex(reflect.ValueOf(k2)); got.IsValid() {
		t.Fatalf("direct MapIndex(k2) = %v, want invalid", got)
	}
	pmv.SetMapIndex(reflect.ValueOf(k2), reflect.ValueOf(v2))
	if pm[k2] != v2 {
		t.Fatalf("direct SetMapIndex(k2, v2): got %p, want %p", pm[k2], v2)
	}
	pmv.SetMapIndex(reflect.ValueOf(k1), reflect.Value{})
	if _, ok := pm[k1]; ok {
		t.Fatal("direct SetMapIndex delete(k1) did not delete entry")
	}
}
