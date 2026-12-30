package irgate_test

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_EHFaultClobberAndLinknameProvenance verifies in all 6 modes
// (-O0/-O2 x default / -pclntab=none / -pclntab=none -ldflags="-s -w") plus
// Darwin -O2 -lto=thin (real ThinLTO summary bitcode):
//  1. Unwinder-authoritative ARM64/AMD64 hardware fault recovery across:
//     - indirect (blr) frameless leaf clobbering x8,
//     - pure call-free leaf (Darwin MODE_FRAMELESS + Linux uwtable(async) .eh_frame FDE),
//     - shrink-wrapped leaf with cold checkNil,
//     - self-recursive single-call-site indirect caller invoking pure leaf
//     (asserting recovered fault error + exact 4 recursive frames + leaf frame),
//     - framed functions faulting after a prior bl call (early return, switch
//     jump table, >4 KiB frame, and self-recursion), validating exact
//     callerIdx/targetIdx and emitted symbol-size bounds with zero basic-block
//     layout ordering assumptions.
func TestE2E_EHFaultClobberAndLinknameProvenance(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ehprov\n\ngo 1.24\n")
	writeTestFile(t, modDir, "frameless_leaf.c", ehFaultNativeFixturesC)
	writeTestFile(t, modDir, "fault_defer_callers.go", ehFaultDeferCallersFixtureGo)
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"unsafe"
)

//go:linkname cFramelessLeaf C.llgo_test_frameless_leaf
func cFramelessLeaf(p *byte) byte

//go:linkname cFramelessLeafAddr C.llgo_test_frameless_leaf_addr
func cFramelessLeafAddr() uintptr

//go:linkname cCallStackAllocLeaf C.llgo_test_call_stack_alloc_leaf
func cCallStackAllocLeaf(p *byte) byte

//go:linkname cStackAllocLeafAddr C.llgo_test_stack_alloc_leaf_addr
func cStackAllocLeafAddr() uintptr

//go:linkname cSPRelCallerAddr C.llgo_test_sp_rel_caller_addr
func cSPRelCallerAddr() uintptr

//go:linkname cCallRedzoneLeaf C.llgo_test_call_redzone_leaf
func cCallRedzoneLeaf(p *byte) byte

//go:linkname cRedzoneLeafAddr C.llgo_test_redzone_leaf_addr
func cRedzoneLeafAddr() uintptr

//go:linkname cRunWithSentinels C.llgo_test_run_with_sentinels
func cRunWithSentinels(mode int32) uint64

//go:linkname rtFaultTrampPtr runtime.rtFaultArm64TrampolineCodePtr
func rtFaultTrampPtr() uintptr

//go:linkname rtFaultTrampRetPC runtime.rtFaultArm64TrampolineRetPC
func rtFaultTrampRetPC() uintptr

//go:linkname rtIsFaultTrampPC runtime.rtIsFaultTrampolinePC
func rtIsFaultTrampPC(retPC, entry uintptr) bool

var (
	sentinelRec any
	sentinelPCs [32]uintptr
	sentinelN   int
)

//go:linkname goFaultCatchCB C.llgo_test_go_catch_cb
//go:noinline
func goFaultCatchCB(mode int32) {
	sentinelRec = nil
	sentinelN = 0
	defer func() {
		sentinelN = runtime.Callers(1, sentinelPCs[:])
		sentinelRec = recover()
	}()
	if mode == 1 {
		faultOut = cCallRedzoneLeaf((*byte)(unsafe.Pointer(uintptr(0x4800))))
	} else {
		faultOut = cCallStackAllocLeaf((*byte)(unsafe.Pointer(uintptr(0x4400))))
	}
}

var (
	clobberMask uintptr = 0x55aa55aa
	clobberZero uintptr = 0
	faultOut    byte
	callSink    uint64
	switchSel   int = 7
	eqBufA      = [24]byte{1, 2, 3, 4, 5}
	eqBufB      = [24]byte{1, 2, 3, 4, 5}
)

//go:noinline
func leafClobberIndirectFault(base uintptr, salt uintptr) byte {
	m := clobberMask
	z := clobberZero
	addr := (((base ^ salt) ^ m) ^ (salt ^ m)) + z
	return *(*byte)(unsafe.Pointer(addr))
}

//go:noinline
func leafFirstInsnFault(p *byte) byte {
	return *p
}

