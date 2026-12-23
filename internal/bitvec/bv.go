// Package bitvec implements compact, fixed-width bitvectors used by SSA
// liveness, coroutine frame pointer maps, and GC stack/object bitmaps
// (mirroring cmd/compile/internal/bitvec).
package bitvec

import "math/bits"

const wordBits = 32

// BitVec is a compact bitvector of N bits stored in 32-bit words.
type BitVec struct {
	N int32    // Number of bits in vector
	B []uint32 // Backing word slice
}

// New allocates a zero-initialized BitVec of n bits.
func New(n int32) BitVec {
	if n < 0 {
		panic("bitvec: negative bit count")
	}
	words := (n + wordBits - 1) / wordBits
	return BitVec{N: n, B: make([]uint32, words)}
}

func (bv BitVec) Get(i int32) bool {
	if i < 0 || i >= bv.N {
		panic("bitvec: index out of range")
	}
	return bv.B[i/wordBits]&(1<<uint(i%wordBits)) != 0
}

func (bv BitVec) Set(i int32) {
	if i < 0 || i >= bv.N {
		panic("bitvec: index out of range")
	}
	bv.B[i/wordBits] |= 1 << uint(i%wordBits)
}

func (bv BitVec) Unset(i int32) {
	if i < 0 || i >= bv.N {
		panic("bitvec: index out of range")
	}
	bv.B[i/wordBits] &^= 1 << uint(i%wordBits)
}

func (bv BitVec) Clear() {
	clear(bv.B)
}

func (bv BitVec) Copy(src BitVec) {
	if bv.N != src.N {
		panic("bitvec: Copy mismatched bit counts")
	}
	copy(bv.B, src.B)
}

func (bv BitVec) IsEmpty() bool {
	for _, w := range bv.B {
		if w != 0 {
			return false
		}
	}
	return true
}

func (bv BitVec) Count() int {
	n := 0
	for _, w := range bv.B {
		n += bits.OnesCount32(w)
	}
	return n
}

func (bv BitVec) Or(a, b BitVec) {
	if bv.N != a.N || bv.N != b.N {
		panic("bitvec: Or mismatched bit counts")
	}
	for i := range bv.B {
		bv.B[i] = a.B[i] | b.B[i]
	}
}

func (bv BitVec) And(a, b BitVec) {
	if bv.N != a.N || bv.N != b.N {
		panic("bitvec: And mismatched bit counts")
	}
	for i := range bv.B {
		bv.B[i] = a.B[i] & b.B[i]
	}
}

func (bv BitVec) AndNot(a, b BitVec) {
	if bv.N != a.N || bv.N != b.N {
		panic("bitvec: AndNot mismatched bit counts")
	}
	for i := range bv.B {
		bv.B[i] = a.B[i] &^ b.B[i]
	}
}

// Next returns the smallest bit index >= i that is set, or -1 if none exists.
func (bv BitVec) Next(i int32) int32 {
	if i < 0 {
		i = 0
	}
	if i >= bv.N {
		return -1
	}
	wIdx := i / wordBits
	bitOff := uint(i % wordBits)
	if w := bv.B[wIdx] >> bitOff; w != 0 {
		idx := i + int32(bits.TrailingZeros32(w))
		if idx < bv.N {
			return idx
		}
		return -1
	}
	for wIdx++; int(wIdx) < len(bv.B); wIdx++ {
		if w := bv.B[wIdx]; w != 0 {
			idx := wIdx*wordBits + int32(bits.TrailingZeros32(w))
			if idx < bv.N {
				return idx
			}
			return -1
		}
	}
	return -1
}

// Bytes packs the bitvector into a little-endian byte slice suitable for GC
// pointer bitmaps (bit k lives at out[k/8] & (1 << (k%8))).
func (bv BitVec) Bytes() []byte {
	nBytes := (bv.N + 7) / 8
	out := make([]byte, nBytes)
	for i := int32(0); i < nBytes; i++ {
		w := bv.B[i/4]
		out[i] = byte(w >> uint((i%4)*8))
	}
	return out
}
