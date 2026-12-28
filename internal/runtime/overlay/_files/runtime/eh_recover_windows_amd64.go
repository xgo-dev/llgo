//go:build llgo && windows && amd64

package runtime

import "unsafe"

// Direct-defer recover() frame-depth verifier for Win64 using RtlVirtualUnwind
// EstablisherFrame matching and .llgo_pcln symbol classification.

const (
	ehWinMaxRecoverFrames = 256
	ehWinMaxGorecoverSize = 4096
)

type ehWinRecoverFrame struct {
	ip uintptr
	fp uintptr
}

type ehWinRecoverState struct {
	frames [ehWinMaxRecoverFrames]ehWinRecoverFrame
	count  int
}

//go:nosplit
func ehWinByte(p *byte, i int) byte {
	return *(*byte)(unsafe.Add(unsafe.Pointer(p), uintptr(i)))
}

//go:nosplit
func ehWinEquals(p *byte, n int, lit string) bool {
	if p == nil || n != len(lit) {
		return false
	}
	lp := unsafe.StringData(lit)
	for i := 0; i < n; i++ {
		if ehWinByte(p, i) != ehWinByte(lp, i) {
			return false
		}
	}
	return true
}

//go:nosplit
func ehWinHasPrefix(p *byte, n int, prefix string) bool {
	if p == nil || n < len(prefix) {
		return false
	}
	pp := unsafe.StringData(prefix)
	for i := 0; i < len(prefix); i++ {
		if ehWinByte(p, i) != ehWinByte(pp, i) {
			return false
		}
	}
	return true
}

//go:nosplit
func ehWinHasSuffix(p *byte, n int, suffix string) bool {
	if p == nil || n < len(suffix) {
		return false
	}
	sp := unsafe.StringData(suffix)
	off := n - len(suffix)
	for i := 0; i < len(suffix); i++ {
		if ehWinByte(p, off+i) != ehWinByte(sp, i) {
			return false
		}
	}
	return true
}

//go:nosplit
func ehWinIsDeferThunk(p *byte, n int) bool {
	if p == nil || n < 7 {
		return false
	}
	i := n - 1
	if ehWinByte(p, i) < '0' || ehWinByte(p, i) > '9' {
		return false
	}
	for i >= 0 && ehWinByte(p, i) >= '0' && ehWinByte(p, i) <= '9' {
		i--
	}
	const marker = "$defer"
	if i+1 < len(marker) {
		return false
	}
	mp := unsafe.StringData(marker)
	start := i + 1 - len(marker)
	for j := 0; j < len(marker); j++ {
		if ehWinByte(p, start+j) != ehWinByte(mp, j) {
			return false
		}
	}
	return true
}

//go:nosplit
func ehWinStripResume(p *byte, n int) int {
	if ehWinHasSuffix(p, n, "$sb$resume") {
		return n - 10
	}
	if ehWinHasSuffix(p, n, "$resume") {
		return n - 7
	}
	return n
}

//go:nosplit
func ehWinIsMethodValueThunk(p *byte, n int) bool {
	if p == nil {
		return false
	}
	n = ehWinStripResume(p, n)
	if n < 6 {
		return false
	}
	i := n - 1
	if ehWinByte(p, i) < '0' || ehWinByte(p, i) > '9' {
		return false
	}
	for i >= 0 && ehWinByte(p, i) >= '0' && ehWinByte(p, i) <= '9' {
		i--
	}
	const marker = "$mval"
	if i+1 < len(marker) {
		return false
	}
	mp := unsafe.StringData(marker)
	start := i + 1 - len(marker)
	for j := 0; j < len(marker); j++ {
		if ehWinByte(p, start+j) != ehWinByte(mp, j) {
			return false
		}
	}
	return true
}

//go:nosplit
func ehWinIsDeferChainWrap(p *byte, n int) bool {
	if p == nil {
		return false
	}
	n = ehWinStripResume(p, n)
	const marker = "$dwrap"
	if n <= len(marker) {
		return false
	}
	i := n - 1
	for i >= 0 {
		c := ehWinByte(p, i)
		if (c >= '0' && c <= '9') || c == '_' {
			i--
			continue
		}
		break
	}
	if i+1 < len(marker) {
		return false
	}
	mp := unsafe.StringData(marker)
	start := i + 1 - len(marker)
	for j := 0; j < len(marker); j++ {
		if ehWinByte(p, start+j) != ehWinByte(mp, j) {
			return false
		}
	}
	return true
}

