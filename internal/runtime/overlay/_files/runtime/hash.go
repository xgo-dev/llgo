//go:build llgo

package runtime

import "unsafe"

// Fast pure-Go wyhash-style block mixer (zero imports beyond unsafe so it
// works identically in freestanding and non-freestanding builds across 32-bit,
// 64-bit, and Wasm targets).

const (
	wyKey0 uint64 = 0xa0761d6478bd642f
	wyKey1 uint64 = 0xe7037ed1a0b428db
	wyKey2 uint64 = 0x8ebc6af09c88c6e3
	wyKey3 uint64 = 0x589965cc75374cc3
	wyKey4 uint64 = 0x1d8e4e27c47d124f
)

//go:nosplit
func wyMix(a, b uint64) uint64 {
	// Exact 64x64 -> 128-bit product folded via hi ^ lo without importing math/bits.
	a0, a1 := a&0xffffffff, a>>32
	b0, b1 := b&0xffffffff, b>>32
	w0 := a0 * b0
	t := a1*b0 + (w0 >> 32)
	w1 := t & 0xffffffff
	w2 := t >> 32
	w1 += a0 * b1
	hi := a1*b1 + w2 + (w1 >> 32)
	lo := a * b
	return hi ^ lo
}

//go:nosplit
func wyRead4(p unsafe.Pointer) uint64 {
	b := (*[4]byte)(p)
	return uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24
}

//go:nosplit
func wyRead8(p unsafe.Pointer) uint64 {
	b := (*[8]byte)(p)
	return uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
}

//go:nosplit
func wyFinish(v uint64) uintptr {
	if unsafe.Sizeof(uintptr(0)) == 4 || GOARCH == "wasm" {
		return uintptr(uint32(v ^ (v >> 32)))
	}
	return uintptr(v)
}

// trimHash matches GOROOT runtime/alg.go:trimHash: on GOARCH=wasm, uintptr is
// 64-bit while internal/runtime/maps.Use64BitHash is false (depthToShift uses
// 32 - depth), so all map hashes must keep the upper 32 bits zero.
//
//go:nosplit
func trimHash(h uintptr) uintptr {
	if GOARCH == "wasm" {
		return uintptr(uint32(h))
	}
	return h
}

//go:nosplit
func wyHash(p unsafe.Pointer, n, seed uintptr) uintptr {
	s := uint64(seed) ^ wyKey0
	if n == 0 || p == nil {
		return wyFinish(wyMix(s, wyKey1))
	}
	var a, b uint64
	switch {
	case n < 4:
		a = uint64(*(*byte)(p))
		a |= uint64(*(*byte)(unsafe.Add(p, n>>1))) << 8
		a |= uint64(*(*byte)(unsafe.Add(p, n-1))) << 16
	case n == 4:
		a = wyRead4(p)
		b = a
	case n < 8:
		a = wyRead4(p)
		b = wyRead4(unsafe.Add(p, n-4))
	case n == 8:
		a = wyRead8(p)
		b = a
	case n <= 16:
		a = wyRead8(p)
		b = wyRead8(unsafe.Add(p, n-8))
	default:
		base := p
		l := n
		if l > 48 {
			s1 := s
			s2 := s
			for ; l > 48; l -= 48 {
				s = wyMix(wyRead8(p)^wyKey1, wyRead8(unsafe.Add(p, 8))^s)
				s1 = wyMix(wyRead8(unsafe.Add(p, 16))^wyKey2, wyRead8(unsafe.Add(p, 24))^s1)
				s2 = wyMix(wyRead8(unsafe.Add(p, 32))^wyKey3, wyRead8(unsafe.Add(p, 40))^s2)
				p = unsafe.Add(p, 48)
			}
			s ^= s1 ^ s2
		}
		for ; l > 16; l -= 16 {
			s = wyMix(wyRead8(p)^wyKey1, wyRead8(unsafe.Add(p, 8))^s)
			p = unsafe.Add(p, 16)
		}
		a = wyRead8(unsafe.Add(base, n-16))
		b = wyRead8(unsafe.Add(base, n-8))
	}
	return wyFinish(wyMix(wyKey4^uint64(n), wyMix(a^wyKey1, b^s)))
}

//go:nosplit
func wyHash32(p unsafe.Pointer, seed uintptr) uintptr {
	if p == nil {
		return wyHash(nil, 0, seed)
	}
	a := wyRead4(p)
	return wyFinish(wyMix(wyKey4^4, wyMix(a^wyKey1, a^uint64(seed)^wyKey0)))
}

//go:nosplit
func wyHash64(p unsafe.Pointer, seed uintptr) uintptr {
	if p == nil {
		return wyHash(nil, 0, seed)
	}
	a := wyRead8(p)
	return wyFinish(wyMix(wyKey4^8, wyMix(a^wyKey1, a^uint64(seed)^wyKey0)))
}