//go:noinline
func leafPureNoCallFault(p *byte) byte {
	if p == nil {
		return 0
	}
	return *p
}

//go:noinline
func priorCallHelper(x uint64, outCallPC, outCallerPC *uintptr, extraDepth int) uint64 {
	pc, _, _, ok := runtime.Caller(1)
	if !ok || pc == 0 {
		panic("priorCallHelper failed to capture caller PC")
	}
	*outCallPC = pc
	cpc, _, _, cok := runtime.Caller(2 + extraDepth)
	if !cok || cpc == 0 {
		panic("priorCallHelper failed to capture framedFaultCaller PC")
	}
	*outCallerPC = cpc
	callSink ^= x
	return x + 1
}

//go:noinline
func framedAfterCallEarlyRetFault(early bool, p *byte, outCallPC, outCallerPC *uintptr) byte {
	_ = priorCallHelper(uint64(uintptr(unsafe.Pointer(p))), outCallPC, outCallerPC, 0)
	if early {
		return 0
	}
	v := *p
	return byte(callSink) ^ v
}

//go:noinline
func framedSwitchAfterCallFault(sel int, p *byte, outCallPC, outCallerPC *uintptr) byte {
	h := priorCallHelper(uint64(sel), outCallPC, outCallerPC, 0)
	switch sel {
	case 0: return 1
	case 1: return 2
	case 2: return 3
	case 3: return 4
	case 4: return 5
	case 5: return 6
	case 6: return 7
	case 7: return *p + byte(h)
	case 8: return 9
	case 9: return 10
	case 10: return 11
	default: return 12
	}
}

//go:noinline
func framedLargeFrameAfterCallFault(p *byte, outCallPC, outCallerPC *uintptr) byte {
	var buf [5120]byte
	buf[0] = byte(priorCallHelper(uint64(uintptr(unsafe.Pointer(&buf[0]))), outCallPC, outCallerPC, 0))
	buf[5119] = *p
	return buf[0] ^ buf[5119]
}

//go:noinline
func framedRecursiveAfterCallFault(depth, extraDepth int, p *byte, outCallPC, outCallerPC *uintptr) byte {
	if depth > 0 {
		v := indirectFramedRecursive(depth-1, extraDepth, p, outCallPC, outCallerPC)
		faultOut ^= v
		return v + 1
	}
	_ = priorCallHelper(uint64(uintptr(unsafe.Pointer(p))), outCallPC, outCallerPC, extraDepth)
	v := *p
	return byte(callSink) ^ v
}

//go:noinline
func leafPureNoCallSameSig(_ int, p *byte) byte {
	if p == nil {
		return 0
	}
	return *p
}

var (
	indirectClobberFn           func(uintptr, uintptr) byte                    = leafClobberIndirectFault
	indirectFirstInsnFn         func(*byte) byte                               = leafFirstInsnFault
	indirectPureNoCallFn        func(*byte) byte                               = leafPureNoCallFault
	indirectPureNoCallSameSigFn func(int, *byte) byte                          = leafPureNoCallSameSig
	indirectFramedEarly         func(bool, *byte, *uintptr, *uintptr) byte     = framedAfterCallEarlyRetFault
	indirectFramedSwitch        func(int, *byte, *uintptr, *uintptr) byte      = framedSwitchAfterCallFault
	indirectFramedLarge         func(*byte, *uintptr, *uintptr) byte           = framedLargeFrameAfterCallFault
	indirectFramedRecursive     func(int, int, *byte, *uintptr, *uintptr) byte
	recursiveDispatchFn         func(int, *byte) byte
)

//go:noinline
func recursiveLeafDispatch(depth int, p *byte) byte {
	// Single non-tail indirect call site selecting between self-recursion and
	// the pure no-call leaf: at depth==0 the leaf's live LR equals the saved
	// return address of the outer recursive activations.
	fn := recursiveDispatchFn
	if depth == 0 {
		fn = indirectPureNoCallSameSigFn
	}
	v := fn(depth-1, p)
	faultOut ^= v
	return v + 1
}

func supportsHardwareFault() bool {
	if runtime.GOOS == "windows" {
		return runtime.GOARCH == "amd64"
	}
	return (runtime.GOOS == "darwin" || runtime.GOOS == "linux") &&
		(runtime.GOARCH == "arm64" || runtime.GOARCH == "amd64")
}

