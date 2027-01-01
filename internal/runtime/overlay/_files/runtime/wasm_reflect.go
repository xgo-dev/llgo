//go:build llgo && wasm

package runtime

import "unsafe"

// WebAssembly runtime bridge for unmodified GOROOT reflect.MakeFunc,
// reflect.makeMethodValue, and dynamic interface methods using compile-time
// normalized Wasm signature adapters (rtWasmSigTable). runtime.reflectcall
// lives in wasm_reflect_call.go.

// rtWasmSigEntry matches the 48-byte table record emitted by
// internal/lower/wasm_makefunc.go BuildWasmMakeFuncCGU.
type rtWasmSigEntry struct {
	hash   uint64
	sigPtr *byte
	sigLen uint64
	mfAddr unsafe.Pointer
	mvAddr unsafe.Pointer
	rcAddr unsafe.Pointer
}

// Mirrors of unmodified GOROOT reflect.makeFuncCtxt, makeFuncImpl, Value,
// and methodValue on GOARCH=wasm (abi.IntArgRegs == 0 => IntArgRegBitmap is
// [0]uint8, which as a trailing zero-sized field adds one aligned word of
// padding per Go struct layout rules).
type rtWasmMakeFuncCtxt struct {
	fn      uintptr
	stack   unsafe.Pointer
	argLen  uintptr
	regPtrs [0]byte
}

type rtWasmMakeFuncImpl struct {
	ctxt rtWasmMakeFuncCtxt
	ftyp *rtABIFuncType
}

type rtWasmReflectValue struct {
	typ  *rtABIType
	ptr  unsafe.Pointer
	flag uintptr
}

type rtWasmMethodValue struct {
	ctxt   rtWasmMakeFuncCtxt
	method int
	rcvr   rtWasmReflectValue
}

type rtWasmFuncLayoutEnt struct {
	frameType *rtABIType
	ftyp      *rtABIFuncType
	isMethod  bool
}

var (
	rtWasmCallReflectFn unsafe.Pointer
	rtWasmCallMethodFn  unsafe.Pointer
	rtWasmMakeFuncStubP uintptr
	rtWasmMethodValPC   uintptr
	rtWasmLayoutLock    rtMutex
	rtWasmLayoutPtr     unsafe.Pointer // *rtWasmFuncLayoutEnt (GC-scanned)
	rtWasmLayoutLen     uintptr
	rtWasmLayoutCap     uintptr
)

// rtWasmRegisterFuncLayout is injected before return in reflect.funcLayout on
// Wasm so runtime.reflectcall can recover the exact *rtABIFuncType (including
// dynamically constructed named func types) in O(1) without parsing strings.
// Uses //go:nosplit + rtAllocZeroed directly so the call site stays unwind-free
// (FlagNoUnwind) and GC-safepoint-free (zero checkNil/convT emission).
//
//go:nosplit
func rtWasmRegisterFuncLayout(frameType *rtABIType, ftyp *rtABIFuncType, rcvr *rtABIType) {
	if frameType == nil || ftyp == nil {
		return
	}
	rtSetOptionalHook(&gcHookScanDynIfaceRoots, rtFuncVal0Ptr(gcScanDynIfaceRootsImpl))
	isMethod := rcvr != nil
	entSz := unsafe.Sizeof(rtWasmFuncLayoutEnt{})
	rtWasmLayoutLock.lock()
	base := rtWasmLayoutPtr
	for i := uintptr(0); i < rtWasmLayoutLen; i++ {
		e := (*rtWasmFuncLayoutEnt)(unsafe.Add(base, i*entSz))
		if e.frameType == frameType {
			rtAtomicStorePtrWB((*unsafe.Pointer)(unsafe.Pointer(&e.ftyp)), unsafe.Pointer(ftyp))
			e.isMethod = isMethod
			rtWasmLayoutLock.unlock()
			return
		}
	}
	if rtWasmLayoutLen >= rtWasmLayoutCap {
		newCap := rtWasmLayoutCap * 2
		if newCap < 16 {
			newCap = 16
		}
		if newCap > (^uintptr(0))/entSz {
			rtWasmLayoutLock.unlock()
			return
		}
		newBuf := rtAllocZeroed(newCap * entSz)
		if newBuf == nil {
			rtWasmLayoutLock.unlock()
			return
		}
		if base != nil && rtWasmLayoutLen > 0 {
			bytes := rtWasmLayoutLen * entSz
			memmove(newBuf, base, bytes)
			if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
				gcWriteBarrierRange(newBuf, bytes)
			}
		}
		rtAtomicStorePtrWB(&rtWasmLayoutPtr, newBuf)
		rtWasmLayoutCap = newCap
		base = newBuf
	}
	e := (*rtWasmFuncLayoutEnt)(unsafe.Add(base, rtWasmLayoutLen*entSz))
	rtAtomicStorePtrWB((*unsafe.Pointer)(unsafe.Pointer(&e.frameType)), unsafe.Pointer(frameType))
	rtAtomicStorePtrWB((*unsafe.Pointer)(unsafe.Pointer(&e.ftyp)), unsafe.Pointer(ftyp))
	e.isMethod = isMethod
	rtWasmLayoutLen++
	rtWasmLayoutLock.unlock()
}

