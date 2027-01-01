//go:build llgo

package runtime

import "unsafe"

// Pure-Go slices, strings, UTF-8 decoding, bounds checks, panic/EH, print
// builtins (including pure-Go float formatting), and exported CFence/EH hooks.

// --- Exported CFence epoch token & EH helpers ---

//go:linkname cfenceSafeToken __llgo_cfence_safe_token
var cfenceSafeToken uint32 = 1

// --- Bounds checks & slice allocation ceiling ---

const (
	rtIs64Bit  = ^uintptr(0) >> 63
	rtMaxAlloc = (uintptr(1) << (31 + 17*rtIs64Bit)) - (1 - rtIs64Bit)
)

func rtFormatUint64(u uint64) string {
	var buf [24]byte
	i := len(buf)
	if u == 0 {
		i--
		buf[i] = '0'
	} else {
		for u > 0 {
			q, r := rtDivMod10U64(u)
			i--
			buf[i] = byte('0' + r)
			u = q
		}
	}
	return string(buf[i:])
}

func rtFormatInt64(n int64) string {
	if n < 0 {
		return "-" + rtFormatUint64(uint64(-n))
	}
	return rtFormatUint64(uint64(n))
}

// panicBoundsCode formats Go 1.13+ bounds-check panic messages matching
// runtime.boundsError.Error(). Bit 0 of code selects unsigned formatting for x;
// code>>1 selects the bounds-check shape (0=index, 1=2-idx cap, 2=2-idx len,
// 3=2-idx low, 4=3-idx cap, 5=3-idx len, 6=3-idx high, 7=3-idx low).
func panicBoundsCode(x, y int64, code uint8) {
	unsigned := (code & 1) != 0
	neg := !unsigned && x < 0
	var xs string
	if unsigned {
		xs = rtFormatUint64(uint64(x))
	} else {
		xs = rtFormatInt64(x)
	}
	switch code >> 1 {
	case 0:
		if neg {
			rtRuntimeErrorPanic("index out of range [" + xs + "]")
		}
		rtRuntimeErrorPanic("index out of range [" + xs + "] with length " + rtFormatInt64(y))
	case 1:
		if neg {
			rtRuntimeErrorPanic("slice bounds out of range [:" + xs + "]")
		}
		rtRuntimeErrorPanic("slice bounds out of range [:" + xs + "] with capacity " + rtFormatInt64(y))
	case 2:
		if neg {
			rtRuntimeErrorPanic("slice bounds out of range [:" + xs + "]")
		}
		rtRuntimeErrorPanic("slice bounds out of range [:" + xs + "] with length " + rtFormatInt64(y))
	case 3:
		if neg {
			rtRuntimeErrorPanic("slice bounds out of range [" + xs + ":]")
		}
		rtRuntimeErrorPanic("slice bounds out of range [" + xs + ":" + rtFormatInt64(y) + "]")
	case 4:
		if neg {
			rtRuntimeErrorPanic("slice bounds out of range [::" + xs + "]")
		}
		rtRuntimeErrorPanic("slice bounds out of range [::" + xs + "] with capacity " + rtFormatInt64(y))
	case 5:
		if neg {
			rtRuntimeErrorPanic("slice bounds out of range [::" + xs + "]")
		}
		rtRuntimeErrorPanic("slice bounds out of range [::" + xs + "] with length " + rtFormatInt64(y))
	case 6:
		if neg {
			rtRuntimeErrorPanic("slice bounds out of range [:" + xs + ":]")
		}
		rtRuntimeErrorPanic("slice bounds out of range [:" + xs + ":" + rtFormatInt64(y) + "]")
	default:
		if neg {
			rtRuntimeErrorPanic("slice bounds out of range [" + xs + "::]")
		}
		rtRuntimeErrorPanic("slice bounds out of range [" + xs + ":" + rtFormatInt64(y) + ":]")
	}
}

func checkBounds(idx, length int) {
	if idx < 0 || idx >= length {
		panicBoundsCode(int64(idx), int64(length), 0)
	}
}

func checkSliceBounds(low, high, capacity int) {
	if high < 0 || high > capacity {
		panicBoundsCode(int64(high), int64(capacity), 2)
	}
	if low < 0 || low > high {
		panicBoundsCode(int64(low), int64(high), 6)
	}
}