func assertFaultError(label string, rec any) {
	if rec == nil {
		panic(label + ": fault was not recovered")
	}
	err, ok := rec.(error)
	if !ok || !strings.Contains(err.Error(), "invalid memory address") {
		panic(fmt.Sprintf("%s: unexpected recovered value %T (%v)", label, rec, rec))
	}
}

func hasLocalSymbol(pcs []uintptr, want string) bool {
	frames := runtime.CallersFrames(pcs)
	for {
		fr, more := frames.Next()
		if strings.Contains(fr.Function, want) {
			return true
		}
		if !more {
			return false
		}
	}
}

//go:noinline
func framedFaultCaller(kind int, callPC, wantCallerPC *uintptr) byte {
	var v byte
	switch kind {
	case 0:
		v = indirectFramedEarly(false, (*byte)(unsafe.Pointer(uintptr(0x3000))), callPC, wantCallerPC)
	case 1:
		v = indirectFramedSwitch(switchSel, (*byte)(unsafe.Pointer(uintptr(0x3400))), callPC, wantCallerPC)
	case 2:
		v = indirectFramedLarge((*byte)(unsafe.Pointer(uintptr(0x3800))), callPC, wantCallerPC)
	case 3:
		v = indirectFramedRecursive(3, 3, (*byte)(unsafe.Pointer(uintptr(0x3c00))), callPC, wantCallerPC)
	default:
		panic("unknown kind")
	}
	faultOut ^= v
	return v + 1
}

func runFramedAfterCallCheck(label, wantFuncName string, fnEntryPC uintptr, kind, extraDepth int) {
	var callPC, wantCallerPC uintptr
	var rec any
	var pcs [32]uintptr
	var n int
	func() {
		defer func() {
			n = runtime.Callers(1, pcs[:])
			rec = recover()
		}()
		faultOut = framedFaultCaller(kind, &callPC, &wantCallerPC)
	}()
	assertFaultError(label, rec)
	if callPC == 0 || fnEntryPC == 0 || wantCallerPC == 0 {
		panic(fmt.Sprintf("%s: missing PCs callPC=%#x fnEntry=%#x wantCallerPC=%#x", label, callPC, fnEntryPC, wantCallerPC))
	}
	for i := 0; i < n; i++ {
		if pcs[i] == callPC+1 {
			panic(fmt.Sprintf("%s: panic trace stuck at priorCallHelper return PC %#x (pcs=%x)", label, pcs[i], pcs[:n]))
		}
	}

	// Match framedFaultCaller by exact return PC (wantCallerPC+1) and inspect
	// targetIdx = callerIdx - 1 - extraDepth without basic-block layout ordering assumptions.
	callerIdx := -1
	for i := 0; i < n; i++ {
		if pcs[i] == wantCallerPC+1 {
			callerIdx = i
			break
		}
	}
	targetIdx := callerIdx - 1 - extraDepth
	if callerIdx < 1 || targetIdx < 1 {
		panic(fmt.Sprintf("%s: bad callerIdx=%d targetIdx=%d wantCaller=%#x pcs=%x", label, callerIdx, targetIdx, wantCallerPC+1, pcs[:n]))
	}
	targetPC := pcs[targetIdx]
	if targetPC < fnEntryPC || targetPC == callPC+1 {
		panic(fmt.Sprintf("%s: targetPC=%#x (idx=%d) invalid for fnEntry=%#x callPC=%#x (pcs=%x)",
			label, targetPC, targetIdx, fnEntryPC, callPC, pcs[:n]))
	}
	for k := 1; k <= extraDepth; k++ {
		rpc := pcs[callerIdx-k]
		if rpc != pcs[callerIdx-1] || rpc < fnEntryPC || rpc == targetPC {
			panic(fmt.Sprintf("%s: recursive frame[%d]=%#x mismatch (outer=%#x fnEntry=%#x target=%#x)",
				label, k, rpc, pcs[callerIdx-1], fnEntryPC, targetPC))
		}
	}

	if hasLocalSymbol(pcs[:n], "runFramedAfterCallCheck") {
		cfr, _ := runtime.CallersFrames(pcs[callerIdx : callerIdx+1]).Next()
		if !strings.Contains(cfr.Function, "framedFaultCaller") {
			panic(fmt.Sprintf("%s: callerIdx=%d resolved to %q, want framedFaultCaller", label, callerIdx, cfr.Function))
		}
		tfr, _ := runtime.CallersFrames(pcs[targetIdx : targetIdx+1]).Next()
		if !strings.Contains(tfr.Function, wantFuncName) {
			panic(fmt.Sprintf("%s: targetIdx=%d resolved to %q, want %q", label, targetIdx, tfr.Function, wantFuncName))
		}
		if tfr.Entry != fnEntryPC {
			panic(fmt.Sprintf("%s: target frame Entry=%#x != fnEntryPC=%#x", label, tfr.Entry, fnEntryPC))
		}
		if fn := runtime.FuncForPC(tfr.PC); fn == nil || fn.Entry() != fnEntryPC {
			panic(fmt.Sprintf("%s: FuncForPC(%#x) entry mismatch want=%#x", label, tfr.PC, fnEntryPC))
		}
		if tfr.PC == callPC {
			panic(fmt.Sprintf("%s: target frame %q stuck at callPC=%#x", label, tfr.Function, callPC))
		}
	}
	fmt.Printf("FRAMED_OFF main.%s %x\n", wantFuncName, targetPC-fnEntryPC)
}

