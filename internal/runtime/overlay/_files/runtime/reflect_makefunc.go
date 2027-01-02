//go:build llgo && !freestanding && !wasm && !(embedded && sched_none)

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Pure-Go runtime bridge for unmodified GOROOT reflect.makeFuncStub and
// reflect.methodValueCall trampolines emitted by internal/plan9asm.
//
// All entrypoints and helpers in this file and reflect_makefunc_abi.go are
// //go:nosplit so Stage 5 does not synthesize runtime $resume state machines
// and no GC safepoint occurs while raw caller pointers are being transferred
// between hardware argument registers and abi.RegArgs / stack frame storage.

// rtMakeFuncRawArgs matches the stack buffer layout built by the LLVM IR
// trampolines in internal/plan9asm/reflect_makefunc.go:
//
//	64-bit: ints@0 (64B), floats@64 (64B), sretPtr@128 (8B), stackPtr@136 (8B) = 144B
//	32-bit: ints@0 (32B), floats@32 (64B), sretPtr@96 (4B),  stackPtr@100 (4B) = 104B
type rtMakeFuncRawArgs struct {
	ints     [8]uintptr
	floats   [8]uint64
	sretPtr  unsafe.Pointer
	stackPtr unsafe.Pointer
}

// rtMakeFuncRawRets matches the stack return buffer read by the LLVM IR
// trampolines in internal/plan9asm/reflect_makefunc.go:
//
//	64-bit: ints@0 (64B), floats@64 (64B) = 128B
//	32-bit: ints@0 (32B), floats@32 (64B) = 96B
//
// On 386, ints[6] (offset 24) carries the SysV hidden-sret callee-pop flag
// (1 when emitReflectMakeFunc386 must return via retl $4) and ints[7]
// (offset 28) carries the x87 float-return count (0..2) read by
// emitReflectMakeFunc386 to push floats[0..n-1] onto st(0)/st(1).
type rtMakeFuncRawRets struct {
	ints   [8]uintptr
	floats [8]uint64
}

const (
	rtMakeFuncPtrSize = unsafe.Sizeof(uintptr(0))

	_ uint = uint(int64(unsafe.Offsetof(rtMakeFuncRawArgs{}.floats)) - int64(8*rtMakeFuncPtrSize))
	_ uint = uint(int64(8*rtMakeFuncPtrSize) - int64(unsafe.Offsetof(rtMakeFuncRawArgs{}.floats)))
	_ uint = uint(int64(unsafe.Offsetof(rtMakeFuncRawArgs{}.sretPtr)) - int64(8*rtMakeFuncPtrSize+64))
	_ uint = uint(int64(8*rtMakeFuncPtrSize+64) - int64(unsafe.Offsetof(rtMakeFuncRawArgs{}.sretPtr)))
	_ uint = uint(int64(unsafe.Offsetof(rtMakeFuncRawArgs{}.stackPtr)) - int64(9*rtMakeFuncPtrSize+64))
	_ uint = uint(int64(9*rtMakeFuncPtrSize+64) - int64(unsafe.Offsetof(rtMakeFuncRawArgs{}.stackPtr)))
	_ uint = uint(int64(unsafe.Sizeof(rtMakeFuncRawArgs{})) - int64(10*rtMakeFuncPtrSize+64))
	_ uint = uint(int64(10*rtMakeFuncPtrSize+64) - int64(unsafe.Sizeof(rtMakeFuncRawArgs{})))
	_ uint = uint(int64(unsafe.Offsetof(rtMakeFuncRawRets{}.floats)) - int64(8*rtMakeFuncPtrSize))
	_ uint = uint(int64(8*rtMakeFuncPtrSize) - int64(unsafe.Offsetof(rtMakeFuncRawRets{}.floats)))
	_ uint = uint(int64(unsafe.Sizeof(rtMakeFuncRawRets{})) - int64(8*rtMakeFuncPtrSize+64))
	_ uint = uint(int64(8*rtMakeFuncPtrSize+64) - int64(unsafe.Sizeof(rtMakeFuncRawRets{})))
)

// Mirrors of unmodified GOROOT reflect.makeFuncCtxt, makeFuncImpl, Value,
// and methodValue.
type rtMakeFuncCtxt struct {
	fn      uintptr
	stack   unsafe.Pointer
	argLen  uintptr
	regPtrs abi.IntArgRegBitmap
}

type rtMakeFuncImpl struct {
	ctxt rtMakeFuncCtxt
	ftyp *rtABIFuncType
}

type rtReflectValue struct {
	typ  *rtABIType
	ptr  unsafe.Pointer
	flag uintptr
}

type rtMethodValue struct {
	ctxt   rtMakeFuncCtxt
	method int
	rcvr   rtReflectValue
}

type rtSliceHeader struct {
	data unsafe.Pointer
	len  int
	cap  int
}

