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
	pcs     []uintptr
	idx     int
	pending []Frame // lazily allocated only when a physical PC expands to >1 inline frames
	pendIdx int
}

const (
	pcCacheSize         = 512 // power of two
	pcCacheProbes       = 4
	rtSmallUnwindFrames = 32
	rtMaxUnwindFrames   = 16384
)

type pcCacheEntry struct {
	pc       uintptr
	entry    uintptr
	fn       *Func
	file     string
	line     int
	fileLine bool
	resolved bool
	inlined  bool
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

func rtLookupPCFileLine(queryPC uintptr) (file string, line int, ok bool) {
	if queryPC == 0 {
		return "", 0, false
	}
	h := rtPCHash(queryPC)
	rtPCLock()
	for probe := uintptr(0); probe < pcCacheProbes; probe++ {
		e := &rtPCCache[(h+probe)&(pcCacheSize-1)]
		if e.pc == queryPC {
			if e.fileLine || e.resolved {
				file = e.file
				line = e.line
				rtPCUnlock()
				return file, line, true
			}
			break
		}
	}
	rtPCUnlock()
	return "", 0, false
}

func rtStorePCFileLine(queryPC, entry uintptr, file string, line int) {
	if queryPC == 0 {
		return
	}
	h := rtPCHash(queryPC)
	rtPCLock()
	emptyIdx := -1
	for probe := uintptr(0); probe < pcCacheProbes; probe++ {
		idx := (h + probe) & (pcCacheSize - 1)
		e := &rtPCCache[idx]
		if e.pc == queryPC {
			if !e.resolved {
				if entry != 0 && e.entry == 0 {
					e.entry = entry
				}
				if !e.fileLine {
					e.file = file
					e.line = line
					e.fileLine = true
				}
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
	rtPCCache[target] = pcCacheEntry{
		pc:       queryPC,
		entry:    entry,
		file:     file,
		line:     line,
		fileLine: true,
	}
	rtPCUnlock()
}

func rtLookupResolvedPC(queryPC uintptr, allowInlined bool) (Frame, uintptr, bool) {
	h := rtPCHash(queryPC)
	var cachedEntry uintptr
	rtPCLock()
	for probe := uintptr(0); probe < pcCacheProbes; probe++ {
		e := &rtPCCache[(h+probe)&(pcCacheSize-1)]
		if e.pc == queryPC {
			if e.resolved && (allowInlined || !e.inlined) {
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
				}, entry, true
			}
			cachedEntry = e.entry
			break
		}
	}
	rtPCUnlock()
	return Frame{}, cachedEntry, false
}

func rtStoreResolvedPC(queryPC, entry uintptr, symName, file string, line int, inlined bool) Frame {
	var fn *Func
	if symName != "" || entry != 0 {
		fn = &Func{name: symName, entry: entry}
	}
	h := rtPCHash(queryPC)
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
					fileLine: true,
					resolved: true,
					inlined:  inlined,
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
		fileLine: true,
		resolved: true,
		inlined:  inlined,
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

	if fr, cachedEntry, hit := rtLookupResolvedPC(queryPC, true); hit {
		return fr
	} else {
		var symName string
		var entry uintptr
		var file string
		var line int
		var inlined bool

		if pe := rtPCLNFindEntry(queryPC); pe != nil {
			var logical [rtMaxInlineDepth]rtLogicalFrame
			if n := rtPCLNExpandAt(pe, queryPC, &logical); n > 0 {
				symName = logical[0].name
				file = logical[0].file
				line = logical[0].line
				entry = pe.fnAddr
				inlined = n > 1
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

		return rtStoreResolvedPC(queryPC, entry, symName, file, line, inlined)
	}
}

func CallersFrames(callers []uintptr) *Frames {
	return &Frames{pcs: callers}
}

func (ci *Frames) Next() (frame Frame, more bool) {
	if ci == nil {
		return Frame{}, false
	}
	if ci.pendIdx < len(ci.pending) {
		fr := ci.pending[ci.pendIdx]
		ci.pendIdx++
		return fr, ci.pendIdx < len(ci.pending) || ci.idx < len(ci.pcs)
	}
	if ci.idx >= len(ci.pcs) {
		return Frame{}, false
	}
	rawPC := ci.pcs[ci.idx]
	ci.idx++
	if rawPC == 0 {
		return Frame{}, ci.idx < len(ci.pcs)
	}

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
	if fr, _, hit := rtLookupResolvedPC(queryPC, false); hit {
		return fr, ci.idx < len(ci.pcs)
	}
	if pe := rtPCLNFindEntry(queryPC); pe != nil {
		var logical [rtMaxInlineDepth]rtLogicalFrame
		n := rtPCLNExpandAt(pe, queryPC, &logical)
		if n > 1 {
			if cap(ci.pending) < n-1 {
				ci.pending = make([]Frame, n-1)
			} else {
				ci.pending = ci.pending[:n-1]
			}
			for i := 1; i < n; i++ {
				lf := logical[i]
				ci.pending[i-1] = Frame{
					PC:       queryPC,
					Func:     &Func{name: lf.name, entry: lf.entry},
					Function: lf.name,
					File:     lf.file,
					Line:     lf.line,
					Entry:    lf.entry,
				}
			}
			ci.pendIdx = 0
			lf0 := logical[0]
			return Frame{
				PC:       queryPC,
				Func:     &Func{name: lf0.name, entry: lf0.entry},
				Function: lf0.name,
				File:     lf0.file,
				Line:     lf0.line,
				Entry:    lf0.entry,
			}, true
		}
		var symName, file string
		var line int
		if n == 1 {
			symName = logical[0].name
			file = logical[0].file
			line = logical[0].line
		} else {
			symName = rtPCLNEntryName(pe)
		}
		return rtStoreResolvedPC(queryPC, pe.fnAddr, symName, file, line, false), ci.idx < len(ci.pcs)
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
	activePanic := ehActivePanicPtr() != nil
	want := rtMaxUnwindFrames
	if skip < rtMaxUnwindFrames && len(pc) < rtMaxUnwindFrames {
		if sum := skip + len(pc) + 8; sum < want {
			want = sum
		}
	}
	if activePanic && want < rtPanicMaxFrames {
		want = rtPanicMaxFrames
	}

	limit := want
	if limit > rtSmallUnwindFrames {
		limit = rtSmallUnwindFrames
	}
	var smallPCs [rtSmallUnwindFrames]uintptr
	var smallEntries [rtSmallUnwindFrames]uintptr
	// Skip 1 frame for ehBacktrace itself so rawPCs[0] begins at runtime.Callers.
	rawN := ehBacktrace(1, &smallPCs[0], &smallEntries[0], limit, limit)
	if rawN == 0 {
		return 0
	}
	physPCs := smallPCs[:rawN]
	physEntries := smallEntries[:rawN]
	if rawN == limit && want > limit {
		bigPCs := make([]uintptr, want)
		bigEntries := make([]uintptr, want)
		rawN = ehBacktrace(1, &bigPCs[0], &bigEntries[0], want, want)
		if rawN == 0 {
			return 0
		}
		physPCs = bigPCs[:rawN]
		physEntries = bigEntries[:rawN]
	}
	if activePanic {
		physPCs, physEntries = rtSplicePanicStack(physPCs, physEntries)
	}

	remSkip := skip
	written := 0

	var logical [rtMaxInlineDepth]rtLogicalFrame
	for i := 0; i < len(physPCs) && written < len(pc); i++ {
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
				if remSkip == 0 && nLog == 1 {
					rtStorePCFileLine(queryPC, pe.fnAddr, logical[0].file, logical[0].line)
					if !rtAppendCallerPC(pc, &remSkip, &written, retPC, 0) {
						return written
					}
				} else if !rtAppendCallerPC(pc, &remSkip, &written, retPC, pe.fnAddr) {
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