func testRecursiveLeafFault() {
	const wantDepth = 3
	const wantRun = wantDepth + 1 // depth 3, 2, 1, 0 at the single indirect call site
	recEntry := reflect.ValueOf(recursiveLeafDispatch).Pointer()
	leafEntry := reflect.ValueOf(leafPureNoCallSameSig).Pointer()
	var rec any
	var pcs [32]uintptr
	var n int
	func() {
		defer func() {
			n = runtime.Callers(1, pcs[:])
			rec = recover()
		}()
		faultOut = recursiveLeafDispatch(wantDepth, (*byte)(unsafe.Pointer(uintptr(0x2800))))
	}()
	assertFaultError("self-recursive-pure-leaf", rec)

	// Locate the consecutive run of repeated return PCs from recursiveLeafDispatch.
	runStart, runLen := -1, 0
	for i := 0; i < n; {
		j := i + 1
		for j < n && pcs[j] == pcs[i] {
			j++
		}
		if j-i >= 2 && pcs[i] >= recEntry {
			runStart, runLen = i, j-i
			break
		}
		i = j
	}
	if runLen != wantRun || runStart < 1 {
		panic(fmt.Sprintf("self-recursive-pure-leaf: got repeated runLen=%d start=%d (want len=%d, start>=1) pcs=%x",
			runLen, runStart, wantRun, pcs[:n]))
	}
	leafPC := pcs[runStart-1]
	if leafPC < leafEntry {
		panic(fmt.Sprintf("self-recursive-pure-leaf: leaf frame PC=%#x < leafEntry=%#x (pcs=%x)", leafPC, leafEntry, pcs[:n]))
	}
	if hasLocalSymbol(pcs[:n], "testRecursiveLeafFault") {
		lfr, _ := runtime.CallersFrames(pcs[runStart-1 : runStart]).Next()
		if !strings.Contains(lfr.Function, "leafPureNoCallSameSig") {
			panic(fmt.Sprintf("self-recursive-pure-leaf: leaf frame=%q, want leafPureNoCallSameSig", lfr.Function))
		}
		for k := 0; k < wantRun; k++ {
			rfr, _ := runtime.CallersFrames(pcs[runStart+k : runStart+k+1]).Next()
			if !strings.Contains(rfr.Function, "recursiveLeafDispatch") {
				panic(fmt.Sprintf("self-recursive-pure-leaf: frame[%d]=%q, want recursiveLeafDispatch", k, rfr.Function))
			}
		}
	}
	fmt.Printf("FRAMED_OFF main.leafPureNoCallSameSig %x\n", leafPC-leafEntry)
	fmt.Printf("FRAMED_OFF main.recursiveLeafDispatch %x\n", pcs[runStart]-recEntry)
}

//go:noinline
func framelessCLeafCaller(outAnchor *uintptr) byte {
	pc, _, _, _ := runtime.Caller(0)
	*outAnchor = pc
	v := cFramelessLeaf((*byte)(unsafe.Pointer(uintptr(0x2c00))))
	faultOut ^= v
	return v + 1
}

