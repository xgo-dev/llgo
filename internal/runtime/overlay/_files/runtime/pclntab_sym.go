//go:build llgo && !wasm && (!freestanding || ((darwin || linux || windows) && !embedded))

package runtime

import "unsafe"

// Core linked .llgo_pcln table reader and off-heap string intern cache shared
// by full runtime builds and native freestanding builds (darwin/linux/windows).

const (
	pclnFlagSkip         uint32 = 1 << 0
	pclnFlagMainEntry    uint32 = 1 << 1
	pclnFlagCompact      uint32 = 1 << 2
	pclnFlagPCShift2     uint32 = 1 << 3
	pclnFlagWrapper      uint32 = 1 << 4
	pclnFlagCoroBoundary uint32 = 1 << 5
	pclnFlagOutline      uint32 = 1 << 6
	pclnFlagCompactV4    uint32 = 1 << 7

	pclnFnSizeMask uint32 = 0x00ffffff
	pclnFlagsShift        = 24

	pclnLoadPolicyLazy       uint32 = 0
	pclnLoadPolicyRequired   uint32 = 1
	pclnLoadPolicyBackground uint32 = 2
	pclnLoadPolicyNone       uint32 = 3

	rtJoinHashSize = 8192
)

type (
	pclnDiskEntry struct {
		fnRel, payRel int32
		sizeAndFlags  uint32
	}
	pclnRawEntry struct {
		fnAddr        uintptr
		payload       unsafe.Pointer
		fnSize, flags uint32
	}
	rtPCLNTable struct {
		entries unsafe.Pointer
		count   int
	}
	rtPCLNJoinEnt struct {
		k1, k2 uintptr
		str    string
	}
)

var (
	rtPCLNTablePtr   unsafe.Pointer
	rtPCLNInitState  uint32
	rtPCLNLoadPolicy uint32

	rtPCLNStrLock rtMutex
	rtPCLNJoinTab unsafe.Pointer
	rtPCLNSlabPtr uintptr
	rtPCLNSlabEnd uintptr
)

