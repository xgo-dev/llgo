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

func rtIsCoroBoundaryEntry(fnAddr uintptr, flags uint32) bool {
	if flags&pclnFlagCoroBoundary != 0 {
		return true
	}
	return fnAddr != 0 && (fnAddr == rtCoroRunInitialPC || fnAddr == rtCoroRunResumePC || fnAddr == rtStepGResumeEntryPC())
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
		return rtCallersFallback(skip, pc)
	}
	if skip < 0 {
		skip = 0
	}
	rtEnsureStepGResumePC()
	activePanic := ehActivePanicPtr() != nil
	if !activePanic {
		if n, ok := rtCallersFastFP(skip, pc); ok {
			return n
		}
	}
	mp := gTLS.m
	var smallPCs, smallEntries, smallFPs [rtSmallUnwindFrames]uintptr
	var logical [rtMaxInlineDepth]rtLogicalFrame

	// Always probe the stack-allocated [rtSmallUnwindFrames] buffer first so
	// shallow stacks never heap-allocate even when skip or len(pc) is large
	// (e.g. Callers(16384, onePC) or Callers(2, make([]uintptr, 32))).
	capN := rtSmallUnwindFrames
	if !activePanic && skip < rtSmallUnwindFrames && len(pc) < rtSmallUnwindFrames {
		if sum := skip + len(pc) + 8; sum < capN {
			capN = sum
		}
	}
	triedSmall := false
	wantFPs := ehWrapMaxFP(mp) != 0

	for {
		var physPCs, physEntries, physFPs []uintptr
		var rawN int
		if !triedSmall {
			triedSmall = true
			var fpPtr *uintptr
			if wantFPs {
				fpPtr = &smallFPs[0]
			}
			// Skip 1 frame for ehBacktraceWithFP itself so rawPCs[0] begins at runtime.Callers.
			rawN = ehBacktraceWithFP(1, &smallPCs[0], &smallEntries[0], fpPtr, capN, capN)
			if rawN == 0 {
				return 0
			}
			physPCs, physEntries = smallPCs[:rawN], smallEntries[:rawN]
			if wantFPs {
				physFPs = smallFPs[:rawN]
			}
			if rawN == capN && capN < rtMaxUnwindFrames {
				want := rtMaxUnwindFrames
				if !activePanic && skip < rtMaxUnwindFrames && len(pc) < rtMaxUnwindFrames {
					if sum := skip + len(pc) + 8; sum < want {
						want = sum
					}
				}
				if activePanic || want > capN {
					capN = want
					if activePanic && capN > 256 {
						capN = 256
					}
					continue
				}
			}
		} else {
			bigPCs, bigEntries := make([]uintptr, capN), make([]uintptr, capN)
			var bigFPs []uintptr
			var fpPtr *uintptr
			if wantFPs {
				bigFPs = make([]uintptr, capN)
				fpPtr = &bigFPs[0]
			}
			rawN = ehBacktraceWithFP(1, &bigPCs[0], &bigEntries[0], fpPtr, capN, capN)
			if rawN == 0 {
				return 0
			}
			physPCs, physEntries = bigPCs[:rawN], bigEntries[:rawN]
			if wantFPs {
				physFPs = bigFPs[:rawN]
			}
			if activePanic && rawN == capN && capN < rtMaxUnwindFrames {
				capN = min(capN*4, rtMaxUnwindFrames)
				continue
			}
		}
		if activePanic {
			if len(physFPs) > 0 {
				kept := ehFilterSingleBodyPCs(mp, &physPCs[0], &physEntries[0], &physFPs[0], len(physPCs))
				physPCs, physEntries, physFPs = physPCs[:kept], physEntries[:kept], physFPs[:kept]
			}
			physPCs, physEntries = rtSplicePanicStack(physPCs, physEntries, physFPs)
			physFPs = nil
		}

		remSkip := skip
		written := 0
		hitStop := false
		var wrapCur uint32
		if mp != nil {
			wrapCur = mp.ehWrap.n
		}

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
				if rtIsCoroBoundaryEntry(pe.fnAddr, pe.flags) {
					hitStop = true
					break
				}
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
				} else {
					var name string
					if nLog == 1 {
						name = logical[0].name
					} else {
						name = rtPCLNEntryName(pe)
					}
					if pe.flags&pclnFlagSkip == 0 {
						if rtIsSkipLogicalFunc(name) {
							if pe.flags&pclnFlagMainEntry != 0 {
								_ = rtAppendCallerPC(pc, &remSkip, &written, rtGoexitVirtPC()+1, 0)
								hitStop = true
								break
							}
							continue
						}
						// When a trailing noreturn call ends right at pe.fnAddr+pe.fnSize,
						// clamp retPC by 1 byte so FuncForPC(pc) and CallersFrames(pcs)
						// (pc-1, inside the >=2-byte call instruction) both resolve here.
						outPC := retPC
						if pe.fnSize >= 2 && outPC >= pe.fnAddr+uintptr(pe.fnSize) {
							outPC = pe.fnAddr + uintptr(pe.fnSize) - 1
						}
						if remSkip == 0 && nLog == 1 {
							cachePC := outPC
							if cachePC > 1 {
								cachePC--
							}
							rtStorePCFileLine(cachePC, pe.fnAddr, logical[0].file, logical[0].line)
							if !rtAppendCallerPC(pc, &remSkip, &written, outPC, 0) {
								return written
							}
						} else if !rtAppendCallerPC(pc, &remSkip, &written, outPC, pe.fnAddr) {
							return written
						}
					}
				}
				if pe.flags&pclnFlagMainEntry != 0 {
					_ = rtAppendCallerPC(pc, &remSkip, &written, rtGoexitVirtPC()+1, 0)
					hitStop = true
					break
				}
				continue
			}
			// Skip module-level DWARF-CFI arm64 fault trampoline unconditionally
			// across PCLN, -pclntab=none, and stripped -s -w builds.
			if rtIsFaultTrampolinePC(retPC, entry) {
				continue
			}
			// Fallback when PCLN is absent (-pclntab=none): rtCoroRunInitial and
			// rtCoroRunResume invoke the producer directly (zero bridge frame) and
			// carry defer ehCatchGoexit() LSDAs (unique unwind entries that never
			// merge with frameless trampolines like rtCallRawFn1), so matching their
			// exact entry PC is layout-independent and boundary-exact at all depths.
			if rtIsCoroBoundaryEntry(entry, 0) {
				hitStop = true
				break
			}
			// Skip active physical single-body $sb$resume trampolines and
			// compiler-synthesized defer-unwind/.$deferChain frames via their
			// exact recorded stack FP in O(N + M) total time (works without PCLN
			// or symbols on Darwin, Linux, and Windows, including stripped -s -w).
			if i < len(physFPs) {
				wk := ehWrapCursorKind(mp, &wrapCur, physFPs[i])
				if wk == ehWrapKindSingleBody || wk == ehWrapKindDeferUnwind {
					continue
				}
			}
			var fallbackName string
			var symEntry uintptr
			if fr, _, hit := rtLookupResolvedPC(queryPC, false); hit {
				fallbackName = fr.Function
				symEntry = fr.Entry
			} else {
				var symName string
				symName, symEntry = osSymbolNameViewForPC(queryPC)
				if symEntry != 0 && (entry == 0 || (symEntry >= entry && symEntry <= queryPC)) {
					fallbackName = symName
				}
			}
			if rtIsCoroBoundaryEntry(symEntry, 0) {
				hitStop = true
				break
			}
			if rtIsSkipLogicalFunc(fallbackName) {
				continue
			}
			if !rtAppendCallerPC(pc, &remSkip, &written, retPC, entry) {
				return written
			}
		}
		if written >= len(pc) || hitStop || activePanic || rawN < capN || capN >= rtMaxUnwindFrames {
			return written
		}
		capN *= 2
		if capN > rtMaxUnwindFrames {
			capN = rtMaxUnwindFrames
		}
	}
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
	if fr, _, hit := rtLookupResolvedPC(pc, false); hit {
		return fr.Func
	}
	if pe := rtPCLNFindEntry(pc); pe != nil {
		return &Func{name: rtPCLNEntryName(pe), entry: pe.fnAddr}
	}
	f := rtResolveFrame(pc, false)
	return f.Func
}

// Stack formats a stack trace of the calling goroutine into buf and returns
// the number of bytes written (strictly bounded by len(buf)).
// When all is true, it captures and formats stack traces of all live goroutines.
//
//go:noinline
func Stack(buf []byte, all bool) int {
	if len(buf) == 0 {
		return 0
	}
	if !all {
		return rtFormatStack(buf[:0:len(buf)], len(buf))
	}
	return rtFormatStackAll(buf[:0:len(buf)], len(buf))
}
