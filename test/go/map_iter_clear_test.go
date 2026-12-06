package gotest

import "testing"

func mapIterClearNaN() float64 {
	var x, y float64
	return x / y
}

func TestMapIterClearAfterGrowStops(t *testing.T) {
	m := map[float64]int{}
	for i := 0; i < 8; i++ {
		m[mapIterClearNaN()] = i
	}

	start := true
	for _, v := range m {
		if start {
			for i := 0; i < 10; i++ {
				m[float64(i)] = i
			}
			clear(m)
			start = false
			continue
		}
		t.Fatalf("map iteration continued after clear; unexpected value %d", v)
	}
}

func TestMapIterClearStops(t *testing.T) {
	m := map[int]int{1: 1, 2: 2, 3: 3}
	sawFirst := false
	for _, v := range m {
		if !sawFirst {
			clear(m)
			sawFirst = true
			continue
		}
		t.Fatalf("map iteration continued after clear; unexpected value %d", v)
	}
	if !sawFirst {
		t.Fatal("map iteration did not start")
	}
}

func TestMapIterAfterClearAndRefill(t *testing.T) {
	const keys = 1000
	m := make(map[int]int)
	for generation := range 4 {
		clear(m)
		for k := range keys {
			m[k] = generation + k
		}
		if len(m) != keys {
			t.Fatalf("len(m) = %d after refill, want %d", len(m), keys)
		}

		var seen [keys]bool
		for k, v := range m {
			if k < 0 || k >= keys || v != generation+k {
				t.Fatalf("generation %d: unexpected entry m[%d] = %d", generation, k, v)
			}
			if seen[k] {
				t.Fatalf("range visited key %d twice", k)
			}
			seen[k] = true
		}
		for k, ok := range seen {
			if !ok {
				t.Fatalf("range missed key %d", k)
			}
		}
	}
}
