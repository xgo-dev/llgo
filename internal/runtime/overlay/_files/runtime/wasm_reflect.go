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

// rtWasmMakeFuncState is allocated via rtAllocZeroed (noscan=false, no GC
// trigger) so all live pointers in ctx, ftyp, and frame remain strongly rooted
// throughout reflect.callReflect / reflect.callMethod execution and across
// coroutine suspension.
type rtWasmMakeFuncState struct {
	cbAddr       unsafe.Pointer
	ctx          unsafe.Pointer
	ftyp         *rtABIFuncType
	frame        unsafe.Pointer
	sretPtr      unsafe.Pointer
	retOff       uintptr
	explicitSRet bool
	hiddenSRet   bool
	retValid     bool
	retChar      byte
	emptyRegs    [4]byte
}

// rtWasmMakeFuncCoroFrame links a suspended reflect.callReflect /
// reflect.callMethod child coroutine frame to its caller's coroutine resume
// state machine. Allocated from coroPoolAlloc so caller $resume frames can
// free it via coroFreeFrame.
type rtWasmMakeFuncCoroFrame struct {
	hdr   coroFrameHeader
	state *rtWasmMakeFuncState
}

// rtWasmInvokeReflectCallback dispatches a 4-arg reflect callback without
// heap-allocating a funcval closure (re-entrant via per-M scratch slots).
// Marked //go:nosplit so coro lowering does not wrap a suspended child in a
// void $resume frame that discards caller retOut; reflect.callReflect and
// reflect.callMethod root ctx, frame, retValid, and regs on their own frames.
//
//go:noinline
//go:nosplit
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
// adapter without heap-allocating a funcval closure. Marked //go:nosplit so
// coro lowering passes a suspended callee's coroutine frame directly back to
// rtWasmMakeFuncCall / rtWasmReflectCallInvoke without stripping retOut.
//
//go:noinline
//go:nosplit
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

var (
	rtErrWasmMFNilCtx     any = plainError("runtime.rtWasmMakeFuncCall: nil closure context")
	rtErrWasmMFNoCallback any = plainError("runtime.rtWasmMakeFuncCall: missing reflect callback or func type")
	rtErrWasmMFNoAdapter  any = plainError("runtime.rtWasmMakeFuncCall: missing adapter for signature")
)

//go:noinline
//go:nosplit
func rtWasmPanicNilCtx() {
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&rtErrWasmMFNilCtx)))
}

//go:noinline
//go:nosplit
func rtWasmPanicMissingCallback() {
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&rtErrWasmMFNoCallback)))
}

//go:noinline
//go:nosplit
func rtWasmPanicMissingAdapter(ftyp *rtABIFuncType) {
	ef := *(*efaceWord)(unsafe.Pointer(&rtErrWasmMFNoAdapter))
	if ftyp != nil {
		var sigBuf rtWasmSigBuf
		rtWasmPlanFuncABI(ftyp, false, &sigBuf)
		if sigBuf.n > 0 {
			const prefix = "runtime.rtWasmMakeFuncCall: missing adapter for signature "
			totalLen := len(prefix) + sigBuf.n
			if buf := rtAllocZeroed(uintptr(totalLen)); buf != nil {
				type strBox struct {
					data unsafe.Pointer
					len  int
				}
				if box := (*strBox)(rtAllocZeroed(unsafe.Sizeof(strBox{}))); box != nil {
					memmove(buf, unsafe.Pointer(unsafe.StringData(prefix)), uintptr(len(prefix)))
					memmove(unsafe.Add(buf, uintptr(len(prefix))), unsafe.Pointer(&sigBuf.data[0]), uintptr(sigBuf.n))
					rtAtomicStorePtrWB(&box.data, buf)
					box.len = totalLen
					ef.data = unsafe.Pointer(box)
				}
			}
		}
	}
	ehRaisePanicVal(ef)
}

// rtWasmPrepareMakeFuncFrame resolves the target callback/type, plans the ABI
// on stack, allocates the GC-scanned state and Go argument frame via
// rtAllocZeroed (no GC trigger), and unpacks rawArgs before any GC safepoint
// can run.
//
//go:noinline
//go:nosplit
func rtWasmPrepareMakeFuncFrame(
	ctx unsafe.Pointer,
	rawArgs *uint64,
	nRawArgs int32,
	isMethod bool,
) *rtWasmMakeFuncState {
	directIfaceRecv := false
	resolvedCtx := ctx
	var ftyp *rtABIFuncType
	var cbAddr unsafe.Pointer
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
		return nil
	}

	var sigBuf rtWasmSigBuf
	explicitSRet, hiddenSRet, retChar := rtWasmPlanFuncABIWithRecv(ftyp, false, directIfaceRecv, &sigBuf)
	retOff, frameSize := rtWasmFuncFrameLayout(ftyp, false)
	state := (*rtWasmMakeFuncState)(rtAllocZeroed(unsafe.Sizeof(rtWasmMakeFuncState{})))
	if state == nil {
		return nil
	}
	frame := rtAllocZeroed(frameSize)
	if frame == nil {
		return nil
	}

	var sretPtr unsafe.Pointer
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
	state.cbAddr = cbAddr
	state.ctx = resolvedCtx
	state.ftyp = ftyp
	state.frame = frame
	state.sretPtr = sretPtr
	state.retOff = retOff
	state.explicitSRet = explicitSRet
	state.hiddenSRet = hiddenSRet
	state.retChar = retChar
	return state
}