//go:nosplit
func ehWinIsCoroDeferUnwind(p *byte, n int) bool {
	return ehWinHasSuffix(p, n, "$deferUnwind") ||
		ehWinHasSuffix(p, n, "$resumeUnwind") ||
		ehWinHasSuffix(p, n, "$deferUnwind$resume") ||
		ehWinHasSuffix(p, n, ".$deferChain") ||
		ehWinHasSuffix(p, n, ".$deferChain$resume")
}

//go:nosplit
func ehWinIsReflectWrapper(p *byte, n int) bool {
	n = ehWinStripResume(p, n)
	return ehWinEquals(p, n, "reflect.callReflect") ||
		ehWinEquals(p, n, "reflect.makeFuncStub") ||
		ehWinEquals(p, n, "reflect.methodValueCall") ||
		ehWinEquals(p, n, "reflect.callMethod") ||
		ehWinEquals(p, n, "reflect.Value.call") ||
		ehWinEquals(p, n, "(reflect.Value).call") ||
		ehWinEquals(p, n, "runtime.reflectcall") ||
		ehWinEquals(p, n, "runtime.rtReflectCallDispatch") ||
		ehWinEquals(p, n, "runtime.rtWin64CallDefault") ||
		ehWinEquals(p, n, "runtime.rtWin64CallSRet") ||
		ehWinEquals(p, n, "runtime.rtWin64CallFloat3") ||
		ehWinEquals(p, n, "runtime.rtWin64CallFloat4") ||
		ehWinEquals(p, n, "runtime.rtReflectMakeFuncCall") ||
		ehWinEquals(p, n, "runtime.rtReflectMakeFuncResume") ||
		ehWinEquals(p, n, "runtime.rtCallRawFn4")
}

