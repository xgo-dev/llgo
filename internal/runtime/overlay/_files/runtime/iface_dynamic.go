//go:build llgo

package runtime

import "unsafe"

// Reflect / RTTI dynamic offset registry, dynamic interface method offset
// registration, and dynamic ITab closure-context registry supporting
// runtime-constructed types (e.g. reflectx / ixgo) across 64-bit native,
// 32-bit native, and WebAssembly targets without fixed slot ceilings.
//
// Offset encoding:
//   - off == 0: nil
//   - off > 0 && (off & (1<<30)) != 0: dynamic reflect offset registered via rtReflectAddOff
//   - off > 0 && (off & (1<<29)) != 0: indirect pointer slot at base + (off & ((1<<29)-1))
//   - off > 0 && (off & (1<<28)) != 0: dynamic method closure registered via rtReflectAddDynamicMethodOff
//   - otherwise: direct byte offset base + off (used for embedded abi.Name payloads)

const (
	reflectOffDynamicTag    int32 = 1 << 30
	reflectOffIndexMask     int32 = reflectOffDynamicTag - 1
	reflectOffIndirTag      int32 = 1 << 29
	reflectOffIndirMask     int32 = reflectOffIndirTag - 1
	reflectOffDynMethodTag  int32 = 1 << 28
	reflectOffDynMethodMask int32 = reflectOffDynMethodTag - 1
	reflectOffInitCap       int32 = 16

	itabFlagHasCtx uint32 = 1

	rtItabWordSize       = unsafe.Sizeof(uintptr(0))
	rtItabFlagsOffset    = 2*rtItabWordSize + 4
	rtItabFunOffset      = unsafe.Offsetof(rtABIITab{}.fun)
	rtItabHasInlineFlags = rtItabFunOffset >= rtItabFlagsOffset+4
)

type rtDynMethodSetEnt struct {
	clo  uintptr
	ftyp *rtABIFuncType
}

type rtDynMethodSetSnap struct {
	mask uintptr
	data unsafe.Pointer // [mask+1]rtDynMethodSetEnt (GC-scanned for ftyp)
}

type rtDynItabEnt struct {
	tab      unsafe.Pointer
	nMethods uintptr
}

type rtDynItabSnap struct {
	listData unsafe.Pointer // [count]rtDynItabEnt (GC-scanned)
	count    uintptr
	hashData unsafe.Pointer // [hashMask+1]rtDynItabEnt (GC-scanned)
	hashMask uintptr
}

var (
	reflectOffLock rtMutex
	reflectOffPtrs unsafe.Pointer // *unsafe.Pointer, atomically published on grow
	reflectOffCapN int32
	reflectOffNext uint32 = 1

	rtDynMethodLock   rtMutex
	rtDynMethodPtrs   unsafe.Pointer // *unsafe.Pointer (GC-scanned), atomically published
	rtDynMethodCapN   int32
	rtDynMethodNext   uint32 = 1
	rtDynMethodCount  uint32
	rtDynMethodSetPtr unsafe.Pointer // *rtDynMethodSetSnap, atomically published

	rtDynItabLock    rtMutex
	rtDynItabCount   uint32         // atomic count; 0 when no dynamic itabs exist
	rtDynItabSnapPtr unsafe.Pointer // *rtDynItabSnap, atomically published
	rtDynItabListCap uintptr
)

func rtReflectAddOff(ptr unsafe.Pointer) int32 {
	if ptr == nil {
		return 0
	}
	rtSetOptionalHook(&gcHookScanDynIfaceRoots, rtFuncVal0Ptr(gcScanDynIfaceRootsImpl))
	reflectOffLock.lock()
	id := int32(reflectOffNext)
	if id <= 0 || id >= reflectOffDynMethodTag {
		reflectOffLock.unlock()
		return 0
	}
	table := reflectOffPtrs
	ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
	if int(id) >= int(reflectOffCapN) {
		newCap := reflectOffCapN * 2
		if newCap < reflectOffInitCap {
			newCap = reflectOffInitCap
		}
		if newCap > reflectOffDynMethodTag {
			newCap = reflectOffDynMethodTag
		}
		newBuf := rtAllocZeroed(uintptr(newCap) * ptrSz)
		if newBuf == nil {
			reflectOffLock.unlock()
			return 0
		}
		if table != nil && reflectOffNext > 1 {
			memmove(newBuf, table, uintptr(reflectOffNext)*ptrSz)
			if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
				gcWriteBarrierRange(newBuf, uintptr(reflectOffNext)*ptrSz)
			}
		}
		rtAtomicStorePtrWB(&reflectOffPtrs, newBuf)
		reflectOffCapN = newCap
		table = newBuf
	}
	slot := (*unsafe.Pointer)(unsafe.Add(table, uintptr(id)*ptrSz))
	rtAtomicStorePtrWB(slot, ptr)
	rtAtomicStore32(&reflectOffNext, uint32(id+1))
	reflectOffLock.unlock()
	return reflectOffDynamicTag | id
}