func checkNil(p unsafe.Pointer) {
	if p == nil {
		panicNil()
	}
}

func panicNil() {
	rtRuntimeErrorPanic("invalid memory address or nil pointer dereference")
}

func panicdivide() {
	rtRuntimeErrorPanic("integer divide by zero")
}

func panicoverflow() {
	rtRuntimeErrorPanic("integer overflow")
}

func panicshift() {
	rtRuntimeErrorPanic("negative shift amount")
}

func panicunsafeslicelen() {
	rtRuntimeErrorPanic("unsafe.Slice: len out of range")
}

func panicunsafeslicenilptr() {
	rtRuntimeErrorPanic("unsafe.Slice: ptr is nil and len is not zero")
}

func panicunsafestringlen() {
	rtRuntimeErrorPanic("unsafe.String: len out of range")
}

func panicunsafestringnilptr() {
	rtRuntimeErrorPanic("unsafe.String: ptr is nil and len is not zero")
}

func rtFormatInt(n int) string {
	return rtFormatInt64(int64(n))
}

func panicSliceConvert(sliceLen, arrLen int) {
	rtRuntimeErrorPanic("cannot convert slice with length " + rtFormatInt(sliceLen) + " to array or pointer to array with length " + rtFormatInt(arrLen))
}

func ehPayloadData(ex unsafe.Pointer) unsafe.Pointer { return ex }

// --- Slices & Strings ---

func makeslice(elemRTTI unsafe.Pointer, length, capacity int) unsafe.Pointer {
	if length < 0 {
		rtRuntimeErrorPanic("makeslice: len out of range")
	}
	if capacity < 0 || length > capacity {
		rtRuntimeErrorPanic("makeslice: cap out of range")
	}
	elemSz := uintptr(1)
	noscan := false
	if elemRTTI != nil {
		rt := (*rtABIType)(elemRTTI)
		elemSz = rt.size
		noscan = rt.ptrBytes == 0
	}
	if elemSz == 0 || capacity == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	if uintptr(capacity) > (^uintptr(0))/elemSz || elemSz*uintptr(capacity) > rtMaxAlloc {
		if uintptr(length) > (^uintptr(0))/elemSz || elemSz*uintptr(length) > rtMaxAlloc {
			rtRuntimeErrorPanic("makeslice: len out of range")
		}
		rtRuntimeErrorPanic("makeslice: cap out of range")
	}
	if !noscan && elemRTTI != nil {
		return gcAlloc(elemSz*uintptr(capacity), elemRTTI)
	}
	return gcAllocObject(elemSz*uintptr(capacity), noscan)
}

func makesliceNoScanUninit(elemSize uintptr, length int) unsafe.Pointer {
	if length < 0 {
		rtRuntimeErrorPanic("makeslice: len out of range")
	}
	if elemSize == 0 || length == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	if total := uintptr(length); (elemSize != 1 && total > (^uintptr(0))/elemSize) || total*elemSize > rtMaxAlloc {
		rtRuntimeErrorPanic("makeslice: len out of range")
	}
	return gcAllocNoScanUninit(uintptr(length) * elemSize)
}

