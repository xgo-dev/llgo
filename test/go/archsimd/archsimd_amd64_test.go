//go:build goexperiment.simd && amd64

package archsimd

import (
	"simd/archsimd"
	"testing"
)

func TestAMD64GuardedAVX2AndAVX512(t *testing.T) {
	if archsimd.X86.AVX2() {
		a := archsimd.LoadInt32x8([]int32{1, 2, 3, 4, 5, 6, 7, 8})
		b := archsimd.LoadInt32x8([]int32{10, 20, 30, 40, 50, 60, 70, 80})
		var o [8]int32
		a.Add(b).StoreArray(&o)
		if o != ([8]int32{11, 22, 33, 44, 55, 66, 77, 88}) {
			t.Fatalf("Int32x8.Add = %v", o)
		}
	}
	if archsimd.X86.AVX512() {
		a := archsimd.LoadInt32x16([]int32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
		var o [16]int32
		a.Add(archsimd.BroadcastInt32x16(100)).StoreArray(&o)
		for i, v := range o {
			if v != int32(i+101) {
				t.Fatalf("Int32x16.Add[%d] = %d, want %d", i, v, i+101)
			}
		}
	}
}