//go:nosplit
func rtWasmLookupFuncLayout(frameType *rtABIType) (*rtABIFuncType, bool, bool) {
	if frameType == nil {
		return nil, false, false
	}
	entSz := unsafe.Sizeof(rtWasmFuncLayoutEnt{})
	rtWasmLayoutLock.lock()
	base := rtWasmLayoutPtr
	for i := uintptr(0); i < rtWasmLayoutLen; i++ {
		e := (*rtWasmFuncLayoutEnt)(unsafe.Add(base, i*entSz))
		if e.frameType == frameType {
			ft, isM := e.ftyp, e.isMethod
			rtWasmLayoutLock.unlock()
			return ft, isM, true
		}
	}
	rtWasmLayoutLock.unlock()
	return nil, false, false
}

// Weak defaults overridden by strong definitions in the synthesized
// llgo.wasm.makefunc CGU whenever package reflect or dynamic interface methods
// are linked into a Wasm program.

//llgointernal:weak
//go:noinline
//go:nosplit
func rtWasmSigTablePtr() unsafe.Pointer { return nil }

//llgointernal:weak
//go:noinline
//go:nosplit
func rtWasmSigTableLen() uint32 { return 0 }

//go:nosplit
func rtWasmSigHash(sig *rtWasmSigBuf) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	if sig == nil {
		return h
	}
	for i := 0; i < sig.n; i++ {
		h ^= uint64(sig.data[i])
		h *= prime64
	}
	return h
}

//go:nosplit
func rtWasmEntryAt(base unsafe.Pointer, idx int) *rtWasmSigEntry {
	return (*rtWasmSigEntry)(unsafe.Add(base, uintptr(idx)*unsafe.Sizeof(rtWasmSigEntry{})))
}

//go:nosplit
func rtWasmEntrySigCmp(e *rtWasmSigEntry, sig *rtWasmSigBuf) int {
	el := int(e.sigLen)
	sl := 0
	if sig != nil {
		sl = sig.n
	}
	n := el
	if sl < n {
		n = sl
	}
	for i := 0; i < n; i++ {
		a := *(*byte)(unsafe.Add(unsafe.Pointer(e.sigPtr), uintptr(i)))
		b := sig.data[i]
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
	}
	if el < sl {
		return -1
	}
	if el > sl {
		return 1
	}
	return 0
}

