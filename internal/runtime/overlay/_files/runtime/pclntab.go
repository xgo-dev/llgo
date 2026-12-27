//go:build llgo && !freestanding

package runtime

import "unsafe"

// Compact linked .llgo_pcln reader, virtual inline-frame PC table, and
// lock-free panic-origin backtrace ring for runtime.Caller, Callers,
// CallersFrames, FuncForPC, and Stack.

const (
	pclnFlagSkip      uint32 = 1 << 0
	pclnFlagMainEntry uint32 = 1 << 1

	rtVirtPoolSize   = 2048
	rtVirtHashSize   = 4096 // power of two, 2x rtVirtPoolSize (load factor <= 0.5)
	rtMaxInlineDepth = 16
)

type pclnRawEntry struct {
	fnAddr  uintptr
	payload unsafe.Pointer
	fnSize  uint32
	flags   uint32
}

type rtPCLNTable struct {
	entries unsafe.Pointer // *pclnRawEntry (allocated via gcAllocNoScan)
	count   int
}

//go:nosplit
func rtPCLNEntryAt(base unsafe.Pointer, idx int) *pclnRawEntry {
	return (*pclnRawEntry)(unsafe.Add(base, uintptr(idx)*unsafe.Sizeof(pclnRawEntry{})))
}

type rtLogicalFrame struct {
	name  string
	file  string
	line  int
	entry uintptr
	isInl bool
}

type rtVirtFrame struct {
	physPC uintptr
	depth  uint32
	entry  uintptr
	file   string
	line   int
	fn     *Func
}

var (
	rtPCLNTablePtr  unsafe.Pointer // *rtPCLNTable, published atomically
	rtPCLNInitState uint32         // 0=uninit, 1=initializing, 2=done

	rtVirtLock  rtMutex
	rtVirtCount uint32
	rtVirtPool  [rtVirtPoolSize]rtVirtFrame
	rtVirtFuncs [rtVirtPoolSize]Func
	rtVirtHash  [rtVirtHashSize]uint16 // 1-based index into rtVirtPool (0=empty)

	rtGoexitFunc = Func{name: "runtime.goexit"}
	rtGoexitVirt = rtVirtFrame{fn: &rtGoexitFunc}
)

// pclnScanRoots shades heap pointers retained by runtime pclntab and caller
// caches during STW root scanning (called from gcScanAllRoots step 4).
//
//go:nosplit
func pclnScanRoots() {
	if raw := rtAtomicLoadPtr(&rtPCLNTablePtr); raw != nil {
		gcShade(raw)
		tbl := (*rtPCLNTable)(raw)
		if tbl.entries != nil && tbl.count > 0 {
			gcShade(tbl.entries)
		}
	}
	for i := 0; i < pcCacheSize; i++ {
		e := &rtPCCache[i]
		if e.fn != nil {
			gcShade(unsafe.Pointer(e.fn))
			if e.fn.name != "" {
				gcShade(unsafe.Pointer(unsafe.StringData(e.fn.name)))
			}
		}
		if e.file != "" {
			gcShade(unsafe.Pointer(unsafe.StringData(e.file)))
		}
	}
	nVirt := int(rtAtomicLoad32(&rtVirtCount))
	if nVirt > rtVirtPoolSize {
		nVirt = rtVirtPoolSize
	}
	for i := 0; i < nVirt; i++ {
		if f := rtVirtPool[i].file; f != "" {
			gcShade(unsafe.Pointer(unsafe.StringData(f)))
		}
		if n := rtVirtFuncs[i].name; n != "" {
			gcShade(unsafe.Pointer(unsafe.StringData(n)))
		}
	}
}

// rtPCLNStart and rtPCLNEnd are overridden by the LLVM backend on native OS
// targets to return the linked start/end bounds of the .llgo_pcln section.
//
//go:noinline
//go:nosplit
func rtPCLNStart() uintptr { return 0 }

