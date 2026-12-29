//go:build llgo && !freestanding && !wasm

package runtime

import "unsafe"

// Dynamic wide-stack spill and large-sret classification helpers for
// runtime.reflectcall across all native targets (arm64, amd64, windows/amd64,
// and 32-bit generic targets like 386/arm).

const (
	rtReflectIs64Bit  = int(^uintptr(0) >> 63) // 1 on 64-bit, 0 on 32-bit
	rtReflectPtrScale = 2 - rtReflectIs64Bit   // 1 on 64-bit, 2 on 32-bit

	rtReflectInlineWords     = 16
	rtReflectInlineSRetWords = 32 // 256 B on 64-bit, 128 B on 32-bit

	rtReflectWideTier64   = 64
	rtReflectWideTier256  = 256
	rtReflectWideTier1088 = 1088                     // 8.5 KiB on 64-bit, 4.25 KiB on 32-bit
	rtReflectWideMaxWords = 2112 * rtReflectPtrScale // 16.5 KiB on both 64-bit and 32-bit

	rtReflectWin64WideWords = 128 // 128 stack words (132 Win64 slots; >64B aggregates take 1 ptr slot)

	rtReflectSRetTierMidWords = 544 * rtReflectPtrScale  // 4352 B ([4096]byte + trailing returns)
	rtReflectSRetMaxWords     = 2112 * rtReflectPtrScale // 16896 B ([16384]byte + trailing returns)

	rtReflectSRetKindInline uint8 = 0 // <= rtReflectInlineSRetWords words
	rtReflectSRetKindMid    uint8 = 1 // <= rtReflectSRetTierMidWords words
	rtReflectSRetKindMax    uint8 = 2 // <= rtReflectSRetMaxWords words
	rtReflectSRetKindOver   uint8 = 3 // > rtReflectSRetMaxWords words (fail closed)
)

// rtReflectSRetTupleSize returns the exact byte size of the sret return tuple
// buffer required by info (using info.ftyp when available, falling back to
// max(stackRetBytes, info.retTotalBytes)).
func rtReflectSRetTupleSize(info rtReflectSigInfo, stackRetBytes uint32) uintptr {
	if info.ftyp != nil {
		numIn := int(info.ftyp.inCount)
		numOut := int(info.ftyp.outCount & ((1 << 15) - 1))
		if numOut == 0 {
			return 0
		}
		base := rtReflectFuncParamBase(info.ftyp)
		explicitSRet := rtFuncUsesExplicitSRet(info.ftyp)
		var off uintptr
		var maxAlign uintptr = 1
		for i := 0; i < numOut; i++ {
			t := rtReflectFuncParamAt(base, numIn+i)
			if t == nil {
				continue
			}
			var al uintptr
			if explicitSRet {
				al = uintptr(t.align)
			} else {
				al = rtLLVMAlign(t)
			}
			if al < 1 {
				al = 1
			}
			if al > maxAlign {
				maxAlign = al
			}
			off = rtReflectAlignUp(off, al) + t.size
		}
		return rtReflectAlignUp(off, maxAlign)
	}
	sz := uintptr(stackRetBytes)
	if info.retKnown && info.retTotalBytes > sz {
		sz = info.retTotalBytes
	}
	return sz
}

func rtReflectClassifySRet(info rtReflectSigInfo, stackArgsSize, stackRetOffset uint32) uint8 {
	var stackRetBytes uint32
	if stackArgsSize > stackRetOffset {
		stackRetBytes = stackArgsSize - stackRetOffset
	}
	sz := rtReflectSRetTupleSize(info, stackRetBytes)
	ws := unsafe.Sizeof(uintptr(0))
	if sz <= uintptr(rtReflectInlineSRetWords)*ws {
		return rtReflectSRetKindInline
	}
	if sz <= uintptr(rtReflectSRetTierMidWords)*ws {
		return rtReflectSRetKindMid
	}
	if sz <= uintptr(rtReflectSRetMaxWords)*ws {
		return rtReflectSRetKindMax
	}
	return rtReflectSRetKindOver
}