//go:nosplit
func rtReflectResolveOff(base unsafe.Pointer, off int32) unsafe.Pointer {
	if off == 0 {
		return nil
	}
	if off > 0 && (off&reflectOffDynamicTag) != 0 {
		id := off & reflectOffIndexMask
		limit := rtAtomicLoad32(&reflectOffNext)
		table := rtAtomicLoadPtr(&reflectOffPtrs)
		if table != nil && id > 0 && uint32(id) < limit {
			return *(*unsafe.Pointer)(unsafe.Add(table, uintptr(id)*unsafe.Sizeof(unsafe.Pointer(nil))))
		}
		return nil
	}
	if off > 0 && (off&reflectOffIndirTag) != 0 {
		if base == nil {
			return nil
		}
		slotOff := off & reflectOffIndirMask
		return *(*unsafe.Pointer)(unsafe.Add(base, int(slotOff)))
	}
	if off > 0 && (off&reflectOffDynMethodTag) != 0 {
		return rtLookupDynMethodClosure(off)
	}
	if base == nil {
		return nil
	}
	return unsafe.Add(base, int(off))
}

//go:nosplit
func rtDynPtrHash(v uintptr) uintptr {
	h := uint64(v >> 3)
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return uintptr(h)
}

func rtDynMethodSetInsertLocked(ptr unsafe.Pointer, ftyp *rtABIFuncType) {
	key := uintptr(ptr)
	if key == 0 {
		return
	}
	entSz := unsafe.Sizeof(rtDynMethodSetEnt{})
	snap := (*rtDynMethodSetSnap)(rtAtomicLoadPtr(&rtDynMethodSetPtr))
	needGrow := snap == nil
	if !needGrow {
		capN := snap.mask + 1
		if uintptr(rtDynMethodCount+1)*2 >= capN {
			needGrow = true
		}
	}
	if needGrow {
		newCap := uintptr(32)
		if snap != nil {
			newCap = (snap.mask + 1) * 2
		}
		newData := rtAllocZeroed(newCap * entSz)
		if newData == nil {
			return
		}
		newMask := newCap - 1
		if snap != nil && snap.data != nil {
			oldCap := snap.mask + 1
			for i := uintptr(0); i < oldCap; i++ {
				src := (*rtDynMethodSetEnt)(unsafe.Add(snap.data, i*entSz))
				if src.clo == 0 {
					continue
				}
				slot := rtDynPtrHash(src.clo) & newMask
				for {
					dst := (*rtDynMethodSetEnt)(unsafe.Add(newData, slot*entSz))
					if dst.clo == 0 {
						dst.ftyp = src.ftyp
						dst.clo = src.clo
						break
					}
					slot = (slot + 1) & newMask
				}
			}
		}
		slot := rtDynPtrHash(key) & newMask
		for {
			dst := (*rtDynMethodSetEnt)(unsafe.Add(newData, slot*entSz))
			if dst.clo == 0 || dst.clo == key {
				dst.ftyp = ftyp
				dst.clo = key
				break
			}
			slot = (slot + 1) & newMask
		}
		if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
			gcWriteBarrierRange(newData, newCap*entSz)
		}
		newSnap := (*rtDynMethodSetSnap)(rtAllocZeroed(unsafe.Sizeof(rtDynMethodSetSnap{})))
		if newSnap == nil {
			return
		}
		newSnap.mask = newMask
		rtAtomicStorePtrWB(&newSnap.data, newData)
		rtAtomicStorePtrWB(&rtDynMethodSetPtr, unsafe.Pointer(newSnap))
		return
	}
	// Publish-safe in-place insert: write ftyp before atomically publishing clo (0 -> key).
	mask := snap.mask
	slot := rtDynPtrHash(key) & mask
	for {
		dst := (*rtDynMethodSetEnt)(unsafe.Add(snap.data, slot*entSz))
		cur := dst.clo
		if cur == key {
			return
		}
		if cur == 0 {
			rtAtomicStorePtrWB((*unsafe.Pointer)(unsafe.Pointer(&dst.ftyp)), unsafe.Pointer(ftyp))
			if unsafe.Sizeof(uintptr(0)) == 8 {
				rtAtomicStore64((*uint64)(unsafe.Pointer(&dst.clo)), uint64(key))
			} else {
				rtAtomicStore32((*uint32)(unsafe.Pointer(&dst.clo)), uint32(key))
			}
			return
		}
		slot = (slot + 1) & mask
	}
}