//go:noinline
//go:nosplit
func rtPCLNEnd() uintptr { return 0 }

func rtPCLNSiftDown(base unsafe.Pointer, root, end int) {
	for {
		child := 2*root + 1
		if child >= end {
			return
		}
		if child+1 < end && rtPCLNEntryAt(base, child).fnAddr < rtPCLNEntryAt(base, child+1).fnAddr {
			child++
		}
		rp := rtPCLNEntryAt(base, root)
		cp := rtPCLNEntryAt(base, child)
		if rp.fnAddr >= cp.fnAddr {
			return
		}
		tmp := *rp
		*rp = *cp
		*cp = tmp
		root = child
	}
}

func rtPCLNSort(base unsafe.Pointer, n int) {
	if n < 2 || base == nil {
		return
	}
	for i := n/2 - 1; i >= 0; i-- {
		rtPCLNSiftDown(base, i, n)
	}
	for end := n - 1; end > 0; end-- {
		first := rtPCLNEntryAt(base, 0)
		last := rtPCLNEntryAt(base, end)
		tmp := *first
		*first = *last
		*last = tmp
		rtPCLNSiftDown(base, 0, end)
	}
}

func rtLoadEmbeddedPCLN() *rtPCLNTable {
	start := rtPCLNStart()
	end := rtPCLNEnd()
	entSz := unsafe.Sizeof(pclnRawEntry{})
	if start == 0 || end <= start || end-start < entSz {
		return &rtPCLNTable{}
	}
	rawCount := int((end - start) / entSz)
	if rawCount <= 0 || uintptr(rawCount) > (^uintptr(0))/entSz {
		return &rtPCLNTable{}
	}
	entries := gcAllocNoScan(uintptr(rawCount) * entSz)
	n := 0
	for i := 0; i < rawCount; i++ {
		e := *(*pclnRawEntry)(unsafe.Add(unsafe.Pointer(start), uintptr(i)*entSz))
		if e.fnAddr != 0 && e.payload != nil {
			*rtPCLNEntryAt(entries, n) = e
			n++
		}
	}
	rtPCLNSort(entries, n)
	// Deduplicate coalesced weak/ODR entries sharing identical fnAddr.
	out := 0
	for i := 0; i < n; i++ {
		ei := *rtPCLNEntryAt(entries, i)
		if out > 0 {
			prev := rtPCLNEntryAt(entries, out-1)
			if ei.fnAddr == prev.fnAddr {
				if ei.fnSize > prev.fnSize {
					*prev = ei
				}
				continue
			}
		}
		*rtPCLNEntryAt(entries, out) = ei
		out++
	}
	return &rtPCLNTable{entries: entries, count: out}
}

func rtEnsurePCLNTable() *rtPCLNTable {
	if tbl := (*rtPCLNTable)(rtAtomicLoadPtr(&rtPCLNTablePtr)); tbl != nil {
		return tbl
	}
	if !rtAtomicCas32(&rtPCLNInitState, 0, 1) {
		for spin := 0; ; spin++ {
			if tbl := (*rtPCLNTable)(rtAtomicLoadPtr(&rtPCLNTablePtr)); tbl != nil {
				return tbl
			}
			gcSTWCheck()
			if spin < 40 {
				rtProcPause()
			} else {
				osFutexWait(&rtPCLNInitState, 1, 1_000_000)
			}
		}
	}
	var tbl *rtPCLNTable
	if rtPCLNExternalEnabled() {
		tbl = rtLoadExternalPCLN()
	}
	if tbl == nil {
		tbl = rtLoadEmbeddedPCLN()
	}
	atomicStorePointer(&rtPCLNTablePtr, unsafe.Pointer(tbl))
	rtAtomicStore32(&rtPCLNInitState, 2)
	osFutexWake(&rtPCLNInitState, 1<<20)
	return tbl
}

