//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// Hardware fault-to-panic error type, direct-defer recover() frame depth
// enforcement, and shared Unix signal redirection helpers.

// errorAddressString represents a synchronous hardware memory fault panic
// raised when runtime/debug.SetPanicOnFault(true) is enabled on a goroutine.
var rtPanicOnFault bool

type errorAddressString struct {
	msg  string
	addr uintptr
}

func (e errorAddressString) RuntimeError() {}

func (e errorAddressString) Error() string {
	return "runtime error: " + e.msg
}

func (e errorAddressString) Addr() uintptr {
	return e.addr
}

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

// rtPanicFault is the ucontext redirection target for synchronous SIGSEGV and
// SIGBUS faults when the current goroutine has panicOnFault enabled.
//
//go:noinline
func rtPanicFault(addr uintptr) {
	var e any = errorAddressString{
		msg:  "invalid memory address or nil pointer dereference",
		addr: addr,
	}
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
	gp := (*g)(gTLS.curG)
	if gp == nil && gTLS.m != nil && gTLS.m.isMain && rtAtomicLoadRelaxed32(&rtSched.mainG.isMainCoro) == 0 {
		gp = &rtSched.mainG
	}
	if gp != nil {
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
	ehMaxRecoverFrames     = 24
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

type ehRecoverWalkState struct {
	frames [ehMaxRecoverFrames]ehRecoverFrame
	count  int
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
	if ehIsCoroDeferUnwindName(wName, wn) || ehIsDeferThunkName(wName, wn) || ehIsReflectWrapperName(wName, wn) {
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

// ehFindSlotFrame locates the stack frame index owning `slot` by matching the
// frame pointer captured by ehEnterLpad in `slot.ownerFP`.
//
//go:nosplit
func ehFindSlotFrame(st *ehRecoverWalkState, startIdx int, slot *llgoEHSlot) int {
	if slot == nil || slot.ownerFP == 0 || startIdx < 0 || startIdx >= st.count {
		return -1
	}
	wantFP := slot.ownerFP
	for j := startIdx; j < st.count; j++ {
		if st.frames[j].fp == wantFP {
			return j
		}
	}
	return -1
}

//go:nosplit
func ehRecoverFrameAt(st *ehRecoverWalkState, idx int) *ehRecoverFrame {
	return (*ehRecoverFrame)(unsafe.Add(unsafe.Pointer(&st.frames[0]), uintptr(idx)*unsafe.Sizeof(ehRecoverFrame{})))
}

// ehRecoverDirect implements Go's direct-defer recover() semantics:
// recover() returns the active panic value if and only if it is called directly
// by a deferred function of the panicking frame (passing only through
// compiler-synthesized defer/method/reflect dispatch wrappers).
//
// Walking the frame-pointer chain (maintained on every function via
// "frame-pointer"="all") works uniformly for both uwtable and nounwind
// functions without DWARF FDE lookups or dynamic allocations.
//
//go:noinline
func ehRecoverDirect() any {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return nil
	}
	slot := (*llgoEHSlot)(mp.ehSlot)

	ptrSz := unsafe.Sizeof(uintptr(0))
	var st ehRecoverWalkState
	sp := uintptr(unsafe.Pointer(&st))
	curFP := uintptr(ehLLVMFrameAddress(0))
	if curFP < sp || curFP-sp > ehMaxFPDelta || (curFP&(ptrSz-1)) != 0 {
		return nil
	}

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

	st.frames[0] = ehRecoverFrame{fp: curFP}
	st.count = 1
	for st.count < ehMaxRecoverFrames && curFP < stopFP {
		nextFP := *(*uintptr)(unsafe.Pointer(curFP))
		retPC := *(*uintptr)(unsafe.Pointer(curFP + ptrSz))
		if nextFP == 0 || retPC == 0 {
			break
		}
		if nextFP <= curFP || nextFP > stopFP || (nextFP-sp) > ehMaxFPDelta || (nextFP&(ptrSz-1)) != 0 {
			break
		}
		*ehRecoverFrameAt(&st, st.count) = ehRecoverFrame{ip: retPC, fp: nextFP}
		st.count++
		curFP = nextFP
	}
	if st.count < 2 {
		return nil
	}

	callerIdx := 1
	gorecEntry := ehGorecoverCodePtr()
	if gorecEntry != 0 && st.frames[1].ip > gorecEntry && st.frames[1].ip-gorecEntry < ehMaxGorecoverCodeSize {
		callerIdx = 2
	}
	if callerIdx >= st.count {
		return nil
	}

	callerName, callerLen := ehFrameSymCStr(*ehRecoverFrameAt(&st, callerIdx))
	if ehIsDeferThunkName(callerName, callerLen) {
		// `defer recover()` thunk: find host function H that ran `defer recover()`.
		hostIdx := callerIdx + 1
		for hostIdx < st.count {
			hn, hl := ehFrameSymCStr(*ehRecoverFrameAt(&st, hostIdx))
			if !ehIsCoroDeferUnwindName(hn, hl) {
				break
			}
			hostIdx++
		}
		if hostIdx >= st.count {
			return nil
		}
		if ehFindSlotFrame(&st, callerIdx, slot) == hostIdx {
			// If H still has an unrecovered panic or active Goexit, `defer recover()`
			// is running as a direct defer of H and must be a no-op (test2 / test7).
			// If H's own panic was already recovered, H is returning normally and its
			// remaining `defer recover()` may recover H's caller's panic (test6).
			if slot.goexitActive != 0 || slot.ex == nil || slot.ex.isGoexit != 0 || slot.ex.recovered == 0 {
				return nil
			}
			slot = slot.prevSlot
		}
		if slot == nil {
			return nil
		}
		ex := slot.ex
		if ex == nil || ex.isGoexit != 0 || ex.recovered != 0 {
			return nil
		}
		ownerIdx := ehFindSlotFrame(&st, callerIdx, slot)
		if ownerIdx <= hostIdx {
			return nil
		}
		prevName, prevLen := ehFrameSymCStr(*ehRecoverFrameAt(&st, hostIdx))
		for k := hostIdx + 1; k < ownerIdx; k++ {
			kn, kl := ehFrameSymCStr(*ehRecoverFrameAt(&st, k))
			if !ehIsTransparentWrapper(kn, kl, prevName, prevLen) {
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
	ownerIdx := ehFindSlotFrame(&st, callerIdx, slot)
	if ownerIdx <= callerIdx {
		return nil
	}
	prevName, prevLen := callerName, callerLen
	for k := callerIdx + 1; k < ownerIdx; k++ {
		kn, kl := ehFrameSymCStr(*ehRecoverFrameAt(&st, k))
		if !ehIsTransparentWrapper(kn, kl, prevName, prevLen) {
			return nil
		}
		prevName, prevLen = kn, kl
	}
	ex.recovered = 1
	return *(*any)(unsafe.Pointer(&ex.panicVal))
}
