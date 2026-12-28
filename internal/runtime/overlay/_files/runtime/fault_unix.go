//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// Hardware fault-to-panic error type, direct-defer recover() depth checks, and signal helpers.
var rtPanicOnFault bool

type errorAddressString struct {
	msg  string
	addr uintptr
}

func (e errorAddressString) RuntimeError() {}
func (e errorAddressString) Error() string { return "runtime error: " + e.msg }
func (e errorAddressString) Addr() uintptr { return e.addr }

//go:linkname ehLLVMFrameAddress llvm.frameaddress.p0
func ehLLVMFrameAddress(level int32) unsafe.Pointer

//go:nosplit
func ehResolveFaultLP(exClass uint64, ex unsafe.Pointer, actions int32, fallbackLP, fallbackAction uintptr) (uintptr, uintptr) {
	if exClass == llgoExceptionClass && ex != nil && fallbackLP != 0 {
		e := (*llgoUnwindException)(ex)
		if e.isFault != 0 {
			if actions&uaCleanupPhase != 0 {
				e.isFault = 0
			}
			return fallbackLP, fallbackAction
		}
	}
	return 0, 0
}

//go:noinline
//go:nosplit
func ehRaiseFaultVal(ef efaceWord) {
	ex := (*llgoUnwindException)(rtAllocZeroed(unsafe.Sizeof(llgoUnwindException{})))
	ex.exceptionClass = llgoExceptionClass
	ex.panicVal = ef
	ex.isFault = 1
	ehLinkInFlight(ex)

	_ = unwindForcedUnwind(unsafe.Pointer(ex), ehStopCodePtr(), nil)
	ehUnlinkInFlight(ex)
	ehPrintUncaughtAndExit(ex)
}

// rtPanicFault is the ucontext target for SIGSEGV/SIGBUS when panicOnFault is enabled.
//
//go:noinline
func rtPanicFault(addr uintptr) {
	var e any = errorAddressString{msg: "invalid memory address or nil pointer dereference", addr: addr}
	ehRaiseFaultVal(*(*efaceWord)(unsafe.Pointer(&e)))
}

