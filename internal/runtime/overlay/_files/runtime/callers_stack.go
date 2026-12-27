//go:build llgo && !freestanding

package runtime

// Stack trace formatting with Go's 50-head / 50-tail frame elision for
// runtime.Stack.

func rtAppendStr(dst []byte, s string) []byte {
	rem := cap(dst) - len(dst)
	if rem <= 0 {
		return dst
	}
	if len(s) > rem {
		s = s[:rem]
	}
	return append(dst, s...)
}

func rtAppendBytes(dst, src []byte) []byte {
	rem := cap(dst) - len(dst)
	if rem <= 0 {
		return dst
	}
	if len(src) > rem {
		src = src[:rem]
	}
	return append(dst, src...)
}

func rtAppendUint(dst []byte, v uint64) []byte {
	var buf [20]byte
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
	return rtAppendBytes(dst, buf[i:])
}

func rtAppendHex(dst []byte, v uintptr) []byte {
	const hex = "0123456789abcdef"
	var tmp [18]byte
	tmp[0] = '0'
	tmp[1] = 'x'
	if v == 0 {
		tmp[2] = '0'
		return rtAppendBytes(dst, tmp[:3])
	}
	var digits [16]byte
	i := len(digits)
	for v > 0 {
		i--
		digits[i] = hex[v&0xf]
		v >>= 4
	}
	n := copy(tmp[2:], digits[i:])
	return rtAppendBytes(dst, tmp[:2+n])
}

func rtAppendStackFrame(out []byte, fr Frame) []byte {
	name := fr.Function
	if name == "" {
		name = "unknown"
	}
	out = rtAppendStr(out, name)
	out = rtAppendStr(out, "()\n\t")
	if fr.File != "" {
		out = rtAppendStr(out, fr.File)
	} else {
		out = rtAppendStr(out, "???")
	}
	out = rtAppendStr(out, ":")
	if fr.Line > 0 {
		out = rtAppendUint(out, uint64(fr.Line))
	} else {
		out = rtAppendStr(out, "0")
	}
	out = rtAppendStr(out, " +")
	dispPC := fr.PC
	if vf := rtLookupVirtFrame(fr.PC); vf != nil {
		dispPC = vf.physPC
	}
	if fr.Entry != 0 && dispPC >= fr.Entry {
		out = rtAppendHex(out, dispPC+1-fr.Entry)
	} else {
		out = rtAppendHex(out, dispPC)
	}
	return rtAppendStr(out, "\n")
}

//go:noinline
func rtFormatStack(out []byte, maxLen int) int {
	const (
		stackSmallCap = 128
		stackEdge     = 50
	)
	var smallPCs [stackSmallCap]uintptr
	pcs := smallPCs[:]
	// Skip runtime.Callers (0), rtFormatStack (1), and runtime.Stack (2).
	n := Callers(3, pcs)
	if n == len(pcs) {
		capN := 512
		for {
			big := make([]uintptr, capN)
			n = Callers(3, big)
			pcs = big
			if n < capN || capN >= rtMaxUnwindFrames {
				break
			}
			capN *= 4
			if capN > rtMaxUnwindFrames {
				capN = rtMaxUnwindFrames
			}
		}
	}
	goid := uint64(1)
	if gp := rtCurrentG(); gp != nil && gp.goid != 0 {
		goid = gp.goid
	}
	out = rtAppendStr(out, "goroutine ")
	out = rtAppendUint(out, goid)
	out = rtAppendStr(out, " [running]:\n")
	if n == 0 || len(out) >= maxLen {
		return len(out)
	}
	frames := CallersFrames(pcs[:n])
	var tail [stackEdge]Frame
	total := 0
	for {
		fr, more := frames.Next()
		if total < stackEdge {
			out = rtAppendStackFrame(out, fr)
			if len(out) >= maxLen {
				return len(out)
			}
		} else {
			tail[total%stackEdge] = fr
		}
		total++
		if !more {
			break
		}
	}
	if total <= stackEdge*2 {
		for i := stackEdge; i < total && len(out) < maxLen; i++ {
			out = rtAppendStackFrame(out, tail[i%stackEdge])
		}
		return len(out)
	}
	out = rtAppendStr(out, "...")
	out = rtAppendUint(out, uint64(total-stackEdge*2))
	out = rtAppendStr(out, " frames elided...\n")
	for i := total - stackEdge; i < total && len(out) < maxLen; i++ {
		out = rtAppendStackFrame(out, tail[i%stackEdge])
	}
	return len(out)
}
