//go:build !nogc

package reflect_test

import (
	"reflect"
	"testing"
)

func TestMapIndexAndSetMapIndexNoIndirectEntryBox(t *testing.T) {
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

	// Measure batches so AllocsPerRun's integer rounding still exposes
	// fractional allocations per operation.
	const batch = 256
	for _, tc := range []struct {
		op       string
		wantSum  int
		maxAlloc float64
	}{
		{"miss", 0, 0.05},
		{"hit", batch, 1.05},
		{"overwrite", 0, 0.05},
		{"delete_miss", 0, 0.05},
	} {
		allocs := testing.AllocsPerRun(128, func() {
			if sum := runOps(tc.op, batch); sum != tc.wantSum {
				t.Fatalf("%s: sum=%d, want %d", tc.op, sum, tc.wantSum)
			}
		}) / batch
		if allocs > tc.maxAlloc {
			t.Errorf("%s: %.2f allocs/op, want <= %.2f", tc.op, allocs, tc.maxAlloc)
		}
	}
}
