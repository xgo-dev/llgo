//go:build llgo && !freestanding && !wasm

package runtime

import "unsafe"

// Dynamic wide-stack spill helpers for runtime.reflectcall when stack
// arguments exceed the zero-allocation 16-word inline buffer (for example,
// large byval structs like database/sql.DB or [4096]byte arrays).

const rtReflectWideMaxWords = 1024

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
	maxBytes := uintptr(rtReflectWideMaxWords) * unsafe.Sizeof(uintptr(0))
	if end > maxBytes {
		p.overflow = true
		return nil
	}
	if uintptr(len(p.stkDyn)) < end {
		newCap := uintptr(len(p.stkDyn)) * 2
		if newCap < 512 {
			newCap = 512
		}
		for newCap < end {
			newCap *= 2
		}
		if newCap > maxBytes {
			newCap = maxBytes
		}
		buf := make([]byte, newCap)
		if len(p.stkDyn) > 0 {
			copy(buf, p.stkDyn[:p.stkBytes])
		} else if p.stkBytes > 0 {
			memmove(unsafe.Pointer(&buf[0]), unsafe.Pointer(&p.stk[0]), p.stkBytes)
		}
		p.stkDyn = buf
	}
	p.stkBytes = end
	return unsafe.Pointer(&p.stkDyn[off])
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