// rtMakeFuncState is allocated via rtAllocZeroed (noscan=false, no GC trigger)
// so all live pointers in ctxt, regs, and frame remain visible to the GC
// throughout callReflect / callMethod execution and across coroutine suspension.
type rtMakeFuncState struct {
	ctxt        unsafe.Pointer
	ftyp        *rtABIFuncType
	sretPtr     unsafe.Pointer
	framePtr    unsafe.Pointer
	dynFrame    unsafe.Pointer
	retOffset   uintptr
	usesSRet    bool
	retValid    bool
	regs        abi.RegArgs
	inlineFrame [8]uintptr
}

// rtMakeFuncCoroFrame links a suspended reflect.callReflect / reflect.callMethod
// child coroutine frame to its caller's Stage 5 resume state machine.
// Allocated from coroPoolAlloc so caller $resume frames can free it via coroFreeFrame.
type rtMakeFuncCoroFrame struct {
	hdr   coroFrameHeader
	state *rtMakeFuncState
}

// rtReflectMakeFuncCall is invoked by the LLVM IR reflect.makeFuncStub and
// reflect.methodValueCall trampolines.
//
//go:noinline
//go:nosplit
func rtReflectMakeFuncCall(rawArgs *rtMakeFuncRawArgs, rawRets *rtMakeFuncRawRets, callFn, moveFn unsafe.Pointer, isMethod bool) {
	t := (*tlsState)(tlsPtr())
	ctxt := t.closureCtx
	if ctxt == nil || rawArgs == nil || rawRets == nil || callFn == nil || moveFn == nil {
		return
	}

	var ftyp *rtABIFuncType
	if isMethod {
		ftyp = rtResolveMethodFuncType((*rtMethodValue)(ctxt))
	} else {
		ftyp = (*rtMakeFuncImpl)(ctxt).ftyp
	}
	if ftyp == nil {
		return
	}

	plan := rtPlanCCGoReturn(ftyp)
	// Record SysV 386 callee-pop sret flag before any allocation, callback,
	// coroutine suspension, or Return-Flag EH unwind so the asm trampoline
	// always matches the caller's stack cleanup (retl $4 vs retl).
	if GOARCH == "386" && GOOS != "windows" && plan.usesSRet {
		*rtRawIntAt(&rawRets.ints, 6) = 1
	}

	retOffset, totalFrameBytes := rtMakeFuncGoFrameLayout(ftyp)
	state := (*rtMakeFuncState)(rtAllocZeroed(unsafe.Sizeof(rtMakeFuncState{})))
	if state == nil {
		return
	}
	state.ctxt = ctxt
	state.ftyp = ftyp
	state.retOffset = retOffset
	if totalFrameBytes <= unsafe.Sizeof(state.inlineFrame) {
		state.framePtr = unsafe.Pointer(&state.inlineFrame[0])
	} else {
		state.dynFrame = rtAllocZeroed(totalFrameBytes)
		if state.dynFrame == nil {
			return
		}
		state.framePtr = state.dynFrame
	}

	state.usesSRet = plan.usesSRet

	// Unpack caller's hardware/stack arguments into state.regs + state.framePtr.
	var reader rtCCGoArgReader
	state.sretPtr = reader.init(rawArgs, plan.usesSRet)
	rtUnpackCCGoArgsToGoABI(ftyp, &reader, &state.regs, state.framePtr)

	// Populate state.regs.Ptrs from state.regs.Ints before any GC safepoint.
	rtCallRawFn2(moveFn, ctxt, unsafe.Pointer(&state.regs))

	// Invoke reflect.callReflect or reflect.callMethod.
	prevCtx := t.closureCtx
	wrapTok := ehEnterWrapWithCaller(ehWrapKindTransparent)
	rtCallRawFn4(callFn, ctxt, state.framePtr, unsafe.Pointer(&state.retValid), unsafe.Pointer(&state.regs))
	ehLeaveWrap(wrapTok)
	t.closureCtx = prevCtx

	// Handle coroutine suspension inside the MakeFunc / methodValue callback.
	if t.suspFrame != nil {
		cf := (*rtMakeFuncCoroFrame)(coroPoolAlloc(unsafe.Sizeof(rtMakeFuncCoroFrame{})))
		if cf != nil {
			cf.hdr.child = t.suspFrame
			cf.hdr.resume = rtResumeCodePtr(rtReflectMakeFuncResume)
			cf.hdr.state = 0
			cf.hdr.flags = 0
			cf.state = state
			t.suspFrame = unsafe.Pointer(cf)
		}
		return
	}

	if state.retValid {
		rtPackGoABIResultsToCCGo(ftyp, state.retOffset, &state.regs, state.framePtr, rawRets, state.sretPtr, state.usesSRet)
	}
}

// rtReflectMakeFuncResume drives a suspended reflect.callReflect or
// reflect.callMethod coroutine frame to completion and stores the Go result
// tuple into caller-provided retOut.
//
//go:noinline
//go:nosplit
func rtReflectMakeFuncResume(tls, frame, retOut unsafe.Pointer) int32 {
	if frame == nil {
		return coroDone
	}
	cf := (*rtMakeFuncCoroFrame)(frame)
	child := cf.hdr.child
	if child != nil {
		childHdr := (*coroFrameHeader)(child)
		wrapTok := ehEnterWrap(ehWrapKindTransparent)
		fvp := unsafe.Pointer(&childHdr.resume)
		f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&fvp))
		status := f(tls, child, nil)
		ehLeaveWrap(wrapTok)
		if status != coroDone {
			return coroSuspended
		}
		// Holder-Unlinks-Before-Free invariant.
		cf.hdr.child = nil
		coroFreeFrame(child)
	}
	state := cf.state
	cf.state = nil
	if state != nil && state.retValid && retOut != nil && state.ftyp != nil {
		rtPackGoABIResultsToTupleBuf(state.ftyp, state.retOffset, &state.regs, state.framePtr, retOut, true)
	}
	return coroDone
}