func testFramelessCLeafFault() {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	leafEntry := cFramelessLeafAddr()
	var anchor uintptr
	var rec any
	var pcs [32]uintptr
	var n int
	func() {
		defer func() {
			n = runtime.Callers(1, pcs[:])
			rec = recover()
		}()
		faultOut = framelessCLeafCaller(&anchor)
	}()
	assertFaultError("frameless-c-leaf", rec)
	foundOff := uintptr(0)
	for i := 0; i < n; i++ {
		if pcs[i] >= leafEntry && pcs[i] <= leafEntry+0x200 {
			foundOff = pcs[i] - leafEntry
			break
		}
	}
	if foundOff == 0 {
		panic(fmt.Sprintf("frameless-c-leaf: fault PC missing from Callers (leafEntry=%#x pcs=%x)", leafEntry, pcs[:n]))
	}
	fmt.Printf("FRAMED_OFF llgo_test_frameless_leaf %x\n", foundOff)
}

func testStackAllocLeafThroughSPRelCaller() {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	leafEntry := cStackAllocLeafAddr()
	callerEntry := cSPRelCallerAddr()
	if badMask := cRunWithSentinels(0); badMask != 0 {
		panic(fmt.Sprintf("stack-alloc-sp-rel-leaf: callee-saved hardware regs corrupted (mask=%#x)", badMask))
	}
	assertFaultError("stack-alloc-sp-rel-leaf", sentinelRec)
	leafOff, callerOff := uintptr(0), uintptr(0)
	for i := 0; i < sentinelN; i++ {
		if leafOff == 0 && sentinelPCs[i] >= leafEntry && sentinelPCs[i] <= leafEntry+0x200 {
			leafOff = sentinelPCs[i] - leafEntry
		}
		if callerOff == 0 && sentinelPCs[i] >= callerEntry && sentinelPCs[i] <= callerEntry+0x200 {
			callerOff = sentinelPCs[i] - callerEntry
		}
	}
	if leafOff == 0 || callerOff == 0 {
		panic(fmt.Sprintf("stack-alloc-sp-rel-leaf: missing leaf(%#x) or sp_rel_caller(%#x) in Callers pcs=%x", leafEntry, callerEntry, sentinelPCs[:sentinelN]))
	}
	fmt.Printf("FRAMED_OFF llgo_test_stack_alloc_leaf %x\n", leafOff)
	fmt.Printf("FRAMED_OFF llgo_test_sp_rel_caller %x\n", callerOff)

	if runtime.GOARCH == "arm64" && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
		tramp := rtFaultTrampPtr()
		retPC := rtFaultTrampRetPC()
		if tramp == 0 || retPC <= tramp || retPC-tramp > 0x70 {
			panic(fmt.Sprintf("bad arm64 fault trampoline range: tramp=%#x retPC=%#x", tramp, retPC))
		}
		if !rtIsFaultTrampPC(retPC, tramp) || !rtIsFaultTrampPC(retPC, 0) {
			panic("rtIsFaultTrampolinePC failed to match exact return site")
		}
		if rtIsFaultTrampPC(retPC+4, retPC+4) || rtIsFaultTrampPC(retPC+8, retPC+8) || rtIsFaultTrampPC(retPC+8, 0) {
			panic("rtIsFaultTrampolinePC wrongly matched PC after trampoline end")
		}
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		rzEntry := cRedzoneLeafAddr()
		if badMask := cRunWithSentinels(1); badMask != 0 {
			panic(fmt.Sprintf("darwin-redzone-leaf: callee-saved hardware regs corrupted (mask=%#x)", badMask))
		}
		assertFaultError("darwin-redzone-leaf", sentinelRec)
		rzOff := uintptr(0)
		for i := 0; i < sentinelN; i++ {
			if sentinelPCs[i] >= rzEntry && sentinelPCs[i] <= rzEntry+0x200 {
				rzOff = sentinelPCs[i] - rzEntry
				break
			}
		}
		if rzOff == 0 {
			panic(fmt.Sprintf("darwin-redzone-leaf: missing redzone leaf(%#x) in Callers pcs=%x", rzEntry, sentinelPCs[:sentinelN]))
		}
	}
}

