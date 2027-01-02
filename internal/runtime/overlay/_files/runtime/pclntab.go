//go:build llgo && !freestanding && !wasm

package runtime

import "unsafe"

// Virtual inline-frame PC table and runtime.Caller/Callers/CallersFrames/
// FuncForPC/Stack adapter backed by the single canonical compact decoder in
// pclntab_decode.go.

const (
	rtVirtPoolSize   = 2048
	rtVirtHashSize   = 4096
	rtMaxInlineDepth = pclnMaxInlineDepth
)

type (
	rtLogicalFrame struct {
		name, file string
		line       int
		entry      uintptr
		isInl      bool
	}
	rtVirtFrame struct {
		physPC, entry uintptr
		depth         uint32
		file          string
		line          int
		fn            *Func
	}
)

var (
	rtVirtLock   rtMutex
	rtVirtCount  uint32
	rtVirtPool   [rtVirtPoolSize]rtVirtFrame
	rtVirtFuncs  [rtVirtPoolSize]Func
	rtVirtHash   [rtVirtHashSize]uint16
	rtGoexitFunc = Func{name: "runtime.goexit"}
	rtGoexitVirt = rtVirtFrame{fn: &rtGoexitFunc}
)

//go:nosplit
func pclnScanRoots() {
	pclnScanSymRoots()
	for i := 0; i < pcCacheSize; i++ {
		if e := &rtPCCache[i]; e.fn != nil {
			gcShade(unsafe.Pointer(e.fn))
			pclnShadeStr(e.fn.name)
		}
		pclnShadeStr(rtPCCache[i].file)
	}
	for i := 0; i < min(int(rtAtomicLoad32(&rtVirtCount)), rtVirtPoolSize); i++ {
		pclnShadeStr(rtVirtPool[i].file)
		pclnShadeStr(rtVirtFuncs[i].name)
	}
}

func rtPCLNLoadExternal() *rtPCLNTable {
	if rtPCLNExternalEnabled() {
		return rtLoadExternalPCLN()
	}
	return nil
}

func rtPCLNBackgroundPreload() {
	_ = rtEnsurePCLNTable()
}

// rtInitPCLNLoad applies non-background external PCLN loading policies at
// program startup before user package initializers and main.main execute:
//   - lazy (0): load on first lookup, soft-failing on missing sidecar.
//   - required (1): load eagerly at startup and abort fatally if unavailable.
//   - none (3): disable runtime sidecar loading while keeping offline sidecars.
func rtInitPCLNLoad(policy uint32) {
	rtAtomicStore32(&rtPCLNLoadPolicy, policy)
	switch policy {
	case pclnLoadPolicyNone:
		if rtAtomicCas32(&rtPCLNInitState, 0, 1) {
			atomicStorePointer(&rtPCLNTablePtr, unsafe.Pointer(&rtPCLNTable{}))
			rtAtomicStore32(&rtPCLNInitState, 2)
			osFutexWake(&rtPCLNInitState, 1<<20)
		}
	case pclnLoadPolicyRequired:
		if !rtPCLNExternalEnabled() {
			return
		}
		tbl := rtEnsurePCLNTable()
		if tbl == nil || tbl.count == 0 {
			rtFatalWrite("fatal error: runtime: failed to load required external pclntab\n")
			osExit(2)
		}
	}
}

// rtInitPCLNBackground starts eager external PCLN preloading on a background
// goroutine using a raw function pointer supplied by the synthesized startup
// entry so package runtime avoids a syntactic `go` statement (which would
// activate loop-preemption IPA in single-goroutine programs).
func rtInitPCLNBackground(fn unsafe.Pointer) {
	rtAtomicStore32(&rtPCLNLoadPolicy, pclnLoadPolicyBackground)
	if !rtPCLNExternalEnabled() || fn == nil {
		return
	}
	newproc(fn, nil)
}

func rtPCLNExpandAt(e *pclnRawEntry, queryPC uintptr, out *[rtMaxInlineDepth]rtLogicalFrame) int {
	if e == nil || e.payload == nil || queryPC < e.fnAddr {
		return 0
	}
	var stackNodes [pclnInlStackCap]pclnInlNode
	var refs [pclnMaxInlineDepth]pclnFrameRef
	n := pclnExpandCore(*e, queryPC, true, &stackNodes, &refs)
	for i := 0; i < n; i++ {
		out[i] = rtLogicalFrame{
			name:  rtPCLNInternFrameName(&refs[i]),
			file:  rtPCLNInternFrameFile(&refs[i]),
			line:  refs[i].line,
			entry: refs[i].entry,
			isInl: refs[i].isInl,
		}
	}
	return n
}

func rtGoexitVirtPC() uintptr { return uintptr(unsafe.Pointer(&rtGoexitVirt)) }