// rtReflectAddDynamicMethodOff registers a Go function or reflect.MakeFunc
// closure as a dynamic method implementation (abi.Method.Ifn / Tfn) and returns
// a tagged abi.TextOff keeping the closure GC-rooted for the process lifetime.
func rtReflectAddDynamicMethodOff(fn any) int32 {
	rtSetOptionalHook(&gcHookScanDynIfaceRoots, rtFuncVal0Ptr(gcScanDynIfaceRootsImpl))
	ef := *(*efaceWord)(unsafe.Pointer(&fn))
	if ef.typ == nil || ef.data == nil {
		return 0
	}
	if ((*rtABIType)(ef.typ).kind & abiKindMask) != abiKindFunc {
		return 0
	}
	closurePtr := ef.data
	ftyp := (*rtABIFuncType)(ef.typ)
	rtDynMethodLock.lock()
	id := int32(rtDynMethodNext)
	if id <= 0 || id >= reflectOffDynMethodTag {
		rtDynMethodLock.unlock()
		return 0
	}
	table := rtDynMethodPtrs
	ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
	if id >= rtDynMethodCapN {
		newCap := rtDynMethodCapN * 2
		if newCap < reflectOffInitCap {
			newCap = reflectOffInitCap
		}
		if newCap > reflectOffDynMethodTag {
			newCap = reflectOffDynMethodTag
		}
		newBuf := rtAllocZeroed(uintptr(newCap) * ptrSz)
		if newBuf == nil {
			rtDynMethodLock.unlock()
			return 0
		}
		if table != nil && rtDynMethodNext > 1 {
			memmove(newBuf, table, uintptr(rtDynMethodNext)*ptrSz)
			if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
				gcWriteBarrierRange(newBuf, uintptr(rtDynMethodNext)*ptrSz)
			}
		}
		rtAtomicStorePtrWB(&rtDynMethodPtrs, newBuf)
		rtDynMethodCapN = newCap
		table = newBuf
	}
	storedPtr := rtWasmWrapDynIfaceMethodLocked(closurePtr, ftyp)
	slot := (*unsafe.Pointer)(unsafe.Add(table, uintptr(id)*ptrSz))
	rtAtomicStorePtrWB(slot, storedPtr)
	rtDynMethodSetInsertLocked(storedPtr, ftyp)
	rtAtomicStore32(&rtDynMethodNext, uint32(id+1))
	rtAtomicStore32(&rtDynMethodCount, rtDynMethodCount+1)
	rtDynMethodLock.unlock()
	return reflectOffDynMethodTag | id
}

//go:nosplit
func rtLookupDynMethodClosure(off int32) unsafe.Pointer {
	if off <= 0 || (off&reflectOffDynMethodTag) == 0 || (off&(reflectOffDynamicTag|reflectOffIndirTag)) != 0 {
		return nil
	}
	id := off & reflectOffDynMethodMask
	limit := rtAtomicLoad32(&rtDynMethodNext)
	table := rtAtomicLoadPtr(&rtDynMethodPtrs)
	if table != nil && id > 0 && uint32(id) < limit {
		return *(*unsafe.Pointer)(unsafe.Add(table, uintptr(id)*unsafe.Sizeof(unsafe.Pointer(nil))))
	}
	return nil
}