//go:nosplit
func rtWasmLookupSig(sig *rtWasmSigBuf) *rtWasmSigEntry {
	base := rtWasmSigTablePtr()
	n := int(rtWasmSigTableLen())
	if base == nil || n <= 0 || sig == nil {
		return nil
	}
	h := rtWasmSigHash(sig)
	lo, hi := 0, n
	for lo < hi {
		mid := lo + (hi-lo)/2
		e := rtWasmEntryAt(base, mid)
		if e.hash < h {
			lo = mid + 1
		} else if e.hash > h {
			hi = mid
		} else {
			c := rtWasmEntrySigCmp(e, sig)
			if c < 0 {
				lo = mid + 1
			} else if c > 0 {
				hi = mid
			} else {
				return e
			}
		}
	}
	return nil
}

//go:nosplit
func rtWasmMatchAdapter(codePtr unsafe.Pointer) (isMF, isMV bool) {
	if codePtr == nil {
		return false, false
	}
	if uintptr(codePtr) == rtWasmMakeFuncStubP && rtWasmMakeFuncStubP != 0 {
		return true, false
	}
	if uintptr(codePtr) == rtWasmMethodValPC && rtWasmMethodValPC != 0 {
		return false, true
	}
	base := rtWasmSigTablePtr()
	n := int(rtWasmSigTableLen())
	for i := 0; i < n; i++ {
		e := rtWasmEntryAt(base, i)
		if e.mfAddr == codePtr {
			return true, false
		}
		if e.mvAddr == codePtr {
			return false, true
		}
	}
	return false, false
}

// rtWasmPatchMakeFunc is injected right before return in reflect.MakeFunc on
// Wasm to replace reflect.makeFuncStub with the exact normalized Wasm adapter.
//
//go:nosplit
func rtWasmPatchMakeFunc(ftyp *rtABIFuncType, impl unsafe.Pointer, callReflectFn unsafe.Pointer) {
	if callReflectFn != nil {
		rtWasmCallReflectFn = callReflectFn
	}
	if impl == nil || ftyp == nil {
		return
	}
	ctxt := (*rtWasmMakeFuncCtxt)(impl)
	if rtWasmMakeFuncStubP == 0 && ctxt.fn != 0 {
		rtWasmMakeFuncStubP = ctxt.fn
	}
	var sigBuf rtWasmSigBuf
	rtWasmPlanFuncABI(ftyp, false, &sigBuf)
	if ent := rtWasmLookupSig(&sigBuf); ent != nil && ent.mfAddr != nil {
		ctxt.fn = uintptr(ent.mfAddr)
	}
}

// rtWasmPatchMethodValue is injected right before return in
// reflect.makeMethodValue on Wasm to install the exact normalized Wasm adapter.
//
//go:nosplit
func rtWasmPatchMethodValue(ftyp *rtABIFuncType, fv unsafe.Pointer, callMethodFn unsafe.Pointer) {
	if callMethodFn != nil {
		rtWasmCallMethodFn = callMethodFn
	}
	if fv == nil || ftyp == nil {
		return
	}
	ctxt := (*rtWasmMakeFuncCtxt)(fv)
	if rtWasmMethodValPC == 0 && ctxt.fn != 0 {
		rtWasmMethodValPC = ctxt.fn
	}
	var sigBuf rtWasmSigBuf
	rtWasmPlanFuncABI(ftyp, false, &sigBuf)
	if ent := rtWasmLookupSig(&sigBuf); ent != nil && ent.mvAddr != nil {
		ctxt.fn = uintptr(ent.mvAddr)
	}
}

