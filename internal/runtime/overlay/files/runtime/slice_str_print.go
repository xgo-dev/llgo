//go:build llgo

package runtime

import "unsafe"

// Pure-Go slices, strings, UTF-8 decoding, bounds checks, panic/EH, print
// builtins (including pure-Go float formatting), and exported CFence/EH hooks.

// --- Exported CFence epoch token & EH runtime hooks ---

//go:linkname cfenceSafeToken __llgo_cfence_safe_token
var cfenceSafeToken uint32 = 1

//go:linkname ehPersonality __llgo_eh_personality
func ehPersonality(version int32) int32 {
	_ = version
	return 0
}

//go:linkname ehEnterLpad __llgo_eh_enter_lpad
func ehEnterLpad(slot, ex unsafe.Pointer) {
	_, _ = slot, ex
}

//go:linkname ehEndCatch __llgo_eh_end_catch
func ehEndCatch(slot unsafe.Pointer) bool {
	_ = slot
	return false
}

// --- Bounds checks, panic & recover ---

func checkBounds(idx, length int) {
	if idx < 0 || idx >= length {
		rtFatalWrite("llgo runtime panic: index out of range\n")
		osExit(2)
	}
}

func checkSliceBounds(low, high, capacity int) {
	if low < 0 || low > high || high > capacity {
		rtFatalWrite("llgo runtime panic: slice bounds out of range\n")
		osExit(2)
	}
}

//go:nosplit
func checkNil(p unsafe.Pointer) {
	if p == nil {
		rtFatalWrite("llgo runtime panic: invalid memory address or nil pointer dereference\n")
		osExit(2)
	}
}

//go:nosplit
func panicdivide() {
	rtFatalWrite("runtime error: integer divide by zero\n")
	osExit(2)
}

//go:nosplit
func panicshift() {
	rtFatalWrite("runtime error: negative shift amount\n")
	osExit(2)
}

func gopanic(e any) {
	ef := *(*efaceWord)(unsafe.Pointer(&e))
	rtFatalWrite("panic: ")
	if ef.typ != nil {
		rt := (*rtABIType)(ef.typ)
		if ((rt.kind&abiKindMask) == abiKindString || rtTypeName(rt) == "string") && ef.data != nil {
			s := (*llgoString)(ef.data)
			if s.ptr != nil && s.len > 0 {
				osWriteFD(2, unsafe.Pointer(s.ptr), int32(s.len))
			}
		} else if name := rtTypeName(rt); name != "" {
			rtFatalWrite(name)
		} else {
			rtFatalWrite("<value>")
		}
	} else {
		rtFatalWrite("nil")
	}
	rtFatalWrite("\n")
	osExit(2)
}

func gorecover() any { return nil }

func ehPayloadData(ex unsafe.Pointer) unsafe.Pointer { return ex }

// --- Slices & Strings ---

func makeslice(elemRTTI unsafe.Pointer, length, capacity int) unsafe.Pointer {
	if length < 0 || capacity < 0 || length > capacity {
		rtFatalWrite("llgo runtime: makeslice len or cap out of range\n")
		osExit(2)
	}
	elemSz := uintptr(1)
	if elemRTTI != nil {
		elemSz = (*rtABIType)(elemRTTI).size
	}
	if elemSz == 0 || capacity == 0 {
		return rtAllocZeroed(1)
	}
	if uintptr(capacity) > (^uintptr(0))/elemSz {
		rtFatalWrite("llgo runtime: makeslice cap out of range\n")
		osExit(2)
	}
	return rtAllocZeroed(elemSz * uintptr(capacity))
}

func growslice(oldPtr unsafe.Pointer, oldLen, oldCap, addLen int, elemSize uintptr, outCap *int) unsafe.Pointer {
	if oldLen < 0 || oldCap < 0 || addLen < 0 {
		rtFatalWrite("llgo runtime: growslice len or cap out of range\n")
		osExit(2)
	}
	const maxInt = int(^uint(0) >> 1)
	if addLen > maxInt-oldLen {
		rtFatalWrite("llgo runtime: growslice len out of range\n")
		osExit(2)
	}
	need := oldLen + addLen
	if need <= oldCap && oldPtr != nil {
		if outCap != nil {
			*outCap = oldCap
		}
		return oldPtr
	}
	newCap := oldCap
	if newCap < 4 {
		newCap = 4
	}
	for newCap < need {
		if newCap > maxInt/2 {
			newCap = need
			break
		}
		newCap *= 2
	}
	if elemSize == 0 {
		if outCap != nil {
			*outCap = newCap
		}
		if oldPtr != nil {
			return oldPtr
		}
		return rtAllocZeroed(1)
	}
	if uintptr(newCap) > (^uintptr(0))/elemSize {
		rtFatalWrite("llgo runtime: growslice cap out of range\n")
		osExit(2)
	}
	newPtr := rtAllocZeroed(elemSize * uintptr(newCap))
	if oldPtr != nil && oldLen > 0 {
		memmove(newPtr, oldPtr, elemSize*uintptr(oldLen))
	}
	if outCap != nil {
		*outCap = newCap
	}
	return newPtr
}