//go:nosplit
func rtLookupDynMethodEntry(p unsafe.Pointer) (*rtABIFuncType, bool) {
	if p == nil || rtAtomicLoadRelaxed32(&rtDynMethodCount) == 0 {
		return nil, false
	}
	snap := (*rtDynMethodSetSnap)(rtAtomicLoadPtr(&rtDynMethodSetPtr))
	if snap == nil || snap.data == nil {
		return nil, false
	}
	key := uintptr(p)
	mask := snap.mask
	entSz := unsafe.Sizeof(rtDynMethodSetEnt{})
	slot := rtDynPtrHash(key) & mask
	for {
		ent := (*rtDynMethodSetEnt)(unsafe.Add(snap.data, slot*entSz))
		var cur uintptr
		if unsafe.Sizeof(uintptr(0)) == 8 {
			cur = uintptr(rtAtomicLoad64((*uint64)(unsafe.Pointer(&ent.clo))))
		} else {
			cur = uintptr(rtAtomicLoad32((*uint32)(unsafe.Pointer(&ent.clo))))
		}
		if cur == 0 {
			return nil, false
		}
		if cur == key {
			return (*rtABIFuncType)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&ent.ftyp)))), true
		}
		slot = (slot + 1) & mask
	}
}

//go:nosplit
func rtIsDynMethodClosure(p unsafe.Pointer) bool {
	_, ok := rtLookupDynMethodEntry(p)
	return ok
}

//go:nosplit
func rtLookupDynMethodFuncType(p unsafe.Pointer) *rtABIFuncType {
	ft, _ := rtLookupDynMethodEntry(p)
	return ft
}

//go:nosplit
func rtResolveDynMethod(base unsafe.Pointer, off int32) (codePtr, ctxPtr unsafe.Pointer, isDyn bool) {
	if off == 0 {
		return nil, nil, false
	}
	if off > 0 && (off&reflectOffDynMethodTag) != 0 && (off&(reflectOffDynamicTag|reflectOffIndirTag)) == 0 {
		clo := rtLookupDynMethodClosure(off)
		if clo == nil {
			return nil, nil, false
		}
		return *(*unsafe.Pointer)(clo), clo, true
	}
	resolved := rtReflectResolveOff(base, off)
	if resolved != nil && rtAtomicLoadRelaxed32(&rtDynMethodCount) != 0 && rtIsDynMethodClosure(resolved) {
		return *(*unsafe.Pointer)(resolved), resolved, true
	}
	return resolved, nil, false
}

func rtRegisterDynItab(tab unsafe.Pointer, nMethods int) {
	if tab == nil || nMethods <= 0 {
		return
	}
	rtSetOptionalHook(&gcHookScanDynIfaceRoots, rtFuncVal0Ptr(gcScanDynIfaceRootsImpl))
	entSz := unsafe.Sizeof(rtDynItabEnt{})
	rtDynItabLock.lock()
	oldSnap := (*rtDynItabSnap)(rtAtomicLoadPtr(&rtDynItabSnapPtr))
	var oldCount uintptr
	if oldSnap != nil {
		oldCount = oldSnap.count
	}
	newCount := oldCount + 1

	listData := unsafe.Pointer(nil)
	if oldSnap != nil {
		listData = oldSnap.listData
	}
	if listData == nil || newCount > rtDynItabListCap {
		newListCap := rtDynItabListCap * 2
		if newListCap < 16 {
			newListCap = 16
		}
		newList := rtAllocZeroed(newListCap * entSz)
		if newList == nil {
			rtDynItabLock.unlock()
			return
		}
		if listData != nil && oldCount > 0 {
			memmove(newList, listData, oldCount*entSz)
			if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
				gcWriteBarrierRange(newList, oldCount*entSz)
			}
		}
		listData = newList
		rtDynItabListCap = newListCap
	}
	dstEnt := (*rtDynItabEnt)(unsafe.Add(listData, oldCount*entSz))
	dstEnt.nMethods = uintptr(nMethods)
	rtAtomicStorePtrWB(&dstEnt.tab, tab)

	var hashData unsafe.Pointer
	var hashMask uintptr
	if oldSnap == nil || newCount*2 >= oldSnap.hashMask+1 {
		newHashCap := uintptr(32)
		if oldSnap != nil {
			newHashCap = (oldSnap.hashMask + 1) * 2
		}
		newHash := rtAllocZeroed(newHashCap * entSz)
		if newHash == nil {
			rtDynItabLock.unlock()
			return
		}
		hashMask = newHashCap - 1
		for i := uintptr(0); i < newCount; i++ {
			e := (*rtDynItabEnt)(unsafe.Add(listData, i*entSz))
			slot := rtDynPtrHash(uintptr(e.tab)) & hashMask
			for {
				hp := (*rtDynItabEnt)(unsafe.Add(newHash, slot*entSz))
				if hp.tab == nil {
					hp.nMethods = e.nMethods
					rtAtomicStorePtrWB(&hp.tab, e.tab)
					break
				}
				slot = (slot + 1) & hashMask
			}
		}
		hashData = newHash
	} else {
		hashData = oldSnap.hashData
		hashMask = oldSnap.hashMask
		slot := rtDynPtrHash(uintptr(tab)) & hashMask
		for {
			hp := (*rtDynItabEnt)(unsafe.Add(hashData, slot*entSz))
			if hp.tab == nil || hp.tab == tab {
				hp.nMethods = uintptr(nMethods)
				rtAtomicStorePtrWB(&hp.tab, tab)
				break
			}
			slot = (slot + 1) & hashMask
		}
	}

	newSnap := (*rtDynItabSnap)(rtAllocZeroed(unsafe.Sizeof(rtDynItabSnap{})))
	if newSnap == nil {
		rtDynItabLock.unlock()
		return
	}
	newSnap.count = newCount
	newSnap.hashMask = hashMask
	rtAtomicStorePtrWB(&newSnap.listData, listData)
	rtAtomicStorePtrWB(&newSnap.hashData, hashData)
	rtAtomicStorePtrWB(&rtDynItabSnapPtr, unsafe.Pointer(newSnap))
	rtAtomicStore32(&rtDynItabCount, uint32(newCount))
	rtDynItabLock.unlock()
}

