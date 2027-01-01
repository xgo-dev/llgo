//go:build llgo && (!freestanding || ((darwin || linux || windows) && !embedded && !wasm))

package runtime

import "unsafe"

// Core linked .llgo_pcln table reader and symbol-name decoder shared by full
// runtime builds and native freestanding builds (darwin/linux/windows), so
// panic/recover and low-level fault handling can identify frames even in
// programs that do not import package runtime.

const (
	pclnFlagSkip         uint32 = 1 << 0
	pclnFlagMainEntry    uint32 = 1 << 1
	pclnFlagCompact      uint32 = 1 << 2
	pclnFlagPCShift2     uint32 = 1 << 3
	pclnFlagWrapper      uint32 = 1 << 4
	pclnFlagCoroBoundary uint32 = 1 << 5
	pclnFlagOutline      uint32 = 1 << 6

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
func rtPCLNEntryAt(base unsafe.Pointer, idx int) *pclnRawEntry {
	return (*pclnRawEntry)(unsafe.Add(base, uintptr(idx)*unsafe.Sizeof(pclnRawEntry{})))
}

//go:nosplit
//go:nowritebarrierrec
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