func rtPCLNFindEntry(pc uintptr) *pclnRawEntry {
	tbl := rtEnsurePCLNTable()
	if tbl.entries == nil || tbl.count == 0 || pc == 0 {
		return nil
	}
	lo, hi := 0, tbl.count
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if rtPCLNEntryAt(tbl.entries, mid).fnAddr <= pc {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	idx := lo - 1
	if idx < 0 {
		return nil
	}
	e := rtPCLNEntryAt(tbl.entries, idx)
	if e.fnSize == 0 {
		if pc == e.fnAddr {
			return e
		}
		return nil
	}
	if pc >= e.fnAddr && pc < e.fnAddr+uintptr(e.fnSize) {
		return e
	}
	return nil
}

func pclnReadULEB128(p uintptr) (uint64, uintptr) {
	var res uint64
	var shift uint
	for {
		b := *(*byte)(unsafe.Pointer(p))
		p++
		res |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return res, p
		}
		shift += 7
	}
}

func pclnReadString(p uintptr) (string, uintptr) {
	n, p := pclnReadULEB128(p)
	if n == 0 || p == 0 {
		return "", p
	}
	hdr := llgoString{ptr: (*byte)(unsafe.Pointer(p)), len: int(n)}
	return *(*string)(unsafe.Pointer(&hdr)), p + uintptr(n)
}

func pclnSkipULEB128(p uintptr, count uint64) uintptr {
	for i := uint64(0); i < count; i++ {
		for (*(*byte)(unsafe.Pointer(p)) & 0x80) != 0 {
			p++
		}
		p++
	}
	return p
}

func pclnSkipStrings(p uintptr, count uint64) uintptr {
	for i := uint64(0); i < count; i++ {
		n, next := pclnReadULEB128(p)
		p = next + uintptr(n)
	}
	return p
}

func pclnStringAt(base uintptr, count uint64, want uint64) string {
	if want >= count {
		return ""
	}
	p := base
	for i := uint64(0); i < count; i++ {
		s, next := pclnReadString(p)
		if i == want {
			return s
		}
		p = next
	}
	return ""
}

// rtPCLNEntryName reads only the Go function name from e.payload (O(1), zero alloc).
func rtPCLNEntryName(e *pclnRawEntry) string {
	if e == nil || e.payload == nil {
		return ""
	}
	name, _ := pclnReadString(uintptr(e.payload))
	return name
}

// rtPCLNSymName returns the .llgo_pcln function name covering pc, or "" if none.
func rtPCLNSymName(pc uintptr) string {
	if e := rtPCLNFindEntry(pc); e != nil {
		return rtPCLNEntryName(e)
	}
	return ""
}

type pclnMatchedRange struct {
	idx         int32
	nameIdx     uint32
	callFileIdx uint32
	callLine    uint32
	parentIdx   int32
}

func pclnReadRangeAt(rangesBase uintptr, numInlRanges uint64, want uint64) (pclnMatchedRange, bool) {
	if want >= numInlRanges {
		return pclnMatchedRange{}, false
	}
	p := pclnSkipULEB128(rangesBase, want*6)
	_, p1 := pclnReadULEB128(p)
	_, p2 := pclnReadULEB128(p1)
	nIdx, p3 := pclnReadULEB128(p2)
	cfIdx, p4 := pclnReadULEB128(p3)
	cLn, p5 := pclnReadULEB128(p4)
	parP1, _ := pclnReadULEB128(p5)
	return pclnMatchedRange{
		idx:         int32(want),
		nameIdx:     uint32(nIdx),
		callFileIdx: uint32(cfIdx),
		callLine:    uint32(cLn),
		parentIdx:   int32(parP1) - 1,
	}, true
}

func pclnLookupRange(matched []pclnMatchedRange, rangesBase uintptr, numInlRanges uint64, target int32) (pclnMatchedRange, bool) {
	if target < 0 {
		return pclnMatchedRange{}, false
	}
	for j := 0; j < len(matched); j++ {
		if matched[j].idx == target {
			return matched[j], true
		}
	}
	return pclnReadRangeAt(rangesBase, numInlRanges, uint64(target))
}

