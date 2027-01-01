//go:build llgo && !nogc && !baremetal && !wasm

package gotest

import (
	"reflect"
	"runtime"
	"sync"
	"testing"
)

func TestInterfaceAssertMethodTableAllocation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value assertMethodBase
		want  int
		ok    bool
	}{
		{"two-methods", &assertMethodPair{7}, 7, true},
		{"eight-methods", &assertMethodMany{assertMethodPair{9}}, 9, true},
		{"missing-method", &assertMethodMissing{}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Populate the itab cache before measuring repeated checks.
			for i := 0; i < 64; i++ {
				checkAssertMethods(tc.value)
			}
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			const calls = 10000
			var sum, successes int
			for i := 0; i < calls; i++ {
				v, ok := checkAssertMethods(tc.value)
				sum += v
				if ok {
					successes++
				}
			}
			runtime.ReadMemStats(&after)
			wantSuccesses := 0
			if tc.ok {
				wantSuccesses = calls
			}
			if sum != calls*tc.want || successes != wantSuccesses {
				t.Fatalf("incorrect repeated assertion results: sum=%d successes=%d", sum, successes)
			}
			// BDWGC reports approximate allocated bytes, not allocation-event
			// counts. Allow incidental runtime work, but reject a per-check
			// method-table copy, even for the single-method failure case.
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 32<<10 {
				t.Fatalf("%d assertions allocated %d bytes; method checks must not copy the method table", calls, allocated)
			}
			runtime.KeepAlive(tc.value)
		})
	}
}

type assertCacheNegA struct{ x int }
type assertCacheNegB struct{ s string }

//go:noinline
func assertCacheE2I(v any) (int, bool) {
	if m, ok := v.(assertMethodExtended); ok {
		return m.B(), true
	}
	return 0, false
}

func TestInterfaceAssertInlineCacheConcurrentPolymorphic(t *testing.T) {
	inputs := []struct {
		v    any
		want int
		ok   bool
	}{
		{&assertMethodPair{7}, 7, true},
		{&assertMethodMany{assertMethodPair{9}}, 9, true},
		{(*assertMethodPair)(nil), -1, true},
		{&assertCacheNegA{1}, 0, false},
		{&assertCacheNegB{"neg"}, 0, false},
		{&assertMethodMissing{}, 0, false},
		{nil, 0, false},
	}
	i2iInputs := []struct {
		v    assertMethodBase
		want int
		ok   bool
	}{
		{&assertMethodPair{7}, 7, true},
		{&assertMethodMany{assertMethodPair{9}}, 9, true},
		{&assertMethodMissing{}, 0, false},
		{&assertMethodWrongSignature{}, 0, false},
		{nil, 0, false},
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 4000; i++ {
				tc := inputs[(i+id)%len(inputs)]
				got, ok := assertCacheE2I(tc.v)
				if ok != tc.ok || got != tc.want {
					t.Errorf("e2i g=%d i=%d: got (%d, %v), want (%d, %v)", id, i, got, ok, tc.want, tc.ok)
					return
				}
				itc := i2iInputs[(i+id)%len(i2iInputs)]
				igot, iok := checkAssertMethods(itc.v)
				if iok != itc.ok || igot != itc.want {
					t.Errorf("i2i g=%d i=%d: got (%d, %v), want (%d, %v)", id, i, igot, iok, itc.want, itc.ok)
					return
				}
				if i%1000 == 0 && id == 0 {
					runtime.GC()
				}
			}
		}(g)
	}
	wg.Wait()
}

type assertOverflowIface interface {
	M1() int
	M2() int
	M3() int
	M4() int
	M5() int
	M6() int
	M7() int
	M8() int
}

type overflowPosImpl[T any] struct{ v int }

func (p *overflowPosImpl[T]) M1() int { return p.v + 1 }
func (p *overflowPosImpl[T]) M2() int { return p.v + 2 }
func (p *overflowPosImpl[T]) M3() int { return p.v + 3 }
func (p *overflowPosImpl[T]) M4() int { return p.v + 4 }
func (p *overflowPosImpl[T]) M5() int { return p.v + 5 }
func (p *overflowPosImpl[T]) M6() int { return p.v + 6 }
func (p *overflowPosImpl[T]) M7() int { return p.v + 7 }
func (p *overflowPosImpl[T]) M8() int { return p.v + 8 }

//go:noinline
func assertOverflowPolyE2I(v any) (int, bool) {
	if m, ok := v.(assertOverflowIface); ok {
		return m.M8(), true
	}
	return 0, false
}

