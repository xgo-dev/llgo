//go:build llgo && !freestanding

package runtime

import "unsafe"

// Compact linked .llgo_pcln reader (v1 external and v2 compact embedded),
// virtual inline-frame PC table, and off-heap string join cache for
// runtime.Caller, Callers, CallersFrames, FuncForPC, and Stack.

const (
	pclnFlagSkip      uint32 = 1 << 0
	pclnFlagMainEntry uint32 = 1 << 1
	pclnFlagCompact   uint32 = 1 << 2
	pclnFlagPCShift2  uint32 = 1 << 3

	rtVirtPoolSize   = 2048
	rtVirtHashSize   = 4096
	rtJoinHashSize   = 8192
	rtMaxInlineDepth = 16
)

type (
	pclnRawEntry struct {
		fnAddr        uintptr
		payload       unsafe.Pointer
		fnSize, flags uint32
	}
	rtPCLNTable struct {
		entries unsafe.Pointer
		count   int
	}
	rtLogicalFrame struct {
		name, file string
		line       int
		entry      uintptr
		isInl      bool
	}
	rtVirtFrame struct {
		physPC, entry uintptr
		depth         uint32
		file          string
		line          int
		fn            *Func
	}
	rtPCLNJoinEnt struct {
		k1, k2 uintptr
		str    string
	}
	pclnInlNode struct {
		idx, parent                 int32
		nameIdx, callFileIdx, cLine uint32
	}
)

var (
	rtPCLNTablePtr  unsafe.Pointer
	rtPCLNInitState uint32

	rtPCLNStrLock rtMutex
	rtPCLNJoinTab unsafe.Pointer
	rtPCLNSlabPtr uintptr
	rtPCLNSlabEnd uintptr

	rtVirtLock   rtMutex
	rtVirtCount  uint32
	rtVirtPool   [rtVirtPoolSize]rtVirtFrame
	rtVirtFuncs  [rtVirtPoolSize]Func
	rtVirtHash   [rtVirtHashSize]uint16
	rtGoexitFunc = Func{name: "runtime.goexit"}
	rtGoexitVirt = rtVirtFrame{fn: &rtGoexitFunc}
)

//go:nosplit
func rtPCLNEntryAt(base unsafe.Pointer, idx int) *pclnRawEntry {
	return (*pclnRawEntry)(unsafe.Add(base, uintptr(idx)*unsafe.Sizeof(pclnRawEntry{})))
}

//go:nosplit
func pclnShadeStr(s string) {
	if s != "" {
		gcShade(unsafe.Pointer(unsafe.StringData(s)))
	}
}

//go:nosplit
func pclnScanRoots() {
	if raw := rtAtomicLoadPtr(&rtPCLNTablePtr); raw != nil {
		gcShade(raw)
		if tbl := (*rtPCLNTable)(raw); tbl.entries != nil && tbl.count > 0 {
			gcShade(tbl.entries)
		}
	}
	for i := 0; i < pcCacheSize; i++ {
		if e := &rtPCCache[i]; e.fn != nil {
			gcShade(unsafe.Pointer(e.fn))
			pclnShadeStr(e.fn.name)
		}
		pclnShadeStr(rtPCCache[i].file)
	}
	for i := 0; i < min(int(rtAtomicLoad32(&rtVirtCount)), rtVirtPoolSize); i++ {
		pclnShadeStr(rtVirtPool[i].file)
		pclnShadeStr(rtVirtFuncs[i].name)
	}
}

//go:noinline
//go:nosplit
func rtPCLNStart() uintptr { return 0 }

//go:noinline
//go:nosplit
func rtPCLNEnd() uintptr { return 0 }

func rtPCLNSiftDown(base unsafe.Pointer, root, end int) {
	for child := 2*root + 1; child < end; child = 2*root + 1 {
		if child+1 < end && rtPCLNEntryAt(base, child).fnAddr < rtPCLNEntryAt(base, child+1).fnAddr {
			child++
		}
		rp, cp := rtPCLNEntryAt(base, root), rtPCLNEntryAt(base, child)
		if rp.fnAddr >= cp.fnAddr {
			return
		}
		*rp, *cp, root = *cp, *rp, child
	}
}

