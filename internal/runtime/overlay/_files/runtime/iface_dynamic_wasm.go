//go:build llgo && wasm

package runtime

import "unsafe"

// WebAssembly dynamic interface method adapter for direct-interface aggregate
// value receivers (such as struct{ P *T }, [1]*T, or nested single-pointer
// structs/arrays).
//
// On wasm32 (addrSize=4, wordSize=8), OpIfaceCall passes the interface data
// word as a single i32 ('i'), whereas a Go function taking a direct-interface
// aggregate flattens the in-memory GoPtrMemT { ptr, i32 } field to two i32s
// ("ii"). Wrapping the registered closure in a GC-rooted rtWasmDynIfaceWrap
// lets interface calls dispatch through the exact 1-i32 adapter while leaving
// the caller's original closure unmutated for direct calls and reflect.Call.

type rtWasmDynIfaceWrap struct {
	codePtr    unsafe.Pointer // Offset 0: matches *funcval / *rtWasmMakeFuncCtxt
	orig       unsafe.Pointer // Original *reflect.makeFuncImpl or compiled Go *funcval
	ftyp       *rtABIFuncType // Original func(Recv, ...) ... type descriptor
	isMakeFunc bool
}

type rtWasmDynIfaceWrapSnap struct {
	mask uintptr
	data unsafe.Pointer // [mask+1]unsafe.Pointer (*rtWasmDynIfaceWrap, GC-scanned)
}

var (
	rtWasmDynIfaceWrapCount   uint32
	rtWasmDynIfaceWrapSnapPtr unsafe.Pointer // *rtWasmDynIfaceWrapSnap, atomically published
)

// rtIsDirectIfaceAgg reports whether t is a direct-interface aggregate
// (single-pointer struct or 1-element array) whose wasm32 value ABI flattens
// to GoPtrMemT ("ii") rather than a bare top-level pointer ('i').
//
//go:nosplit
func rtIsDirectIfaceAgg(t *rtABIType) bool {
	if t == nil || !rtypeIsDirectIface(t) {
		return false
	}
	k := t.kind & abiKindMask
	return k == abiKindStruct || k == abiKindArray
}

//go:nosplit
func rtWasmDynIfaceWrapInsertLocked(w *rtWasmDynIfaceWrap) bool {
	if w == nil {
		return false
	}
	wp := unsafe.Pointer(w)
	key := uintptr(wp)
	ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
	snap := (*rtWasmDynIfaceWrapSnap)(rtAtomicLoadPtr(&rtWasmDynIfaceWrapSnapPtr))
	needGrow := snap == nil
	if !needGrow {
		capN := snap.mask + 1
		if uintptr(rtWasmDynIfaceWrapCount+1)*2 >= capN {
			needGrow = true
		}
	}
	if needGrow {
		newCap := uintptr(32)
		if snap != nil {
			newCap = (snap.mask + 1) * 2
		}
		newData := rtAllocZeroed(newCap * ptrSz)
		if newData == nil {
			return false
		}
		newMask := newCap - 1
		if snap != nil && snap.data != nil {
			oldCap := snap.mask + 1
			for i := uintptr(0); i < oldCap; i++ {
				src := *(*unsafe.Pointer)(unsafe.Add(snap.data, i*ptrSz))
				if src == nil {
					continue
				}
				slot := rtDynPtrHash(uintptr(src)) & newMask
				for {
					dst := (*unsafe.Pointer)(unsafe.Add(newData, slot*ptrSz))
					if *dst == nil {
						*dst = src
						break
					}
					slot = (slot + 1) & newMask
				}
			}
		}
		slot := rtDynPtrHash(key) & newMask
		for {
			dst := (*unsafe.Pointer)(unsafe.Add(newData, slot*ptrSz))
			if *dst == nil || *dst == wp {
				*dst = wp
				break
			}
			slot = (slot + 1) & newMask
		}
		if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
			gcWriteBarrierRange(newData, newCap*ptrSz)
		}
		newSnap := (*rtWasmDynIfaceWrapSnap)(rtAllocZeroed(unsafe.Sizeof(rtWasmDynIfaceWrapSnap{})))
		if newSnap == nil {
			return false
		}
		newSnap.mask = newMask
		rtAtomicStorePtrWB(&newSnap.data, newData)
		rtAtomicStorePtrWB(&rtWasmDynIfaceWrapSnapPtr, unsafe.Pointer(newSnap))
		rtAtomicStore32(&rtWasmDynIfaceWrapCount, rtWasmDynIfaceWrapCount+1)
		return true
	}
	mask := snap.mask
	slot := rtDynPtrHash(key) & mask
	for {
		dst := (*unsafe.Pointer)(unsafe.Add(snap.data, slot*ptrSz))
		cur := rtAtomicLoadPtr(dst)
		if cur == wp {
			return true
		}
		if cur == nil {
			rtAtomicStorePtrWB(dst, wp)
			rtAtomicStore32(&rtWasmDynIfaceWrapCount, rtWasmDynIfaceWrapCount+1)
			return true
		}
		slot = (slot + 1) & mask
	}
}