func testIndirectClobberLeafFaults() {
	if eqBufA != eqBufB {
		panic("memequal mismatch")
	}
	if !supportsHardwareFault() {
		return
	}
	old := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(old)

	recoverCall := func(label string, fn func()) {
		var rec any
		func() {
			defer func() { rec = recover() }()
			fn()
		}()
		assertFaultError(label, rec)
	}
	recoverCall("indirect-clobber", func() { faultOut = indirectClobberFn(0x1000, 0xdeadbeef) })
	recoverCall("indirect-first-insn", func() { faultOut = indirectFirstInsnFn((*byte)(unsafe.Pointer(uintptr(0x2000)))) })
	recoverCall("indirect-pure-nocall", func() { faultOut = indirectPureNoCallFn((*byte)(unsafe.Pointer(uintptr(0x2400)))) })
	recursiveDispatchFn = recursiveLeafDispatch
	indirectFramedRecursive = framedRecursiveAfterCallFault
	testRecursiveLeafFault()
	testFramelessCLeafFault()
	testStackAllocLeafThroughSPRelCaller()

	runFramedAfterCallCheck("framed-early-ret", "framedAfterCallEarlyRetFault",
		reflect.ValueOf(framedAfterCallEarlyRetFault).Pointer(), 0, 0)
	runFramedAfterCallCheck("framed-switch", "framedSwitchAfterCallFault",
		reflect.ValueOf(framedSwitchAfterCallFault).Pointer(), 1, 0)
	runFramedAfterCallCheck("framed-large-5k", "framedLargeFrameAfterCallFault",
		reflect.ValueOf(framedLargeFrameAfterCallFault).Pointer(), 2, 0)
	runFramedAfterCallCheck("framed-recursive", "framedRecursiveAfterCallFault",
		reflect.ValueOf(framedRecursiveAfterCallFault).Pointer(), 3, 3)
}

