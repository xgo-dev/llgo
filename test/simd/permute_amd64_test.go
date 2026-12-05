//go:build goexperiment.simd && amd64

package simd_test

import (
	"simd/archsimd"
	"testing"
)

func TestSIMDBytePermuteOrZero(t *testing.T) {
	var table [16]uint8
	for i := range table {
		table[i] = uint8(i*7 + 13)
	}
	vector := archsimd.LoadUint8x16Array(&table)
	for base := 0; base < 256; base += 16 {
		var indices [16]int8
		var got [16]uint8
		for i := range indices {
			indices[i] = int8(base + i)
		}
		vector.PermuteOrZero(archsimd.LoadInt8x16Array(&indices)).StoreArray(&got)
		for i, index := range indices {
			var want uint8
			if index >= 0 {
				want = table[index%16]
			}
			if got[i] != want {
				t.Fatalf("index=%d got=%d want=%d", index, got[i], want)
			}
		}
	}
}

func lookupHexDigits(table, indices archsimd.Uint8x16) archsimd.Uint8x16 {
	return table.PermuteOrZero(indices.BitsToInt8())
}

//go:noinline
func guardedByteTable(out *[2][16]uint8, a, b, index *[16]uint8) {
	if archsimd.X86.AVX512VBMI() {
		x, y := archsimd.LoadUint8x16Array(a), archsimd.LoadUint8x16Array(b)
		i := archsimd.LoadUint8x16Array(index)
		x.Permute(i).StoreArray(&out[0])
		x.ConcatPermute(y, i).StoreArray(&out[1])
	}
}

//go:noinline
func guardedFloatTables(out *[8]uint32, pair *[4]uint32, a, index *[8]uint32, b *[4]uint32) {
	if archsimd.X86.AVX2() {
		x := archsimd.LoadUint32x8Array(a).BitsToFloat32()
		x.Permute(archsimd.LoadUint32x8Array(index)).AsUint32x8().StoreArray(out)
	}
	if archsimd.X86.AVX512() {
		x := archsimd.LoadUint32x4Array((*[4]uint32)(a[:])).BitsToFloat32()
		y := archsimd.LoadUint32x4Array(b).BitsToFloat32()
		i := archsimd.LoadUint32x4Array((*[4]uint32)(index[:]))
		x.ConcatPermute(y, i).AsUint32x4().StoreArray(pair)
	}
}

func TestSIMDX86GuardedPermute(t *testing.T) {
	vbmi, avx2, avx512 := archsimd.X86.AVX512VBMI(), archsimd.X86.AVX2(), archsimd.X86.AVX512()
	t.Logf("AVX2=%t AVX512=%t VBMI=%t", avx2, avx512, vbmi)
	var a, b, index [16]uint8
	for i := range a {
		a[i], b[i] = uint8(1+i), uint8(175+i)
	}
	for base := 0; base < 256; base += len(index) {
		var got [2][16]uint8
		for i := range index {
			index[i] = uint8(base + i)
			got[0][i], got[1][i] = 99, 100
		}
		want := got
		if vbmi {
			for i, k := range index {
				want[0][i], want[1][i] = a[k&15], a[k&15]
				if k&16 != 0 {
					want[1][i] = b[k&15]
				}
			}
		}
		guardedByteTable(&got, &a, &b, &index)
		if got != want {
			t.Fatalf("byte indices %v: got %v, want %v", index, got, want)
		}
	}

	// Select across both halves and preserve signed zero and NaN payload bits.
	x := [8]uint32{0x80000000, 0, 0xffc12345, 0x7f801234, 9, 10, 11, 12}
	y := [4]uint32{0x7fc05678, 16, 17, 18}
	i := [8]uint32{0xfffffffc, 0xfffffff8, 2, 7, 3, 6, 1, 5}
	got, pair := [8]uint32{42}, [4]uint32{43}
	want, wantPair := got, pair
	if avx2 {
		for j, k := range i {
			want[j] = x[k&7]
		}
	}
	if avx512 {
		for j := range pair {
			k := i[j]
			wantPair[j] = x[k&3]
			if k&4 != 0 {
				wantPair[j] = y[k&3]
			}
		}
	}
	guardedFloatTables(&got, &pair, &x, &i, &y)
	if got != want || pair != wantPair {
		t.Fatalf("float tables = %x/%x, want %x/%x", got, pair, want, wantPair)
	}
}