//go:nosplit
func rtFaultPanicCodePtr() uintptr {
	fn := rtPanicFault
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

// rtFaultCurrentGPanicOnFault checks whether the faulting goroutine enabled
// debug.SetPanicOnFault(true) using strictly async-signal-safe TLS reads.
//
//go:nosplit
func rtFaultCurrentGPanicOnFault() bool {
	if gp := rtResolveCurrentG(&gTLS, gTLS.m); gp != nil {
		return gp.panicOnFault
	}
	return rtPanicOnFault
}

// rtArm64IsLeafFrame reports whether faultPC is executing inside a shrink-wrapped
// arm64 leaf function that has not pushed (x29, x30) onto the stack.
// Bounds fp strictly against sp (matching pprof_sampling_unix.go) and prefers
// the lock-free .llgo_pcln entry address before touching caller lr-4 so bogus
// registers cannot fault recursively inside the signal handler.
//
//go:nosplit
func rtArm64IsLeafFrame(faultPC, lr, fp, sp uintptr) bool {
	if faultPC < ehMinValidAddr || (faultPC&3) != 0 {
		return false
	}
	if sp != 0 && fp >= sp && fp-sp < ehMaxLeafFPDelta && (fp&7) == 0 {
		if *(*uintptr)(unsafe.Pointer(fp + 8)) == lr {
			return false
		}
	}
	target := rtPCLNEntryAddrNoAlloc(faultPC)
	if target == 0 {
		if lr < ehMinValidAddr || (lr&3) != 0 {
			return false
		}
		var dist uintptr
		if lr >= faultPC {
			dist = lr - faultPC
		} else {
			dist = faultPC - lr
		}
		if dist >= ehMaxArm64BLDist {
			return false
		}
		callInsn := *(*uint32)(unsafe.Pointer(lr - 4))
		if (callInsn & 0xfc000000) != 0x94000000 {
			return false
		}
		imm26 := int32(callInsn & 0x03ffffff)
		if (imm26 & 0x02000000) != 0 {
			imm26 |= ^int32(0x03ffffff)
		}
		target = uintptr(int64(lr-4) + int64(imm26)*4)
	}
	if target < ehMinValidAddr || target > faultPC || faultPC-target >= ehMaxLeafFuncScanBytes {
		return false
	}
	// Scan instructions between function entry and faultPC for any 64-bit
	// `stp x29, x30, [sp, ...]` frame prologue store.
	for pc := target; pc < faultPC; pc += 4 {
		w := *(*uint32)(unsafe.Pointer(pc))
		if (w & 0xff407fff) == 0xa9007bfd {
			return false
		}
	}
	return true
}

// --- Direct-defer recover() frame depth enforcement ---

const (
	ehMaxRecoverSteps      = 4096
	ehMinValidAddr         = uintptr(4096)      // Reject low/null page pointers before dereferencing
	ehMaxLeafFPDelta       = uintptr(512 << 10) // 512 KiB max SP->FP delta for leaf check (matches pprof_sampling_unix)
	ehMaxLeafFuncScanBytes = uintptr(4096)      // Max arm64 leaf function prologue scan distance
	ehMaxArm64BLDist       = uintptr(64 << 20)  // Conservative text-segment distance for direct arm64 `bl` caller
	ehMaxFPDelta           = uintptr(16 << 20)  // 16 MiB max stack frame walk span (supports large stack frames)
	ehMaxGorecoverCodeSize = uintptr(256)       // Upper bound on runtime.gorecover wrapper code size
	ehMaxSymCStrLen        = 512                // Cap for C-string symbol scans from dladdr
)

type ehRecoverFrame struct {
	ip uintptr
	fp uintptr
}

//go:nosplit
func ehGorecoverCodePtr() uintptr {
	fn := gorecover
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

//go:nosplit
func ehCStrLen(p *byte) int {
	if p == nil {
		return 0
	}
	n := 0
	for n < ehMaxSymCStrLen && *(*byte)(unsafe.Add(unsafe.Pointer(p), uintptr(n))) != 0 {
		n++
	}
	return n
}

//go:nosplit
func ehCStrByte(p *byte, i int) byte {
	return *(*byte)(unsafe.Add(unsafe.Pointer(p), uintptr(i)))
}

//go:nosplit
func ehCStrEquals(p *byte, n int, s string) bool {
	if p == nil || n != len(s) {
		return false
	}
	for i := 0; i < n; i++ {
		if ehCStrByte(p, i) != s[i] {
			return false
		}
	}
	return true
}

//go:nosplit
func ehCStrHasPrefix(p *byte, n int, prefix string) bool {
	if p == nil || n < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if ehCStrByte(p, i) != prefix[i] {
			return false
		}
	}
	return true
}

//go:nosplit
func ehCStrHasSuffix(p *byte, n int, suffix string) bool {
	if p == nil || n < len(suffix) {
		return false
	}
	off := n - len(suffix)
	for i := 0; i < len(suffix); i++ {
		if ehCStrByte(p, off+i) != suffix[i] {
			return false
		}
	}
	return true
}

// ehIsDeferThunkName reports whether a symbol ends with `$defer<digits>`
// (synthesized during GoIR construction for `defer recover()` or `defer i.M(...)`).
//
//go:nosplit
func ehIsDeferThunkName(p *byte, n int) bool {
	if p == nil || n < 7 {
		return false
	}
	i := n - 1
	if ehCStrByte(p, i) < '0' || ehCStrByte(p, i) > '9' {
		return false
	}
	for i >= 0 && ehCStrByte(p, i) >= '0' && ehCStrByte(p, i) <= '9' {
		i--
	}
	const marker = "$defer"
	if i+1 < len(marker) {
		return false
	}
	start := i + 1 - len(marker)
	for j := 0; j < len(marker); j++ {
		if ehCStrByte(p, start+j) != marker[j] {
			return false
		}
	}
	return true
}

//go:nosplit
func ehStripResumeSuffix(p *byte, n int) int {
	const resumeSuffix = "$resume"
	if ehCStrHasSuffix(p, n, resumeSuffix) {
		return n - len(resumeSuffix)
	}
	return n
}

// ehIsMethodValueThunkName reports whether a symbol ends with `$mval<digits>`
// (optionally followed by `$resume`), synthesized for bound method values.
//
//go:nosplit
func ehIsMethodValueThunkName(p *byte, n int) bool {
	if p == nil {
		return false
	}
	n = ehStripResumeSuffix(p, n)
	if n < 6 {
		return false
	}
	i := n - 1
	if ehCStrByte(p, i) < '0' || ehCStrByte(p, i) > '9' {
		return false
	}
	for i >= 0 && ehCStrByte(p, i) >= '0' && ehCStrByte(p, i) <= '9' {
		i--
	}
	const marker = "$mval"
	if i+1 < len(marker) {
		return false
	}
	start := i + 1 - len(marker)
	for j := 0; j < len(marker); j++ {
		if ehCStrByte(p, start+j) != marker[j] {
			return false
		}
	}
	return true
}

// ehIsDeferChainWrapName reports whether a symbol is a range-over-func defer
// chain argument wrapper (`$dwrap<digits>` or `$dwrap_<typeIDs>`, optionally
// followed by `$resume`).
//
//go:nosplit
func ehIsDeferChainWrapName(p *byte, n int) bool {
	if p == nil {
		return false
	}
	n = ehStripResumeSuffix(p, n)
	const marker = "$dwrap"
	if n <= len(marker) {
		return false
	}
	i := n - 1
	for i >= 0 {
		c := ehCStrByte(p, i)
		if (c >= '0' && c <= '9') || c == '_' {
			i--
			continue
		}
		break
	}
	if i == n-1 || i+1 < len(marker) {
		return false
	}
	start := i + 1 - len(marker)
	for j := 0; j < len(marker); j++ {
		if ehCStrByte(p, start+j) != marker[j] {
			return false
		}
	}
	return true
}

//go:nosplit
func ehIsCoroDeferUnwindName(p *byte, n int) bool {
	return ehCStrHasSuffix(p, n, "$deferUnwind") ||
		ehCStrHasSuffix(p, n, "$resumeUnwind") ||
		ehCStrHasSuffix(p, n, ".$deferChain") ||
		ehCStrHasSuffix(p, n, ".$deferChain$resume")
}

//go:nosplit
func ehIsReflectWrapperName(p *byte, n int) bool {
	return ehCStrEquals(p, n, "reflect.callReflect") ||
		ehCStrEquals(p, n, "reflect.callReflect$resume") ||
		ehCStrEquals(p, n, "reflect.makeFuncStub") ||
		ehCStrEquals(p, n, "reflect.methodValueCall") ||
		ehCStrEquals(p, n, "reflect.callMethod") ||
		ehCStrEquals(p, n, "reflect.callMethod$resume") ||
		ehCStrEquals(p, n, "reflect.Value.call") ||
		ehCStrEquals(p, n, "reflect.Value.call$resume") ||
		ehCStrEquals(p, n, "(reflect.Value).call") ||
		ehCStrEquals(p, n, "(reflect.Value).call$resume") ||
		ehCStrEquals(p, n, "runtime.reflectcall") ||
		ehCStrEquals(p, n, "runtime.reflectcall$resume") ||
		ehCStrEquals(p, n, "runtime.rtReflectCallDispatch") ||
		ehCStrEquals(p, n, "runtime.rtReflectCallDispatch$resume") ||
		ehCStrEquals(p, n, "runtime.rtReflectMakeFuncCall") ||
		ehCStrEquals(p, n, "runtime.rtReflectMakeFuncResume") ||
		ehCStrEquals(p, n, "runtime.rtCallRawFn4")
}

// ehRttiThunkMatchesCallee checks whether wName (`rtti.thunk.<target>`) wraps
// cName, handling both raw linker names (`(pkg.T).M`) and .llgo_pcln-formatted
// Go names (`pkg.T.M` / `pkg.(*T).M`) in stripped binaries.
//
//go:nosplit
func ehRttiThunkMatchesCallee(wName *byte, wn int, cName *byte, cn int) bool {
	const rttiPrefix = "rtti.thunk."
	if !ehCStrHasPrefix(wName, wn, rttiPrefix) || cName == nil || cn == 0 {
		return false
	}
	rest := (*byte)(unsafe.Add(unsafe.Pointer(wName), len(rttiPrefix)))
	rn := wn - len(rttiPrefix)
	if cn == rn {
		eq := true
		for i := 0; i < cn; i++ {
			if ehCStrByte(rest, i) != ehCStrByte(cName, i) {
				eq = false
				break
			}
		}
		if eq {
			return true
		}
	}
	if rn < 5 || ehCStrByte(rest, 0) != '(' {
		return false
	}
	depth, closeIdx := 0, -1
	for i := 0; i < rn; i++ {
		switch ehCStrByte(rest, i) {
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
	if closeIdx <= 1 || closeIdx+1 >= rn || ehCStrByte(rest, closeIdx+1) != '.' {
		return false
	}
	recvStart, isPtr := 1, false
	if ehCStrByte(rest, recvStart) == '*' {
		isPtr = true
		recvStart++
	}
	headEnd := closeIdx
	for i := recvStart; i < closeIdx; i++ {
		if ehCStrByte(rest, i) == '[' {
			headEnd = i
			break
		}
	}
	searchFrom := recvStart
	for i := headEnd - 1; i >= recvStart; i-- {
		if ehCStrByte(rest, i) == '/' {
			searchFrom = i + 1
			break
		}
	}
	dot := -1
	for i := searchFrom; i < headEnd; i++ {
		if ehCStrByte(rest, i) == '.' {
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
		if ehCStrByte(cName, pos) != ehCStrByte(rest, recvStart+i) {
			return false
		}
		pos++
	}
	if isPtr {
		if ehCStrByte(cName, pos) != '.' || ehCStrByte(cName, pos+1) != '(' || ehCStrByte(cName, pos+2) != '*' {
			return false
		}
		pos += 3
	} else {
		if ehCStrByte(cName, pos) != '.' {
			return false
		}
		pos++
	}
	for i := 0; i < typLen; i++ {
		if ehCStrByte(cName, pos) != ehCStrByte(rest, dot+1+i) {
			return false
		}
		pos++
	}
	if isPtr {
		if ehCStrByte(cName, pos) != ')' {
			return false
		}
		pos++
	}
	for i := 0; i < methLen; i++ {
		if ehCStrByte(cName, pos) != ehCStrByte(rest, closeIdx+1+i) {
			return false
		}
		pos++
	}
	return true
}

// ehIsTransparentWrapper reports whether wrapperName is a compiler-synthesized
// defer/interface/method/reflect dispatch frame that is transparent to Go's
// direct-defer recover() depth rule when calling calleeName.
//
//go:nosplit
func ehIsTransparentWrapper(wName *byte, wn int, cName *byte, cn int) bool {
	if wName == nil || wn == 0 {
		// reflect.makeFuncStub and reflect.methodValueCall are emitted as raw
		// LLVM IR trampolines by plan9asm without .llgo_pcln records, so on
		// Linux/stripped builds their frame name is empty. They are the
		// exclusive callers of runtime.rtReflectMakeFuncCall.
		return ehCStrEquals(cName, cn, "runtime.rtReflectMakeFuncCall")
	}
	if ehIsCoroDeferUnwindName(wName, wn) ||
		ehIsDeferThunkName(wName, wn) ||
		ehIsDeferChainWrapName(wName, wn) ||
		ehIsMethodValueThunkName(wName, wn) ||
		ehIsReflectWrapperName(wName, wn) ||
		ehCStrHasPrefix(wName, wn, "rtti.promoted.") {
		return true
	}
	if ehRttiThunkMatchesCallee(wName, wn, cName, cn) {
		return true
	}
	const exprSuffix = "$expr"
	if ehCStrHasSuffix(wName, wn, exprSuffix) {
		if cName == nil || cn == 0 {
			return false
		}
		end := wn - len(exprSuffix)
		dot := end - 1
		for dot >= 0 && ehCStrByte(wName, dot) != '.' {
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
			if ehCStrByte(wName, dot+i) != ehCStrByte(cName, cOff+i) {
				return false
			}
		}
		return true
	}
	return false
}

// ehFrameSymCStr resolves the symbol name for f.ip, preferring .llgo_pcln
// (which has exact [fnAddr, fnAddr+fnSize) bounds and survives -s -w stripping).
// On Darwin it falls back to dladdr via ehSymbolCStr; on Linux ehSymbolCStr is
// a zero-libc stub returning nil, so recover frame-depth classification relies
// on .llgo_pcln names being present.
func ehFrameSymCStr(f ehRecoverFrame) (*byte, int) {
	qpc := f.ip
	if qpc > 1 {
		qpc--
	}
	if name := rtPCLNSymName(qpc); len(name) > 0 {
		return unsafe.StringData(name), len(name)
	}
	p := ehSymbolCStr(qpc)
	return p, ehCStrLen(p)
}

// ehStepFP advances one frame upward along the frame-pointer chain, staying
// strictly within [sp, stopFP].
//
//go:nosplit
func ehStepFP(curFP, sp, stopFP uintptr) (ehRecoverFrame, bool) {
	ptrSz := unsafe.Sizeof(uintptr(0))
	if curFP == 0 || curFP >= stopFP {
		return ehRecoverFrame{}, false
	}
	nextFP := *(*uintptr)(unsafe.Pointer(curFP))
	retPC := *(*uintptr)(unsafe.Pointer(curFP + ptrSz))
	if nextFP == 0 || retPC == 0 {
		return ehRecoverFrame{}, false
	}
	if nextFP <= curFP || nextFP > stopFP || (nextFP-sp) > ehMaxFPDelta || (nextFP&(ptrSz-1)) != 0 {
		return ehRecoverFrame{}, false
	}
	return ehRecoverFrame{ip: retPC, fp: nextFP}, true
}

func ehIsTransparentFrame(f ehRecoverFrame, cName *byte, cn int) (bool, *byte, int) {
	wn, wl := ehFrameSymCStr(f)
	if rtPCLNIsWrapperPC(f.ip) {
		return true, wn, wl
	}
	return ehIsTransparentWrapper(wn, wl, cName, cn), wn, wl
}

// ehMarkReplacedDeferUnwindSlots propagates recovery from a $deferUnwind slot
// to the enclosing host panic slot(s) whose panic was replaced (excluding Goexit).
func ehMarkReplacedDeferUnwindSlots(ownerFrame ehRecoverFrame, slot *llgoEHSlot, sp uintptr) {
	if slot == nil || slot.prevSlot == nil {
		return
	}
	if on, ol := ehFrameSymCStr(ownerFrame); !ehIsCoroDeferUnwindName(on, ol) {
		return
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	curSlot, curFrame := slot.prevSlot, ownerFrame
	for steps := 0; steps < ehMaxRecoverSteps && curSlot != nil; steps++ {
		walkStop := curSlot.ownerFP
		if walkStop <= curFrame.fp || walkStop-sp > ehMaxFPDelta || (walkStop&(ptrSz-1)) != 0 {
			return
		}
		next, ok := ehStepFP(curFrame.fp, sp, walkStop)
		if !ok {
			return
		}
		curFrame = next
		if curFrame.fp == curSlot.ownerFP {
			if curSlot.goexitActive != 0 || (curSlot.ex != nil && curSlot.ex.isGoexit != 0) {
				return
			}
			if curSlot.ex != nil {
				curSlot.ex.recovered = 1
			}
			curSlot = curSlot.prevSlot
		}
		if fn, fl := ehFrameSymCStr(curFrame); !ehIsCoroDeferUnwindName(fn, fl) {
			return
		}
	}
}

// ehRecoverDirect implements Go's direct-defer recover() semantics using FP walks.
//
//go:noinline
func ehRecoverDirect() any {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return nil
	}
	slot := (*llgoEHSlot)(mp.ehSlot)

	ptrSz := unsafe.Sizeof(uintptr(0))
	curFP := uintptr(ehLLVMFrameAddress(0))
	if curFP < ehMinValidAddr || (curFP&(ptrSz-1)) != 0 {
		return nil
	}
	sp := curFP

	// Bound the walk strictly to the live Go stack range [curFP, stopFP] where
	// stopFP is the highest active ownerFP (slot or slot.prevSlot) within the
	// current stack span. Stopping at stopFP avoids ever dereferencing past the
	// Go panic owner into C/pthread frames whose x29/rbp may not be a valid FP.
	stopFP := uintptr(0)
	if slot.ownerFP > curFP && slot.ownerFP-sp <= ehMaxFPDelta && (slot.ownerFP&(ptrSz-1)) == 0 {
		stopFP = slot.ownerFP
	}
	if slot.prevSlot != nil && slot.prevSlot.ownerFP > stopFP && slot.prevSlot.ownerFP > curFP &&
		slot.prevSlot.ownerFP-sp <= ehMaxFPDelta && (slot.prevSlot.ownerFP&(ptrSz-1)) == 0 {
		stopFP = slot.prevSlot.ownerFP
	}
	if stopFP == 0 {
		return nil
	}

	f1, ok := ehStepFP(curFP, sp, stopFP)
	if !ok {
		return nil
	}
	caller := f1
	gorecEntry := ehGorecoverCodePtr()
	if gorecEntry != 0 && f1.ip > gorecEntry && f1.ip-gorecEntry < ehMaxGorecoverCodeSize {
		f2, ok2 := ehStepFP(f1.fp, sp, stopFP)
		if !ok2 {
			return nil
		}
		caller = f2
	}

	callerName, callerLen := ehFrameSymCStr(caller)
	if ehIsDeferThunkName(callerName, callerLen) {
		// `defer recover()` thunk: find host function H that ran `defer recover()`.
		host, okH := ehStepFP(caller.fp, sp, stopFP)
		if !okH {
			return nil
		}
		var hostName *byte
		var hostLen int
		for steps := 0; steps < ehMaxRecoverSteps; steps++ {
			hostName, hostLen = ehFrameSymCStr(host)
			if !ehIsCoroDeferUnwindName(hostName, hostLen) {
				break
			}
			next, okN := ehStepFP(host.fp, sp, stopFP)
			if !okN {
				return nil
			}
			host = next
		}
		if host.fp == slot.ownerFP {
			// If H still has an unrecovered panic or active Goexit, `defer recover()`
			// is running as a direct defer of H and must be a no-op (test2 / test7).
			// If H's own panic was already recovered, H is returning normally and its
			// remaining `defer recover()` may recover H's caller's panic (test6).
			if slot.goexitActive != 0 || slot.ex == nil || slot.ex.isGoexit != 0 || slot.ex.recovered == 0 {
				return nil
			}
			slot = slot.prevSlot
		}
		if slot == nil || slot.ownerFP <= host.fp {
			return nil
		}
		ex := slot.ex
		if ex == nil || ex.isGoexit != 0 || ex.recovered != 0 {
			return nil
		}
		prevName, prevLen := hostName, hostLen
		walkFP := host.fp
		for steps := 0; steps < ehMaxRecoverSteps; steps++ {
			fr, okN := ehStepFP(walkFP, sp, stopFP)
			if !okN {
				return nil
			}
			if fr.fp == slot.ownerFP {
				ex.recovered = 1
				ehMarkReplacedDeferUnwindSlots(fr, slot, sp)
				return *(*any)(unsafe.Pointer(&ex.panicVal))
			}
			var transparent bool
			transparent, prevName, prevLen = ehIsTransparentFrame(fr, prevName, prevLen)
			if !transparent && (slot.flags&ehSlotPanicDeferResume) != 0 && ehCStrEquals(prevName, prevLen, "runtime.rtCallResume") {
				transparent = true
			}
			if !transparent {
				return nil
			}
			walkFP = fr.fp
		}
		return nil
	}

	ex := slot.ex
	if ex == nil || ex.isGoexit != 0 || ex.recovered != 0 || slot.ownerFP <= caller.fp {
		return nil
	}
	prevName, prevLen := callerName, callerLen
	walkFP := caller.fp
	for steps := 0; steps < ehMaxRecoverSteps; steps++ {
		fr, okN := ehStepFP(walkFP, sp, stopFP)
		if !okN {
			return nil
		}
		if fr.fp == slot.ownerFP {
			ex.recovered = 1
			ehMarkReplacedDeferUnwindSlots(fr, slot, sp)
			return *(*any)(unsafe.Pointer(&ex.panicVal))
		}
		var transparent bool
		transparent, prevName, prevLen = ehIsTransparentFrame(fr, prevName, prevLen)
		if !transparent && (slot.flags&ehSlotPanicDeferResume) != 0 && ehCStrEquals(prevName, prevLen, "runtime.rtCallResume") {
			transparent = true
		}
		if !transparent {
			return nil
		}
		walkFP = fr.fp
	}
	return nil
}