// rtWasmWrapDynIfaceMethodLocked returns a GC-rooted rtWasmDynIfaceWrap when
// closurePtr takes a direct-interface aggregate receiver on wasm32, or
// closurePtr unchanged otherwise. Caller holds rtDynMethodLock.
//
//go:nosplit
func rtWasmWrapDynIfaceMethodLocked(closurePtr unsafe.Pointer, ftyp *rtABIFuncType) unsafe.Pointer {
	if !rtWasmAddr32 || closurePtr == nil || ftyp == nil {
		return closurePtr
	}
	nIn, _ := rtWasmFuncCounts(ftyp)
	if nIn < 1 {
		return closurePtr
	}
	recvT := rtWasmFuncParamAt(rtWasmFuncParamBase(ftyp), 0)
	if !rtIsDirectIfaceAgg(recvT) {
		return closurePtr
	}
	origCode := *(*unsafe.Pointer)(closurePtr)
	isMF, _ := rtWasmMatchAdapter(origCode)

	var sigBuf rtWasmSigBuf
	rtWasmPlanFuncABIWithRecv(ftyp, false, true, &sigBuf)
	wrapCode := origCode
	if ent := rtWasmLookupSig(&sigBuf); ent != nil && ent.mfAddr != nil {
		wrapCode = ent.mfAddr
	}

	raw := rtAllocZeroed(unsafe.Sizeof(rtWasmDynIfaceWrap{}))
	if raw == nil {
		return closurePtr
	}
	w := (*rtWasmDynIfaceWrap)(raw)
	w.codePtr = wrapCode
	rtAtomicStorePtrWB(&w.orig, closurePtr)
	rtAtomicStorePtrWB((*unsafe.Pointer)(unsafe.Pointer(&w.ftyp)), unsafe.Pointer(ftyp))
	w.isMakeFunc = isMF
	if !rtWasmDynIfaceWrapInsertLocked(w) {
		return closurePtr
	}
	return raw
}

//go:nosplit
func rtWasmLookupDynIfaceWrap(p unsafe.Pointer) *rtWasmDynIfaceWrap {
	if p == nil || rtAtomicLoadRelaxed32(&rtWasmDynIfaceWrapCount) == 0 {
		return nil
	}
	snap := (*rtWasmDynIfaceWrapSnap)(rtAtomicLoadPtr(&rtWasmDynIfaceWrapSnapPtr))
	if snap == nil || snap.data == nil {
		return nil
	}
	mask := snap.mask
	ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
	slot := rtDynPtrHash(uintptr(p)) & mask
	for {
		cur := rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Add(snap.data, slot*ptrSz)))
		if cur == nil {
			return nil
		}
		if cur == p {
			return (*rtWasmDynIfaceWrap)(cur)
		}
		slot = (slot + 1) & mask
	}
}

// rtWasmPrepareCompiledDynIfaceCall expands the 1-i32 interface receiver into
// the 2-i32 GoPtrMemT receiver expected by a compiled Go function or closure
// taking a direct-interface aggregate value receiver. Returns nil rcAddr when
// no adapter exists so the caller can panic cleanly on a cold non-nosplit path.
//
//go:noinline
//go:nosplit
func rtWasmPrepareCompiledDynIfaceCall(w *rtWasmDynIfaceWrap, rawArgs *uint64, nRawArgs int32, expanded *[65]uint64) (rcAddr, origCode, origCtx unsafe.Pointer) {
	var sigBuf rtWasmSigBuf
	explicitSRet, hiddenSRet, _ := rtWasmPlanFuncABI(w.ftyp, false, &sigBuf)
	ent := rtWasmLookupSig(&sigBuf)
	if ent == nil || ent.rcAddr == nil {
		return nil, nil, nil
	}
	srcIdx := 0
	dstIdx := 0
	n := int(nRawArgs)
	if n > 64 {
		n = 64
	}
	if explicitSRet || hiddenSRet {
		if rawArgs != nil && srcIdx < n {
			expanded[dstIdx] = *(*uint64)(unsafe.Add(unsafe.Pointer(rawArgs), uintptr(srcIdx)*8))
		}
		srcIdx++
		dstIdx++
	}
	if rawArgs != nil && srcIdx < n {
		expanded[dstIdx] = uint64(uint32(*(*uint64)(unsafe.Add(unsafe.Pointer(rawArgs), uintptr(srcIdx)*8))))
	}
	srcIdx++
	dstIdx++
	expanded[dstIdx] = 0
	dstIdx++
	for srcIdx < n && dstIdx < len(expanded) {
		expanded[dstIdx] = *(*uint64)(unsafe.Add(unsafe.Pointer(rawArgs), uintptr(srcIdx)*8))
		srcIdx++
		dstIdx++
	}
	return ent.rcAddr, *(*unsafe.Pointer)(w.orig), w.orig
}

//go:nosplit
func gcScanWasmDynIfaceWraps() {
	if snapRaw := rtAtomicLoadPtr(&rtWasmDynIfaceWrapSnapPtr); snapRaw != nil {
		gcShade(snapRaw)
		snap := (*rtWasmDynIfaceWrapSnap)(snapRaw)
		if snap.data != nil {
			gcShade(snap.data)
			ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
			n := snap.mask + 1
			for i := uintptr(0); i < n; i++ {
				raw := *(*unsafe.Pointer)(unsafe.Add(snap.data, i*ptrSz))
				if raw == nil {
					continue
				}
				gcShade(raw)
				w := (*rtWasmDynIfaceWrap)(raw)
				if w.orig != nil {
					gcShade(w.orig)
				}
				if w.ftyp != nil {
					gcShade(unsafe.Pointer(w.ftyp))
				}
			}
		}
	}
	if base := rtAtomicLoadPtr(&rtWasmLayoutPtr); base != nil {
		gcShade(base)
		entSz := unsafe.Sizeof(rtWasmFuncLayoutEnt{})
		for i := uintptr(0); i < rtWasmLayoutLen; i++ {
			e := (*rtWasmFuncLayoutEnt)(unsafe.Add(base, i*entSz))
			if e.frameType != nil {
				gcShade(unsafe.Pointer(e.frameType))
			}
			if e.ftyp != nil {
				gcShade(unsafe.Pointer(e.ftyp))
			}
		}
	}
}
