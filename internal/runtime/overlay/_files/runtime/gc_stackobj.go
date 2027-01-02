//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Demand-scanned stack-object registry for address-taken stack allocas whose
// ShadowFrame.Ranges entries carry the low tag bit (uintptr(rtti) | 1).
//
// During STW root scanning, each shadow frame registers its demand-tagged
// stack ranges here rather than scanning them unconditionally. Whenever
// gcShade encounters a non-heap pointer falling inside [base, base+size), the
// matching stack object is marked and queued onto an iterative unmanaged
// worklist drained by gcDrainMarkStack (zero recursion, zero Go-heap
// allocation). All globals are prefixed with `gcStackObj` so lower's
// isGCTrackedGlobal excludes them from automatic strong-root scanning.

type gcStackObjEntry struct {
	base   uintptr
	size   uintptr
	rt     *rtABIType
	marked uint8
}

var (
	gcStackObjBoot    [gcStackObjBootLen]gcStackObjEntry
	gcStackObjPtr     *gcStackObjEntry
	gcStackObjLen     uintptr
	gcStackObjCap     uintptr
	gcStackObjOSB     uintptr
	gcStackObjMinAddr uintptr
	gcStackObjMaxAddr uintptr

	gcStackObjWorkBoot [gcStackObjWorkBootLen]uint32
	gcStackObjWorkPtr  *uint32
	gcStackObjWorkLen  uintptr
	gcStackObjWorkCap  uintptr
	gcStackObjWorkOSB  uintptr
)

//go:nosplit
func gcMulNoOverflow(a, b uintptr) (uintptr, bool) {
	const halfBits = unsafe.Sizeof(uintptr(0)) * 4
	const halfMask = (uintptr(1) << halfBits) - 1
	ah := a >> halfBits
	bh := b >> halfBits
	if ah != 0 && bh != 0 {
		return 0, false
	}
	al := a & halfMask
	bl := b & halfMask
	mid := ah*bl + bh*al
	if mid > halfMask {
		return 0, false
	}
	lo := al * bl
	hi := mid << halfBits
	prod := lo + hi
	if prod < lo {
		return 0, false
	}
	return prod, true
}

// gcGrowUnmanagedTable doubles an unmanaged runtime table using only
// shift/multiply arithmetic (no integer division) so NoUnwind callers such as
// gcWriteBarrierRange -> gcShade -> gcShadeStackObject stay unwind-free.
//
//go:nosplit
func gcGrowUnmanagedTable(curPtr unsafe.Pointer, curLen, curCap, curOSB, entrySz uintptr) (newPtr unsafe.Pointer, newCap, newOSB uintptr, oldPtr unsafe.Pointer, oldOSB uintptr) {
	if entrySz == 0 {
		rtOOM()
	}
	newCap = curCap << 1
	if newCap == 0 {
		newCap = 64
	}
	if newCap <= curCap {
		rtOOM()
	}
	reqBytes, mulOK := gcMulNoOverflow(newCap, entrySz)
	if !mulOK {
		rtOOM()
	}
	newBytes, ok := gcAlignPage(reqBytes)
	if !ok {
		rtOOM()
	}
	for {
		nextCap := newCap << 1
		if nextCap <= newCap {
			break
		}
		nextBytes, fitOK := gcMulNoOverflow(nextCap, entrySz)
		if !fitOK || nextBytes > newBytes {
			break
		}
		newCap = nextCap
	}
	newPtr = osAllocPages(newBytes)
	if newPtr == nil {
		rtOOM()
	}
	if curLen > 0 {
		copyBytes, copyOK := gcMulNoOverflow(curLen, entrySz)
		if !copyOK || copyBytes > newBytes {
			rtOOM()
		}
		memmove(newPtr, curPtr, copyBytes)
	}
	if curOSB > 0 {
		oldPtr = curPtr
		oldOSB = curOSB
	}
	return newPtr, newCap, newBytes, oldPtr, oldOSB
}

//go:nosplit
func gcStackObjEntryAt(i uintptr) *gcStackObjEntry {
	return (*gcStackObjEntry)(unsafe.Add(unsafe.Pointer(gcStackObjPtr), i*unsafe.Sizeof(gcStackObjEntry{})))
}

//go:nosplit
func gcStackObjWorkAt(i uintptr) *uint32 {
	return (*uint32)(unsafe.Add(unsafe.Pointer(gcStackObjWorkPtr), i*unsafe.Sizeof(uint32(0))))
}

//go:nosplit
func gcStackObjReset() {
	gcStackObjLen = 0
	gcStackObjWorkLen = 0
	gcStackObjMinAddr = ^uintptr(0)
	gcStackObjMaxAddr = 0
}