//go:nosplit
//go:norace
func rtPCLNEntryAt(base unsafe.Pointer, idx int) *pclnRawEntry {
	return (*pclnRawEntry)(unsafe.Add(base, uintptr(idx)*unsafe.Sizeof(pclnRawEntry{})))
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtPCLNDecodeDiskEntry(slotAddr uintptr) (pclnRawEntry, bool) {
	de := (*pclnDiskEntry)(unsafe.Pointer(slotAddr))
	if de.fnRel == 0 || de.payRel == 0 {
		return pclnRawEntry{}, false
	}
	fnAddr := uintptr(int64(slotAddr) + int64(de.fnRel))
	payAddr := uintptr(int64(slotAddr+4) + int64(de.payRel))
	if fnAddr == 0 || payAddr == 0 {
		return pclnRawEntry{}, false
	}
	return pclnRawEntry{
		fnAddr:  fnAddr,
		payload: unsafe.Pointer(payAddr),
		fnSize:  de.sizeAndFlags & pclnFnSizeMask,
		flags:   de.sizeAndFlags >> pclnFlagsShift,
	}, true
}

//go:nosplit
func pclnShadeStr(s string) {
	if s != "" {
		gcShade(unsafe.Pointer(unsafe.StringData(s)))
	}
}

//go:nosplit
func pclnScanSymRoots() {
	if raw := rtAtomicLoadPtr(&rtPCLNTablePtr); raw != nil {
		gcShade(raw)
		if tbl := (*rtPCLNTable)(raw); tbl.entries != nil && tbl.count > 0 {
			gcShade(tbl.entries)
		}
	}
}

//go:noinline
//go:nosplit
//go:norace
func rtPCLNStart() uintptr { return 0 }

//go:noinline
//go:nosplit
//go:norace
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
	start, end := rtPCLNStart(), rtPCLNEnd()
	diskSz, rawSz := unsafe.Sizeof(pclnDiskEntry{}), unsafe.Sizeof(pclnRawEntry{})
	if start == 0 || end <= start || int((end-start)/diskSz) <= 0 {
		return &rtPCLNTable{}
	}
	rawCount := int((end - start) / diskSz)
	entries, n := gcAllocNoScan(uintptr(rawCount)*rawSz), 0
	for i := 0; i < rawCount; i++ {
		if e, ok := rtPCLNDecodeDiskEntry(start + uintptr(i)*diskSz); ok {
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
	if rtAtomicLoad32(&rtPCLNLoadPolicy) == pclnLoadPolicyNone {
		tbl = &rtPCLNTable{}
	} else {
		tbl = rtPCLNLoadExternal()
		if tbl == nil {
			tbl = rtLoadEmbeddedPCLN()
		}
	}
	atomicStorePointer(&rtPCLNTablePtr, unsafe.Pointer(tbl))
	rtAtomicStore32(&rtPCLNInitState, 2)
	osFutexWake(&rtPCLNInitState, 1<<20)
	return tbl
}

//go:nosplit
//go:norace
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

func pclnMakeString(p uintptr, n int) string {
	if n <= 0 || p == 0 {
		return ""
	}
	hdr := llgoString{ptr: (*byte)(unsafe.Pointer(p)), len: n}
	return *(*string)(unsafe.Pointer(&hdr))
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

func rtPCLNLookupIntern(k1, k2 uintptr) (string, bool) {
	rtPCLNStrLock.lock()
	if rtPCLNJoinTab != nil {
		base := pclnMixHash(k1, k2) & (rtJoinHashSize - 1)
		for probe := uintptr(0); probe < 16; probe++ {
			ent := (*rtPCLNJoinEnt)(unsafe.Add(rtPCLNJoinTab, ((base+probe)&(rtJoinHashSize-1))*unsafe.Sizeof(rtPCLNJoinEnt{})))
			if ent.k1 == k1 && ent.k2 == k2 {
				s := ent.str
				rtPCLNStrLock.unlock()
				return s, true
			}
			if ent.k1 == 0 {
				break
			}
		}
	}
	rtPCLNStrLock.unlock()
	return "", false
}

// rtPCLNInternBuf interns buf[:n] in an off-heap osAllocPages arena keyed by
// (k1, k2) so Callers/FuncForPC never allocate on the Go GC heap.
func rtPCLNInternBuf(k1, k2 uintptr, buf *[pclnStrBufCap]byte, n int) string {
	if n <= 0 {
		return ""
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
	tot := uintptr(n)
	if rtPCLNSlabPtr+tot > rtPCLNSlabEnd {
		sz := max(pclnPageAlign(tot), uintptr(65536))
		if p := osAllocPages(sz); p == nil {
			rtPCLNStrLock.unlock()
			return ""
		} else {
			rtPCLNSlabPtr, rtPCLNSlabEnd = uintptr(p), uintptr(p)+sz
		}
	}
	dst := unsafe.Pointer(rtPCLNSlabPtr)
	rtPCLNSlabPtr += tot
	memmove(dst, unsafe.Pointer(buf), tot)
	str := pclnMakeString(uintptr(dst), n)
	if target != nil {
		*target = rtPCLNJoinEnt{k1, k2, str}
	}
	rtPCLNStrLock.unlock()
	return str
}

func rtPCLNInternPool(poolAddr uintptr, idx uint64) string {
	if poolAddr == 0 {
		return ""
	}
	k2 := uintptr(idx) + 1
	if s, ok := rtPCLNLookupIntern(poolAddr, k2); ok {
		return s
	}
	var buf [pclnStrBufCap]byte
	n := pclnPoolGet(&buf, poolAddr, idx)
	return rtPCLNInternBuf(poolAddr, k2, &buf, n)
}

func rtPCLNInternFuncName(payBase uintptr) string {
	if payBase == 0 {
		return ""
	}
	if s, ok := rtPCLNLookupIntern(payBase, 0); ok {
		return s
	}
	var buf [pclnStrBufCap]byte
	n := pclnFormatFuncName(&buf, payBase)
	return rtPCLNInternBuf(payBase, 0, &buf, n)
}

func rtPCLNInternFrameName(ref *pclnFrameRef) string {
	if !ref.isInl {
		return rtPCLNInternFuncName(ref.payBase)
	}
	entryAddr, tag, restPtr, ok := pclnInlEntryAt(ref.inlsBase, ref.numInl, ref.inlAllPool, ref.inlNameIdx)
	if !ok {
		return ""
	}
	if tag&1 == 0 {
		return rtPCLNInternPool(ref.poolAddr, tag>>1)
	}
	if s, hit := rtPCLNLookupIntern(entryAddr, 0); hit {
		return s
	}
	var buf [pclnStrBufCap]byte
	n := pclnFormatInlEntry(&buf, ref.poolAddr, tag, restPtr)
	return rtPCLNInternBuf(entryAddr, 0, &buf, n)
}

func rtPCLNInternFrameFile(ref *pclnFrameRef) string {
	if ref.fileIdx == ^uint32(0) {
		return ""
	}
	pIdx, ok := pclnFilePoolIdxAt(ref.filesBase, ref.numFiles, ref.fileIdx)
	if !ok {
		return ""
	}
	return rtPCLNInternPool(ref.poolAddr, pIdx)
}

func rtPCLNEntryName(e *pclnRawEntry) string {
	if e == nil || e.payload == nil || e.flags&(pclnFlagCompact|pclnFlagCompactV4) != (pclnFlagCompact|pclnFlagCompactV4) {
		return ""
	}
	return rtPCLNInternFuncName(uintptr(e.payload))
}

func rtPCLNSymName(pc uintptr) string { return rtPCLNEntryName(rtPCLNFindEntry(pc)) }

func rtPCLNIsWrapperPC(pc uintptr) bool {
	if pc == 0 {
		return false
	}
	qpc := pc
	if qpc > 1 {
		qpc--
	}
	e := rtPCLNFindEntry(qpc)
	return e != nil && (e.flags&pclnFlagWrapper) != 0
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