// rtPCLNLeafFileLine decodes only the innermost (file, line) at queryPC within
// e, stopping as soon as sorted line entries pass pcOff and skipping all inline
// metadata tables.
func rtPCLNLeafFileLine(e *pclnRawEntry, queryPC uintptr) (file string, line int) {
	if e == nil || e.payload == nil || queryPC < e.fnAddr {
		return "", 0
	}
	pcOff := uint64(queryPC - e.fnAddr)
	p := uintptr(e.payload)
	_, p = pclnReadString(p)
	numFiles, p := pclnReadULEB128(p)
	filesBase := p
	p = pclnSkipStrings(p, numFiles)

	numLines, p := pclnReadULEB128(p)
	var curPC, leafFileIdx, leafLine uint64
	hasLine := false
	for i := uint64(0); i < numLines; i++ {
		delta, p1 := pclnReadULEB128(p)
		if i == 0 {
			curPC = delta
		} else {
			curPC += delta
		}
		if curPC > pcOff {
			break
		}
		fIdx, p2 := pclnReadULEB128(p1)
		ln, p3 := pclnReadULEB128(p2)
		p = p3
		leafFileIdx = fIdx
		leafLine = ln
		hasLine = true
	}
	if !hasLine {
		return "", 0
	}
	return pclnStringAt(filesBase, numFiles, leafFileIdx), int(leafLine)
}

// rtPCLNExpandAt decodes the full logical frame chain (innermost -> outermost)
// at queryPC within e into out, returning the number of frames written.
func rtPCLNExpandAt(e *pclnRawEntry, queryPC uintptr, out *[rtMaxInlineDepth]rtLogicalFrame) int {
	if e == nil || e.payload == nil || queryPC < e.fnAddr {
		return 0
	}
	pcOff := uint64(queryPC - e.fnAddr)
	p := uintptr(e.payload)

	fnName, p := pclnReadString(p)
	numFiles, p := pclnReadULEB128(p)
	filesBase := p
	p = pclnSkipStrings(p, numFiles)

	numLines, p := pclnReadULEB128(p)
	var curPC, leafFileIdx, leafLine uint64
	hasLine := false
	for i := uint64(0); i < numLines; i++ {
		delta, p1 := pclnReadULEB128(p)
		if i == 0 {
			curPC = delta
		} else {
			curPC += delta
		}
		if curPC > pcOff {
			p = pclnSkipULEB128(p1, 2+(numLines-1-i)*3)
			break
		}
		fIdx, p2 := pclnReadULEB128(p1)
		ln, p3 := pclnReadULEB128(p2)
		p = p3
		leafFileIdx = fIdx
		leafLine = ln
		hasLine = true
	}
	leafFile := ""
	if hasLine {
		leafFile = pclnStringAt(filesBase, numFiles, leafFileIdx)
	}

	numInlNames, p := pclnReadULEB128(p)
	inlNamesBase := p
	p = pclnSkipStrings(p, numInlNames)

	numInlRanges, p := pclnReadULEB128(p)
	if numInlRanges == 0 {
		out[0] = rtLogicalFrame{
			name:  fnName,
			file:  leafFile,
			line:  int(leafLine),
			entry: e.fnAddr,
			isInl: false,
		}
		return 1
	}

	// Record only inline ranges containing pcOff (bounded by rtMaxInlineDepth)
	// so stack scratch stays compact (~320 B) with no cap on total inline ranges.
	rangesBase := p
	var matched [rtMaxInlineDepth]pclnMatchedRange
	mCount := 0
	for i := uint64(0); i < numInlRanges; i++ {
		sOff, p1 := pclnReadULEB128(p)
		eOff, p2 := pclnReadULEB128(p1)
		nIdx, p3 := pclnReadULEB128(p2)
		cfIdx, p4 := pclnReadULEB128(p3)
		cLn, p5 := pclnReadULEB128(p4)
		parP1, p6 := pclnReadULEB128(p5)
		p = p6
		if pcOff >= sOff && pcOff < eOff && mCount < rtMaxInlineDepth {
			matched[mCount] = pclnMatchedRange{
				idx:         int32(i),
				nameIdx:     uint32(nIdx),
				callFileIdx: uint32(cfIdx),
				callLine:    uint32(cLn),
				parentIdx:   int32(parP1) - 1,
			}
			mCount++
		}
	}

	if mCount == 0 {
		out[0] = rtLogicalFrame{
			name:  fnName,
			file:  leafFile,
			line:  int(leafLine),
			entry: e.fnAddr,
			isInl: false,
		}
		return 1
	}

	mSlice := matched[:mCount]
	deepest := 0
	if mCount > 1 {
		deepestDepth := -1
		for j := 0; j < mCount; j++ {
			d := 0
			prev := mSlice[j].idx
			for cur := mSlice[j].parentIdx; cur >= 0 && cur < prev && d < rtMaxInlineDepth; {
				pr, ok := pclnLookupRange(mSlice, rangesBase, numInlRanges, cur)
				if !ok {
					break
				}
				prev = cur
				d++
				cur = pr.parentIdx
			}
			if d > deepestDepth {
				deepestDepth = d
				deepest = j
			}
		}
	}

	// Unwind from deepest inlined subroutine up to the enclosing physical function.
	count := 0
	curFile := leafFile
	curLine := int(leafLine)
	r := mSlice[deepest]
	for count < rtMaxInlineDepth-1 {
		out[count] = rtLogicalFrame{
			name:  pclnStringAt(inlNamesBase, numInlNames, uint64(r.nameIdx)),
			file:  curFile,
			line:  curLine,
			entry: e.fnAddr,
			isInl: true,
		}
		count++
		curFile = pclnStringAt(filesBase, numFiles, uint64(r.callFileIdx))
		curLine = int(r.callLine)
		if r.parentIdx < 0 || r.parentIdx >= r.idx {
			break
		}
		pr, ok := pclnLookupRange(mSlice, rangesBase, numInlRanges, r.parentIdx)
		if !ok {
			break
		}
		r = pr
	}
	out[count] = rtLogicalFrame{
		name:  fnName,
		file:  curFile,
		line:  curLine,
		entry: e.fnAddr,
		isInl: false,
	}
	count++
	return count
}

