//go:build llgo && wasm

package runtime

import "unsafe"

// WebAssembly runtime.reflectcall implementation and cold signature-lookup
// fallbacks. Split from wasm_reflect.go to keep runtime files compact while
// preserving zero GC-triggering allocations between argument packing and
// callee dispatch.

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

//go:noinline
func rtWasmPanicReflectCallNil() {
	gopanic(plainError("runtime.reflectcall: call of nil function"))
}

//go:noinline
func rtWasmPanicReflectCallUnknownSig(wantSig string, stackArgsType *rtABIType) {
	if wantSig == "" && stackArgsType != nil {
		wantSig = rtTypeName(stackArgsType)
	}
	gopanic(plainError("runtime.reflectcall(wasm): unknown callee signature " + wantSig))
}

//go:noinline
func rtWasmPanicReflectCallMissingAdapter(ftyp *rtABIFuncType, isMethod bool) {
	var sigBuf rtWasmSigBuf
	rtWasmPlanFuncABI(ftyp, isMethod, &sigBuf)
	gopanic(plainError("runtime.reflectcall(wasm): missing adapter for signature " + string(sigBuf.data[:sigBuf.n])))
}

//go:noinline
//go:nosplit
func rtWasmPlanAndLookupReflectCall(ftyp *rtABIFuncType, isMethod bool) (rcAddr unsafe.Pointer, explicitSRet, hiddenSRet bool, retChar byte) {
	var sigBuf rtWasmSigBuf
	explicitSRet, hiddenSRet, retChar = rtWasmPlanFuncABI(ftyp, isMethod, &sigBuf)
	ent := rtWasmLookupSig(&sigBuf)
	if ent == nil || ent.rcAddr == nil {
		return nil, false, false, 0
	}
	return ent.rcAddr, explicitSRet, hiddenSRet, retChar
}

//go:noinline
//go:nosplit
func rtWasmPackReflectCallArgs(
	ftyp *rtABIFuncType,
	isMethod bool,
	explicitSRet, hiddenSRet bool,
	stackArgs unsafe.Pointer,
	rawBuf *[65]uint64,
) (sretBuf unsafe.Pointer) {
	argIdx := 0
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
		rawBuf[0] = uint64(uintptr(sretBuf))
		argIdx = 1
	}

	var goOff uintptr
	if isMethod {
		if rtWasmAddr32 {
			rawBuf[argIdx] = uint64(*(*uint32)(stackArgs))
		} else {
			rawBuf[argIdx] = *(*uint64)(stackArgs)
		}
		argIdx++
		goOff = unsafe.Sizeof(uintptr(0))
	}

	nIn, _ := rtWasmFuncCounts(ftyp)
	base := rtWasmFuncParamBase(ftyp)
	for i := 0; i < nIn; i++ {
		pt := rtWasmFuncParamAt(base, i)
		al := uintptr(pt.align)
		if al < 1 {
			al = 1
		}
		goOff = rtWasmAlignUp(goOff, al)
		if rtWasmIsLargeAgg(pt) {
			rawBuf[argIdx] = uint64(uintptr(unsafe.Add(stackArgs, goOff)))
			argIdx++
		} else {
			rtWasmPackFromGo(pt, true, unsafe.Add(stackArgs, goOff), &rawBuf[0], 64, &argIdx)
		}
		goOff += pt.size
	}
	return sretBuf
}

//go:noinline
//go:nosplit
func rtWasmFinishReflectCallReturn(
	ftyp *rtABIFuncType,
	sretBuf unsafe.Pointer,
	explicitSRet, hiddenSRet bool,
	retChar byte,
	rawBuf *[65]uint64,
	stackArgs unsafe.Pointer,
	stackRetOffset uint32,
) {
	nIn, nOut := rtWasmFuncCounts(ftyp)
	if nOut == 0 {
		return
	}
	if explicitSRet || hiddenSRet {
		rtWasmCopyResultSRetToGo(ftyp, sretBuf, explicitSRet, stackArgs, uintptr(stackRetOffset))
		return
	}
	if retChar != 'v' {
		base := rtWasmFuncParamBase(ftyp)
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
				rtWasmUnpackToGo(rt, true, &rawBuf[64], 1, &retIdx, unsafe.Add(stackArgs, outOff))
			}
			outOff += rt.size
		}
	}
}

type rtWasmReflectCallCoroFrame struct {
	hdr       coroFrameHeader
	stackArgs unsafe.Pointer
	retOut    unsafe.Pointer
	tmpRetOut unsafe.Pointer
	retBytes  uintptr
}

// rtWasmMultiResultSize computes the canonical Go struct payload size used by
// coroutine *retOut buffers (matching goir.MultiResultLayout byte-for-byte).
//
//go:nosplit
func rtWasmMultiResultSize(ft *rtABIFuncType) uintptr {
	nIn, nOut := rtWasmFuncCounts(ft)
	if nOut == 0 {
		return 0
	}
	base := rtWasmFuncParamBase(ft)
	if nOut == 1 {
		rt := rtWasmFuncParamAt(base, nIn)
		if rt == nil {
			return 0
		}
		return rt.size
	}
	var off uintptr
	var maxAlign uintptr = 1
	for i := 0; i < nOut; i++ {
		rt := rtWasmFuncParamAt(base, nIn+i)
		if rt == nil {
			continue
		}
		al := uintptr(rt.align)
		if al < 1 {
			al = 1
		}
		if al > maxAlign {
			maxAlign = al
		}
		off = rtWasmAlignUp(off, al) + rt.size
		if i == nOut-1 && rt.size == 0 && off > 0 {
			off++
		}
	}
	return rtWasmAlignUp(off, maxAlign)
}