//go:nosplit
//go:nowritebarrierrec
func gcStackObjRegister(base unsafe.Pointer, rt *rtABIType) {
	if base == nil || rt == nil || rt.size == 0 || rt.ptrBytes == 0 {
		return
	}
	if gcStackObjPtr == nil {
		gcStackObjPtr = &gcStackObjBoot[0]
		gcStackObjCap = uintptr(len(gcStackObjBoot))
	}
	if gcStackObjLen >= gcStackObjCap {
		var oldBuf unsafe.Pointer
		var oldBytes uintptr
		var nb unsafe.Pointer
		nb, gcStackObjCap, gcStackObjOSB, oldBuf, oldBytes = gcGrowUnmanagedTable(
			unsafe.Pointer(gcStackObjPtr), gcStackObjLen, gcStackObjCap, gcStackObjOSB, unsafe.Sizeof(gcStackObjEntry{}))
		gcStackObjPtr = (*gcStackObjEntry)(nb)
		if oldBuf != nil {
			osFreePages(oldBuf, oldBytes)
		}
	}
	e := gcStackObjEntryAt(gcStackObjLen)
	e.base = uintptr(base)
	e.size = rt.size
	e.rt = rt
	e.marked = 0
	gcStackObjLen++
}

//go:nosplit
func gcStackObjLess(i, j uintptr) bool {
	a := gcStackObjEntryAt(i)
	b := gcStackObjEntryAt(j)
	if a.base != b.base {
		return a.base < b.base
	}
	return a.size > b.size
}

//go:nosplit
//go:nowritebarrierrec
func gcStackObjSwap(i, j uintptr) {
	a := gcStackObjEntryAt(i)
	b := gcStackObjEntryAt(j)
	tmp := *a
	*a = *b
	*b = tmp
}

//go:nosplit
//go:nowritebarrierrec
func gcStackObjSiftDown(root, end uintptr) {
	for {
		child := (root << 1) + 1
		if child >= end {
			return
		}
		if child+1 < end && gcStackObjLess(child, child+1) {
			child++
		}
		if !gcStackObjLess(root, child) {
			return
		}
		gcStackObjSwap(root, child)
		root = child
	}
}

// gcStackObjFinalize sorts all registered demand-tagged stack objects by base
// address (largest size first on ties) via in-place division-free heapsort,
// deduplicates duplicate/nested entries in one linear pass, and computes
// [gcStackObjMinAddr, gcStackObjMaxAddr) for O(log n) lookup in gcShadeStackObject.
//
//go:nosplit
//go:nowritebarrierrec
func gcStackObjFinalize() {
	n := gcStackObjLen
	if n == 0 {
		gcStackObjMinAddr = ^uintptr(0)
		gcStackObjMaxAddr = 0
		return
	}
	if n > 1 {
		for start := n >> 1; start > 0; {
			start--
			gcStackObjSiftDown(start, n)
		}
		for end := n; end > 1; {
			end--
			gcStackObjSwap(0, end)
			gcStackObjSiftDown(0, end)
		}
	}
	w := uintptr(0)
	maxAddr := uintptr(0)
	for r := uintptr(0); r < n; r++ {
		cur := *gcStackObjEntryAt(r)
		if w > 0 {
			prev := gcStackObjEntryAt(w - 1)
			if cur.base == prev.base {
				continue
			}
			if cur.base >= prev.base && cur.base-prev.base < prev.size &&
				cur.base+cur.size <= prev.base+prev.size {
				continue
			}
		}
		if w != r {
			*gcStackObjEntryAt(w) = cur
		}
		if end := cur.base + cur.size; end > maxAddr {
			maxAddr = end
		}
		w++
	}
	gcStackObjLen = w
	gcStackObjMinAddr = gcStackObjEntryAt(0).base
	gcStackObjMaxAddr = maxAddr
}

// gcCollectAllStackObjs pre-registers and finalizes all demand-tagged stack
// objects across all Ms, goroutines, external threads, and callback chains
// before STW root shading begins.
//
//go:nosplit
func gcCollectAllStackObjs() {
	gcStackObjReset()
	scannedAnyM := false
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if t := mp.tls; t != nil {
			gcCollectShadowStackObjs(t.gcFrame)
			if t.curG != nil {
				gp := (*gcGPrefix)(t.curG)
				if gp.gcFrame != nil && gp.gcFrame != t.gcFrame {
					gcCollectShadowStackObjs(gp.gcFrame)
				}
			}
		}
		scannedAnyM = true
	}
	if !scannedAnyM {
		gcCollectShadowStackObjs(gTLS.gcFrame)
		if gTLS.curG != nil {
			gp := (*gcGPrefix)(gTLS.curG)
			if gp.gcFrame != nil && gp.gcFrame != gTLS.gcFrame {
				gcCollectShadowStackObjs(gp.gcFrame)
			}
		}
	}
	gcCollectSchedStackObjs()
	gcCollectOSStackObjs()
	gcStackObjFinalize()
}