func growsliceNoScan(oldPtr unsafe.Pointer, oldLen, oldCap, addLen int, elemSize uintptr, outCap *int) unsafe.Pointer {
	return growslice(oldPtr, oldLen, oldCap, addLen, elemSize, outCap)
}

func slicecopy(dstPtr unsafe.Pointer, dstLen int, srcPtr unsafe.Pointer, srcLen int, elemSize uintptr) int {
	n := dstLen
	if srcLen < n {
		n = srcLen
	}
	if n > 0 && elemSize > 0 && dstPtr != nil && srcPtr != nil && dstPtr != srcPtr {
		memmove(dstPtr, srcPtr, elemSize*uintptr(n))
	}
	return n
}

func concatstrings(aPtr unsafe.Pointer, aLen int, bPtr unsafe.Pointer, bLen int) unsafe.Pointer {
	na := uintptr(0)
	if aLen > 0 {
		na = uintptr(aLen)
	}
	nb := uintptr(0)
	if bLen > 0 {
		nb = uintptr(bLen)
	}
	if na > (^uintptr(0))-nb-1 {
		rtFatalWrite("llgo runtime: concatstrings length overflow\n")
		osExit(2)
	}
	dst := rtAllocZeroed(na + nb + 1)
	if na > 0 && aPtr != nil {
		memmove(dst, aPtr, na)
	}
	if nb > 0 && bPtr != nil {
		memmove(unsafe.Add(dst, na), bPtr, nb)
	}
	return dst
}

func stringtoslicebyte(sPtr unsafe.Pointer, sLen int) unsafe.Pointer {
	n := uintptr(0)
	if sLen > 0 {
		n = uintptr(sLen)
	}
	dst := rtAllocZeroed(n)
	if n > 0 && sPtr != nil {
		memmove(dst, sPtr, n)
	}
	return dst
}

func slicebytetostring(bPtr unsafe.Pointer, bLen int) unsafe.Pointer {
	n := uintptr(0)
	if bLen > 0 {
		n = uintptr(bLen)
	}
	dst := rtAllocZeroed(n + 1)
	if n > 0 && bPtr != nil {
		memmove(dst, bPtr, n)
	}
	return dst
}

func cmpstring(xPtr unsafe.Pointer, xLen int, yPtr unsafe.Pointer, yLen int) int {
	n := xLen
	if yLen < n {
		n = yLen
	}
	if n > 0 && xPtr != yPtr && xPtr != nil && yPtr != nil {
		for i := 0; i < n; i++ {
			bx := *(*byte)(unsafe.Add(xPtr, i))
			by := *(*byte)(unsafe.Add(yPtr, i))
			if bx != by {
				if bx < by {
					return -1
				}
				return 1
			}
		}
	}
	if xLen < yLen {
		return -1
	}
	if xLen > yLen {
		return 1
	}
	return 0
}

func stringtoslicerune(sPtr unsafe.Pointer, sLen int, outLen *int) unsafe.Pointer {
	if sLen <= 0 || sPtr == nil {
		if outLen != nil {
			*outLen = 0
		}
		return rtAllocZeroed(1)
	}
	n := 0
	for pos := 0; pos < sLen; {
		var next int
		_ = decoderuneAt(sPtr, sLen, pos, &next)
		pos = next
		n++
	}
	if outLen != nil {
		*outLen = n
	}
	if n == 0 {
		return rtAllocZeroed(1)
	}
	if uintptr(n) > (^uintptr(0))/4 {
		rtFatalWrite("llgo runtime: stringtoslicerune length overflow\n")
		osExit(2)
	}
	dst := gcAllocNoScan(uintptr(n) * 4)
	idx := 0
	for pos := 0; pos < sLen; {
		var next int
		r := decoderuneAt(sPtr, sLen, pos, &next)
		*(*rune)(unsafe.Add(dst, uintptr(idx)*4)) = r
		pos = next
		idx++
	}
	return dst
}

