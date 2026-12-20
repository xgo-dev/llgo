//go:build goexperiment.simd && wasm

package simd_test

import (
	"simd/archsimd"
	"testing"
)

func TestSIMDBitSelectMixedMask(t *testing.T) {
	var x, y, mask, got [16]uint8
	for i := range mask {
		x[i] = uint8(i*13 + 7)
		y[i] = ^x[i]
		mask[i] = uint8(i * 17)
	}
	a := archsimd.LoadUint8x16Array(&x)
	b := archsimd.LoadUint8x16Array(&y)
	a.BitSelect(b, archsimd.LoadUint8x16Array(&mask)).StoreArray(&got)
	for i, v := range got {
		if want := x[i]&mask[i] | y[i]&^mask[i]; v != want {
			t.Errorf("lane %d, mask %#02x: got %#02x, want %#02x", i, mask[i], v, want)
		}
	}
}