func growsliceImpl(oldPtr unsafe.Pointer, oldLen, oldCap, addLen int, elemSize uintptr, elemRTTI unsafe.Pointer, outCap *int, noscan bool) unsafe.Pointer {
	if oldLen < 0 || oldCap < 0 || addLen < 0 {
		rtRuntimeErrorPanic("growslice: len out of range")
	}
	const maxInt = int(^uint(0) >> 1)
	if addLen > maxInt-oldLen {
		rtRuntimeErrorPanic("growslice: len out of range")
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
		return unsafe.Pointer(&gcZeroBase)
	}
	if uintptr(newCap) > (^uintptr(0))/elemSize || elemSize*uintptr(newCap) > rtMaxAlloc {
		rtRuntimeErrorPanic("growslice: cap out of range")
	}
	totalBytes := elemSize * uintptr(newCap)
	if elemSize == 1 && totalBytes <= gcMaxSmallSize {
		rounded := gcClassSize(gcSizeToClass(totalBytes))
		if rounded > totalBytes {
			totalBytes = rounded
			newCap = int(rounded)
		}
	}
	var newPtr unsafe.Pointer
	if noscan && oldPtr != nil && oldLen > 0 && totalBytes > 512 {
		var dirty bool
		newPtr, dirty = gcAllocNoScanRaw(totalBytes)
		oldBytes := elemSize * uintptr(oldLen)
		memmove(newPtr, oldPtr, oldBytes)
		if dirty && totalBytes > oldBytes {
			memclrNoHeapPointers(unsafe.Add(newPtr, oldBytes), totalBytes-oldBytes)
		}
	} else {
		if !noscan && elemRTTI != nil {
			newPtr = gcAlloc(totalBytes, elemRTTI)
		} else {
			newPtr = gcAllocObject(totalBytes, noscan)
		}
		if oldPtr != nil && oldLen > 0 {
			memmove(newPtr, oldPtr, elemSize*uintptr(oldLen))
		}
	}
	if outCap != nil {
		*outCap = newCap
	}
	return newPtr
}

func makeByteNoZero(n int) []byte {
	if n < 0 || uintptr(n) > rtMaxAlloc {
		rtRuntimeErrorPanic("makeslice: len out of range")
	}
	if n == 0 {
		return nil
	}
	c := uintptr(n)
	if c <= gcMaxSmallSize {
		c = gcClassSize(gcSizeToClass(c))
	}
	p := gcAllocNoScanUninit(c)
	return unsafe.Slice((*byte)(p), int(c))[:n]
}

func growslice(oldPtr unsafe.Pointer, oldLen, oldCap, addLen int, elemRTTI unsafe.Pointer, outCap *int) unsafe.Pointer {
	elemSize, noscan := uintptr(1), false
	if elemRTTI != nil {
		rt := (*rtABIType)(elemRTTI)
		elemSize, noscan = rt.size, rt.ptrBytes == 0
	}
	return growsliceImpl(oldPtr, oldLen, oldCap, addLen, elemSize, elemRTTI, outCap, noscan)
}

func growsliceNoScan(oldPtr unsafe.Pointer, oldLen, oldCap, addLen int, elemSize uintptr, outCap *int) unsafe.Pointer {
	return growsliceImpl(oldPtr, oldLen, oldCap, addLen, elemSize, nil, outCap, true)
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
	if na > (^uintptr(0))-nb || na+nb > rtMaxAlloc {
		rtRuntimeErrorPanic("concatstrings: len out of range")
	}
	if na+nb == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	dst := gcAllocNoScanUninit(na + nb)
	if na > 0 {
		if aPtr != nil {
			memmove(dst, aPtr, na)
		} else {
			memclrNoHeapPointers(dst, na)
		}
	}
	if nb > 0 {
		if bPtr != nil {
			memmove(unsafe.Add(dst, na), bPtr, nb)
		} else {
			memclrNoHeapPointers(unsafe.Add(dst, na), nb)
		}
	}
	return dst
}

func stringtoslicebyte(sPtr unsafe.Pointer, sLen int) unsafe.Pointer {
	n := uintptr(0)
	if sLen > 0 {
		n = uintptr(sLen)
	}
	if n == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	dst := gcAllocNoScanUninit(n)
	if sPtr != nil {
		memmove(dst, sPtr, n)
	} else {
		memclrNoHeapPointers(dst, n)
	}
	return dst
}

func slicebytetostring(bPtr unsafe.Pointer, bLen int) unsafe.Pointer {
	n := uintptr(0)
	if bLen > 0 {
		n = uintptr(bLen)
	}
	if n == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	dst := gcAllocNoScanUninit(n)
	if bPtr != nil {
		memmove(dst, bPtr, n)
	} else {
		memclrNoHeapPointers(dst, n)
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
		rtRuntimeErrorPanic("stringtoslicerune: len out of range")
	}
	dst := gcAllocNoScanUninit(uintptr(n) * 4)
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
		rtRuntimeErrorPanic("slicerunetostring: len out of range")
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
	dst := gcAllocNoScanUninit(total + 1)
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
