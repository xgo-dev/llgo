//go:build llgo && wasm

package runtime

import "unsafe"

// WebAssembly runtime bridge for unmodified GOROOT reflect.MakeFunc,
// reflect.makeMethodValue, dynamic interface methods, and runtime.reflectcall
// using compile-time normalized Wasm signature adapters (rtWasmSigTable).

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
// Uses rtAllocZeroed directly so the call site stays unwind-free (FlagNoUnwind).
func rtWasmRegisterFuncLayout(frameType *rtABIType, ftyp *rtABIFuncType, rcvr *rtABIType) {
	if frameType == nil || ftyp == nil {
		return
	}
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
func rtWasmSigHash(sig []byte) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	for i := 0; i < len(sig); i++ {
		h ^= uint64(sig[i])
		h *= prime64
	}
	return h
}

//go:nosplit
func rtWasmEntryAt(base unsafe.Pointer, idx int) *rtWasmSigEntry {
	return (*rtWasmSigEntry)(unsafe.Add(base, uintptr(idx)*unsafe.Sizeof(rtWasmSigEntry{})))
}

//go:nosplit
func rtWasmEntrySigCmp(e *rtWasmSigEntry, sig []byte) int {
	el := int(e.sigLen)
	n := el
	if len(sig) < n {
		n = len(sig)
	}
	for i := 0; i < n; i++ {
		a := *(*byte)(unsafe.Add(unsafe.Pointer(e.sigPtr), uintptr(i)))
		b := sig[i]
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
	}
	if el < len(sig) {
		return -1
	}
	if el > len(sig) {
		return 1
	}
	return 0
}

//go:nosplit
func rtWasmLookupSig(sig []byte) *rtWasmSigEntry {
	base := rtWasmSigTablePtr()
	n := int(rtWasmSigTableLen())
	if base == nil || n <= 0 {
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
	var sigBuf [96]byte
	sig, _, _, _ := rtWasmPlanFuncABI(ftyp, false, sigBuf[:0])
	if ent := rtWasmLookupSig(sig); ent != nil && ent.mfAddr != nil {
		ctxt.fn = uintptr(ent.mfAddr)
	}
}

// rtWasmPatchMethodValue is injected right before return in
// reflect.makeMethodValue on Wasm to install the exact normalized Wasm adapter.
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
	var sigBuf [96]byte
	sig, _, _, _ := rtWasmPlanFuncABI(ftyp, false, sigBuf[:0])
	if ent := rtWasmLookupSig(sig); ent != nil && ent.mvAddr != nil {
		ctxt.fn = uintptr(ent.mvAddr)
	}
}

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
		return (*rtABIFuncType)(rtReflectResolveOff(unsafe.Pointer(rt), it.methods[mv.method].typ))
	}
	ut := rtTypeUncommon(rt)
	if ut == nil || mv.method >= int(ut.xcount) {
		return nil
	}
	m := (*rtABIMethod)(unsafe.Add(unsafe.Pointer(ut), uintptr(ut.moff)+uintptr(mv.method)*unsafe.Sizeof(rtABIMethod{})))
	return (*rtABIFuncType)(rtReflectResolveOff(unsafe.Pointer(rt), m.mtyp))
}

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

func rtWasmInvokeReflectCallback(cbAddr, ctx, frame unsafe.Pointer, retValid *bool, regs unsafe.Pointer) {
	fv := [1]unsafe.Pointer{cbAddr}
	var fn func(unsafe.Pointer, unsafe.Pointer, *bool, unsafe.Pointer)
	*(*unsafe.Pointer)(unsafe.Pointer(&fn)) = unsafe.Pointer(&fv[0])
	fn(ctx, frame, retValid, regs)
}

