//go:build llgo

package runtime

import "unsafe"

// Minimal zero-dependency print builtins (stderr fd=2) and direct stdout
// helper, shared by both the full runtime and the freestanding minimal-IO
// runtime unit.

//go:linkname printNoEscape internal/abi.NoEscape
func printNoEscape(p unsafe.Pointer) unsafe.Pointer

// rtDivMod10U64 computes (u/10, u%10) via bit-by-bit restoring shift-subtract
// using only constant-1-bit shifts, additions, and subtractions so 32-bit
// freestanding bare-metal targets (Cortex-M0/M4F, RV32I) never reference
// compiler-rt helpers (__aeabi_lmul, __aeabi_uldivmod, __aeabi_llsr/llsl,
// __udivdi3, __mulsi3).
//
//go:nosplit
func rtDivMod10U64(u uint64) (uint64, uint64) {
	var q uint64
	var r uint32
	for i := 0; i < 64; i++ {
		r = (r << 1) | uint32(u>>63)
		u <<= 1
		q <<= 1
		if r >= 10 {
			r -= 10
			q |= 1
		}
	}
	return q, uint64(r)
}

func writeStdout(s string) {
	if len(s) > 0 {
		osWriteFD(1, unsafe.Pointer(unsafe.StringData(s)), int32(len(s)))
	}
}

func printWriteBytes(p unsafe.Pointer, n int) {
	if n > 0 && p != nil {
		osWriteFD(2, p, int32(n))
	}
}

func printstring(p unsafe.Pointer, n int) { printWriteBytes(p, n) }

func printsp() {
	const s = " "
	printWriteBytes(unsafe.Pointer(unsafe.StringData(s)), 1)
}

func printnl() {
	const s = "\n"
	printWriteBytes(unsafe.Pointer(unsafe.StringData(s)), 1)
}

func printbool(v int32) {
	if v != 0 {
		s := "true"
		printstring(unsafe.Pointer(unsafe.StringData(s)), len(s))
	} else {
		s := "false"
		printstring(unsafe.Pointer(unsafe.StringData(s)), len(s))
	}
}

//go:nosplit
func rtFormatUintBuf(buf *[24]byte, v uint64) int {
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	} else {
		for v > 0 {
			q, r := rtDivMod10U64(v)
			i--
			buf[i] = byte('0' + r)
			v = q
		}
	}
	return i
}

func printuint(v uint64) {
	var buf [24]byte
	i := rtFormatUintBuf(&buf, v)
	printWriteBytes(unsafe.Add(unsafe.Pointer(&buf[0]), i), len(buf)-i)
}

func printint(v int64) {
	if v < 0 {
		const neg = "-"
		printWriteBytes(unsafe.Pointer(unsafe.StringData(neg)), 1)
		printuint(uint64(-v))
		return
	}
	printuint(uint64(v))
}

//go:nosplit
func rtFormatHexBuf(buf *[20]byte, v uint64) int {
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	} else {
		for v > 0 {
			i--
			d := byte(v & 0xF)
			if d < 10 {
				buf[i] = '0' + d
			} else {
				buf[i] = 'a' + (d - 10)
			}
			v >>= 4
		}
	}
	i -= 2
	buf[i] = '0'
	buf[i+1] = 'x'
	return i
}

func printhex(v uint64) {
	var buf [20]byte
	i := rtFormatHexBuf(&buf, v)
	printWriteBytes(unsafe.Add(unsafe.Pointer(&buf[0]), i), len(buf)-i)
}

func printpointer(p unsafe.Pointer) { printhex(uint64(uintptr(p))) }

func printslice(p unsafe.Pointer, length, capacity int) {
	const (
		lbr   = "["
		slash = "/"
		rbr   = "]"
	)
	printWriteBytes(unsafe.Pointer(unsafe.StringData(lbr)), 1)
	printint(int64(length))
	printWriteBytes(unsafe.Pointer(unsafe.StringData(slash)), 1)
	printint(int64(capacity))
	printWriteBytes(unsafe.Pointer(unsafe.StringData(rbr)), 1)
	printpointer(p)
}

func printeface(typ, data unsafe.Pointer) {
	const (
		lp    = "("
		comma = ","
		rp    = ")"
	)
	printWriteBytes(unsafe.Pointer(unsafe.StringData(lp)), 1)
	printpointer(typ)
	printWriteBytes(unsafe.Pointer(unsafe.StringData(comma)), 1)
	printpointer(data)
	printWriteBytes(unsafe.Pointer(unsafe.StringData(rp)), 1)
}
