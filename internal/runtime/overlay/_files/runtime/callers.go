//go:build llgo && !freestanding

package runtime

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
	if f == nil {
		return "", 0
	}
	return rtPCLNFileLineForPC(pc)
}

// Frames may be used to get function/file/line information for a slice of PCs.
type Frames struct {
	pcs       []uintptr
	idx       int
	pending   [rtMaxInlineDepth]Frame
	pendIdx   int
	pendCount int
}

const (
	pcCacheSize   = 512 // power of two
	pcCacheProbes = 4
)

type pcCacheEntry struct {
	pc       uintptr
	entry    uintptr
	fn       *Func
	file     string
	line     int
	resolved bool
}

var (
	rtPCCacheLock rtMutex
	rtPCCache     [pcCacheSize]pcCacheEntry
)

//go:nosplit
func rtPCLock() { rtPCCacheLock.lock() }

//go:nosplit
func rtPCUnlock() { rtPCCacheLock.unlock() }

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

	if vf := rtLookupVirtFrame(queryPC); vf != nil {
		var name string
		if vf.fn != nil {
			name = vf.fn.name
		}
		return Frame{
			PC:       queryPC,
			Func:     vf.fn,
			Function: name,
			File:     vf.file,
			Line:     vf.line,
			Entry:    vf.entry,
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
				file := e.file
				line := e.line
				rtPCUnlock()
				var name string
				if fn != nil {
					name = fn.name
				}
				return Frame{
					PC:       queryPC,
					Func:     fn,
					Function: name,
					File:     file,
					Line:     line,
					Entry:    entry,
				}
			}
			cachedEntry = e.entry
			break
		}
	}
	rtPCUnlock()

	var symName string
	var entry uintptr
	var file string
	var line int

	if pe := rtPCLNFindEntry(queryPC); pe != nil {
		var logical [rtMaxInlineDepth]rtLogicalFrame
		if n := rtPCLNExpandAt(pe, queryPC, &logical); n > 0 {
			symName = logical[0].name
			file = logical[0].file
			line = logical[0].line
			entry = pe.fnAddr
		} else {
			symName = rtPCLNEntryName(pe)
			entry = pe.fnAddr
		}
	} else {
		var symEntry uintptr
		symName, symEntry = osSymbolForPC(queryPC)
		entry = cachedEntry
		if symEntry != 0 {
			if entry == 0 || (symEntry >= entry && symEntry <= queryPC) {
				entry = symEntry
			} else {
				// dladdr matched an unrelated preceding global symbol rather than
				// this function's closer unwind region start; drop the mismatched name.
				symName = ""
			}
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
				file = e.file
				line = e.line
				if fn != nil {
					symName = fn.name
				} else {
					symName = ""
				}
			} else {
				*e = pcCacheEntry{
					pc:       queryPC,
					entry:    entry,
					fn:       fn,
					file:     file,
					line:     line,
					resolved: true,
				}
			}
			rtPCUnlock()
			return Frame{
				PC:       queryPC,
				Func:     fn,
				Function: symName,
				File:     file,
				Line:     line,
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
	rtPCCache[target] = pcCacheEntry{
		pc:       queryPC,
		entry:    entry,
		fn:       fn,
		file:     file,
		line:     line,
		resolved: true,
	}
	rtPCUnlock()

	return Frame{
		PC:       queryPC,
		Func:     fn,
		Function: symName,
		File:     file,
		Line:     line,
		Entry:    entry,
	}
}

func CallersFrames(callers []uintptr) *Frames {
	return &Frames{pcs: callers}
}

func (ci *Frames) Next() (frame Frame, more bool) {
	if ci == nil {
		return Frame{}, false
	}
	if ci.pendIdx < ci.pendCount {
		fr := ci.pending[ci.pendIdx]
		ci.pendIdx++
		return fr, ci.pendIdx < ci.pendCount || ci.idx < len(ci.pcs)
	}
	if ci.idx >= len(ci.pcs) {
		return Frame{}, false
	}
	rawPC := ci.pcs[ci.idx]
	ci.idx++

	queryPC := rawPC
	if queryPC > 1 {
		queryPC--
	}
	if vf := rtLookupVirtFrame(queryPC); vf != nil {
		var name string
		if vf.fn != nil {
			name = vf.fn.name
		}
		return Frame{
			PC:       queryPC,
			Func:     vf.fn,
			Function: name,
			File:     vf.file,
			Line:     vf.line,
			Entry:    vf.entry,
		}, ci.idx < len(ci.pcs)
	}
	if pe := rtPCLNFindEntry(queryPC); pe != nil {
		var logical [rtMaxInlineDepth]rtLogicalFrame
		n := rtPCLNExpandAt(pe, queryPC, &logical)
		if n > 1 {
			ci.pendIdx = 1
			ci.pendCount = n
			for i := 0; i < n; i++ {
				lf := logical[i]
				ci.pending[i] = Frame{
					PC:       queryPC,
					Func:     &Func{name: lf.name, entry: lf.entry},
					Function: lf.name,
					File:     lf.file,
					Line:     lf.line,
					Entry:    lf.entry,
				}
			}
			return ci.pending[0], true
		}
	}
	return rtResolveFrame(rawPC, true), ci.idx < len(ci.pcs)
}

func rtAppendCallerPC(pc []uintptr, remSkip, written *int, retPC, entry uintptr) bool {
	if *remSkip > 0 {
		*remSkip--
		return true
	}
	if *written >= len(pc) {
		return false
	}
	pc[*written] = retPC
	if entry != 0 {
		rtRecordPCEntry(retPC, entry)
	}
	*written++
	return *written < len(pc)
}

//go:noinline
func Callers(skip int, pc []uintptr) int {
	if len(pc) == 0 || !ehBacktraceSupported() {
		return 0
	}
	if skip < 0 {
		skip = 0
	}
	var rawPCs [rtPanicMaxFrames]uintptr
	var rawEntries [rtPanicMaxFrames]uintptr
	// Skip 1 frame for ehBacktrace itself so rawPCs[0] begins at runtime.Callers.
	rawN := ehBacktrace(1, &rawPCs[0], &rawEntries[0], rtPanicMaxFrames, rtPanicMaxFrames)
	if rawN == 0 {
		return 0
	}

	var physPCs [rtPanicMaxFrames * 2]uintptr
	var physEntries [rtPanicMaxFrames * 2]uintptr
	physN := rtSplicePanicStack(rawPCs[:rawN], rawEntries[:rawN], &physPCs, &physEntries)

	remSkip := skip
	written := 0

	var logical [rtMaxInlineDepth]rtLogicalFrame
	for i := 0; i < physN && written < len(pc); i++ {
		retPC := physPCs[i]
		entry := physEntries[i]
		if retPC == 0 {
			continue
		}
		queryPC := retPC
		if queryPC > 1 {
			queryPC--
		}
		pe := rtPCLNFindEntry(queryPC)
		if pe != nil {
			nLog := rtPCLNExpandAt(pe, queryPC, &logical)
			if nLog > 1 {
				for k := 0; k < nLog; k++ {
					if rtIsSkipLogicalFunc(logical[k].name) {
						continue
					}
					vPC := rtInternVirtFrame(queryPC, uint32(k), logical[k])
					if !rtAppendCallerPC(pc, &remSkip, &written, vPC+1, 0) {
						return written
					}
				}
			} else if pe.flags&pclnFlagSkip == 0 {
				if !rtAppendCallerPC(pc, &remSkip, &written, retPC, pe.fnAddr) {
					return written
				}
			}
			if pe.flags&pclnFlagMainEntry != 0 {
				_ = rtAppendCallerPC(pc, &remSkip, &written, rtGoexitVirtPC()+1, 0)
				break
			}
			continue
		}
		if !rtAppendCallerPC(pc, &remSkip, &written, retPC, entry) {
			return written
		}
	}
	return written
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
	file, line = rtPCLNFileLineForPC(callPC)
	return callPC, file, line, true
}

func FuncForPC(pc uintptr) *Func {
	if pc == 0 {
		return nil
	}
	if vf := rtLookupVirtFrame(pc); vf != nil {
		return vf.fn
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
// (multi-goroutine suspension/traceback is not yet implemented).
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
			out = rtAppendHex(out, dispPC-fr.Entry)
		} else {
			out = rtAppendHex(out, dispPC)
		}
		out = rtAppendStr(out, "\n")
		if !more || len(out) >= len(buf) {
			break
		}
	}
	return len(out)
}