func (p *rtReflectPackedArgs) winScratchAlloc(sz uintptr) unsafe.Pointer {
	if sz == 0 {
		return nil
	}
	if p.nativeC {
		off := rtReflectAlignUp(p.winScratchOff, 8)
		if off+sz <= uintptr(len(p.winScratch)) {
			p.winScratchOff = off + sz
			return unsafe.Pointer(&p.winScratch[off])
		}
	}
	// Allocate an independent, non-moving, GC-scanned backing chunk so pointers
	// handed to Win64 byval parameters remain valid across additional argument
	// allocations, GC cycles, and coroutine suspensions.
	chunk := gcAllocObject(sz, false)
	if chunk == nil {
		return nil
	}
	p.winScratchDyn = append(p.winScratchDyn, chunk)
	return chunk
}

func (p *rtReflectPackedArgs) stkAlloc(align, sz uintptr) unsafe.Pointer {
	if sz == 0 {
		return nil
	}
	off := rtReflectAlignUp(p.stkBytes, align)
	end := off + sz
	inlineCap := unsafe.Sizeof(p.stk)
	if len(p.stkDyn) == 0 && end <= inlineCap {
		p.stkBytes = end
		return unsafe.Add(unsafe.Pointer(&p.stk[0]), off)
	}
	if p.nativeC {
		p.overflow = true
		return nil
	}
	ws := unsafe.Sizeof(uintptr(0))
	if p.win64 {
		maxWinBytes := uintptr(rtReflectWin64WideWords) * ws
		if end > maxWinBytes {
			p.overflow = true
			return nil
		}
		if uintptr(len(p.stkDyn))*ws < end {
			buf := make([]uintptr, rtReflectWin64WideWords)
			if len(p.stkDyn) > 0 {
				copy(buf, p.stkDyn)
			} else if p.stkBytes > 0 {
				memmove(unsafe.Pointer(&buf[0]), unsafe.Pointer(&p.stk[0]), p.stkBytes)
			}
			p.stkDyn = buf
		}
		p.stkBytes = end
		return unsafe.Add(unsafe.Pointer(&p.stkDyn[0]), off)
	}
	tier64Bytes := rtReflectWideTier64 * ws
	tier256Bytes := rtReflectWideTier256 * ws
	tier1088Bytes := rtReflectWideTier1088 * ws
	maxBytes := uintptr(rtReflectWideMaxWords) * ws
	if end > maxBytes {
		p.overflow = true
		return nil
	}
	if uintptr(len(p.stkDyn))*ws < end {
		newWords := rtReflectWideTier64
		if end > tier1088Bytes {
			newWords = rtReflectWideMaxWords
		} else if end > tier256Bytes {
			newWords = rtReflectWideTier1088
		} else if end > tier64Bytes {
			newWords = rtReflectWideTier256
		}
		buf := make([]uintptr, newWords)
		if len(p.stkDyn) > 0 {
			copy(buf, p.stkDyn)
		} else if p.stkBytes > 0 {
			memmove(unsafe.Pointer(&buf[0]), unsafe.Pointer(&p.stk[0]), p.stkBytes)
		}
		p.stkDyn = buf
	}
	p.stkBytes = end
	return unsafe.Add(unsafe.Pointer(&p.stkDyn[0]), off)
}

func (p *rtReflectPackedArgs) pushStackBytes(src unsafe.Pointer, sz uintptr) {
	if src == nil || sz == 0 {
		return
	}
	ws := unsafe.Sizeof(uintptr(0))
	slotSz := rtReflectAlignUp(sz, ws)
	dst := p.stkAlloc(ws, slotSz)
	if dst == nil {
		return
	}
	memmove(dst, src, sz)
}

func (p *rtReflectPackedArgs) pushStackWord(v uintptr) {
	ws := unsafe.Sizeof(uintptr(0))
	dst := p.stkAlloc(ws, ws)
	if dst == nil {
		return
	}
	*(*uintptr)(dst) = v
}
