//go:build llgo && windows && amd64

package runtime

import "unsafe"

// Win64 Itanium LSDA call-site parser and RtlVirtualUnwind stack backtracer.

//go:nosplit
func ehReadU8(p uintptr) (byte, uintptr) {
	return *(*byte)(unsafe.Pointer(p)), p + 1
}

//go:nosplit
func ehReadULEB128(p uintptr) (uintptr, uintptr) {
	var res uintptr
	var shift uint
	for {
		b := *(*byte)(unsafe.Pointer(p))
		p++
		res |= uintptr(b&0x7f) << shift
		if b&0x80 == 0 {
			return res, p
		}
		shift += 7
	}
}

//go:nosplit
func ehReadSLEB128(p uintptr) (int64, uintptr) {
	var res int64
	var shift uint
	var b byte
	for {
		b = *(*byte)(unsafe.Pointer(p))
		p++
		res |= int64(b&0x7f) << shift
		if b&0x80 == 0 {
			break
		}
		shift += 7
	}
	if shift < 64 && b&0x40 != 0 {
		res |= -(int64(1) << shift)
	}
	return res, p
}

//go:nosplit
func ehReadEncoded(p uintptr, enc byte) (uintptr, uintptr) {
	if enc == dwEHPEOmit {
		return 0, p
	}
	baseAddr := p
	var val uintptr
	switch enc & 0x0f {
	case dwEHPEAbsPtr:
		val, p = *(*uintptr)(unsafe.Pointer(p)), p+unsafe.Sizeof(uintptr(0))
	case dwEHPEULEB128:
		val, p = ehReadULEB128(p)
	case dwEHPEUData2:
		val, p = uintptr(*(*uint16)(unsafe.Pointer(p))), p+2
	case dwEHPEUData4:
		val, p = uintptr(*(*uint32)(unsafe.Pointer(p))), p+4
	case dwEHPEUData8:
		val, p = uintptr(*(*uint64)(unsafe.Pointer(p))), p+8
	case dwEHPESLEB128:
		var sv int64
		sv, p = ehReadSLEB128(p)
		val = uintptr(sv)
	case dwEHPESData2:
		val, p = uintptr(int64(*(*int16)(unsafe.Pointer(p)))), p+2
	case dwEHPESData4:
		val, p = uintptr(int64(*(*int32)(unsafe.Pointer(p)))), p+4
	case dwEHPESData8:
		val, p = uintptr(*(*int64)(unsafe.Pointer(p))), p+8
	default:
		return 0, p
	}
	if val != 0 {
		if enc&0x70 == dwEHPEPCRel {
			val += baseAddr
		}
		if enc&dwEHPEIndirect != 0 {
			val = *(*uintptr)(unsafe.Pointer(val))
		}
	}
	return val, p
}

//go:nosplit
func ehWinLookupLP(lsda unsafe.Pointer, start, ip uintptr, isFault bool) uintptr {
	if lsda == nil {
		return 0
	}
	p := uintptr(lsda)
	lpStartEnc, p := ehReadU8(p)
	lpStart := start
	if lpStartEnc != dwEHPEOmit {
		lpStart, p = ehReadEncoded(p, lpStartEnc)
	}
	ttypeEnc, p := ehReadU8(p)
	if ttypeEnc != dwEHPEOmit {
		_, p = ehReadULEB128(p)
	}
	csEnc, p := ehReadU8(p)
	csLen, p := ehReadULEB128(p)
	csEnd := p + csLen

	var faultFallbackLP, faultFallbackAction uintptr
	matched := false
	for p < csEnd {
		var csStart, csSize, csLP, action uintptr
		csStart, p = ehReadEncoded(p, csEnc)
		csSize, p = ehReadEncoded(p, csEnc)
		csLP, p = ehReadEncoded(p, csEnc)
		action, p = ehReadULEB128(p)
		if csLP != 0 && (faultFallbackLP == 0 || (faultFallbackAction == 0 && action != 0)) {
			faultFallbackLP, faultFallbackAction = lpStart+csLP, action
		}
		if !matched && ip >= start+csStart && ip < start+csStart+csSize {
			matched = true
			if csLP != 0 {
				return lpStart + csLP
			}
		}
	}
	if isFault && faultFallbackLP != 0 {
		return faultFallbackLP
	}
	return 0
}

