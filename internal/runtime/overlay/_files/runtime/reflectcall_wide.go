//go:build llgo && !freestanding && !wasm

package runtime

import "unsafe"

// Dynamic wide-stack spill helpers for runtime.reflectcall when stack
// arguments exceed the zero-allocation 16-word inline buffer (for example,
// large byval structs like database/sql.DB or [4096]byte arrays).

const (
	rtReflectWideTier64   = 64
	rtReflectWideTier256  = 256
	rtReflectWideMaxWords = 1024
)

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
	if p.win64 || p.nativeC {
		p.overflow = true
		return nil
	}
	ws := unsafe.Sizeof(uintptr(0))
	tier64Bytes := rtReflectWideTier64 * ws
	tier256Bytes := rtReflectWideTier256 * ws
	maxBytes := uintptr(rtReflectWideMaxWords) * ws
	if end > maxBytes {
		p.overflow = true
		return nil
	}
	if uintptr(len(p.stkDyn))*ws < end {
		newWords := rtReflectWideTier64
		if end > tier256Bytes {
			newWords = rtReflectWideMaxWords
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