// rtLookupDynItabCtx returns the dynamic closure context for method idx on tab,
// or nil if tab is a static itab or method idx is a compiled static method.
// Used on 32-bit architectures without an inline 4-byte flags slot in abi.ITab.
//
//go:nosplit
func rtLookupDynItabCtx(tab unsafe.Pointer, idx int) unsafe.Pointer {
	if tab == nil || idx < 0 || rtAtomicLoadRelaxed32(&rtDynItabCount) == 0 {
		return nil
	}
	snap := (*rtDynItabSnap)(rtAtomicLoadPtr(&rtDynItabSnapPtr))
	if snap == nil || snap.hashData == nil {
		return nil
	}
	entSz := unsafe.Sizeof(rtDynItabEnt{})
	mask := snap.hashMask
	slot := rtDynPtrHash(uintptr(tab)) & mask
	for {
		hp := (*rtDynItabEnt)(unsafe.Add(snap.hashData, slot*entSz))
		cur := rtAtomicLoadPtr(&hp.tab)
		if cur == nil {
			return nil
		}
		if cur == tab {
			if uintptr(idx) >= hp.nMethods {
				return nil
			}
			return *(*unsafe.Pointer)(unsafe.Add(tab, rtItabFunOffset+(hp.nMethods+uintptr(idx))*rtItabWordSize))
		}
		slot = (slot + 1) & mask
	}
}

// rtLookupDynItabCtxByFunPtr maps an interior pointer `&itab.Fun[i]` (passed
// by unmodified GOROOT reflect.methodReceiver for interface values) to its
// parallel closure context `itab.ctx[i]`, or nil for static methods/itabs.
//
//go:nosplit
func rtLookupDynItabCtxByFunPtr(funPtr unsafe.Pointer) unsafe.Pointer {
	if funPtr == nil || rtAtomicLoadRelaxed32(&rtDynItabCount) == 0 {
		return nil
	}
	snap := (*rtDynItabSnap)(rtAtomicLoadPtr(&rtDynItabSnapPtr))
	if snap == nil || snap.listData == nil {
		return nil
	}
	addr := uintptr(funPtr)
	entSz := unsafe.Sizeof(rtDynItabEnt{})
	for i := uintptr(0); i < snap.count; i++ {
		e := (*rtDynItabEnt)(unsafe.Add(snap.listData, i*entSz))
		if e.tab == nil || e.nMethods == 0 {
			continue
		}
		funStart := uintptr(e.tab) + rtItabFunOffset
		funEnd := funStart + e.nMethods*rtItabWordSize
		if addr >= funStart && addr < funEnd {
			off := addr - funStart
			if off%rtItabWordSize != 0 {
				return nil
			}
			idx := off / rtItabWordSize
			return *(*unsafe.Pointer)(unsafe.Add(e.tab, rtItabFunOffset+(e.nMethods+idx)*rtItabWordSize))
		}
	}
	return nil
}