//go:nosplit
func ehBacktraceSupported() bool { return true }

// ehBacktrace captures up to maxFrames return addresses and function entry
// addresses using Win64 RtlCaptureContext + RtlVirtualUnwind.
//
//go:noinline
//go:nosplit
func ehBacktrace(skip int, pcs, entries *uintptr, maxFrames, maxEntries int) int {
	return ehBacktraceWithFP(skip+1, pcs, entries, nil, maxFrames, maxEntries)
}

//go:noinline
//go:nosplit
func ehBacktraceUnwindWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	return ehBacktraceWithFP(skip+1, pcs, entries, fps, maxFrames, maxEntries)
}

// ehBacktraceWithFP captures up to maxFrames return addresses, function entry
// addresses, and (when fps != nil) canonical Win64 EstablisherFrames.
//
//go:noinline
//go:nosplit
func ehBacktraceWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	if maxFrames <= 0 || pcs == nil {
		return 0
	}
	if skip < 0 {
		skip = 0
	}
	ctx, slot, page := winAcquireContext()
	if ctx == nil {
		return 0
	}
	winRtlCaptureContext(ctx)

	seen := 0
	count := 0
	ptrSz := unsafe.Sizeof(uintptr(0))
	maxSteps := skip + maxFrames + 16
	if maxSteps < 4096 {
		maxSteps = 4096
	}
	if maxSteps > 16448 {
		maxSteps = 16448
	}
	for step := 0; step < maxSteps; step++ {
		pc := uintptr(ctx.rip)
		if pc == 0 {
			break
		}
		prevRSP := ctx.rsp
		var imageBase uintptr
		fn := winRtlLookupFunctionEntry(pc, &imageBase, nil)
		var entry uintptr
		var establisher uintptr
		if fn == nil {
			if ctx.rsp == 0 {
				break
			}
			establisher = uintptr(ctx.rsp)
			ctx.rip = *(*uint64)(unsafe.Pointer(uintptr(ctx.rsp)))
			ctx.rsp += 8
		} else {
			entry = imageBase + uintptr(fn.beginAddress)
			var handlerData unsafe.Pointer
			winRtlVirtualUnwind(winUnwFlagNHandler, imageBase, pc, fn, ctx, &handlerData, &establisher, nil)
		}
		if count >= maxFrames {
			if fps != nil && establisher != 0 && count > 0 {
				prevOff := uintptr(count-1) * ptrSz
				if *(*uintptr)(unsafe.Add(unsafe.Pointer(fps), prevOff)) == establisher {
					*(*uintptr)(unsafe.Add(unsafe.Pointer(fps), prevOff)) = 0
				}
			}
			break
		}
		if seen < skip {
			seen++
		} else {
			off := uintptr(count) * ptrSz
			*(*uintptr)(unsafe.Add(unsafe.Pointer(pcs), off)) = pc
			if entries != nil && count < maxEntries {
				*(*uintptr)(unsafe.Add(unsafe.Pointer(entries), off)) = entry
			}
			if fps != nil {
				*(*uintptr)(unsafe.Add(unsafe.Pointer(fps), off)) = establisher
				if count > 0 && establisher != 0 {
					prevOff := uintptr(count-1) * ptrSz
					if *(*uintptr)(unsafe.Add(unsafe.Pointer(fps), prevOff)) == establisher {
						*(*uintptr)(unsafe.Add(unsafe.Pointer(fps), prevOff)) = 0
					}
				}
			}
			count++
			if count >= maxFrames && fps == nil {
				break
			}
		}
		if fn != nil && (ctx.rsp < prevRSP || (ctx.rsp == prevRSP && uintptr(ctx.rip) == pc)) {
			break
		}
	}
	winReleaseContext(slot, page)
	return count
}