//go:nosplit
func ehWinRttiThunkMatches(wName *byte, wn int, cName *byte, cn int) bool {
	const rttiPrefix = "rtti.thunk."
	if !ehWinHasPrefix(wName, wn, rttiPrefix) || cName == nil || cn == 0 {
		return false
	}
	rest := (*byte)(unsafe.Add(unsafe.Pointer(wName), len(rttiPrefix)))
	rn := wn - len(rttiPrefix)
	if cn == rn {
		eq := true
		for i := 0; i < cn; i++ {
			if ehWinByte(rest, i) != ehWinByte(cName, i) {
				eq = false
				break
			}
		}
		if eq {
			return true
		}
	}
	if rn < 5 || ehWinByte(rest, 0) != '(' {
		return false
	}
	depth, closeIdx := 0, -1
	for i := 0; i < rn; i++ {
		switch ehWinByte(rest, i) {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx <= 1 || closeIdx+1 >= rn || ehWinByte(rest, closeIdx+1) != '.' {
		return false
	}
	recvStart, isPtr := 1, false
	if ehWinByte(rest, recvStart) == '*' {
		isPtr = true
		recvStart++
	}
	headEnd := closeIdx
	for i := recvStart; i < closeIdx; i++ {
		if ehWinByte(rest, i) == '[' {
			headEnd = i
			break
		}
	}
	searchFrom := recvStart
	for i := headEnd - 1; i >= recvStart; i-- {
		if ehWinByte(rest, i) == '/' {
			searchFrom = i + 1
			break
		}
	}
	dot := -1
	for i := searchFrom; i < headEnd; i++ {
		if ehWinByte(rest, i) == '.' {
			dot = i
			break
		}
	}
	if dot <= searchFrom {
		return false
	}
	pkgLen := dot - recvStart
	typLen := closeIdx - (dot + 1)
	methLen := rn - (closeIdx + 1)
	wantLen := pkgLen + 1 + typLen + methLen
	if isPtr {
		wantLen += 3
	}
	if cn != wantLen {
		return false
	}
	pos := 0
	for i := 0; i < pkgLen; i++ {
		if ehWinByte(cName, pos) != ehWinByte(rest, recvStart+i) {
			return false
		}
		pos++
	}
	if isPtr {
		if ehWinByte(cName, pos) != '.' || ehWinByte(cName, pos+1) != '(' || ehWinByte(cName, pos+2) != '*' {
			return false
		}
		pos += 3
	} else {
		if ehWinByte(cName, pos) != '.' {
			return false
		}
		pos++
	}
	for i := 0; i < typLen; i++ {
		if ehWinByte(cName, pos) != ehWinByte(rest, dot+1+i) {
			return false
		}
		pos++
	}
	if isPtr {
		if ehWinByte(cName, pos) != ')' {
			return false
		}
		pos++
	}
	for i := 0; i < methLen; i++ {
		if ehWinByte(cName, pos) != ehWinByte(rest, closeIdx+1+i) {
			return false
		}
		pos++
	}
	return true
}

//go:nosplit
func ehWinIsTransparent(wName *byte, wn int, cName *byte, cn int) bool {
	if wName == nil || wn == 0 {
		// reflect.makeFuncStub and reflect.methodValueCall are emitted as raw
		// LLVM IR trampolines by plan9asm without .llgo_pcln records; they are
		// the exclusive callers of runtime.rtReflectMakeFuncCall.
		return ehWinEquals(cName, cn, "runtime.rtReflectMakeFuncCall")
	}
	// Compiler-synthesized $deferUnwind/$resumeUnwind/$deferChain helpers always
	// push ehWrapKindDeferUnwind (checked via ehIsMarkedTransparent before this
	// symbol fallback), so never match them by suffix alone.
	if ehWinIsDeferThunk(wName, wn) ||
		ehWinIsDeferChainWrap(wName, wn) ||
		ehWinIsMethodValueThunk(wName, wn) ||
		ehWinIsReflectWrapper(wName, wn) ||
		ehWinHasPrefix(wName, wn, "rtti.promoted.") {
		return true
	}
	if ehWinRttiThunkMatches(wName, wn, cName, cn) {
		return true
	}
	const exprSuffix = "$expr"
	if ehWinHasSuffix(wName, wn, exprSuffix) && cName != nil && cn > 0 {
		end := wn - len(exprSuffix)
		dot := end - 1
		for dot >= 0 && ehWinByte(wName, dot) != '.' {
			dot--
		}
		if dot < 0 {
			return false
		}
		methLen := end - dot
		if cn < methLen {
			return false
		}
		cOff := cn - methLen
		for i := 0; i < methLen; i++ {
			if ehWinByte(wName, dot+i) != ehWinByte(cName, cOff+i) {
				return false
			}
		}
		return true
	}
	return false
}

//go:nosplit
func ehWinGorecoverCodePtr(fromDeferThunk bool) uintptr {
	fn := gorecover
	if fromDeferThunk {
		fn = gorecoverDefer
	}
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
		return *(*uintptr)(fv)
	}
	return 0
}

func ehWinFrameSym(f ehWinRecoverFrame) (*byte, int) {
	qpc := f.ip
	if qpc > 1 {
		qpc--
	}
	if name := rtPCLNSymName(qpc); len(name) > 0 {
		return unsafe.StringData(name), len(name)
	}
	return nil, 0
}

//go:nosplit
func ehWinRecoverFrameAt(st *ehWinRecoverState, idx int) *ehWinRecoverFrame {
	return (*ehWinRecoverFrame)(unsafe.Add(unsafe.Pointer(&st.frames), uintptr(idx)*unsafe.Sizeof(ehWinRecoverFrame{})))
}

//go:nosplit
func ehWinFindSlotFrame(st *ehWinRecoverState, startIdx int, slot *llgoEHSlot) int {
	if slot == nil || slot.ownerFP == 0 || startIdx < 0 || startIdx >= st.count {
		return -1
	}
	wantFP := slot.ownerFP
	for j := startIdx; j < st.count; j++ {
		if ehWinRecoverFrameAt(st, j).fp == wantFP {
			return j
		}
	}
	return -1
}

//go:nosplit
func ehWinIsCoroRecoverWrap(p *byte, n int) bool {
	return ehWinEquals(p, n, "runtime.panicDeferResume") ||
		ehWinEquals(p, n, "runtime.rtRecoverWrapResume") ||
		ehWinEquals(p, n, "runtime.rtForwardWrapResume") ||
		ehWinEquals(p, n, "runtime.rtCallResume") ||
		ehWinEquals(p, n, "runtime.ehDrivePanicDeferChild")
}

//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrap(kind uint32) uint32 {
	mp := gTLS.m
	if mp == nil || (mp.ehSlot == nil && kind != ehWrapKindSingleBody) {
		return ehWrapNoTok
	}
	return ehWrapPushFP(mp, ehWinCallerEstablisher(), kind)
}

