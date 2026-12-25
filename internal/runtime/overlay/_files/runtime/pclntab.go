//go:build llgo && !freestanding

package runtime

import "unsafe"

// Compact linked .llgo_pcln reader, virtual inline-frame PC table, and
// lock-free panic-origin backtrace ring for runtime.Caller, Callers,
// CallersFrames, FuncForPC, and Stack.

const (
	pclnFlagSkip      uint32 = 1 << 0
	pclnFlagMainEntry uint32 = 1 << 1

	rtPanicRingSize  = 32
	rtPanicMaxFrames = 64
	rtVirtPoolSize   = 2048
	rtMaxInlineDepth = 16
)

type pclnRawEntry struct {
	fnAddr  uintptr
	payload unsafe.Pointer
	fnSize  uint32
	flags   uint32
}

type rtPCLNTable struct {
	entries []pclnRawEntry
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

type rtPanicTrace struct {
	ex      unsafe.Pointer
	n       int32
	pcs     [rtPanicMaxFrames]uintptr
	entries [rtPanicMaxFrames]uintptr
}

var (
	rtPCLNTablePtr unsafe.Pointer // *rtPCLNTable, published atomically

	rtVirtLock  rtMutex
	rtVirtCount uint32
	rtVirtPool  [rtVirtPoolSize]rtVirtFrame
	rtVirtFuncs [rtVirtPoolSize]Func

	rtGoexitFunc = Func{name: "runtime.goexit"}
	rtGoexitVirt = rtVirtFrame{fn: &rtGoexitFunc}

	rtPanicRingSeq uint32
	rtPanicRing    [rtPanicRingSize]rtPanicTrace
)

// rtPCLNStart and rtPCLNEnd are overridden by the LLVM backend on native OS
// targets to return the linked start/end bounds of the .llgo_pcln section.
//
//go:noinline
func rtPCLNStart() uintptr { return 0 }

//go:noinline
func rtPCLNEnd() uintptr { return 0 }

//go:linkname rtCapturePanicStack __llgo_rt_capture_panic_stack
//go:noinline
//go:nosplit
func rtCapturePanicStack(ex unsafe.Pointer) {
	if ex == nil || !ehBacktraceSupported() {
		return
	}
	seq := rtAtomicXadd32(&rtPanicRingSeq, 1) - 1
	idx := uintptr(seq) & (rtPanicRingSize - 1)
	slot := (*rtPanicTrace)(unsafe.Add(unsafe.Pointer(&rtPanicRing[0]), idx*unsafe.Sizeof(rtPanicTrace{})))
	rtAtomicStorePtr(&slot.ex, nil)
	pcsPtr := (*uintptr)(unsafe.Pointer(&slot.pcs))
	entPtr := (*uintptr)(unsafe.Pointer(&slot.entries))
	// Skip ehBacktrace (0) and rtCapturePanicStack (1) so pcs[0] begins at
	// runtime.gopanic (or the function into which gopanic was inlined).
	n := ehBacktrace(2, pcsPtr, entPtr, rtPanicMaxFrames, rtPanicMaxFrames)
	rtAtomicStore32((*uint32)(unsafe.Pointer(&slot.n)), uint32(n))
	rtAtomicStorePtr(&slot.ex, ex)
}

func rtFindPanicTrace(ex unsafe.Pointer) *rtPanicTrace {
	if ex == nil {
		return nil
	}
	seq := rtAtomicLoad32(&rtPanicRingSeq)
	for off := uint32(1); off <= rtPanicRingSize; off++ {
		idx := uintptr(seq-off) & (rtPanicRingSize - 1)
		slot := (*rtPanicTrace)(unsafe.Add(unsafe.Pointer(&rtPanicRing[0]), idx*unsafe.Sizeof(rtPanicTrace{})))
		if rtAtomicLoadPtr(&slot.ex) == ex {
			if rtAtomicLoad32((*uint32)(unsafe.Pointer(&slot.n))) > 0 {
				return slot
			}
			return nil
		}
	}
	return nil
}

func rtPCLNSiftDown(s []pclnRawEntry, root, end int) {
	for {
		child := 2*root + 1
		if child >= end {
			return
		}
		if child+1 < end && s[child].fnAddr < s[child+1].fnAddr {
			child++
		}
		if s[root].fnAddr >= s[child].fnAddr {
			return
		}
		s[root], s[child] = s[child], s[root]
		root = child
	}
}

func rtPCLNSort(s []pclnRawEntry) {
	n := len(s)
	if n < 2 {
		return
	}
	for i := n/2 - 1; i >= 0; i-- {
		rtPCLNSiftDown(s, i, n)
	}
	for end := n - 1; end > 0; end-- {
		s[0], s[end] = s[end], s[0]
		rtPCLNSiftDown(s, 0, end)
	}
}

func rtEnsurePCLNTable() *rtPCLNTable {
	if tbl := (*rtPCLNTable)(rtAtomicLoadPtr(&rtPCLNTablePtr)); tbl != nil {
		return tbl
	}
	start := rtPCLNStart()
	end := rtPCLNEnd()
	entSz := unsafe.Sizeof(pclnRawEntry{})
	if start == 0 || end <= start || end-start < entSz {
		empty := &rtPCLNTable{}
		atomicStorePointer(&rtPCLNTablePtr, unsafe.Pointer(empty))
		return empty
	}
	rawCount := int((end - start) / entSz)
	entries := make([]pclnRawEntry, 0, rawCount)
	for i := 0; i < rawCount; i++ {
		e := *(*pclnRawEntry)(unsafe.Add(unsafe.Pointer(start), uintptr(i)*entSz))
		if e.fnAddr != 0 && e.payload != nil {
			entries = append(entries, e)
		}
	}
	rtPCLNSort(entries)
	// Deduplicate coalesced weak/ODR entries sharing identical fnAddr.
	out := 0
	for i := 0; i < len(entries); i++ {
		if out > 0 && entries[i].fnAddr == entries[out-1].fnAddr {
			if entries[i].fnSize > entries[out-1].fnSize {
				entries[out-1] = entries[i]
			}
			continue
		}
		entries[out] = entries[i]
		out++
	}
	entries = entries[:out]
	tbl := &rtPCLNTable{entries: entries}
	atomicStorePointer(&rtPCLNTablePtr, unsafe.Pointer(tbl))
	return tbl
}

func rtPCLNFindEntry(pc uintptr) *pclnRawEntry {
	tbl := rtEnsurePCLNTable()
	entries := tbl.entries
	if len(entries) == 0 || pc == 0 {
		return nil
	}
	lo, hi := 0, len(entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if entries[mid].fnAddr <= pc {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	idx := lo - 1
	if idx < 0 {
		return nil
	}
	e := &entries[idx]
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
	if n == 0 {
		return "", p
	}
	s := unsafe.String((*byte)(unsafe.Pointer(p)), int(n))
	return s, p + uintptr(n)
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
	var curPC uint64
	var leafFileIdx uint64
	var leafLine uint64
	hasLine := false
	for i := uint64(0); i < numLines; i++ {
		delta, p1 := pclnReadULEB128(p)
		fIdx, p2 := pclnReadULEB128(p1)
		ln, p3 := pclnReadULEB128(p2)
		p = p3
		if i == 0 {
			curPC = delta
		} else {
			curPC += delta
		}
		if curPC <= pcOff {
			leafFileIdx = fIdx
			leafLine = ln
			hasLine = true
		}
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

	// Find the deepest inline range containing pcOff while recording parent pointers.
	type rawRange struct {
		nameIdx     uint64
		callFileIdx uint64
		callLine    uint64
		parentIdx   int32
	}
	const maxScanRanges = 128
	var ranges [maxScanRanges]rawRange
	deepest := int32(-1)
	deepestDepth := -1
	scanN := numInlRanges
	if scanN > maxScanRanges {
		scanN = maxScanRanges
	}
	for i := uint64(0); i < scanN; i++ {
		sOff, p1 := pclnReadULEB128(p)
		eOff, p2 := pclnReadULEB128(p1)
		nIdx, p3 := pclnReadULEB128(p2)
		cfIdx, p4 := pclnReadULEB128(p3)
		cLn, p5 := pclnReadULEB128(p4)
		parP1, p6 := pclnReadULEB128(p5)
		p = p6
		par := int32(parP1) - 1
		ranges[i] = rawRange{
			nameIdx:     nIdx,
			callFileIdx: cfIdx,
			callLine:    cLn,
			parentIdx:   par,
		}
		if pcOff >= sOff && pcOff < eOff {
			d := 0
			for cur := par; cur >= 0 && cur < int32(i) && d < rtMaxInlineDepth; cur = ranges[cur].parentIdx {
				d++
			}
			if d > deepestDepth {
				deepestDepth = d
				deepest = int32(i)
			}
		}
	}

	if deepest < 0 {
		out[0] = rtLogicalFrame{
			name:  fnName,
			file:  leafFile,
			line:  int(leafLine),
			entry: e.fnAddr,
			isInl: false,
		}
		return 1
	}

	// Unwind from deepest inlined subroutine up to the enclosing physical function.
	count := 0
	curFile := leafFile
	curLine := int(leafLine)
	cur := deepest
	for cur >= 0 && cur < int32(scanN) && count < rtMaxInlineDepth-1 {
		r := ranges[cur]
		out[count] = rtLogicalFrame{
			name:  pclnStringAt(inlNamesBase, numInlNames, r.nameIdx),
			file:  curFile,
			line:  curLine,
			entry: e.fnAddr,
			isInl: true,
		}
		count++
		curFile = pclnStringAt(filesBase, numFiles, r.callFileIdx)
		curLine = int(r.callLine)
		cur = r.parentIdx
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

func rtInternVirtFrame(physPC uintptr, depth uint32, lf rtLogicalFrame) uintptr {
	rtVirtLock.lock()
	n := rtVirtCount
	for i := uint32(0); i < n; i++ {
		vf := &rtVirtPool[i]
		if vf.physPC == physPC && vf.depth == depth {
			addr := uintptr(unsafe.Pointer(vf))
			rtVirtLock.unlock()
			return addr
		}
	}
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
	addr := uintptr(unsafe.Pointer(vf))
	rtAtomicStore32(&rtVirtCount, n+1)
	rtVirtLock.unlock()
	return addr
}

// rtPCLNFileLineForPC resolves (file, line) for callPC without allocating *Func
// or calling dladdr. Used by runtime.Caller and (*Func).FileLine.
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

func rtPCLNFileLineForPC(pc uintptr) (file string, line int) {
	if pc == 0 {
		return "", 0
	}
	if vf := rtLookupVirtFrame(pc); vf != nil {
		return vf.file, vf.line
	}
	e := rtPCLNFindEntry(pc)
	if e == nil {
		return "", 0
	}
	var frames [rtMaxInlineDepth]rtLogicalFrame
	if n := rtPCLNExpandAt(e, pc, &frames); n > 0 {
		return frames[0].file, frames[0].line
	}
	return "", 0
}

func rtFuncEntryForPC(rawPC, unwindEntry uintptr) uintptr {
	if rawPC == 0 {
		return unwindEntry
	}
	queryPC := rawPC
	if queryPC > 1 {
		queryPC--
	}
	if e := rtPCLNFindEntry(queryPC); e != nil {
		return e.fnAddr
	}
	return unwindEntry
}

func rtTrimAfterMainEntry(pcs []uintptr) int {
	for i := 0; i < len(pcs); i++ {
		q := pcs[i]
		if q > 1 {
			q--
		}
		if e := rtPCLNFindEntry(q); e != nil && e.flags&pclnFlagMainEntry != 0 {
			return i + 1
		}
	}
	return len(pcs)
}

func rtSplicePanicStack(
	curPCs []uintptr,
	curEntries []uintptr,
	outPCs *[rtPanicMaxFrames * 2]uintptr,
	outEntries *[rtPanicMaxFrames * 2]uintptr,
) int {
	curN := rtTrimAfterMainEntry(curPCs)
	ex := ehActivePanicPtr()
	if ex == nil {
		for i := 0; i < curN; i++ {
			outPCs[i] = curPCs[i]
			outEntries[i] = curEntries[i]
		}
		return curN
	}
	pt := rtFindPanicTrace(ex)
	if pt == nil {
		for i := 0; i < curN; i++ {
			outPCs[i] = curPCs[i]
			outEntries[i] = curEntries[i]
		}
		return curN
	}
	panN := int(rtAtomicLoad32((*uint32)(unsafe.Pointer(&pt.n))))
	if panN > rtPanicMaxFrames {
		panN = rtPanicMaxFrames
	}
	panN = rtTrimAfterMainEntry(pt.pcs[:panN])
	if panN == 0 {
		for i := 0; i < curN; i++ {
			outPCs[i] = curPCs[i]
			outEntries[i] = curEntries[i]
		}
		return curN
	}

	// Walk from the common stack bottom upwards to locate the catching frame
	// where the defer-unwind landingpad diverged from the panic origin stack.
	ci := curN - 1
	pi := panN - 1
	for ci >= 0 && pi >= 0 && curPCs[ci] == pt.pcs[pi] {
		ci--
		pi--
	}
	prefixEnd := -1
	if ci >= 0 && pi >= 0 {
		ce := rtFuncEntryForPC(curPCs[ci], curEntries[ci])
		pe := rtFuncEntryForPC(pt.pcs[pi], pt.entries[pi])
		if ce != 0 && ce == pe {
			prefixEnd = ci
		}
	}
	if prefixEnd < 0 {
		// Fallback: scan upward from ci for the first frame whose function entry
		// appears in the panic stack (handles rare bottom-frame mismatches).
		for i := curN - 1; i >= 0 && prefixEnd < 0; i-- {
			ce := rtFuncEntryForPC(curPCs[i], curEntries[i])
			if ce == 0 {
				continue
			}
			for j := panN - 1; j >= 0; j-- {
				if rtFuncEntryForPC(pt.pcs[j], pt.entries[j]) == ce {
					prefixEnd = i
					break
				}
			}
		}
	}
	if prefixEnd < 0 {
		for i := 0; i < curN; i++ {
			outPCs[i] = curPCs[i]
			outEntries[i] = curEntries[i]
		}
		return curN
	}

	// Strip immediately preceding $deferUnwind / $resumeUnwind helper frames.
	for prefixEnd > 0 {
		q := curPCs[prefixEnd-1]
		if q > 1 {
			q--
		}
		if e := rtPCLNFindEntry(q); e != nil && e.flags&pclnFlagSkip != 0 {
			prefixEnd--
			continue
		}
		break
	}

	total := 0
	for i := 0; i < prefixEnd && total < len(outPCs); i++ {
		outPCs[total] = curPCs[i]
		outEntries[total] = curEntries[i]
		total++
	}
	for i := 0; i < panN && total < len(outPCs); i++ {
		outPCs[total] = pt.pcs[i]
		outEntries[total] = pt.entries[i]
		total++
	}
	return total
}