// rtWasmReflectCallResume drives a suspended compiled callee invoked through
// runtime.reflectcall to completion, delivering its Go result tuple into
// stackArgs+stackRetOffset and signalling callerRetOut=true so reflectcall
// skips synchronous sret/rawRet unpacking.
//
//go:noinline
//go:nosplit
func rtWasmReflectCallResume(tls, frame, callerRetOut unsafe.Pointer) int32 {
	if frame == nil {
		return coroDone
	}
	cf := (*rtWasmReflectCallCoroFrame)(frame)
	child := cf.hdr.child
	if child != nil {
		childHdr := (*coroFrameHeader)(child)
		dst := cf.tmpRetOut
		if dst == nil {
			dst = cf.retOut
		}
		status := rtCallResume(childHdr.resume, tls, child, dst)
		if status != coroDone {
			return coroSuspended
		}
		// Holder-Unlinks-Before-Free invariant.
		cf.hdr.child = nil
		coroFreeFrame(child)
	}
	if cf.retOut != nil && cf.retBytes > 0 {
		if cf.tmpRetOut != nil {
			rtGCWriteBarrierRange(cf.retOut, cf.tmpRetOut, cf.retBytes)
		} else if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
			gcWriteBarrierRange(cf.retOut, cf.retBytes)
		}
	}
	cf.stackArgs = nil
	cf.retOut = nil
	cf.tmpRetOut = nil
	if callerRetOut != nil {
		*(*bool)(callerRetOut) = true
	}
	return coroDone
}

// rtWasmReflectCallInvoke dispatches a compiled Wasm reflectcall invoker and,
// when the callee suspends, wraps its coroutine frame so resumption delivers Go
// return values directly into stackArgs+stackRetOffset.
//
//go:noinline
//go:nosplit
func rtWasmReflectCallInvoke(
	rcAddr, codePtr, fn, rawArgs, rawRet, stackArgs unsafe.Pointer,
	stackArgsSize, stackRetOffset uint32,
	ftyp *rtABIFuncType,
) bool {
	rtWasmCallInvoker4(rcAddr, codePtr, fn, rawArgs, rawRet)
	if gTLS.suspFrame != nil {
		cf := (*rtWasmReflectCallCoroFrame)(coroPoolAlloc(unsafe.Sizeof(rtWasmReflectCallCoroFrame{})))
		if cf != nil {
			var retOut, tmpRetOut unsafe.Pointer
			var retBytes uintptr
			if stackArgs != nil && stackArgsSize > stackRetOffset {
				retOut = unsafe.Add(stackArgs, uintptr(stackRetOffset))
				retBytes = uintptr(stackArgsSize - stackRetOffset)
				if need := rtWasmMultiResultSize(ftyp); need > retBytes {
					tmpRetOut = rtAllocZeroed(need)
				}
			}
			cf.hdr.child = gTLS.suspFrame
			cf.hdr.resume = rtResumeCodePtr(rtWasmReflectCallResume)
			cf.hdr.state = 0
			cf.hdr.flags = cframeFlagCFrame
			cf.stackArgs = stackArgs
			cf.retOut = retOut
			cf.tmpRetOut = tmpRetOut
			cf.retBytes = retBytes
			gTLS.suspFrame = unsafe.Pointer(cf)
		}
		return true
	}
	return false
}

// reflectcall implements runtime.reflectcall on WebAssembly targets for
// unmodified GOROOT reflect.Value.Call / Method.Call / reflect.callMethod.
func reflectcall(stackArgsType *rtABIType, fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset, frameSize uint32, regArgs unsafe.Pointer) {
	_ = frameSize
	if fn == nil {
		rtWasmPanicReflectCallNil()
		return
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
		retValidBuf := (*bool)(rtAllocZeroed(8))
		rtWasmInvokeReflectCallback(rtWasmCallReflectFn, fn, stackArgs, retValidBuf, regArgs)
		keepAlive(stackArgs)
		keepAlive(unsafe.Pointer(retValidBuf))
		return
	}
	if isMV && rtWasmCallMethodFn != nil {
		retValidBuf := (*bool)(rtAllocZeroed(8))
		rtWasmInvokeReflectCallback(rtWasmCallMethodFn, fn, stackArgs, retValidBuf, regArgs)
		keepAlive(stackArgs)
		keepAlive(unsafe.Pointer(retValidBuf))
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
		rtWasmPanicReflectCallUnknownSig(wantSig, stackArgsType)
		return
	}

	rcAddr, explicitSRet, hiddenSRet, retChar := rtWasmPlanAndLookupReflectCall(ftyp, isMethod)
	if rcAddr == nil {
		rtWasmPanicReflectCallMissingAdapter(ftyp, isMethod)
		return
	}

	// rawBuf[0..63] holds rawArgs; rawBuf[64] holds rawRet (GC-scanned, no GC trigger).
	rawBuf := (*[65]uint64)(rtAllocZeroed(65 * 8))
	sretBuf := rtWasmPackReflectCallArgs(ftyp, isMethod, explicitSRet, hiddenSRet, stackArgs, rawBuf)

	prevCtx := gTLS.closureCtx
	suspended := rtWasmReflectCallInvoke(
		rcAddr, codePtr, fn, unsafe.Pointer(&rawBuf[0]), unsafe.Pointer(&rawBuf[64]),
		stackArgs, stackArgsSize, stackRetOffset, ftyp,
	)
	gTLS.closureCtx = prevCtx
	keepAlive(stackArgs)
	keepAlive(unsafe.Pointer(rawBuf))

	if !suspended {
		rtWasmFinishReflectCallReturn(ftyp, sretBuf, explicitSRet, hiddenSRet, retChar, rawBuf, stackArgs, stackRetOffset)
	}
	keepAlive(sretBuf)
}