//go:nosplit
//go:nowritebarrierrec
func gcStackObjWorkPush(idx uint32) {
	if gcStackObjWorkPtr == nil {
		gcStackObjWorkPtr = &gcStackObjWorkBoot[0]
		gcStackObjWorkCap = uintptr(len(gcStackObjWorkBoot))
	}
	if gcStackObjWorkLen >= gcStackObjWorkCap {
		var oldBuf unsafe.Pointer
		var oldBytes uintptr
		var nb unsafe.Pointer
		nb, gcStackObjWorkCap, gcStackObjWorkOSB, oldBuf, oldBytes = gcGrowUnmanagedTable(
			unsafe.Pointer(gcStackObjWorkPtr), gcStackObjWorkLen, gcStackObjWorkCap, gcStackObjWorkOSB, unsafe.Sizeof(uint32(0)))
		gcStackObjWorkPtr = (*uint32)(nb)
		if oldBuf != nil {
			osFreePages(oldBuf, oldBytes)
		}
	}
	*gcStackObjWorkAt(gcStackObjWorkLen) = idx
	gcStackObjWorkLen++
}

// gcFindStackObject resolves ptr to its demand-tagged stack-object table index
// in [0, gcStackObjLen) without mutating formal mark bits or worklists.
//
//go:nosplit
//go:nowritebarrierrec
func gcFindStackObject(ptr unsafe.Pointer) (uintptr, bool) {
	if gcStackObjLen == 0 || ptr == nil {
		return 0, false
	}
	addr := uintptr(ptr)
	if addr < gcStackObjMinAddr || addr >= gcStackObjMaxAddr {
		return 0, false
	}
	lo := uintptr(0)
	hi := gcStackObjLen
	for lo < hi {
		mid := lo + ((hi - lo) >> 1)
		if gcStackObjEntryAt(mid).base <= addr {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return 0, false
	}
	idx := lo - 1
	e := gcStackObjEntryAt(idx)
	if addr-e.base < e.size {
		return idx, true
	}
	return 0, false
}

//go:nosplit
func gcShadeStackObject(ptr unsafe.Pointer) {
	idx, ok := gcFindStackObject(ptr)
	if !ok {
		return
	}
	e := gcStackObjEntryAt(idx)
	if e.marked == 0 {
		e.marked = 1
		gcStackObjWorkPush(uint32(idx))
	}
}

//go:nosplit
func gcDrainStackObjects() bool {
	if gcStackObjWorkLen == 0 {
		return false
	}
	for gcStackObjWorkLen > 0 {
		gcStackObjWorkLen--
		idx := *gcStackObjWorkAt(gcStackObjWorkLen)
		e := gcStackObjEntryAt(uintptr(idx))
		rt := e.rt
		if rt == nil || rt.ptrBytes == 0 {
			continue
		}
		if rt.gcData != nil {
			gcScanMaskWords(unsafe.Pointer(e.base), rt.ptrBytes, rt.gcData, 0)
		} else {
			gcShadeRangeWords(unsafe.Pointer(e.base), rt.ptrBytes)
		}
	}
	return true
}

//go:nosplit
func gcCollectShadowStackObjs(top *shadowFrame) {
	hdrSz := unsafe.Sizeof(shadowFrame{})
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	rangeSz := 2 * ptrSz
	for f := top; f != nil; f = f.prev {
		if f.nranges == 0 {
			continue
		}
		rangesBase := unsafe.Add(unsafe.Pointer(f), hdrSz+uintptr(f.nslots)*ptrSz)
		for i := uintptr(0); i < uintptr(f.nranges); i++ {
			rr := unsafe.Add(rangesBase, i*rangeSz)
			base := *(*unsafe.Pointer)(rr)
			rtti := *(*unsafe.Pointer)(unsafe.Add(rr, ptrSz))
			if base == nil || rtti == nil || (uintptr(rtti)&1) == 0 {
				continue
			}
			rt := (*rtABIType)(unsafe.Pointer(uintptr(rtti) &^ 1))
			gcStackObjRegister(base, rt)
		}
	}
}