//go:nosplit
func rtWasmMethodValueFuncType(mv *rtWasmMethodValue) *rtABIFuncType {
	if mv == nil || mv.rcvr.typ == nil || mv.method < 0 {
		return nil
	}
	rt := mv.rcvr.typ
	if (rt.kind & abiKindMask) == abiKindInterface {
		it := (*rtABIInterfaceType)(unsafe.Pointer(rt))
		if mv.method >= len(it.methods) {
			return nil
		}
		data := unsafe.Pointer(unsafe.SliceData(it.methods))
		if data == nil {
			return nil
		}
		im := (*rtABIImethod)(unsafe.Add(data, uintptr(mv.method)*unsafe.Sizeof(rtABIImethod{})))
		return (*rtABIFuncType)(rtReflectResolveOff(unsafe.Pointer(rt), im.typ))
	}
	ut := rtTypeUncommon(rt)
	if ut == nil || mv.method >= int(ut.xcount) {
		return nil
	}
	m := (*rtABIMethod)(unsafe.Add(unsafe.Pointer(ut), uintptr(ut.moff)+uintptr(mv.method)*unsafe.Sizeof(rtABIMethod{})))
	return (*rtABIFuncType)(rtReflectResolveOff(unsafe.Pointer(rt), m.mtyp))
}

//go:nosplit
func rtWasmFuncFrameLayout(ft *rtABIFuncType, prependRecvPtr bool) (retOff, totalSize uintptr) {
	nIn, nOut := rtWasmFuncCounts(ft)
	base := rtWasmFuncParamBase(ft)
	ptrSz := unsafe.Sizeof(uintptr(0))
	var off uintptr
	if prependRecvPtr {
		off = ptrSz
	}
	for i := 0; i < nIn; i++ {
		pt := rtWasmFuncParamAt(base, i)
		al := uintptr(pt.align)
		if al < 1 {
			al = 1
		}
		off = rtWasmAlignUp(off, al) + pt.size
	}
	retOff = rtWasmAlignUp(off, ptrSz)
	off = retOff
	for i := 0; i < nOut; i++ {
		rt := rtWasmFuncParamAt(base, nIn+i)
		al := uintptr(rt.align)
		if al < 1 {
			al = 1
		}
		off = rtWasmAlignUp(off, al) + rt.size
	}
	totalSize = rtWasmAlignUp(off, ptrSz)
	if totalSize < ptrSz {
		totalSize = ptrSz
	}
	return retOff, totalSize
}

// rtWasmInvokeReflectCallback dispatches a 4-arg reflect callback without
// heap-allocating a funcval closure (re-entrant via per-M scratch slots).
// Intentionally non-nosplit so it owns a shadow frame and supports coroutine
// suspension inside user callbacks.
//
//go:noinline
func rtWasmInvokeReflectCallback(cbAddr, ctx, frame unsafe.Pointer, retValid *bool, regs unsafe.Pointer) {
	if cbAddr == nil {
		return
	}
	mp := rtCurrentM()
	if mp == nil {
		mp = &gMainM
	}
	mp.scratchFV = uintptr(cbAddr)
	mp.scratchPtr = unsafe.Pointer(&mp.scratchFV)
	fn := *(*func(unsafe.Pointer, unsafe.Pointer, *bool, unsafe.Pointer))(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	fn(ctx, frame, retValid, regs)
}

// rtWasmCallInvoker4 dispatches a 4-pointer compiled __llgo.wasm.rc.<S>
// adapter without heap-allocating a funcval closure. Intentionally non-nosplit
// so it owns a shadow frame and supports coroutine suspension inside callees.
//
//go:noinline
func rtWasmCallInvoker4(rcAddr, codePtr, ctx, args, ret unsafe.Pointer) {
	if rcAddr == nil {
		return
	}
	mp := rtCurrentM()
	if mp == nil {
		mp = &gMainM
	}
	mp.scratchFV = uintptr(rcAddr)
	mp.scratchPtr = unsafe.Pointer(&mp.scratchFV)
	invoke := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer, unsafe.Pointer))(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	invoke(codePtr, ctx, args, ret)
}

//go:noinline
func rtWasmPanicNilCtx() {
	gopanic(plainError("runtime.rtWasmMakeFuncCall: nil closure context"))
}

//go:noinline
func rtWasmPanicMissingCallback() {
	gopanic(plainError("runtime.rtWasmMakeFuncCall: missing reflect callback or func type"))
}

