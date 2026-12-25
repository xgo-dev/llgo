//go:build llgo && !freestanding

package runtime

import "internal/runtime/atomic"

// Stack unwinding and symbol resolution for Callers, Caller, CallersFrames,
// FuncForPC, and Stack.

// Frame is the information returned by Frames for each call frame.
type Frame struct {
	PC       uintptr
	Func     *Func
	Function string
	File     string
	Line     int
	Entry    uintptr
}

// Func represents a Go function in the binary.
type Func struct {
	name  string
	entry uintptr
}

func (f *Func) Name() string {
	if f == nil {
		return ""
	}
	return f.name
}

func (f *Func) Entry() uintptr {
	if f == nil {
		return 0
	}
	return f.entry
}

func (f *Func) FileLine(pc uintptr) (file string, line int) {
	_, _ = f, pc
	return "", 0
}

// Frames may be used to get function/file/line information for a slice of PCs.
type Frames struct {
	pcs []uintptr
	idx int
}

const (
	pcCacheSize   = 512 // power of two
	pcCacheProbes = 4
)

type pcCacheEntry struct {
	pc       uintptr
	entry    uintptr
	fn       *Func
	resolved bool
}

var (
	rtPCCacheLock uint32
	rtPCCache     [pcCacheSize]pcCacheEntry
)

func rtPCLock() {
	for !atomic.Cas(&rtPCCacheLock, 0, 1) {
		osYield()
	}
}

func rtPCUnlock() {
	atomic.StoreRel(&rtPCCacheLock, 0)
}

func rtPCHash(pc uintptr) uintptr {
	h := uint64(pc)
	h ^= h >> 17
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 31
	return uintptr(h) & (pcCacheSize - 1)
}

func rtRecordPCEntry(rawPC, entry uintptr) {
	if rawPC == 0 || entry == 0 {
		return
	}
	queryPC := rawPC
	if queryPC > 1 {
		queryPC--
	}
	h := rtPCHash(queryPC)
	rtPCLock()
	emptyIdx := -1
	for probe := uintptr(0); probe < pcCacheProbes; probe++ {
		idx := (h + probe) & (pcCacheSize - 1)
		e := &rtPCCache[idx]
		if e.pc == queryPC {
			if !e.resolved {
				e.entry = entry
			}
			rtPCUnlock()
			return
		}
		if e.pc == 0 && emptyIdx < 0 {
			emptyIdx = int(idx)
		}
	}
	target := int(h)
	if emptyIdx >= 0 {
		target = emptyIdx
	}
	rtPCCache[target] = pcCacheEntry{pc: queryPC, entry: entry}
	rtPCUnlock()
}

func rtResolveFrame(rawPC uintptr, isReturnPC bool) Frame {
	if rawPC == 0 {
		return Frame{}
	}
	queryPC := rawPC
	if isReturnPC {
		queryPC--
		if queryPC == 0 {
			return Frame{}
		}
	}

	h := rtPCHash(queryPC)
	var cachedEntry uintptr
	rtPCLock()
	for probe := uintptr(0); probe < pcCacheProbes; probe++ {
		e := &rtPCCache[(h+probe)&(pcCacheSize-1)]
		if e.pc == queryPC {
			if e.resolved {
				fn := e.fn
				entry := e.entry
				rtPCUnlock()
				var name string
				if fn != nil {
					name = fn.name
				}
				return Frame{
					PC:       queryPC,
					Func:     fn,
					Function: name,
					Entry:    entry,
				}
			}
			cachedEntry = e.entry
			break
		}
	}
	rtPCUnlock()

	symName, symEntry := osSymbolForPC(queryPC)
	entry := cachedEntry
	if symEntry != 0 {
		if entry == 0 || (symEntry >= entry && symEntry <= queryPC) {
			entry = symEntry
		} else {
			// dladdr matched an unrelated preceding global symbol rather than
			// this function's closer unwind region start; drop the mismatched name.
			symName = ""
		}
	}
	var fn *Func
	if symName != "" || entry != 0 {
		fn = &Func{name: symName, entry: entry}
	}

	rtPCLock()
	emptyIdx := -1
	for probe := uintptr(0); probe < pcCacheProbes; probe++ {
		idx := (h + probe) & (pcCacheSize - 1)
		e := &rtPCCache[idx]
		if e.pc == queryPC {
			if e.resolved {
				fn = e.fn
				entry = e.entry
				if fn != nil {
					symName = fn.name
				} else {
					symName = ""
				}
			} else {
				*e = pcCacheEntry{pc: queryPC, entry: entry, fn: fn, resolved: true}
			}
			rtPCUnlock()
			return Frame{
				PC:       queryPC,
				Func:     fn,
				Function: symName,
				Entry:    entry,
			}
		}
		if e.pc == 0 && emptyIdx < 0 {
			emptyIdx = int(idx)
		}
	}
	target := int(h)
	if emptyIdx >= 0 {
		target = emptyIdx
	}
	rtPCCache[target] = pcCacheEntry{pc: queryPC, entry: entry, fn: fn, resolved: true}
	rtPCUnlock()

	return Frame{
		PC:       queryPC,
		Func:     fn,
		Function: symName,
		Entry:    entry,
	}
}

