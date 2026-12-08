//go:build llgo && goexperiment.simd && (amd64 || arm64)

package portable

import (
	"simd"
	"testing"
)

// Check each 128-bit group's selected lanes against a full-width polynomial
// product, including when the runtime selects the emulated bridge.
func TestPortableBridgeCarryless(t *testing.T) {
	n := (simd.Uint64s{}).Len()
	a, b, out := make([]uint64, n), make([]uint64, n), make([]uint64, n)
	for i := range a {
		a[i] = uint64(i+1) * 0x123456789abcdef
		b[i] = uint64(i+3) * 0xfedcba987654321
	}
	x, y := simd.LoadUint64s(a), simd.LoadUint64s(b)
	for part := 0; part < 2; part++ {
		if part == 0 {
			x.CarrylessMultiplyEven(y).Store(out)
		} else {
			x.CarrylessMultiplyOdd(y).Store(out)
		}
		for base := 0; base < n; base += 2 {
			var lo, hi uint64
			for bit := 0; bit < 64; bit++ {
				if (a[base+part]>>bit)&1 != 0 {
					lo ^= b[base+part] << bit
					if bit != 0 {
						hi ^= b[base+part] >> (64 - bit)
					}
				}
			}
			if out[base] != lo || out[base+1] != hi {
				t.Fatalf("part=%d group=%d got=%x want=[%x %x]", part, base/2, out[base:base+2], lo, hi)
			}
		}
	}
}