func main() {
	testIndirectClobberLeafFaults()
	nonLeafN, leafN := testHardwareFaultDeferCallers()
	fmt.Printf("FAULT_PROVENANCE_OK FAULT_NONLEAF=%d FAULT_LEAF=%d\n", nonLeafN, leafN)
}
`)

	wantBoundSyms := []string{
		"main.framedAfterCallEarlyRetFault",
		"main.framedSwitchAfterCallFault",
		"main.framedLargeFrameAfterCallFault",
		"main.framedRecursiveAfterCallFault",
		"main.leafPureNoCallSameSig",
		"main.recursiveLeafDispatch",
		"llgo_test_frameless_leaf",
		"llgo_test_stack_alloc_leaf",
		"llgo_test_sp_rel_caller",
	}

	type modeCase struct {
		name      string
		opt       build.OptLevel
		pcln      build.PCLNMode
		lto       string
		debugInfo bool
		ldFlags   []string
	}
	cases := []modeCase{
		{name: "O0_default", opt: build.OptO0, pcln: build.PCLNEmbedded, debugInfo: true},
		{name: "O0_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-w"}},
		{name: "O0_stripped_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
		{name: "O2_default", opt: build.OptO2, pcln: build.PCLNEmbedded, debugInfo: true},
		{name: "O2_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-w"}},
		{name: "O2_stripped_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
	}
	if runtime.GOOS == "darwin" && spec.IsDarwin() {
		cases = append(cases, modeCase{
			name:      "O2_thinlto",
			opt:       build.OptO2,
			pcln:      build.PCLNEmbedded,
			lto:       "thin",
			debugInfo: true,
			ldFlags:   darwinThinLTOLDFlags(be.ClangPath()),
		})
	}
	checkUnixFaultBounds := (runtime.GOOS == "darwin" || runtime.GOOS == "linux") &&
		(runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64")
	var mu sync.Mutex
	gotFaultLines := make(map[string]string, len(cases))
	t.Run("modes", func(t *testing.T) {
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				outDir := t.TempDir()
				outBin := filepath.Join(outDir, "eh_prov_"+tc.name)
				if spec.IsWindows() {
					outBin += ".exe"
				}
				cfg := build.Config{
					Dir:        modDir,
					OutputPath: outBin,
					Target:     spec,
					Mode:       build.ModeExe,
					OptLevel:   tc.opt,
					GCProfile:  "precise",
					CoroMode:   "stackless",
					PCLNMode:   tc.pcln,
					LTO:        tc.lto,
					DebugInfo:  tc.debugInfo,
					LDFlags:    tc.ldFlags,
				}
				res, err := drv.Build(context.Background(), cfg, ".")
				if err != nil {
					t.Fatalf("Build(%s): %v", tc.name, err)
				}
				var symSizes map[string]uint64
				symBinPath := res.OutputPath
				if checkUnixFaultBounds {
					if slices.Contains(tc.ldFlags, "-s") {
						// Build an unstripped twin with identical codegen/debug settings
						// (-w omits DWARF without stripping symbols) so stripped subtests
						// reuse L3 objects and inspect exact symbol sizes.
						unstrippedCfg := cfg
						unstrippedCfg.OutputPath = filepath.Join(outDir, "eh_prov_"+tc.name+"_syms")
						unstrippedCfg.LDFlags = []string{"-w"}
						ures, uerr := drv.Build(context.Background(), unstrippedCfg, ".")
						if uerr != nil {
							t.Fatalf("Build(%s unstripped twin): %v", tc.name, uerr)
						}
						symBinPath = ures.OutputPath
					}
					symSizes = readBinaryFuncSizes(t, symBinPath, wantBoundSyms)
					if runtime.GOARCH == "arm64" {
						verifyArm64FramelessLeaf(t, symBinPath, "llgo_test_frameless_leaf", symSizes["llgo_test_frameless_leaf"])
						verifyArm64StackAllocNonLRLeaf(t, symBinPath, "llgo_test_stack_alloc_leaf", symSizes["llgo_test_stack_alloc_leaf"])
					}
					if runtime.GOOS == "linux" && tc.opt == build.OptO2 && !slices.Contains(tc.ldFlags, "-s") {
						verifyLinuxELFEHFrameFDE(t, symBinPath, "main.leafFirstInsnFault")
						verifyLinuxELFEHFrameFDE(t, symBinPath, "main.leafPureNoCallFault")
						verifyLinuxELFEHFrameFDE(t, symBinPath, "runtime.memequal")
					}
				}
				gotOut, gotErr := runNativeBinaryStreams(t, res.OutputPath)
				if gotErr != "" {
					t.Fatalf("%s: unexpected stderr=%q stdout=%q", tc.name, gotErr, gotOut)
				}
				lines := strings.Split(strings.TrimSpace(gotOut), "\n")
				if len(lines) == 0 || !strings.HasPrefix(lines[len(lines)-1], "FAULT_PROVENANCE_OK FAULT_NONLEAF=") {
					t.Fatalf("%s: stdout=%q missing FAULT_PROVENANCE_OK FAULT_NONLEAF=...", tc.name, gotOut)
				}
				mu.Lock()
				gotFaultLines[tc.name] = lines[len(lines)-1]
				mu.Unlock()
				if checkUnixFaultBounds {
					checked := 0
					for _, line := range lines[:len(lines)-1] {
						if !strings.HasPrefix(line, "FRAMED_OFF ") {
							continue
						}
						parts := strings.Fields(line)
						if len(parts) != 3 {
							t.Fatalf("%s: malformed FRAMED_OFF line %q", tc.name, line)
						}
						sym := parts[1]
						off, perr := strconv.ParseUint(parts[2], 16, 64)
						if perr != nil {
							t.Fatalf("%s: parse offset %q: %v", tc.name, line, perr)
						}
						sz := symSizes[sym]
						if sz == 0 {
							t.Fatalf("%s: missing binary symbol size for %s (sizes=%v)", tc.name, sym, symSizes)
						}
						if off == 0 || off > sz {
							t.Fatalf("%s: %s fault offset %#x outside emitted function size %#x", tc.name, sym, off, sz)
						}
						checked++
					}
					if checked != len(wantBoundSyms) {
						t.Fatalf("%s: verified %d/%d FRAMED_OFF bounds in stdout:\n%s", tc.name, checked, len(wantBoundSyms), gotOut)
					}
				}
			})
		}
	})
	for _, grp := range [][]string{{"O0_default", "O0_nopcln", "O0_stripped_nopcln"}, {"O2_default", "O2_nopcln", "O2_stripped_nopcln"}} {
		want := gotFaultLines[grp[0]]
		for _, name := range grp[1:] {
			if got := gotFaultLines[name]; want != "" && got != "" && got != want {
				t.Fatalf("%s: fault Callers count diverged from %s: got %q, want %q", name, grp[0], got, want)
			}
		}
	}
}