//go:noinline
func rtWasmPanicMissingAdapter(ftyp *rtABIFuncType) {
	var sigBuf rtWasmSigBuf
	rtWasmPlanFuncABI(ftyp, false, &sigBuf)
	gopanic(plainError("runtime.rtWasmMakeFuncCall: missing adapter for signature " + string(sigBuf.data[:sigBuf.n])))
}

// rtWasmPrepareMakeFuncFrame resolves the target callback/type, plans the ABI
// on stack, allocates the GC-scanned Go argument frame via rtAllocZeroed
// (no GC trigger), and unpacks rawArgs before any GC safepoint can run.
//
//go:noinline
//go:nosplit
func rtWasmPrepareMakeFuncFrame(
	ctx unsafe.Pointer,
	rawArgs *uint64,
	nRawArgs int32,
	isMethod bool,
) (
	cbAddr, resolvedCtx unsafe.Pointer,
	ftyp *rtABIFuncType,
	frame, sretPtr unsafe.Pointer,
	retOff, frameSize uintptr,
	explicitSRet, hiddenSRet bool,
	retChar byte,
) {
	directIfaceRecv := false
	resolvedCtx = ctx
	if isMethod {
		ftyp = rtWasmMethodValueFuncType((*rtWasmMethodValue)(ctx))
		cbAddr = rtWasmCallMethodFn
	} else if w := rtWasmLookupDynIfaceWrap(ctx); w != nil && w.isMakeFunc {
		resolvedCtx = w.orig
		ftyp = w.ftyp
		cbAddr = rtWasmCallReflectFn
		directIfaceRecv = true
	} else {
		ftyp = (*rtWasmMakeFuncImpl)(ctx).ftyp
		cbAddr = rtWasmCallReflectFn
	}
	if ftyp == nil || cbAddr == nil {
		return nil, nil, nil, nil, nil, 0, 0, false, false, 0
	}

	var sigBuf rtWasmSigBuf
	explicitSRet, hiddenSRet, retChar = rtWasmPlanFuncABIWithRecv(ftyp, false, directIfaceRecv, &sigBuf)
	retOff, frameSize = rtWasmFuncFrameLayout(ftyp, false)
	// Reserve 8 tail bytes inside the GC-scanned frame for retValid and
	// emptyRegs so rtWasmMakeFuncCall has zero address-taken locals.
	frame = rtAllocZeroed(frameSize + 8)

	argIdx := 0
	if explicitSRet || hiddenSRet {
		if rawArgs != nil && nRawArgs > 0 {
			sretPtr = unsafe.Pointer(uintptr(*rawArgs))
		}
		argIdx = 1
	}

	nIn, _ := rtWasmFuncCounts(ftyp)
	base := rtWasmFuncParamBase(ftyp)
	var goOff uintptr
	for i := 0; i < nIn; i++ {
		pt := rtWasmFuncParamAt(base, i)
		al := uintptr(pt.align)
		if al < 1 {
			al = 1
		}
		goOff = rtWasmAlignUp(goOff, al)
		if i == 0 && directIfaceRecv {
			var lo uint32
			if rawArgs != nil && argIdx < int(nRawArgs) {
				lo = uint32(*(*uint64)(unsafe.Add(unsafe.Pointer(rawArgs), uintptr(argIdx)*8)))
			}
			argIdx++
			*(*uint64)(unsafe.Add(frame, goOff)) = uint64(lo)
		} else if rtWasmIsLargeAgg(pt) {
			var srcPtr unsafe.Pointer
			if rawArgs != nil && argIdx < int(nRawArgs) {
				srcPtr = unsafe.Pointer(uintptr(*(*uint64)(unsafe.Add(unsafe.Pointer(rawArgs), uintptr(argIdx)*8))))
			}
			argIdx++
			if srcPtr != nil && pt.size > 0 {
				memmove(unsafe.Add(frame, goOff), srcPtr, pt.size)
			}
		} else {
			rtWasmUnpackToGo(pt, true, rawArgs, int(nRawArgs), &argIdx, unsafe.Add(frame, goOff))
		}
		goOff += pt.size
	}
	return cbAddr, resolvedCtx, ftyp, frame, sretPtr, retOff, frameSize, explicitSRet, hiddenSRet, retChar
}