func rtGoexitVirtPC() uintptr {
	return uintptr(unsafe.Pointer(&rtGoexitVirt))
}

func rtLookupVirtFrame(pc uintptr) *rtVirtFrame {
	if pc == uintptr(unsafe.Pointer(&rtGoexitVirt)) {
		return &rtGoexitVirt
	}
	base := uintptr(unsafe.Pointer(&rtVirtPool[0]))
	stride := unsafe.Sizeof(rtVirtFrame{})
	n := uintptr(rtAtomicLoad32(&rtVirtCount))
	if n == 0 || pc < base {
		return nil
	}
	end := base + n*stride
	if pc >= end {
		return nil
	}
	off := pc - base
	if off%stride != 0 {
		return nil
	}
	return (*rtVirtFrame)(unsafe.Pointer(pc))
}

func rtVirtHashSlot(physPC uintptr, depth uint32) uint32 {
	h := uint64(physPC) ^ (uint64(depth) * 0x9e3779b97f4a7c15)
	h ^= h >> 17
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 31
	return uint32(h) & (rtVirtHashSize - 1)
}

func rtInternVirtFrame(physPC uintptr, depth uint32, lf rtLogicalFrame) uintptr {
	slot := rtVirtHashSlot(physPC, depth)
	rtVirtLock.lock()
	for {
		v := rtVirtHash[slot]
		if v == 0 {
			break
		}
		vf := &rtVirtPool[v-1]
		if vf.physPC == physPC && vf.depth == depth {
			addr := uintptr(unsafe.Pointer(vf))
			rtVirtLock.unlock()
			return addr
		}
		slot = (slot + 1) & (rtVirtHashSize - 1)
	}
	n := rtVirtCount
	if n >= rtVirtPoolSize {
		rtVirtLock.unlock()
		return physPC
	}
	fn := &rtVirtFuncs[n]
	fn.name = lf.name
	fn.entry = lf.entry
	vf := &rtVirtPool[n]
	vf.physPC = physPC
	vf.depth = depth
	vf.entry = lf.entry
	vf.file = lf.file
	vf.line = lf.line
	vf.fn = fn
	rtVirtHash[slot] = uint16(n + 1)
	addr := uintptr(unsafe.Pointer(vf))
	rtAtomicStore32(&rtVirtCount, n+1)
	rtVirtLock.unlock()
	return addr
}