func CallersFrames(callers []uintptr) *Frames {
	return &Frames{pcs: callers}
}

func (ci *Frames) Next() (frame Frame, more bool) {
	if ci == nil || ci.idx >= len(ci.pcs) {
		return Frame{}, false
	}
	pc := ci.pcs[ci.idx]
	ci.idx++
	return rtResolveFrame(pc, true), ci.idx < len(ci.pcs)
}

//go:noinline
func Callers(skip int, pc []uintptr) int {
	if len(pc) == 0 || !ehBacktraceSupported() {
		return 0
	}
	if skip < 0 {
		skip = 0
	}
	var entriesBuf [64]uintptr
	// Skip 1 frame for ehBacktrace itself so skip=0 begins at runtime.Callers.
	n := ehBacktrace(skip+1, &pc[0], &entriesBuf[0], len(pc), len(entriesBuf))
	recN := n
	if recN > len(entriesBuf) {
		recN = len(entriesBuf)
	}
	for i := 0; i < recN; i++ {
		rtRecordPCEntry(pc[i], entriesBuf[i])
	}
	return n
}

//go:noinline
func Caller(skip int) (pc uintptr, file string, line int, ok bool) {
	if skip < 0 {
		skip = 0
	}
	var pcs [1]uintptr
	// Skip runtime.Callers (0) and runtime.Caller (1), plus caller's skip.
	if Callers(skip+2, pcs[:]) == 0 || pcs[0] == 0 {
		return 0, "", 0, false
	}
	callPC := pcs[0]
	if callPC > 1 {
		callPC--
	}
	// DWARF file/line decoding is not yet wired; return the real call-site PC
	// directly without allocating a *Func or invoking dladdr on this hot path.
	return callPC, "", 0, true
}

func FuncForPC(pc uintptr) *Func {
	if pc == 0 {
		return nil
	}
	f := rtResolveFrame(pc, false)
	return f.Func
}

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

// Stack formats a stack trace of the calling goroutine into buf and returns
// the number of bytes written (strictly bounded by len(buf)).
//
// Current limitations: all=true currently captures only the calling goroutine
// (multi-goroutine suspension/traceback is not yet implemented), and source
// file/line entries are emitted as "???:0" until DWARF line tables are wired.
//
//go:noinline
func Stack(buf []byte, all bool) int {
	_ = all
	if len(buf) == 0 {
		return 0
	}
	var pcs [64]uintptr
	n := Callers(2, pcs[:])
	out := buf[:0:len(buf)]
	goid := uint64(1)
	if gp := rtCurrentG(); gp != nil && gp.goid != 0 {
		goid = gp.goid
	}
	out = rtAppendStr(out, "goroutine ")
	out = rtAppendUint(out, goid)
	out = rtAppendStr(out, " [running]:\n")
	if n == 0 || len(out) >= len(buf) {
		return len(out)
	}
	frames := CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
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
		out = rtAppendStr(out, ":0 +")
		if fr.Entry != 0 && fr.PC >= fr.Entry {
			out = rtAppendHex(out, fr.PC-fr.Entry)
		} else {
			out = rtAppendHex(out, fr.PC)
		}
		out = rtAppendStr(out, "\n")
		if !more || len(out) >= len(buf) {
			break
		}
	}
	return len(out)
}