//go:noinline
//go:nosplit
func rtCallRawFn2(fnAddr, a0, a1 unsafe.Pointer) {
	if fnAddr == nil {
		return
	}
	mp := rtCurrentM()
	if mp == nil {
		mp = &gMainM
	}
	mp.scratchFV = uintptr(fnAddr)
	mp.scratchPtr = unsafe.Pointer(&mp.scratchFV)
	f := *(*func(unsafe.Pointer, unsafe.Pointer))(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	f(a0, a1)
}

//go:noinline
//go:nosplit
func rtCallRawFn4(fnAddr, a0, a1, a2, a3 unsafe.Pointer) {
	if fnAddr == nil {
		return
	}
	mp := rtCurrentM()
	if mp == nil {
		mp = &gMainM
	}
	mp.scratchFV = uintptr(fnAddr)
	mp.scratchPtr = unsafe.Pointer(&mp.scratchFV)
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer, unsafe.Pointer))(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	wrapTok := ehEnterWrap(ehWrapKindTransparent)
	f(a0, a1, a2, a3)
	ehLeaveWrap(wrapTok)
}

//go:nosplit
func rtMakeFuncTypeUncommon(t *rtABIType) *rtABIUncommonType {
	if t == nil || (t.tflag&abiTFlagUncommon) == 0 {
		return nil
	}
	var base uintptr
	switch t.kind & abiKindMask {
	case abiKindStruct:
		base = unsafe.Sizeof(rtABIStructType{})
	case abiKindPointer:
		base = unsafe.Sizeof(rtABIPtrType{})
	case abiKindFunc:
		base = unsafe.Sizeof(rtABIFuncType{})
	case abiKindSlice:
		base = unsafe.Sizeof(rtABISliceType{})
	case abiKindArray:
		base = unsafe.Sizeof(rtABIArrayType{})
	case abiKindChan:
		base = unsafe.Sizeof(rtABIChanType{})
	case abiKindMap:
		base = unsafe.Sizeof(abiMapType{})
	case abiKindInterface:
		base = unsafe.Sizeof(rtABIInterfaceType{})
	default:
		base = unsafe.Sizeof(rtABIType{})
	}
	return (*rtABIUncommonType)(unsafe.Add(unsafe.Pointer(t), base))
}

//go:nosplit
func rtResolveMethodFuncType(mv *rtMethodValue) *rtABIFuncType {
	if mv == nil || mv.rcvr.typ == nil || mv.method < 0 {
		return nil
	}
	rt := mv.rcvr.typ
	if (rt.kind & abiKindMask) == abiKindInterface {
		it := (*rtABIInterfaceType)(unsafe.Pointer(rt))
		hdr := (*rtSliceHeader)(unsafe.Pointer(&it.methods))
		if hdr.data == nil || mv.method >= hdr.len {
			return nil
		}
		im := (*rtABIImethod)(unsafe.Add(hdr.data, uintptr(mv.method)*unsafe.Sizeof(rtABIImethod{})))
		return (*rtABIFuncType)(rtReflectResolveOff(unsafe.Pointer(rt), im.typ))
	}
	ut := rtMakeFuncTypeUncommon(rt)
	if ut == nil || mv.method >= int(ut.xcount) {
		return nil
	}
	m := (*rtABIMethod)(unsafe.Add(unsafe.Pointer(ut), uintptr(ut.moff)+uintptr(mv.method)*unsafe.Sizeof(rtABIMethod{})))
	return (*rtABIFuncType)(rtReflectResolveOff(unsafe.Pointer(rt), m.mtyp))
}

//go:nosplit
func rtFuncTypeParamBase(ftyp *rtABIFuncType) unsafe.Pointer {
	off := unsafe.Sizeof(rtABIFuncType{})
	if (ftyp.tflag & abiTFlagUncommon) != 0 {
		off += unsafe.Sizeof(rtABIUncommonType{})
	}
	return unsafe.Add(unsafe.Pointer(ftyp), off)
}

//go:nosplit
func rtFuncTypeNumIn(ftyp *rtABIFuncType) int {
	return int(ftyp.inCount)
}

//go:nosplit
func rtFuncTypeNumOut(ftyp *rtABIFuncType) int {
	return int(ftyp.outCount & ((1 << 15) - 1))
}

//go:nosplit
func rtFuncTypeParamAt(base unsafe.Pointer, idx int) *rtABIType {
	return *(**rtABIType)(unsafe.Add(base, uintptr(idx)*rtMakeFuncPtrSize))
}