// rtWasmMakeFuncCall is invoked by generated __llgo.wasm.mf.<S> and
// __llgo.wasm.mv.<S> adapters and by reflect.makeFuncStub / methodValueCall.
func rtWasmMakeFuncCall(ctx unsafe.Pointer, rawArgs *uint64, nRawArgs int32, rawRet *uint64, isMethod bool) {
	if ctx == nil {
		gopanic(plainError("runtime.rtWasmMakeFuncCall: nil closure context"))
	}
	var ftyp *rtABIFuncType
	var cbAddr unsafe.Pointer
	directIfaceRecv := false
	if isMethod {
		ftyp = rtWasmMethodValueFuncType((*rtWasmMethodValue)(ctx))
		cbAddr = rtWasmCallMethodFn
	} else if w := rtWasmLookupDynIfaceWrap(ctx); w != nil {
		if !w.isMakeFunc {
			var expanded [65]uint64
			rcAddr, origCode, origCtx := rtWasmPrepareCompiledDynIfaceCall(w, rawArgs, nRawArgs, &expanded)
			prevCtx := gTLS.closureCtx
			fv := [1]unsafe.Pointer{rcAddr}
			var invoke func(codePtr, ctx, args, ret unsafe.Pointer)
			*(*unsafe.Pointer)(unsafe.Pointer(&invoke)) = unsafe.Pointer(&fv[0])
			invoke(origCode, origCtx, unsafe.Pointer(&expanded[0]), unsafe.Pointer(rawRet))
			gTLS.closureCtx = prevCtx
			return
		}
		ctx = w.orig
		ftyp = w.ftyp
		cbAddr = rtWasmCallReflectFn
		directIfaceRecv = true
	} else {
		ftyp = (*rtWasmMakeFuncImpl)(ctx).ftyp
		cbAddr = rtWasmCallReflectFn
	}
	if ftyp == nil || cbAddr == nil {
		gopanic(plainError("runtime.rtWasmMakeFuncCall: missing reflect callback or func type"))
	}

	var sigBuf [96]byte
	_, explicitSRet, hiddenSRet, retChar := rtWasmPlanFuncABIWithRecv(ftyp, false, directIfaceRecv, sigBuf[:0])
	retOff, frameSize := rtWasmFuncFrameLayout(ftyp, false)
	frame := rtAllocZeroed(frameSize)

	argIdx := 0
	var sretPtr unsafe.Pointer
	if explicitSRet || hiddenSRet {
		if rawArgs != nil && nRawArgs > 0 {
			sretPtr = unsafe.Pointer(uintptr(*rawArgs))
		}
		argIdx = 1
	}

	nIn, nOut := rtWasmFuncCounts(ftyp)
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

	var retValid bool
	var emptyRegs struct{}
	rtWasmInvokeReflectCallback(cbAddr, ctx, frame, &retValid, unsafe.Pointer(&emptyRegs))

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

// rtWasmFindFuncTypeBySig searches compiled typelinks, interface/concrete
// method tables, and dynamic reflectOff tables for an *rtABIFuncType matching
// wantSig (e.g. "func([]uint8) (int, error)").
func rtWasmFindFuncTypeBySig(wantSig string) *rtABIFuncType {
	if wantSig == "" {
		return nil
	}
	all := rtBuildSortedTypelinks()
	for i := 0; i < len(all); i++ {
		t := (*rtABIType)(all[i])
		if t == nil {
			continue
		}
		if (t.kind&abiKindMask) == abiKindFunc && rtTypeName(t) == wantSig {
			return (*rtABIFuncType)(unsafe.Pointer(t))
		}
	}
	for i := 0; i < len(all); i++ {
		t := (*rtABIType)(all[i])
		if t == nil {
			continue
		}
		if (t.kind & abiKindMask) == abiKindInterface {
			it := (*rtABIInterfaceType)(unsafe.Pointer(t))
			for j := range it.methods {
				mt := (*rtABIType)(rtReflectResolveOff(unsafe.Pointer(t), it.methods[j].typ))
				if mt != nil && (mt.kind&abiKindMask) == abiKindFunc && rtTypeName(mt) == wantSig {
					return (*rtABIFuncType)(unsafe.Pointer(mt))
				}
			}
		}
		if ut := rtTypeUncommon(t); ut != nil && ut.mcount > 0 {
			for j := 0; j < int(ut.mcount); j++ {
				m := (*rtABIMethod)(unsafe.Add(unsafe.Pointer(ut), uintptr(ut.moff)+uintptr(j)*unsafe.Sizeof(rtABIMethod{})))
				mt := (*rtABIType)(rtReflectResolveOff(unsafe.Pointer(t), m.mtyp))
				if mt != nil && (mt.kind&abiKindMask) == abiKindFunc && rtTypeName(mt) == wantSig {
					return (*rtABIFuncType)(unsafe.Pointer(mt))
				}
			}
		}
	}
	if table := rtAtomicLoadPtr(&reflectOffPtrs); table != nil {
		limit := int(rtAtomicLoad32(&reflectOffNext))
		if capN := int(reflectOffCapN); limit > capN {
			limit = capN
		}
		ptrSz := unsafe.Sizeof(unsafe.Pointer(nil))
		for i := 1; i < limit; i++ {
			p := *(*unsafe.Pointer)(unsafe.Add(table, uintptr(i)*ptrSz))
			if p == nil {
				continue
			}
			mt := (*rtABIType)(p)
			if (mt.kind&abiKindMask) == abiKindFunc && rtTypeName(mt) == wantSig {
				return (*rtABIFuncType)(p)
			}
		}
	}
	return nil
}

func rtWasmParseStackArgsSig(stackArgsType *rtABIType) (wantSig string, isMethod bool) {
	if stackArgsType == nil {
		return "", false
	}
	name := rtTypeName(stackArgsType)
	if len(name) > 10 && name[:9] == "funcargs(" && name[len(name)-1] == ')' {
		return name[9 : len(name)-1], false
	}
	if len(name) > 12 && name[:11] == "methodargs(" && name[len(name)-1] == ')' {
		// methodargs(<rcvr>)(func(...))
		depth := 0
		for i := 10; i < len(name); i++ {
			if name[i] == '(' {
				depth++
			} else if name[i] == ')' {
				depth--
				if depth == 0 {
					if i+2 < len(name) && name[i+1] == '(' {
						return name[i+2 : len(name)-1], true
					}
					break
				}
			}
		}
	}
	return "", false
}

// reflectcall implements runtime.reflectcall on WebAssembly targets for
// unmodified GOROOT reflect.Value.Call / Method.Call / reflect.callMethod.
func reflectcall(stackArgsType *rtABIType, fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset, frameSize uint32, regArgs unsafe.Pointer) {
	_, _ = stackArgsSize, frameSize
	if fn == nil {
		gopanic(plainError("runtime.reflectcall: call of nil function"))
	}
	fn = rtResolveReflectCallFn(fn)
	var wrappedFtyp *rtABIFuncType
	if w := rtWasmLookupDynIfaceWrap(fn); w != nil {
		fn = w.orig
		if !w.isMakeFunc {
			wrappedFtyp = w.ftyp
		}
	}
	codePtr := *(*unsafe.Pointer)(fn)
	isMF, isMV := rtWasmMatchAdapter(codePtr)
	if isMF && rtWasmCallReflectFn != nil {
		var retValid bool
		rtWasmInvokeReflectCallback(rtWasmCallReflectFn, fn, stackArgs, &retValid, regArgs)
		return
	}
	if isMV && rtWasmCallMethodFn != nil {
		var retValid bool
		rtWasmInvokeReflectCallback(rtWasmCallMethodFn, fn, stackArgs, &retValid, regArgs)
		return
	}

	var ftyp *rtABIFuncType
	var isMethod bool
	var found bool
	if wrappedFtyp != nil {
		ftyp = wrappedFtyp
		isMethod = false
		found = true
	} else {
		ftyp, isMethod, found = rtWasmLookupFuncLayout(stackArgsType)
	}
	var wantSig string
	if !found {
		wantSig, isMethod = rtWasmParseStackArgsSig(stackArgsType)
		ftyp = rtWasmFindFuncTypeBySig(wantSig)
	}
	if ftyp == nil {
		ftyp = rtLookupDynMethodFuncType(fn)
		if ftyp != nil {
			isMethod = false
		}
	}
	if ftyp == nil {
		if wantSig == "" && stackArgsType != nil {
			wantSig = rtTypeName(stackArgsType)
		}
		gopanic(plainError("runtime.reflectcall(wasm): unknown callee signature " + wantSig))
	}

	var sigBuf [96]byte
	sig, explicitSRet, hiddenSRet, retChar := rtWasmPlanFuncABI(ftyp, isMethod, sigBuf[:0])
	ent := rtWasmLookupSig(sig)
	if ent == nil || ent.rcAddr == nil {
		gopanic(plainError("runtime.reflectcall(wasm): missing adapter for signature " + string(sig)))
	}

	var rawArgs [64]uint64
	var rawRet uint64
	argIdx := 0

	var sretBuf unsafe.Pointer
	if explicitSRet || hiddenSRet {
		// Compute conservative sret buffer size >= both Go & LLVM result size.
		nIn, nOut := rtWasmFuncCounts(ftyp)
		base := rtWasmFuncParamBase(ftyp)
		var sz uintptr = 64
		for i := 0; i < nOut; i++ {
			rt := rtWasmFuncParamAt(base, nIn+i)
			sz += rt.size + 16
		}
		sretBuf = rtAllocZeroed(sz)
		rawArgs[0] = uint64(uintptr(sretBuf))
		argIdx = 1
	}

	var goOff uintptr
	if isMethod {
		if rtWasmAddr32 {
			rawArgs[argIdx] = uint64(*(*uint32)(stackArgs))
		} else {
			rawArgs[argIdx] = *(*uint64)(stackArgs)
		}
		argIdx++
		goOff = unsafe.Sizeof(uintptr(0))
	}

	nIn, nOut := rtWasmFuncCounts(ftyp)
	base := rtWasmFuncParamBase(ftyp)
	for i := 0; i < nIn; i++ {
		pt := rtWasmFuncParamAt(base, i)
		al := uintptr(pt.align)
		if al < 1 {
			al = 1
		}
		goOff = rtWasmAlignUp(goOff, al)
		if rtWasmIsLargeAgg(pt) {
			rawArgs[argIdx] = uint64(uintptr(unsafe.Add(stackArgs, goOff)))
			argIdx++
		} else {
			rtWasmPackFromGo(pt, true, unsafe.Add(stackArgs, goOff), &rawArgs[0], len(rawArgs), &argIdx)
		}
		goOff += pt.size
	}

	prevCtx := gTLS.closureCtx
	fv := [1]unsafe.Pointer{ent.rcAddr}
	var invoke func(codePtr, ctx, args, ret unsafe.Pointer)
	*(*unsafe.Pointer)(unsafe.Pointer(&invoke)) = unsafe.Pointer(&fv[0])
	invoke(codePtr, fn, unsafe.Pointer(&rawArgs[0]), unsafe.Pointer(&rawRet))
	gTLS.closureCtx = prevCtx

	if nOut == 0 {
		return
	}
	if explicitSRet || hiddenSRet {
		rtWasmCopyResultSRetToGo(ftyp, sretBuf, explicitSRet, stackArgs, uintptr(stackRetOffset))
		return
	}
	if retChar != 'v' {
		outOff := uintptr(stackRetOffset)
		retIdx := 0
		for i := 0; i < nOut; i++ {
			rt := rtWasmFuncParamAt(base, nIn+i)
			al := uintptr(rt.align)
			if al < 1 {
				al = 1
			}
			outOff = rtWasmAlignUp(outOff, al)
			if rt.size > 0 {
				rtWasmUnpackToGo(rt, true, &rawRet, 1, &retIdx, unsafe.Add(stackArgs, outOff))
			}
			outOff += rt.size
		}
	}
}