func rtLoadEmbeddedPCLN() *rtPCLNTable {
	start, end, entSz := rtPCLNStart(), rtPCLNEnd(), unsafe.Sizeof(pclnRawEntry{})
	if start == 0 || end <= start || int((end-start)/entSz) <= 0 {
		return &rtPCLNTable{}
	}
	rawCount := int((end - start) / entSz)
	entries, n := gcAllocNoScan(uintptr(rawCount)*entSz), 0
	for i := 0; i < rawCount; i++ {
		if e := *rtPCLNEntryAt(unsafe.Pointer(start), i); e.fnAddr != 0 && e.payload != nil {
			*rtPCLNEntryAt(entries, n) = e
			n++
		}
	}
	for i := n/2 - 1; i >= 0; i-- {
		rtPCLNSiftDown(entries, i, n)
	}
	for last := n - 1; last > 0; last-- {
		a, b := rtPCLNEntryAt(entries, 0), rtPCLNEntryAt(entries, last)
		*a, *b = *b, *a
		rtPCLNSiftDown(entries, 0, last)
	}
	out := 0
	for i := 0; i < n; i++ {
		if ei := *rtPCLNEntryAt(entries, i); out > 0 && ei.fnAddr == rtPCLNEntryAt(entries, out-1).fnAddr {
			if prev := rtPCLNEntryAt(entries, out-1); ei.fnSize > prev.fnSize {
				*prev = ei
			}
		} else {
			*rtPCLNEntryAt(entries, out) = ei
			out++
		}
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

//go:nosplit
func rtPCLNBSearch(tbl *rtPCLNTable, pc uintptr) *pclnRawEntry {
	if tbl == nil || tbl.entries == nil || tbl.count == 0 || pc == 0 {
		return nil
	}
	lo, hi := 0, tbl.count
	for lo < hi {
		if mid := int(uint(lo+hi) >> 1); rtPCLNEntryAt(tbl.entries, mid).fnAddr <= pc {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo > 0 {
		if e := rtPCLNEntryAt(tbl.entries, lo-1); (e.fnSize == 0 && pc == e.fnAddr) || (e.fnSize != 0 && pc >= e.fnAddr && pc < e.fnAddr+uintptr(e.fnSize)) {
			return e
		}
	}
	return nil
}

func rtPCLNFindEntry(pc uintptr) *pclnRawEntry { return rtPCLNBSearch(rtEnsurePCLNTable(), pc) }

func pclnReadULEB128(p uintptr) (uint64, uintptr) {
	var res uint64
	for shift := uint(0); ; shift += 7 {
		b := *(*byte)(unsafe.Pointer(p))
		p++
		res |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return res, p
		}
	}
}

func pclnReadU32(p uintptr) (uint32, uintptr) {
	v, next := pclnReadULEB128(p)
	return uint32(v), next
}

func pclnMakeString(p uintptr, n int) string {
	if n <= 0 || p == 0 {
		return ""
	}
	hdr := llgoString{ptr: (*byte)(unsafe.Pointer(p)), len: n}
	return *(*string)(unsafe.Pointer(&hdr))
}

func pclnReadString(p uintptr) (string, uintptr) {
	n, next := pclnReadULEB128(p)
	return pclnMakeString(next, int(n)), next + uintptr(n)
}

func pclnReadCString(p uintptr) string {
	n := uintptr(0)
	for *(*byte)(unsafe.Pointer(p + n)) != 0 {
		n++
	}
	return pclnMakeString(p, int(n))
}

func pclnSkipULEB128(p uintptr, count uint64) uintptr {
	for ; count > 0; count-- {
		_, p = pclnReadULEB128(p)
	}
	return p
}

func pclnSkipStrings(p uintptr, count uint64) uintptr {
	for ; count > 0; count-- {
		n, next := pclnReadULEB128(p)
		p = next + uintptr(n)
	}
	return p
}

func pclnStringAt(base uintptr, count, want uint64) string {
	if want >= count {
		return ""
	}
	s, _ := pclnReadString(pclnSkipStrings(base, want))
	return s
}

func pclnMixHash(k1, k2 uintptr) uintptr {
	h := uint64(k1) ^ (uint64(k2) * 0x9e3779b97f4a7c15)
	h = (h ^ (h >> 17)) * 0xbf58476d1ce4e5b9
	return uintptr(h ^ (h >> 31))
}

func pclnPageAlign(n uintptr) uintptr {
	pg := max(uintptr(osPageSize()), uintptr(4096))
	return (n + pg - 1) &^ (pg - 1)
}

// rtPCLNJoinStr interns (a + [sep] + b) in an off-heap osAllocPages arena
// keyed by (k1, k2) so Callers/FuncForPC never allocate on the Go GC heap.
func rtPCLNJoinStr(k1, k2 uintptr, a string, sep byte, b string) string {
	if len(a) == 0 {
		return b
	}
	rtPCLNStrLock.lock()
	if rtPCLNJoinTab == nil {
		rtPCLNJoinTab = osAllocPages(pclnPageAlign(uintptr(rtJoinHashSize) * unsafe.Sizeof(rtPCLNJoinEnt{})))
	}
	var target *rtPCLNJoinEnt
	if rtPCLNJoinTab != nil {
		base := pclnMixHash(k1, k2) & (rtJoinHashSize - 1)
		target = (*rtPCLNJoinEnt)(unsafe.Add(rtPCLNJoinTab, base*unsafe.Sizeof(rtPCLNJoinEnt{})))
		for probe := uintptr(0); probe < 16; probe++ {
			ent := (*rtPCLNJoinEnt)(unsafe.Add(rtPCLNJoinTab, ((base+probe)&(rtJoinHashSize-1))*unsafe.Sizeof(rtPCLNJoinEnt{})))
			if ent.k1 == k1 && ent.k2 == k2 {
				s := ent.str
				rtPCLNStrLock.unlock()
				return s
			}
			if ent.k1 == 0 {
				target = ent
				break
			}
		}
	}
	tot := uintptr(len(a) + len(b))
	if sep != 0 {
		tot++
	}
	if rtPCLNSlabPtr+tot > rtPCLNSlabEnd {
		sz := max(pclnPageAlign(tot), uintptr(65536))
		if p := osAllocPages(sz); p == nil {
			rtPCLNStrLock.unlock()
			return b
		} else {
			rtPCLNSlabPtr, rtPCLNSlabEnd = uintptr(p), uintptr(p)+sz
		}
	}
	dst, off := unsafe.Pointer(rtPCLNSlabPtr), uintptr(len(a))
	rtPCLNSlabPtr += tot
	memmove(dst, unsafe.Pointer(unsafe.StringData(a)), off)
	if sep != 0 {
		*(*byte)(unsafe.Add(dst, off)) = sep
		off++
	}
	if len(b) > 0 {
		memmove(unsafe.Add(dst, off), unsafe.Pointer(unsafe.StringData(b)), uintptr(len(b)))
	}
	str := pclnMakeString(uintptr(dst), int(tot))
	if target != nil {
		*target = rtPCLNJoinEnt{k1, k2, str}
	}
	rtPCLNStrLock.unlock()
	return str
}

func pclnResolveStr(slotAddr uintptr, depth int) string {
	p := unsafe.Pointer(slotAddr)
	rel := int32(uint32(*(*byte)(p)) | uint32(*(*byte)(unsafe.Add(p, 1)))<<8 | uint32(*(*byte)(unsafe.Add(p, 2)))<<16 | uint32(*(*byte)(unsafe.Add(p, 3)))<<24)
	if rel == 0 || depth > 4 {
		return ""
	}
	tgt := uintptr(int64(slotAddr) + int64(rel))
	tag := *(*byte)(unsafe.Pointer(tgt))
	if tag == 0 {
		return ""
	}
	if tag > 2 {
		return pclnReadCString(tgt)
	}
	pfx, sep := pclnResolveStr(tgt+1, depth+1), byte('.')
	if tag == 2 {
		if sep = '/'; pfx == "/" {
			sep = 0
		}
	}
	return rtPCLNJoinStr(tgt, 0, pfx, sep, pclnReadCString(tgt+5))
}

func pclnResolveAt(base, count uintptr, idx uint32) string {
	if uintptr(idx) >= count {
		return ""
	}
	return pclnResolveStr(base+uintptr(idx)*4, 0)
}

func pclnV2Name(p uintptr, need bool) (string, uintptr) {
	if *(*byte)(unsafe.Pointer(p))&1 == 0 {
		return pclnReadString(p + 1)
	}
	rest, next := pclnReadString(p + 5)
	if !need {
		return "", next
	}
	if pfx := pclnResolveStr(p+1, 0); len(rest) == 0 {
		return pfx, next
	} else {
		return rtPCLNJoinStr(p, 1, pfx, '.', rest), next
	}
}

func rtPCLNEntryName(e *pclnRawEntry) string {
	if e == nil || e.payload == nil {
		return ""
	}
	if e.flags&pclnFlagCompact != 0 {
		name, _ := pclnV2Name(uintptr(e.payload), true)
		return name
	}
	name, _ := pclnReadString(uintptr(e.payload))
	return name
}

func rtPCLNSymName(pc uintptr) string { return rtPCLNEntryName(rtPCLNFindEntry(pc)) }

func pclnScanLinesV2(p uintptr, numFiles, pcOff uint64, pcShift uint, needEnd bool) (initFile uint32, initLine int64, leafFile, leafLine uint32, hasLine bool, nextP uintptr) {
	var curPC, f0 uint64
	if *(*byte)(unsafe.Pointer(p)) == 0 {
		curPC, p = pclnReadULEB128(p + 1)
		curPC <<= pcShift
	}
	ln0, p := pclnReadULEB128(p)
	if numFiles > 1 {
		f0, p = pclnReadULEB128(p)
	}
	initFile, initLine = uint32(f0), int64(ln0)
	var lastLine [16]int32
	curFile, curLine, altFile, altLine := initFile, initLine, ^uint32(0), int64(0)
	if curFile < 16 {
		lastLine[curFile] = int32(curLine)
	}
	done := curPC > pcOff
	if !done {
		hasLine, leafFile, leafLine = true, initFile, uint32(initLine)
	}
	for !done || needEnd {
		op := *(*byte)(unsafe.Pointer(p))
		p++
		if op == 0 {
			break
		}
		if op <= 2 {
			var f uint32
			if op == 1 {
				f, p = pclnReadU32(p)
			}
			if !done {
				if curFile < 16 {
					lastLine[curFile] = int32(curLine)
				}
				if op == 2 {
					altFile, curFile, altLine, curLine = curFile, altFile, curLine, altLine
				} else {
					altFile, altLine, curFile, curLine = curFile, curLine, f, 0
					if curFile < 16 {
						curLine = int64(lastLine[curFile])
					}
				}
			}
			continue
		}
		steps, ld := uint64(0), int64(0)
		if op >= 0x20 {
			steps, ld = uint64((op-0x20)>>4)+1, int64((op-0x20)&15)-4
		} else {
			if steps = uint64(op-4) + 1; op == 3 {
				steps, p = pclnReadULEB128(p)
			}
			var zz uint64
			zz, p = pclnReadULEB128(p)
			ld = int64((zz >> 1) ^ -(zz & 1))
		}
		if !done {
			if nextPC := curPC + (steps << pcShift); nextPC > pcOff {
				done = true
			} else {
				curPC, curLine, leafFile, leafLine = nextPC, curLine+ld, curFile, uint32(curLine+ld)
			}
		}
	}
	return initFile, initLine, leafFile, leafLine, hasLine, p
}

func pclnV2Leaf(e *pclnRawEntry, pcOff uint64, needName, needInl bool) (hdr byte, pcShift uint, fnName string, filesBase, numFiles, inlBase, numInl, p uintptr, initFile uint32, initLine int64, leafFile string, leafLine int) {
	base := uintptr(e.payload)
	hdr = *(*byte)(unsafe.Pointer(base))
	if e.flags&pclnFlagPCShift2 != 0 {
		pcShift = 2
	}
	fnName, p = pclnV2Name(base, needName)
	nf, ni := uint64((hdr>>3)&3), uint64((hdr>>5)&3)
	if nf == 3 {
		nf, p = pclnReadULEB128(p)
	}
	filesBase, numFiles, p = p, uintptr(nf), p+uintptr(nf)*4
	if ni == 3 {
		ni, p = pclnReadULEB128(p)
	}
	inlBase, numInl, p = p, uintptr(ni), p+uintptr(ni)*4
	if hdr&2 == 0 {
		return
	}
	if hdr&0x80 != 0 {
		var ln uint64
		ln, p = pclnReadULEB128(p)
		initLine, leafFile, leafLine = int64(ln), pclnResolveAt(filesBase, numFiles, 0), int(ln)
		return
	}
	var lf, ll uint32
	var ok bool
	initFile, initLine, lf, ll, ok, p = pclnScanLinesV2(p, uint64(numFiles), pcOff, pcShift, needInl)
	if ok {
		leafFile, leafLine = pclnResolveAt(filesBase, numFiles, lf), int(ll)
	}
	return
}

func pclnDecodeInlV2(p uintptr, initFile uint32, initLine int64, pcOff uint64, pcShift uint, fnName, leafFile string, leafLine int, filesBase, numFiles, inlBase, numInl, fnAddr uintptr, out *[rtMaxInlineDepth]rtLogicalFrame) int {
	numNodes, p := pclnReadULEB128(p)
	var stackNodes [256]pclnInlNode
	nodesPtr, allocSz := unsafe.Pointer(&stackNodes[0]), uintptr(0)
	if numNodes > 256 {
		allocSz = pclnPageAlign(uintptr(numNodes) * unsafe.Sizeof(pclnInlNode{}))
		if nodesPtr = osAllocPages(allocSz); nodesPtr == nil {
			out[0] = rtLogicalFrame{name: fnName, file: leafFile, line: leafLine, entry: fnAddr}
			return 1
		}
	}
	curCF, prevCL := initFile, initLine
	for i := uint64(0); i < numNodes; i++ {
		tag := *(*byte)(unsafe.Pointer(p))
		p++
		par, nIdx, ld := int32(-1), uint32((tag>>2)&7), int64(tag&3)
		if pm := (tag >> 5) & 3; pm == 1 {
			par = int32(i) - 1
		} else if pm == 2 {
			var pv uint32
			pv, p = pclnReadU32(p)
			par = int32(pv)
		}
		if tag&0x80 == 0 {
			curCF, p = pclnReadU32(p)
		}
		if nIdx == 7 {
			nIdx, p = pclnReadU32(p)
		}
		if ld == 3 {
			var zz uint64
			zz, p = pclnReadULEB128(p)
			ld = int64((zz >> 1) ^ -(zz & 1))
		}
		prevCL += ld
		*(*pclnInlNode)(unsafe.Add(nodesPtr, uintptr(i)*unsafe.Sizeof(pclnInlNode{}))) = pclnInlNode{int32(i), par, nIdx, curCF, uint32(prevCL)}
	}
	numRanges, p := pclnReadULEB128(p)
	var prevHi uint64
	prevNid, matched := int32(-1), int32(-1)
	for i := uint64(0); i < numRanges; i++ {
		op := *(*byte)(unsafe.Pointer(p))
		p++
		var gap, rlen uint64
		nid := prevNid
		if op < 0x80 {
			nid, gap, rlen = prevNid+int32(op>>6), uint64((op>>3)&7), uint64(op&7)+1
		} else {
			if op < 0xfd {
				gap, rlen = uint64((op-0x80)>>3), uint64(op&7)+1
			} else {
				gap, p = pclnReadULEB128(p)
				rlen, p = pclnReadULEB128(p)
			}
			if op == 0xfe {
				nid = prevNid + 1
			} else if op != 0xfd {
				var nv uint32
				nv, p = pclnReadU32(p)
				nid = int32(nv)
			}
		}
		lo := prevHi + gap
		prevHi, prevNid = lo+rlen, nid
		if pcOff < (prevHi << pcShift) {
			if pcOff >= (lo<<pcShift) && nid >= 0 && uint64(nid) < numNodes {
				matched = nid
			}
			break
		}
	}
	count, curFile, curLine := 0, leafFile, leafLine
	for cur := matched; cur >= 0 && uint64(cur) < numNodes && count < rtMaxInlineDepth-1; {
		nd := (*pclnInlNode)(unsafe.Add(nodesPtr, uintptr(cur)*unsafe.Sizeof(pclnInlNode{})))
		out[count] = rtLogicalFrame{name: pclnResolveAt(inlBase, numInl, nd.nameIdx), file: curFile, line: curLine, entry: fnAddr, isInl: true}
		count++
		curFile, curLine = pclnResolveAt(filesBase, numFiles, nd.callFileIdx), int(nd.cLine)
		if nd.parent >= cur {
			break
		}
		cur = nd.parent
	}
	out[count] = rtLogicalFrame{name: fnName, file: curFile, line: curLine, entry: fnAddr}
	if allocSz > 0 {
		osFreePages(nodesPtr, allocSz)
	}
	return count + 1
}

func pclnReadV1Range(p uintptr, idx int32) pclnInlNode {
	nIdx, p := pclnReadU32(p)
	cfIdx, p := pclnReadU32(p)
	cLn, p := pclnReadU32(p)
	parP1, _ := pclnReadU32(p)
	return pclnInlNode{idx, int32(parP1) - 1, nIdx, cfIdx, cLn}
}

func rtPCLNExpandAt(e *pclnRawEntry, queryPC uintptr, out *[rtMaxInlineDepth]rtLogicalFrame) int {
	if e == nil || e.payload == nil || queryPC < e.fnAddr {
		return 0
	}
	pcOff := uint64(queryPC - e.fnAddr)
	if e.flags&pclnFlagCompact != 0 {
		hdr, pcShift, fnName, filesBase, numFiles, inlBase, numInl, p, initFile, initLine, leafFile, leafLine := pclnV2Leaf(e, pcOff, true, true)
		if hdr&4 == 0 {
			out[0] = rtLogicalFrame{name: fnName, file: leafFile, line: leafLine, entry: e.fnAddr}
			return 1
		}
		return pclnDecodeInlV2(p, initFile, initLine, pcOff, pcShift, fnName, leafFile, leafLine, filesBase, numFiles, inlBase, numInl, e.fnAddr, out)
	}
	fnName, p := pclnReadString(uintptr(e.payload))
	numFiles, filesBase := pclnReadULEB128(p)
	numLines, p := pclnReadULEB128(pclnSkipStrings(filesBase, numFiles))
	curPC, lf, ll := uint64(0), ^uint64(0), uint64(0)
	for i := uint64(0); i < numLines; i++ {
		delta, p1 := pclnReadULEB128(p)
		if curPC += delta; curPC > pcOff {
			p = pclnSkipULEB128(p1, 2+(numLines-1-i)*3)
			break
		}
		lf, p1 = pclnReadULEB128(p1)
		ll, p = pclnReadULEB128(p1)
	}
	leafFile := pclnStringAt(filesBase, numFiles, lf)
	numInlNames, inlNamesBase := pclnReadULEB128(p)
	numInlRanges, rangesBase := pclnReadULEB128(pclnSkipStrings(inlNamesBase, numInlNames))
	p = rangesBase
	var matched [rtMaxInlineDepth]pclnInlNode
	mCount := 0
	for i := uint64(0); i < numInlRanges; i++ {
		sOff, p1 := pclnReadULEB128(p)
		eOff, p2 := pclnReadULEB128(p1)
		if pcOff >= sOff && pcOff < eOff && mCount < rtMaxInlineDepth {
			matched[mCount] = pclnReadV1Range(p2, int32(i))
			mCount++
		}
		p = pclnSkipULEB128(p2, 4)
	}
	if mCount == 0 {
		out[0] = rtLogicalFrame{name: fnName, file: leafFile, line: int(ll), entry: e.fnAddr}
		return 1
	}
	deepest, deepestDepth := 0, -1
	for j := 0; j < mCount; j++ {
		d, prev := 0, matched[j].idx
		for cur := matched[j].parent; cur >= 0 && cur < prev && uint64(cur) < numInlRanges && d < rtMaxInlineDepth; d++ {
			prev, cur = cur, pclnReadV1Range(pclnSkipULEB128(rangesBase, uint64(cur)*6+2), cur).parent
		}
		if d > deepestDepth {
			deepestDepth, deepest = d, j
		}
	}
	count, curFile, curLine, r := 0, leafFile, int(ll), matched[deepest]
	for count < rtMaxInlineDepth-1 {
		out[count] = rtLogicalFrame{name: pclnStringAt(inlNamesBase, numInlNames, uint64(r.nameIdx)), file: curFile, line: curLine, entry: e.fnAddr, isInl: true}
		count++
		curFile, curLine = pclnStringAt(filesBase, numFiles, uint64(r.callFileIdx)), int(r.cLine)
		if r.parent < 0 || r.parent >= r.idx || uint64(r.parent) >= numInlRanges {
			break
		}
		r = pclnReadV1Range(pclnSkipULEB128(rangesBase, uint64(r.parent)*6+2), r.parent)
	}
	out[count] = rtLogicalFrame{name: fnName, file: curFile, line: curLine, entry: e.fnAddr}
	return count + 1
}

func rtGoexitVirtPC() uintptr { return uintptr(unsafe.Pointer(&rtGoexitVirt)) }

func rtLookupVirtFrame(pc uintptr) *rtVirtFrame {
	if pc == uintptr(unsafe.Pointer(&rtGoexitVirt)) {
		return &rtGoexitVirt
	}
	base, stride, n := uintptr(unsafe.Pointer(&rtVirtPool[0])), unsafe.Sizeof(rtVirtFrame{}), uintptr(rtAtomicLoad32(&rtVirtCount))
	if n == 0 || pc < base || pc >= base+n*stride || (pc-base)%stride != 0 {
		return nil
	}
	return (*rtVirtFrame)(unsafe.Pointer(pc))
}

func rtInternVirtFrame(physPC uintptr, depth uint32, lf rtLogicalFrame) uintptr {
	slot := uint32(pclnMixHash(physPC, uintptr(depth))) & (rtVirtHashSize - 1)
	rtVirtLock.lock()
	for v := rtVirtHash[slot]; v != 0; v = rtVirtHash[slot] {
		if vf := &rtVirtPool[v-1]; vf.physPC == physPC && vf.depth == depth {
			rtVirtLock.unlock()
			return uintptr(unsafe.Pointer(vf))
		}
		slot = (slot + 1) & (rtVirtHashSize - 1)
	}
	n := rtVirtCount
	if n >= rtVirtPoolSize {
		rtVirtLock.unlock()
		return physPC
	}
	fn, vf := &rtVirtFuncs[n], &rtVirtPool[n]
	fn.name, fn.entry = lf.name, lf.entry
	*vf, rtVirtHash[slot] = rtVirtFrame{physPC, lf.entry, depth, lf.file, lf.line, fn}, uint16(n+1)
	rtAtomicStore32(&rtVirtCount, n+1)
	rtVirtLock.unlock()
	return uintptr(unsafe.Pointer(vf))
}

func rtIsSkipLogicalFunc(name string) bool {
	switch name {
	case "runtime.rtRuntimeErrorPanic", "runtime.checkNil", "runtime.checkBounds", "runtime.checkSliceBounds", "runtime.panicdivide", "runtime.panicshift",
		"runtime.panicSliceConvert", "runtime.panicunsafeslicelen", "runtime.panicunsafeslicenilptr", "runtime.panicunsafestringlen", "runtime.panicunsafestringnilptr",
		"runtime.ehBacktrace", "runtime.ehBacktraceCallback", "runtime.ehRaisePanicVal", "runtime.ehRaiseFaultVal", "runtime.rtPanicFault", "runtime.rtCapturePanicStack", "__llgo_rt_capture_panic_stack":
		return true
	}
	n := len(name)
	return (n > 12 && name[n-12:] == "$deferUnwind") || (n > 13 && name[n-13:] == "$resumeUnwind")
}

//go:nosplit
func rtPCLNEntryAddrNoAlloc(pc uintptr) uintptr {
	if pc != 0 && rtAtomicLoad32(&rtPCLNInitState) == 2 {
		if e := rtPCLNBSearch((*rtPCLNTable)(rtAtomicLoadPtr(&rtPCLNTablePtr)), pc); e != nil {
			return e.fnAddr
		}
	}
	return 0
}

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
	if e := rtPCLNFindEntry(pc); e != nil && e.payload != nil && pc >= e.fnAddr {
		if e.flags&pclnFlagCompact != 0 {
			_, _, _, _, _, _, _, _, _, _, file, line = pclnV2Leaf(e, uint64(pc-e.fnAddr), false, false)
		} else if out := [rtMaxInlineDepth]rtLogicalFrame{}; rtPCLNExpandAt(e, pc, &out) > 0 {
			file, line = out[0].file, out[0].line
		}
		rtStorePCFileLine(pc, e.fnAddr, file, line)
	}
	return file, line
}