//go:noinline
//go:nosplit
func rtResolveReflectCallFnSlow(fn unsafe.Pointer) unsafe.Pointer {
	if rtAtomicLoadRelaxed32(&rtDynItabCount) != 0 {
		if ctx := rtLookupDynItabCtxByFunPtr(fn); ctx != nil {
			return ctx
		}
	}
	if rtAtomicLoadRelaxed32(&rtDynMethodCount) != 0 {
		target := *(*unsafe.Pointer)(fn)
		if rtIsDynMethodClosure(target) {
			return target
		}
	}
	return fn
}

// rtResolveReflectCallFn resolves a reflectcall fn pointer to its underlying
// dynamic closure (*reflect.makeFuncImpl / *funcval) when invoked through
// either an interface value's dynamic itab (`&itab.Fun[i]`) or a concrete
// type's dynamic method table (`&ifn`).
//
//go:nosplit
func rtResolveReflectCallFn(fn unsafe.Pointer) unsafe.Pointer {
	if fn == nil {
		return nil
	}
	if (rtAtomicLoadRelaxed32(&rtDynItabCount) | rtAtomicLoadRelaxed32(&rtDynMethodCount)) == 0 {
		return fn
	}
	return rtResolveReflectCallFnSlow(fn)
}

// gcScanDynIfaceRoots shades all runtime dynamic reflect-offset, dynamic method
// closure, and dynamic itab tables so GC preserves them across collections.
//
//go:nosplit
func gcScanDynIfaceRootsImpl() {
	ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
	if table := rtAtomicLoadPtr(&reflectOffPtrs); table != nil {
		gcShade(table)
		limit := int(rtAtomicLoad32(&reflectOffNext))
		capN := int(reflectOffCapN)
		if limit > capN {
			limit = capN
		}
		for i := 1; i < limit; i++ {
			if p := *(*unsafe.Pointer)(unsafe.Add(table, uintptr(i)*ptrSz)); p != nil {
				gcShade(p)
			}
		}
	}
	if table := rtAtomicLoadPtr(&rtDynMethodPtrs); table != nil {
		gcShade(table)
		limit := int(rtAtomicLoad32(&rtDynMethodNext))
		capN := int(rtDynMethodCapN)
		if limit > capN {
			limit = capN
		}
		for i := 1; i < limit; i++ {
			if p := *(*unsafe.Pointer)(unsafe.Add(table, uintptr(i)*ptrSz)); p != nil {
				gcShade(p)
			}
		}
	}
	if snapRaw := rtAtomicLoadPtr(&rtDynMethodSetPtr); snapRaw != nil {
		gcShade(snapRaw)
		snap := (*rtDynMethodSetSnap)(snapRaw)
		if snap.data != nil {
			gcShade(snap.data)
			entSz := unsafe.Sizeof(rtDynMethodSetEnt{})
			n := snap.mask + 1
			for i := uintptr(0); i < n; i++ {
				ent := (*rtDynMethodSetEnt)(unsafe.Add(snap.data, i*entSz))
				if ent.ftyp != nil {
					gcShade(unsafe.Pointer(ent.ftyp))
				}
			}
		}
	}
	if snapRaw := rtAtomicLoadPtr(&rtDynItabSnapPtr); snapRaw != nil {
		gcShade(snapRaw)
		snap := (*rtDynItabSnap)(snapRaw)
		if snap.listData != nil {
			gcShade(snap.listData)
			entSz := unsafe.Sizeof(rtDynItabEnt{})
			for i := uintptr(0); i < snap.count; i++ {
				ent := (*rtDynItabEnt)(unsafe.Add(snap.listData, i*entSz))
				if ent.tab != nil {
					gcShade(ent.tab)
				}
			}
		}
		if snap.hashData != nil {
			gcShade(snap.hashData)
		}
	}
	gcScanWasmDynIfaceWraps()
}