func slicerunetostring(rPtr unsafe.Pointer, rLen int, outLen *int) unsafe.Pointer {
	if rLen <= 0 || rPtr == nil {
		if outLen != nil {
			*outLen = 0
		}
		return rtAllocZeroed(1)
	}
	if uintptr(rLen) > ((^uintptr(0))-1)/4 {
		rtFatalWrite("llgo runtime: slicerunetostring length overflow\n")
		osExit(2)
	}
	total := uintptr(0)
	for i := 0; i < rLen; i++ {
		r := *(*rune)(unsafe.Add(rPtr, uintptr(i)*4))
		if r < 0 || r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
			r = 0xFFFD
		}
		switch {
		case r < 0x80:
			total += 1
		case r < 0x800:
			total += 2
		case r < 0x10000:
			total += 3
		default:
			total += 4
		}
	}
	if outLen != nil {
		*outLen = int(total)
	}
	dst := gcAllocNoScan(total + 1)
	off := uintptr(0)
	for i := 0; i < rLen; i++ {
		r := *(*rune)(unsafe.Add(rPtr, uintptr(i)*4))
		if r < 0 || r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
			r = 0xFFFD
		}
		switch {
		case r < 0x80:
			*(*byte)(unsafe.Add(dst, off)) = byte(r)
			off += 1
		case r < 0x800:
			*(*byte)(unsafe.Add(dst, off)) = byte(0xC0 | (r >> 6))
			*(*byte)(unsafe.Add(dst, off+1)) = byte(0x80 | (r & 0x3F))
			off += 2
		case r < 0x10000:
			*(*byte)(unsafe.Add(dst, off)) = byte(0xE0 | (r >> 12))
			*(*byte)(unsafe.Add(dst, off+1)) = byte(0x80 | ((r >> 6) & 0x3F))
			*(*byte)(unsafe.Add(dst, off+2)) = byte(0x80 | (r & 0x3F))
			off += 3
		default:
			*(*byte)(unsafe.Add(dst, off)) = byte(0xF0 | (r >> 18))
			*(*byte)(unsafe.Add(dst, off+1)) = byte(0x80 | ((r >> 12) & 0x3F))
			*(*byte)(unsafe.Add(dst, off+2)) = byte(0x80 | ((r >> 6) & 0x3F))
			*(*byte)(unsafe.Add(dst, off+3)) = byte(0x80 | (r & 0x3F))
			off += 4
		}
	}
	*(*byte)(unsafe.Add(dst, total)) = 0
	return dst
}

func intstring(r int64, outLen *int) unsafe.Pointer {
	if r < 0 || r > 0x10FFFF || (r >= 0xD800 && r <= 0xDFFF) {
		r = 0xFFFD
	}
	dst := rtAllocZeroed(5)
	n := 0
	switch {
	case r < 0x80:
		*(*byte)(dst) = byte(r)
		n = 1
	case r < 0x800:
		*(*byte)(dst) = byte(0xC0 | (r >> 6))
		*(*byte)(unsafe.Add(dst, 1)) = byte(0x80 | (r & 0x3F))
		n = 2
	case r < 0x10000:
		*(*byte)(dst) = byte(0xE0 | (r >> 12))
		*(*byte)(unsafe.Add(dst, 1)) = byte(0x80 | ((r >> 6) & 0x3F))
		*(*byte)(unsafe.Add(dst, 2)) = byte(0x80 | (r & 0x3F))
		n = 3
	default:
		*(*byte)(dst) = byte(0xF0 | (r >> 18))
		*(*byte)(unsafe.Add(dst, 1)) = byte(0x80 | ((r >> 12) & 0x3F))
		*(*byte)(unsafe.Add(dst, 2)) = byte(0x80 | ((r >> 6) & 0x3F))
		*(*byte)(unsafe.Add(dst, 3)) = byte(0x80 | (r & 0x3F))
		n = 4
	}
	if outLen != nil {
		*outLen = n
	}
	return dst
}