func rtIsSkipLogicalFunc(name string) bool {
	switch name {
	case "runtime.rtRuntimeErrorPanic",
		"runtime.checkNil",
		"runtime.checkBounds",
		"runtime.checkSliceBounds",
		"runtime.panicdivide",
		"runtime.panicshift",
		"runtime.panicSliceConvert",
		"runtime.panicunsafeslicelen",
		"runtime.panicunsafeslicenilptr",
		"runtime.panicunsafestringlen",
		"runtime.panicunsafestringnilptr",
		"runtime.ehBacktrace",
		"runtime.ehBacktraceCallback",
		"runtime.ehRaisePanicVal",
		"runtime.ehRaiseFaultVal",
		"runtime.rtPanicFault",
		"runtime.rtCapturePanicStack",
		"__llgo_rt_capture_panic_stack":
		return true
	}
	n := len(name)
	if n > 12 && name[n-12:] == "$deferUnwind" {
		return true
	}
	if n > 13 && name[n-13:] == "$resumeUnwind" {
		return true
	}
	return false
}

// rtPCLNEntryAddrNoAlloc performs a strictly async-signal-safe, lock-free,
// zero-allocation lookup of the function entry PC in an already-published
// .llgo_pcln table. Returns 0 if the table is not yet published or pc is absent.
//
//go:nosplit
func rtPCLNEntryAddrNoAlloc(pc uintptr) uintptr {
	if pc == 0 || rtAtomicLoad32(&rtPCLNInitState) != 2 {
		return 0
	}
	raw := rtAtomicLoadPtr(&rtPCLNTablePtr)
	if raw == nil {
		return 0
	}
	tbl := (*rtPCLNTable)(raw)
	if tbl.entries == nil || tbl.count == 0 {
		return 0
	}
	lo, hi := 0, tbl.count
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if rtPCLNEntryAt(tbl.entries, mid).fnAddr <= pc {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	idx := lo - 1
	if idx < 0 {
		return 0
	}
	e := rtPCLNEntryAt(tbl.entries, idx)
	if e.fnSize == 0 {
		if pc == e.fnAddr {
			return e.fnAddr
		}
		return 0
	}
	if pc >= e.fnAddr && pc < e.fnAddr+uintptr(e.fnSize) {
		return e.fnAddr
	}
	return 0
}

// rtPCLNFileLineForPC resolves (file, line) for callPC without allocating *Func
// or calling dladdr. Used by runtime.Caller and (*Func).FileLine.
func rtPCLNFileLineForPC(pc uintptr) (file string, line int) {
	if pc == 0 {
		return "", 0
	}
	if vf := rtLookupVirtFrame(pc); vf != nil {
		return vf.file, vf.line
	}
	if file, line, ok := rtLookupPCFileLine(pc); ok {
		return file, line
	}
	e := rtPCLNFindEntry(pc)
	if e == nil {
		return "", 0
	}
	file, line = rtPCLNLeafFileLine(e, pc)
	rtStorePCFileLine(pc, e.fnAddr, file, line)
	return file, line
}