//go:noinline
//go:nosplit
func rtWasmFinishMakeFuncReturn(
	ftyp *rtABIFuncType,
	frame unsafe.Pointer,
	retOff uintptr,
	explicitSRet, hiddenSRet bool,
	retChar byte,
	sretPtr unsafe.Pointer,
	rawRet *uint64,
) {
	nIn, nOut := rtWasmFuncCounts(ftyp)
	if nOut == 0 {
		return
	}
	if explicitSRet || hiddenSRet {
		if sretPtr != nil {
			rtWasmCopyResultGoToSRet(ftyp, frame, retOff, explicitSRet, sretPtr)
		}
		return
	}
	if retChar != 'v' && rawRet != nil {
		// Single-leaf scalar return (possibly alongside zero-sized results).
		base := rtWasmFuncParamBase(ftyp)
		outOff := retOff
		retIdx := 0
		for i := 0; i < nOut; i++ {
			rt := rtWasmFuncParamAt(base, nIn+i)
			al := uintptr(rt.align)
			if al < 1 {
				al = 1
			}
			outOff = rtWasmAlignUp(outOff, al)
			if rt.size > 0 {
				rtWasmPackFromGo(rt, true, unsafe.Add(frame, outOff), rawRet, 1, &retIdx)
			}
			outOff += rt.size
		}
	}
}

// rtWasmMakeFuncCall is invoked by generated __llgo.wasm.mf.<S> and
// __llgo.wasm.mv.<S> adapters and by reflect.makeFuncStub / methodValueCall.
// Intentionally non-nosplit with zero address-taken locals so it owns a full
// shadow frame across user callbacks while triggering zero GC allocations
// before rawArgs are copied into GC-scanned memory.
func rtWasmMakeFuncCall(ctx unsafe.Pointer, rawArgs *uint64, nRawArgs int32, rawRet *uint64, isMethod bool) {
	if ctx == nil {
		rtWasmPanicNilCtx()
		return
	}
	if !isMethod {
		if w := rtWasmLookupDynIfaceWrap(ctx); w != nil && !w.isMakeFunc {
			expanded := (*[65]uint64)(rtAllocZeroed(65 * 8))
			rcAddr, origCode, origCtx := rtWasmPrepareCompiledDynIfaceCall(w, rawArgs, nRawArgs, expanded)
			if rcAddr == nil {
				rtWasmPanicMissingAdapter(w.ftyp)
				return
			}
			prevCtx := gTLS.closureCtx
			rtWasmCallInvoker4(rcAddr, origCode, origCtx, unsafe.Pointer(expanded), unsafe.Pointer(rawRet))
			gTLS.closureCtx = prevCtx
			keepAlive(unsafe.Pointer(expanded))
			return
		}
	}

	cbAddr, resolvedCtx, ftyp, frame, sretPtr, retOff, frameSize, explicitSRet, hiddenSRet, retChar :=
		rtWasmPrepareMakeFuncFrame(ctx, rawArgs, nRawArgs, isMethod)
	if ftyp == nil || cbAddr == nil {
		rtWasmPanicMissingCallback()
		return
	}
	retValid := (*bool)(unsafe.Add(frame, frameSize))
	emptyRegs := unsafe.Add(frame, frameSize+4)
	rtWasmInvokeReflectCallback(cbAddr, resolvedCtx, frame, retValid, emptyRegs)
	rtWasmFinishMakeFuncReturn(ftyp, frame, retOff, explicitSRet, hiddenSRet, retChar, sretPtr, rawRet)
	keepAlive(frame)
}