// decoderuneAt is the 4-argument UTF-8 rune decoder invoked by Stage 6
// `for range string` lowering without colliding with unmodified GOROOT
// src/runtime/utf8.go's `decoderune`.
func decoderuneAt(p unsafe.Pointer, length, pos int, outNext *int) rune {
	if p == nil || pos < 0 || pos >= length {
		if outNext != nil {
			*outNext = pos + 1
		}
		return 0xFFFD
	}
	rem := length - pos
	s := unsafe.Add(p, pos)
	b0 := *(*byte)(s)
	if b0 < 0x80 {
		if outNext != nil {
			*outNext = pos + 1
		}
		return rune(b0)
	}
	if (b0 & 0xE0) == 0xC0 {
		if rem >= 2 {
			b1 := *(*byte)(unsafe.Add(s, 1))
			if (b1 & 0xC0) == 0x80 {
				r := (rune(b0&0x1F) << 6) | rune(b1&0x3F)
				if r >= 0x80 {
					if outNext != nil {
						*outNext = pos + 2
					}
					return r
				}
			}
		}
		if outNext != nil {
			*outNext = pos + 1
		}
		return 0xFFFD
	}
	if (b0 & 0xF0) == 0xE0 {
		if rem >= 3 {
			b1 := *(*byte)(unsafe.Add(s, 1))
			b2 := *(*byte)(unsafe.Add(s, 2))
			if (b1&0xC0) == 0x80 && (b2&0xC0) == 0x80 {
				r := (rune(b0&0x0F) << 12) | (rune(b1&0x3F) << 6) | rune(b2&0x3F)
				if r >= 0x800 && !(r >= 0xD800 && r <= 0xDFFF) {
					if outNext != nil {
						*outNext = pos + 3
					}
					return r
				}
			}
		}
		if outNext != nil {
			*outNext = pos + 1
		}
		return 0xFFFD
	}
	if (b0 & 0xF8) == 0xF0 {
		if rem >= 4 {
			b1 := *(*byte)(unsafe.Add(s, 1))
			b2 := *(*byte)(unsafe.Add(s, 2))
			b3 := *(*byte)(unsafe.Add(s, 3))
			if (b1&0xC0) == 0x80 && (b2&0xC0) == 0x80 && (b3&0xC0) == 0x80 {
				r := (rune(b0&0x07) << 18) | (rune(b1&0x3F) << 12) | (rune(b2&0x3F) << 6) | rune(b3&0x3F)
				if r >= 0x10000 && r <= 0x10FFFF {
					if outNext != nil {
						*outNext = pos + 4
					}
					return r
				}
			}
		}
	}
	if outNext != nil {
		*outNext = pos + 1
	}
	return 0xFFFD
}

// --- Print Builtins (stderr fd=2) & Direct Stdout Helper ---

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

func printuint(v uint64) {
	var buf [24]byte
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	} else {
		for v > 0 {
			i--
			buf[i] = byte('0' + v%10)
			v /= 10
		}
	}
	printWriteBytes(unsafe.Pointer(&buf[i]), len(buf)-i)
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

func printhex(v uint64) {
	const digits = "0123456789abcdef"
	var buf [20]byte
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	} else {
		for v > 0 {
			i--
			buf[i] = digits[v&0xF]
			v >>= 4
		}
	}
	i -= 2
	buf[i] = '0'
	buf[i+1] = 'x'
	printWriteBytes(unsafe.Pointer(&buf[i]), len(buf)-i)
}

func printpointer(p unsafe.Pointer) { printhex(uint64(uintptr(p))) }

// printfloat formats an IEEE-754 float64 in Go's builtin print notation
// (+d.ddddddde+ddd, NaN, +Inf, -Inf) in pure Go with zero stdio/fprintf.
func printfloat(v float64) {
	switch {
	case v != v:
		s := "NaN"
		printstring(unsafe.Pointer(unsafe.StringData(s)), len(s))
		return
	case v+v == v && v > 0:
		s := "+Inf"
		printstring(unsafe.Pointer(unsafe.StringData(s)), len(s))
		return
	case v+v == v && v < 0:
		s := "-Inf"
		printstring(unsafe.Pointer(unsafe.StringData(s)), len(s))
		return
	}
	const n = 7
	var buf [n + 7]byte
	buf[0] = '+'
	e := 0
	if v == 0 {
		if 1/v < 0 {
			buf[0] = '-'
		}
	} else {
		if v < 0 {
			v = -v
			buf[0] = '-'
		}
		for v >= 10 {
			e++
			v /= 10
		}
		for v < 1 {
			e--
			v *= 10
		}
		h := 5.0
		for i := 0; i < n; i++ {
			h /= 10
		}
		v += h
		if v >= 10 {
			e++
			v /= 10
		}
	}
	for i := 0; i < n; i++ {
		s := int(v)
		buf[i+2] = byte(s + '0')
		v -= float64(s)
		v *= 10
	}
	buf[1] = buf[2]
	buf[2] = '.'
	buf[n+2] = 'e'
	buf[n+3] = '+'
	if e < 0 {
		e = -e
		buf[n+3] = '-'
	}
	buf[n+4] = byte(e/100) + '0'
	buf[n+5] = byte(e/10)%10 + '0'
	buf[n+6] = byte(e%10) + '0'
	printWriteBytes(unsafe.Pointer(&buf[0]), len(buf))
}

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
