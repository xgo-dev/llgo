//go:build goexperiment.simd && amd64

package simd_test

import (
	"simd/archsimd"
	"testing"
)

func TestSIMD512Rearrange(t *testing.T) {
	if !archsimd.X86.AVX512() {
		t.Skip("requires AVX512")
	}
	var a, b, indices, out [16]uint32
	for i := range a {
		a[i] = uint32(i + 1)
		b[i] = uint32(400 + i)
		indices[i] = 0xffffffe0 + uint32(i*11%32)
	}
	x, y := archsimd.LoadUint32x16Array(&a), archsimd.LoadUint32x16Array(&b)
	x.ConcatPermute(y, archsimd.LoadUint32x16Array(&indices)).StoreArray(&out)
	for i, got := range out {
		j := indices[i] & 31
		want := a[j&15]
		if j >= 16 {
			want = b[j&15]
		}
		if got != want {
			t.Fatalf("permute lane %d = %d, want %d", i, got, want)
		}
	}
	for _, bits := range []uint16{0, 1, 0x8126, 0xaaaa, 0xffff} {
		m := archsimd.Mask32x16FromBits(bits)
		var packed, expanded [16]uint32
		rank := 0
		for i := range a {
			if bits&(1<<i) != 0 {
				packed[rank] = a[i]
				expanded[i] = a[rank]
				rank++
			}
		}
		x.Compress(m).StoreArray(&out)
		if out != packed {
			t.Fatalf("compress mask %#x = %v, want %v", bits, out, packed)
		}
		x.Expand(m).StoreArray(&out)
		if out != expanded {
			t.Fatalf("expand mask %#x = %v, want %v", bits, out, expanded)
		}
	}
}

//go:noinline
func guardedNarrowCompress(bytes *[32]uint8, words *[8]int16, bits uint32, outBytes *[32]uint8, outWords *[8]int16) {
	if archsimd.X86.AVX512VBMI2() {
		archsimd.LoadUint8x32Array(bytes).Compress(archsimd.Mask8x32FromBits(bits)).StoreArray(outBytes)
		archsimd.LoadInt16x8Array(words).Compress(archsimd.Mask16x8FromBits(uint8(bits))).StoreArray(outWords)
	}
}

func TestSIMDX86NarrowCompress(t *testing.T) {
	t.Logf("VBMI2=%t", archsimd.X86.AVX512VBMI2())
	var bytes [32]uint8
	for i := range bytes {
		bytes[i] = uint8(0xe0 + i)
	}
	var words [8]int16
	for i := range words {
		words[i] = int16(-400 - i)
	}
	for _, bits := range []uint32{0, 1, 0x80000080, 0xcc003381, 0xffffffff} {
		var gotBytes, wantBytes [32]uint8
		var gotWords, wantWords [8]int16
		guardedNarrowCompress(&bytes, &words, bits, &gotBytes, &gotWords)
		if !archsimd.X86.AVX512VBMI2() {
			if gotBytes != wantBytes || gotWords != wantWords {
				t.Fatal("disabled VBMI2 modified the outputs")
			}
			continue
		}
		n := 0
		for i, v := range bytes {
			if bits&(1<<i) != 0 {
				wantBytes[n] = v
				n++
			}
		}
		if gotBytes != wantBytes {
			t.Fatalf("byte compress mask %#x = %x, want %x", bits, gotBytes, wantBytes)
		}

		n = 0
		for i, v := range words {
			if bits&(1<<i) != 0 {
				wantWords[n] = v
				n++
			}
		}
		if gotWords != wantWords {
			t.Fatalf("word compress mask %#x = %v, want %v", uint8(bits), gotWords, wantWords)
		}
	}
}

//go:noinline
func guardedExpand512(x archsimd.Uint8x64, mask archsimd.Mask8x64) (v archsimd.Uint8x64) {
	if archsimd.X86.AVX512VBMI2() {
		return x.Expand(mask)
	}
	return
}

func TestSIMDX86ByteExpand(t *testing.T) {
	if !archsimd.X86.AVX512VBMI2() {
		t.Skip("requires AVX512VBMI2")
	}
	var a [64]uint8
	for i := range a {
		a[i] = uint8(i + 1)
	}
	x := archsimd.LoadUint8x64Array(&a)
	for _, bits := range []uint64{0, 1 << 63, 0x3ffffffff, 0x697ae1fd96ce94f6, ^uint64(0)} {
		var got, want [64]uint8
		guardedExpand512(x, archsimd.Mask8x64FromBits(bits)).StoreArray(&got)
		for i, rank := 0, 0; i < len(want); i++ {
			if bits>>i&1 != 0 {
				want[i] = a[rank]
				rank++
			}
		}
		if got != want {
			t.Fatalf("byte expand mask %#x = %v, want %v", bits, got, want)
		}
	}
}