// ehWinCallerEstablishers2 returns the canonical Win64 EstablisherFrames of
// (caller, grandparent) relative to ehEnterWrapWithCaller's caller.
//
//go:noinline
//go:nosplit
func ehWinCallerEstablishers2() (callerFP, grandFP uintptr) {
	ctx, slot, page := winAcquireContext()
	if ctx == nil {
		return 0, 0
	}
	winRtlCaptureContext(ctx)
	for step := 0; step < 4; step++ {
		pc := uintptr(ctx.rip)
		if pc == 0 {
			break
		}
		var imageBase uintptr
		fn := winRtlLookupFunctionEntry(pc, &imageBase, nil)
		var establisher uintptr
		if fn == nil {
			if ctx.rsp == 0 {
				break
			}
			establisher = uintptr(ctx.rsp)
			ctx.rip = *(*uint64)(unsafe.Pointer(uintptr(ctx.rsp)))
			ctx.rsp += 8
		} else {
			var handlerData unsafe.Pointer
			winRtlVirtualUnwind(winUnwFlagNHandler, imageBase, pc, fn, ctx, &handlerData, &establisher, nil)
		}
		if step == 2 {
			callerFP = establisher
		} else if step == 3 {
			grandFP = establisher
		}
	}
	winReleaseContext(slot, page)
	return callerFP, grandFP
}

//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrapWithCaller(kind uint32) uint32 {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return ehWrapNoTok
	}
	callerFP, grandFP := ehWinCallerEstablishers2()
	tok := ehWrapNoTok
	if grandFP > callerFP {
		tok = ehWrapPushFP(mp, grandFP, kind)
	}
	tok2 := ehWrapPushFP(mp, callerFP, kind)
	if tok == ehWrapNoTok {
		return tok2
	}
	return tok
}

//go:noinline
func ehDirectHostMatchesOwnerFP(wantFP uintptr) bool {
	mp := gTLS.m
	if wantFP == 0 {
		return false
	}
	ctx, ctxSlot, ctxPage := winAcquireContext()
	if ctx == nil {
		return false
	}
	winRtlCaptureContext(ctx)
	var st ehWinRecoverState
	for st.count < 16 {
		pc := uintptr(ctx.rip)
		if pc == 0 {
			break
		}
		var imageBase uintptr
		fn := winRtlLookupFunctionEntry(pc, &imageBase, nil)
		var establisher uintptr
		if fn == nil {
			if ctx.rsp == 0 {
				break
			}
			establisher = uintptr(ctx.rsp)
			ctx.rip = *(*uint64)(unsafe.Pointer(uintptr(ctx.rsp)))
			ctx.rsp += 8
		} else {
			var handlerData unsafe.Pointer
			winRtlVirtualUnwind(winUnwFlagNHandler, imageBase, pc, fn, ctx, &handlerData, &establisher, nil)
		}
		*ehWinRecoverFrameAt(&st, st.count) = ehWinRecoverFrame{ip: pc, fp: establisher}
		st.count++
		if establisher >= wantFP {
			break
		}
	}
	winReleaseContext(ctxSlot, ctxPage)
	for idx := 2; idx < st.count; idx++ {
		fr := *ehWinRecoverFrameAt(&st, idx)
		if fr.fp == wantFP {
			return true
		}
		if !ehIsMarkedDeferUnwind(mp, fr.fp) {
			return false
		}
	}
	return false
}