func rtLookupVirtFrame(pc uintptr) *rtVirtFrame {
	if pc == uintptr(unsafe.Pointer(&rtGoexitVirt)) {
		return &rtGoexitVirt
	}
	if vf := rtLookupFallbackVirtFrame(pc); vf != nil {
		return vf
	}
	base, stride, n := uintptr(unsafe.Pointer(&rtVirtPool[0])), unsafe.Sizeof(rtVirtFrame{}), uintptr(rtAtomicLoad32(&rtVirtCount))
	if n == 0 || pc < base || pc >= base+n*stride || (pc-base)%stride != 0 {
		return nil
	}
	return (*rtVirtFrame)(unsafe.Pointer(pc))
}

func rtInternVirtFrame(physPC uintptr, depth uint32, lf rtLogicalFrame) uintptr {
	slot := uint32(pclnMixHash(physPC, uintptr(depth))) & (rtVirtHashSize - 1)
	rtVirtLock.lock()
	for v := rtVirtHash[slot]; v != 0; v = rtVirtHash[slot] {
		if vf := &rtVirtPool[v-1]; vf.physPC == physPC && vf.depth == depth {
			rtVirtLock.unlock()
			return uintptr(unsafe.Pointer(vf))
		}
		slot = (slot + 1) & (rtVirtHashSize - 1)
	}
	n := rtVirtCount
	if n >= rtVirtPoolSize {
		rtVirtLock.unlock()
		return physPC
	}
	fn, vf := &rtVirtFuncs[n], &rtVirtPool[n]
	fn.name, fn.entry = lf.name, lf.entry
	*vf, rtVirtHash[slot] = rtVirtFrame{physPC, lf.entry, depth, lf.file, lf.line, fn}, uint16(n+1)
	rtAtomicStore32(&rtVirtCount, n+1)
	rtVirtLock.unlock()
	return uintptr(unsafe.Pointer(vf))
}

func rtIsSingleBodyResumeFunc(name string) bool {
	n := len(name)
	return n > 10 && name[n-10:] == "$sb$resume"
}

func rtIsDeferUnwindSymName(name string) bool {
	n := len(name)
	if (n > 12 && name[n-12:] == "$deferUnwind") ||
		(n > 13 && name[n-13:] == "$resumeUnwind") ||
		(n > 12 && name[n-12:] == ".$deferChain") {
		return true
	}
	for i := 0; i+13 <= n; i++ {
		if name[i:i+13] == "$deferUnwind$" || name[i:i+13] == ".$deferChain$" {
			return true
		}
	}
	return false
}

const rtSkipLogicalFuncNames = "runtime.rtRuntimeErrorPanic\x00" +
	"runtime.rtRangeFuncPanic\x00" +
	"runtime.checkNil\x00" +
	"runtime.panicNil\x00" +
	"runtime.checkBounds\x00" +
	"runtime.checkSliceBounds\x00" +
	"runtime.panicBoundsCode\x00" +
	"runtime.panicdivide\x00" +
	"runtime.panicoverflow\x00" +
	"runtime.panicshift\x00" +
	"runtime.panicSliceConvert\x00" +
	"runtime.panicunsafeslicelen\x00" +
	"runtime.panicunsafeslicenilptr\x00" +
	"runtime.panicunsafestringlen\x00" +
	"runtime.panicunsafestringnilptr\x00" +
	"runtime.ehBacktrace\x00" +
	"runtime.ehBacktraceWithFP\x00" +
	"runtime.ehBacktraceUnwindWithFP\x00" +
	"runtime.ehWalkFPBacktrace\x00" +
	"runtime.ehBacktraceCallback\x00" +
	"runtime.ehCaptureInlineTrace\x00" +
	"runtime.ehInitPanicChainAndTrace\x00" +
	"runtime.ehRaisePanicVal\x00" +
	"runtime.ehRaiseFaultVal\x00" +
	"runtime.rtPanicFault\x00" +
	"runtime.rtArm64FaultTrampoline\x00" +
	"runtime.rtCapturePanicStack\x00" +
	"__llgo_rt_capture_panic_stack\x00" +
	"runtime.panicDeferResume\x00" +
	"runtime.ehDrivePanicDeferChild\x00" +
	"runtime.goexitDeferResume\x00" +
	"runtime.rtCallResume\x00"

func rtIsSkipLogicalFunc(name string) bool {
	n := len(name)
	if n == 0 {
		return false
	}
	list := rtSkipLogicalFuncNames
	i := 0
	for i < len(list) {
		start := i
		for i < len(list) && list[i] != 0 {
			i++
		}
		if i-start == n && list[start:i] == name {
			return true
		}
		i++
	}
	return false
}

func rtPCLNFileLineForPC(pc uintptr) (file string, line int) {
	if pc == 0 {
		return "", 0
	}
	if vf := rtLookupVirtFrame(pc); vf != nil {
		return vf.file, vf.line
	}
	if file, line, ok := rtLookupPCFileLine(pc); ok {
		return file, line
	}
	if e := rtPCLNFindEntry(pc); e != nil && e.payload != nil && pc >= e.fnAddr {
		var refs [pclnMaxInlineDepth]pclnFrameRef
		if pclnExpandCore(*e, pc, false, nil, &refs) > 0 {
			file = rtPCLNInternFrameFile(&refs[0])
			line = refs[0].line
		}
		rtStorePCFileLine(pc, e.fnAddr, file, line)
	}
	return file, line
}