// TestInterfaceAssertItabCacheOverflowZeroAlloc fills 100% of runtime.itabCache
// (2048 slots) with distinct reflect.StructOf negative entries first, then
// asserts distinct positive concrete types so every positive entry is
// guaranteed to spill into runtime.itabOverflowHead. Repeated polymorphic
// assertions must hit itabCacheOverflowLookup with zero duplicate itab
// allocations and remain race-free and GC-safe.
func TestInterfaceAssertItabCacheOverflowZeroAlloc(t *testing.T) {
	// 1. Saturate all 2048 slots of runtime.itabCache with distinct negative
	//    types so zero free slots remain anywhere in the fixed table.
	const nFill = 2400
	zeroT := reflect.TypeOf(struct{}{})
	intT := reflect.TypeOf(int(0))
	negVals := make([]any, nFill)
	for i := 0; i < nFill; i++ {
		st := reflect.StructOf([]reflect.StructField{
			{Name: "X", Type: intT},
			{Name: "Pad", Type: reflect.ArrayOf(i+1, zeroT)},
		})
		negVals[i] = reflect.New(st).Interface()
		if got, ok := assertOverflowPolyE2I(negVals[i]); ok || got != 0 {
			t.Fatalf("fill neg[%d]: got (%d, %v), want (0, false)", i, got, ok)
		}
	}

	// 2. Assert 16 distinct positive types into the completely saturated cache;
	//    every one must spill into itabOverflowHead.
	posVals := []any{
		&overflowPosImpl[bool]{10},
		&overflowPosImpl[int8]{20},
		&overflowPosImpl[int16]{30},
		&overflowPosImpl[int32]{40},
		&overflowPosImpl[int64]{50},
		&overflowPosImpl[uint8]{60},
		&overflowPosImpl[uint16]{70},
		&overflowPosImpl[uint32]{80},
		&overflowPosImpl[uint64]{90},
		&overflowPosImpl[uintptr]{100},
		&overflowPosImpl[float32]{110},
		&overflowPosImpl[float64]{120},
		&overflowPosImpl[complex64]{130},
		&overflowPosImpl[complex128]{140},
		&overflowPosImpl[string]{150},
		&overflowPosImpl[[1]byte]{160},
	}
	for i, v := range posVals {
		want := (i+1)*10 + 8
		if got, ok := assertOverflowPolyE2I(v); !ok || got != want {
			t.Fatalf("warm pos[%d]: got (%d, %v), want (%d, true)", i, got, ok, want)
		}
	}

	runtime.GC()

	// 3. Cycle polymorphically across all 16 overflowing positive types and 32
	//    overflowing tail negative types (defeating the 1-entry inline cache
	//    on every call). Without itabCacheOverflowLookup, 500 * 16 = 8000
	//    positive assertions would allocate ~800 KB of duplicate itabs.
	tailNeg := negVals[nFill-32:]
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	const rounds = 500
	for r := 0; r < rounds; r++ {
		for i, v := range posVals {
			want := (i+1)*10 + 8
			if got, ok := assertOverflowPolyE2I(v); !ok || got != want {
				t.Fatalf("round %d pos[%d]: got (%d, %v), want (%d, true)", r, i, got, ok, want)
			}
		}
		for i, v := range tailNeg {
			if got, ok := assertOverflowPolyE2I(v); ok || got != 0 {
				t.Fatalf("round %d neg[%d]: got (%d, %v), want (0, false)", r, i, got, ok)
			}
		}
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("overflow itabCache: %d collector bytes / %d polymorphic overflow checks", allocated, rounds*(len(posVals)+len(tailNeg)))
	if allocated > 16<<10 {
		t.Fatalf("overflow itabCache assertions allocated %d bytes (duplicate itab leak!)", allocated)
	}

	// 4. Concurrent multi-goroutine stress over overflow entries with GC.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for k := 0; k < 512; k++ {
				pidx := (k + id) % len(posVals)
				want := (pidx+1)*10 + 8
				if got, ok := assertOverflowPolyE2I(posVals[pidx]); !ok || got != want {
					t.Errorf("conc pos[%d]: got (%d, %v), want (%d, true)", pidx, got, ok, want)
					return
				}
				nidx := (k + id) % len(tailNeg)
				if got, ok := assertOverflowPolyE2I(tailNeg[nidx]); ok || got != 0 {
					t.Errorf("conc neg[%d]: got (%d, %v), want (0, false)", nidx, got, ok)
					return
				}
				if k == 256 && id == 0 {
					runtime.GC()
				}
			}
		}(g)
	}
	wg.Wait()
}