//go:noinline
func ehWinRecoverDirect(fromDeferThunk bool) any {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return nil
	}
	slot := (*llgoEHSlot)(mp.ehSlot)
	stopFP := uintptr(0)
	for s := slot; s != nil; s = s.prevSlot {
		if s.ownerFP > stopFP {
			stopFP = s.ownerFP
		}
	}
	if stopFP == 0 {
		return nil
	}

	ctx, ctxSlot, ctxPage := winAcquireContext()
	if ctx == nil {
		return nil
	}
	winRtlCaptureContext(ctx)

	var st ehWinRecoverState
	for st.count < ehWinMaxRecoverFrames {
		pc := uintptr(ctx.rip)
		if pc == 0 {
			break
		}
		var imageBase uintptr
		fn := winRtlLookupFunctionEntry(pc, &imageBase, nil)
		var establisher uintptr
		if fn == nil {
			if ctx.rsp == 0 {
				break
			}
			establisher = uintptr(ctx.rsp)
			ctx.rip = *(*uint64)(unsafe.Pointer(uintptr(ctx.rsp)))
			ctx.rsp += 8
		} else {
			var handlerData unsafe.Pointer
			winRtlVirtualUnwind(winUnwFlagNHandler, imageBase, pc, fn, ctx, &handlerData, &establisher, nil)
		}
		*ehWinRecoverFrameAt(&st, st.count) = ehWinRecoverFrame{ip: pc, fp: establisher}
		st.count++
		if establisher >= stopFP {
			break
		}
	}
	winReleaseContext(ctxSlot, ctxPage)
	if st.count < 2 {
		return nil
	}

	callerIdx := 1
	gorecEntry := ehWinGorecoverCodePtr(fromDeferThunk)
	f1 := ehWinRecoverFrameAt(&st, 1)
	if gorecEntry != 0 && f1.ip > gorecEntry && f1.ip-gorecEntry < ehWinMaxGorecoverSize {
		callerIdx = 2
	}
	if callerIdx >= st.count {
		return nil
	}

	callerName, callerLen := ehWinFrameSym(*ehWinRecoverFrameAt(&st, callerIdx))
	if fromDeferThunk {
		hostIdx := callerIdx + 1
		poppedRecoveredSlot := false
		needHostAfterChain := false
		for hostIdx < st.count {
			if slot != nil && ehWinRecoverFrameAt(&st, hostIdx).fp == slot.ownerFP {
				if slot.goexitActive != 0 || slot.ex == nil || slot.ex.isGoexit != 0 || slot.ex.recovered == 0 {
					return nil
				}
				poppedRecoveredSlot = true
				if slot.fromDeferChain != 0 {
					needHostAfterChain = true
				}
				slot = slot.prevSlot
				for slot != nil && slot.superseded != 0 && slot.goexitActive == 0 {
					slot = slot.prevSlot
				}
			}
			hf := *ehWinRecoverFrameAt(&st, hostIdx)
			if ehIsMarkedDeferUnwind(mp, hf.fp) ||
				(needHostAfterChain && ehIsMarkedCoroRecoverWrap(mp, hf.fp)) {
				hostIdx++
				continue
			}
			hn, hl := ehWinFrameSym(hf)
			if needHostAfterChain && ehWinIsCoroRecoverWrap(hn, hl) {
				hostIdx++
				continue
			}
			break
		}
		if hostIdx >= st.count {
			return nil
		}
		if slot == nil {
			return nil
		}
		ex := slot.ex
		if ex == nil || ex.isGoexit != 0 || ex.recovered != 0 {
			return nil
		}
		ownerIdx := ehWinFindSlotFrame(&st, callerIdx, slot)
		if ownerIdx <= hostIdx {
			return nil
		}
		prevName, prevLen := ehWinFrameSym(*ehWinRecoverFrameAt(&st, hostIdx))
		for k := hostIdx + 1; k < ownerIdx; k++ {
			kf := *ehWinRecoverFrameAt(&st, k)
			if ehIsMarkedTransparent(mp, kf.fp) ||
				(poppedRecoveredSlot && ehIsMarkedCoroRecoverWrap(mp, kf.fp)) {
				prevName, prevLen = nil, 0
				continue
			}
			kn, kl := ehWinFrameSym(kf)
			if !rtPCLNIsWrapperPC(kf.ip) && !ehWinIsTransparent(kn, kl, prevName, prevLen) &&
				!(poppedRecoveredSlot && ehWinIsCoroRecoverWrap(kn, kl)) {
				return nil
			}
			prevName, prevLen = kn, kl
		}
		ex.recovered = 1
		return *(*any)(unsafe.Pointer(&ex.panicVal))
	}

	ex := slot.ex
	if ex == nil || ex.isGoexit != 0 || ex.recovered != 0 {
		return nil
	}
	ownerIdx := ehWinFindSlotFrame(&st, callerIdx, slot)
	if ownerIdx <= callerIdx {
		return nil
	}
	prevName, prevLen := callerName, callerLen
	for k := callerIdx + 1; k < ownerIdx; k++ {
		kf := *ehWinRecoverFrameAt(&st, k)
		if ehIsMarkedTransparent(mp, kf.fp) {
			prevName, prevLen = nil, 0
			continue
		}
		kn, kl := ehWinFrameSym(kf)
		if !rtPCLNIsWrapperPC(kf.ip) && !ehWinIsTransparent(kn, kl, prevName, prevLen) {
			return nil
		}
		prevName, prevLen = kn, kl
	}
	ex.recovered = 1
	return *(*any)(unsafe.Pointer(&ex.panicVal))
}