// rtWasmCopyResultGoToRetOut copies Go return values from frame+retOff into a
// coroutine caller's *retOut tuple buffer (Go struct layout matching
// goir.MultiResultLayout / coro multiRetStructType) with hybrid write barriers.
//
//go:nosplit
func rtWasmCopyResultGoToRetOut(ft *rtABIFuncType, frame unsafe.Pointer, retOff uintptr, retOut unsafe.Pointer) {
	if ft == nil || frame == nil || retOut == nil {
		return
	}
	nIn, nOut := rtWasmFuncCounts(ft)
	if nOut == 0 {
		return
	}
	base := rtWasmFuncParamBase(ft)
	goOff := retOff
	var dstOff uintptr
	for i := 0; i < nOut; i++ {
		rt := rtWasmFuncParamAt(base, nIn+i)
		al := uintptr(rt.align)
		if al < 1 {
			al = 1
		}
		goOff = rtWasmAlignUp(goOff, al)
		dstOff = rtWasmAlignUp(dstOff, al)
		if rt.size > 0 {
			rtGCWriteBarrierRange(unsafe.Add(retOut, dstOff), unsafe.Add(frame, goOff), rt.size)
		}
		goOff += rt.size
		dstOff += rt.size
	}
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

// rtWasmMakeFuncResume drives a suspended reflect.callReflect or
// reflect.callMethod coroutine frame to completion and copies the Go result
// tuple into caller-provided retOut.
//
//go:noinline
//go:nosplit
func rtWasmMakeFuncResume(tls, frame, retOut unsafe.Pointer) int32 {
	if frame == nil {
		return coroDone
	}
	cf := (*rtWasmMakeFuncCoroFrame)(frame)
	child := cf.hdr.child
	if child != nil {
		childHdr := (*coroFrameHeader)(child)
		status := rtCallResume(childHdr.resume, tls, child, nil)
		if status != coroDone {
			return coroSuspended
		}
		// Holder-Unlinks-Before-Free invariant.
		cf.hdr.child = nil
		coroFreeFrame(child)
	}
	if state := cf.state; state != nil {
		if state.retValid && retOut != nil && state.ftyp != nil {
			rtWasmCopyResultGoToRetOut(state.ftyp, state.frame, state.retOff, retOut)
		}
		cf.state = nil
	}
	return coroDone
}

// rtWasmMakeFuncCall is invoked by generated __llgo.wasm.mf.<S> and
// __llgo.wasm.mv.<S> adapters and by reflect.makeFuncStub / methodValueCall.
// Marked //go:nosplit (matching native rtReflectMakeFuncCall) so coro lowering
// does not synthesize a void $resume wrapper: when a callback suspends, we
// publish rtWasmMakeFuncCoroFrame on gTLS.suspFrame so the caller's $resume
// delivers Go return values into its *retOut slot without touching popped
// stack allocas.
//
//go:noinline
//go:nosplit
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
			rtWasmCallInvoker4(rcAddr, origCode, origCtx, unsafe.Pointer(expanded), unsafe.Pointer(rawRet))
			gTLS.closureCtx = unsafe.Pointer(w)
			return
		}
	}

	state := rtWasmPrepareMakeFuncFrame(ctx, rawArgs, nRawArgs, isMethod)
	if state == nil {
		rtWasmPanicMissingCallback()
		return
	}
	rtWasmInvokeReflectCallback(state.cbAddr, state.ctx, state.frame, &state.retValid, unsafe.Pointer(&state.emptyRegs[0]))
	if gTLS.suspFrame != nil {
		state.sretPtr = nil
		cf := (*rtWasmMakeFuncCoroFrame)(coroPoolAlloc(unsafe.Sizeof(rtWasmMakeFuncCoroFrame{})))
		if cf != nil {
			cf.hdr.child = gTLS.suspFrame
			cf.hdr.resume = rtResumeCodePtr(rtWasmMakeFuncResume)
			cf.hdr.state = 0
			cf.hdr.flags = cframeFlagCFrame
			cf.state = state
			gTLS.suspFrame = unsafe.Pointer(cf)
		}
		return
	}
	if state.retValid {
		rtWasmFinishMakeFuncReturn(state.ftyp, state.frame, state.retOff, state.explicitSRet, state.hiddenSRet, state.retChar, state.sretPtr, rawRet)
	}
}
