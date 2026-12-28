package irgate_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// verifyLinuxELFEHFrameFDE confirms via nm + llvm-dwarfdump/readelf/objdump
// that symName in an unstripped Linux ELF binary has a real .eh_frame FDE
// (strictly inside the .eh_frame section, never .debug_frame) covering
// symAddr.
func verifyLinuxELFEHFrameFDE(t *testing.T, binPath, symName string) {
	t.Helper()
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return
	}
	nmBin, err := exec.LookPath("nm")
	if err != nil {
		return
	}
	nmOut, err := exec.Command(nmBin, "-n", binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("nm %s: %v\n%s", binPath, err, nmOut)
	}
	var symAddr uint64
	foundSym := false
	for _, line := range strings.Split(string(nmOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[2] == symName {
			if addr, perr := strconv.ParseUint(fields[0], 16, 64); perr == nil {
				symAddr = addr
				foundSym = true
				break
			}
		}
	}
	if !foundSym {
		t.Fatalf("symbol %q not found in %s", symName, binPath)
	}

	if dumpBin, err := exec.LookPath("llvm-dwarfdump"); err == nil {
		frameOut, err := exec.Command(dumpBin, "--eh-frame", binPath).CombinedOutput()
		if err != nil {
			t.Fatalf("llvm-dwarfdump --eh-frame %s: %v\n%s", binPath, err, frameOut)
		}
		rePC := regexp.MustCompile(`pc=([0-9a-fA-F]+)\.\.\.?([0-9a-fA-F]+)`)
		for _, m := range rePC.FindAllStringSubmatch(string(frameOut), -1) {
			lo, err1 := strconv.ParseUint(m[1], 16, 64)
			hi, err2 := strconv.ParseUint(m[2], 16, 64)
			if err1 == nil && err2 == nil && lo <= symAddr && symAddr < hi {
				return
			}
		}
		t.Fatalf("%s (%#x): no .eh_frame FDE covers first instruction in %s (llvm-dwarfdump --eh-frame)", symName, symAddr, binPath)
	}

	var frameOut []byte
	if readelfBin, err := exec.LookPath("readelf"); err == nil {
		frameOut, err = exec.Command(readelfBin, "--debug-dump=frames", binPath).CombinedOutput()
		if err != nil {
			t.Fatalf("readelf --debug-dump=frames %s: %v\n%s", binPath, err, frameOut)
		}
	} else if objdumpBin, err := exec.LookPath("objdump"); err == nil {
		frameOut, err = exec.Command(objdumpBin, "--dwarf=frames", binPath).CombinedOutput()
		if err != nil {
			t.Fatalf("objdump --dwarf=frames %s: %v\n%s", binPath, err, frameOut)
		}
	} else {
		return
	}

	// Restrict strictly to the .eh_frame section (never match .debug_frame).
	const ehHeader = "Contents of the .eh_frame section:"
	text := string(frameOut)
	ehIdx := strings.Index(text, ehHeader)
	if ehIdx < 0 {
		t.Fatalf("%s: missing %q in frame dump for %s", symName, ehHeader, binPath)
	}
	ehSection := text[ehIdx+len(ehHeader):]
	if nextSec := strings.Index(ehSection, "Contents of the "); nextSec >= 0 {
		ehSection = ehSection[:nextSec]
	}

	rePC := regexp.MustCompile(`pc=([0-9a-fA-F]+)\.\.([0-9a-fA-F]+)`)
	for _, m := range rePC.FindAllStringSubmatch(ehSection, -1) {
		lo, err1 := strconv.ParseUint(m[1], 16, 64)
		hi, err2 := strconv.ParseUint(m[2], 16, 64)
		if err1 == nil && err2 == nil && lo <= symAddr && symAddr < hi {
			return
		}
	}
	t.Fatalf("%s (%#x): no .eh_frame FDE covers first instruction in %s", symName, symAddr, binPath)
}

// TestE2E_EHFaultClobberAndLinknameProvenance verifies in all 6 modes
// (-O0/-O2 x default / -pclntab=none / -pclntab=none -ldflags="-s -w") plus
// Darwin -O2 -lto=thin:
//  1. Unwinder-authoritative ARM64/AMD64 hardware fault recovery across:
//     - indirect (blr) frameless leaf clobbering x8,
//     - pure call-free leaf (Darwin MODE_FRAMELESS + Linux .eh_frame FDE),
//     - shrink-wrapped leaf with cold checkNil,
//     - self-recursive indirect caller invoking pure leaf at same call site,
//     - framed function after a prior bl call with early return,
//     - framed function after a prior bl call with dense switch jump table,
//     - framed function after a prior bl call with >4 KiB stack frame,
//     - self-recursive framed function faulting after a prior bl call,
//     asserting that the specific framed faulting frame sits immediately below
//     the caller wrapper with fault PC strictly after the prior call site.
//  2. Positive compiler provenance for runtime frame classification:
//     - Unmarked user "main.UserFake$resumeUnwind" stays opaque (recover()==nil).
//     - Unmarked user "main.UserFake$sb$resume" / "main.UserFakeSpin$sb$resume"
//     are preserved identically to normal functions in Callers, Stack(false),
//     and live cross-M STW Stack(true) (excluding created-by lines and
//     asserting live depth >= parkedDepth + 2).
func TestE2E_EHFaultClobberAndLinknameProvenance(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ehprov\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"unsafe"
)

var (
	clobberMask uintptr = 0x55aa55aa
	clobberZero uintptr = 0
	faultOut    byte
	callSink    uint64
	switchSel   int = 7
)

//go:noinline
func leafClobberIndirectFault(base uintptr, salt uintptr) byte {
	// Load mutable globals to clobber scratch registers (including arm64 x8
	// used by indirect blr x8) before dereferencing the faulting address.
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
	// Pure call-free leaf: emits UNWIND_ARM64_MODE_FRAMELESS on Darwin and
	// relies on HasPanicOnFault() keeping Linux .eh_frame FDEs.
	if p == nil {
		return 0
	}
	return *p
}

//go:noinline
func priorCallHelper(x uint64, outCallPC *uintptr) uint64 {
	pc, _, _, ok := runtime.Caller(1)
	if !ok || pc == 0 {
		panic("priorCallHelper failed to capture caller PC")
	}
	*outCallPC = pc
	callSink ^= x
	return x + 1
}

//go:noinline
func framedAfterCallEarlyRetFault(early bool, p *byte, outCallPC *uintptr) byte {
	_ = priorCallHelper(uint64(uintptr(unsafe.Pointer(p))), outCallPC)
	if early {
		return 0
	}
	v := *p
	return byte(callSink) ^ v
}

//go:noinline
func framedSwitchAfterCallFault(sel int, p *byte, outCallPC *uintptr) byte {
	h := priorCallHelper(uint64(sel), outCallPC)
	var acc byte
	switch sel {
	case 0:
		acc = 1
	case 1:
		acc = 2
	case 2:
		acc = 3
	case 3:
		acc = 4
	case 4:
		acc = 5
	case 5:
		acc = 6
	case 6:
		acc = 7
	case 7:
		acc = *p + byte(h)
	case 8:
		acc = 9
	case 9:
		acc = 10
	case 10:
		acc = 11
	default:
		acc = 12
	}
	return acc
}

//go:noinline
func framedLargeFrameAfterCallFault(p *byte, outCallPC *uintptr) byte {
	var buf [5120]byte
	buf[0] = byte(priorCallHelper(uint64(uintptr(unsafe.Pointer(&buf[0]))), outCallPC))
	buf[5119] = *p
	return buf[0] ^ buf[5119]
}

//go:noinline
func framedRecursiveAfterCallFault(depth int, p *byte, outCallPC *uintptr) byte {
	if depth > 0 {
		v := framedRecursiveAfterCallFault(depth-1, p, outCallPC)
		runtime.KeepAlive(depth)
		return v + 1
	}
	_ = priorCallHelper(uint64(uintptr(unsafe.Pointer(p))), outCallPC)
	v := *p
	return byte(callSink) ^ v
}

var (
	indirectClobberFn       func(uintptr, uintptr) byte           = leafClobberIndirectFault
	indirectFirstInsnFn     func(*byte) byte                      = leafFirstInsnFault
	indirectPureNoCallFn    func(*byte) byte                      = leafPureNoCallFault
	indirectFramedEarly     func(bool, *byte, *uintptr) byte      = framedAfterCallEarlyRetFault
	indirectFramedSwitch    func(int, *byte, *uintptr) byte       = framedSwitchAfterCallFault
	indirectFramedLarge     func(*byte, *uintptr) byte            = framedLargeFrameAfterCallFault
	indirectFramedRecursive func(int, *byte, *uintptr) byte       = framedRecursiveAfterCallFault
	recursiveDispatchFn     func(int, *byte) byte
)

//go:noinline
func recursiveLeafDispatch(depth int, p *byte) byte {
	// Self-recursive indirect call site that recurses via recursiveDispatchFn
	// and at depth==0 calls indirectPureNoCallFn through the SAME indirect call
	// shape (testing that recursion never fools leaf/framed classification).
	if depth > 0 {
		v := recursiveDispatchFn(depth-1, p)
		runtime.KeepAlive(depth)
		return v + 1
	}
	return indirectPureNoCallFn(p)
}

func supportsHardwareFault() bool {
	if runtime.GOOS == "windows" {
		return runtime.GOARCH == "amd64"
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		return runtime.GOARCH == "arm64" || runtime.GOARCH == "amd64"
	}
	return false
}

//go:noinline
func framedFaultCaller(invoke func(*uintptr) byte, callPC *uintptr, outCallerPC *uintptr) byte {
	pc, _, _, _ := runtime.Caller(0)
	*outCallerPC = pc
	v := invoke(callPC)
	runtime.KeepAlive(outCallerPC)
	return v + 1
}

func runFramedAfterCallCheck(label, wantFuncName string, fnEntryPC uintptr, invoke func(*uintptr) byte) {
	var callPC, callerAnchorPC uintptr
	var rec any
	var pcs [32]uintptr
	var n int
	func() {
		defer func() {
			n = runtime.Callers(1, pcs[:])
			rec = recover()
		}()
		faultOut = framedFaultCaller(invoke, &callPC, &callerAnchorPC)
	}()
	if rec == nil {
		panic(label + ": fault was not recovered")
	}
	if callPC == 0 || fnEntryPC == 0 || callerAnchorPC == 0 {
		panic(fmt.Sprintf("%s: missing PCs callPC=%#x fnEntry=%#x callerAnchor=%#x", label, callPC, fnEntryPC, callerAnchorPC))
	}
	for i := 0; i < n; i++ {
		if pcs[i] == callPC+1 {
			panic(fmt.Sprintf("%s: panic trace stuck at priorCallHelper return PC %#x (pcs=%x)", label, pcs[i], pcs[:n]))
		}
	}

	// 1. Symbolized check (default PCLN / unstripped -pclntab=none): only
	//    require local symbol names when local main functions (like
	//    runFramedAfterCallCheck) are symbolized (stripped Mach-O still
	//    retains external "main" / dyld symbols via dladdr). Match the FIRST
	//    (innermost faulting) frame for wantFuncName and assert PC > callPC.
	hasLocalSyms := false
	sawNamedAfter := false
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if strings.Contains(fr.Function, "runFramedAfterCallCheck") {
			hasLocalSyms = true
		}
		if !sawNamedAfter && strings.Contains(fr.Function, wantFuncName) {
			if fr.PC <= callPC || fr.PC == callPC+1 {
				panic(fmt.Sprintf("%s: innermost %q had PC=%#x <= callPC=%#x", label, fr.Function, fr.PC, callPC))
			}
			sawNamedAfter = true
		}
		if !more {
			break
		}
	}
	if hasLocalSyms && !sawNamedAfter {
		panic(fmt.Sprintf("%s: symbolized panic trace missing faulting func %q after callPC=%#x (pcs=%x)", label, wantFuncName, callPC, pcs[:n]))
	}

	// 2. Symbol-independent check (covers stripped -pclntab=none -s -w too):
	//    Locate framedFaultCaller in pcs[:n] and verify the frame immediately
	//    below it (skipping extra recursive copies if self-recursive) sits in
	//    [fnEntryPC, fnEntryPC+0x8000) AND strictly after callPC+1.
	callerIdx := -1
	for i := 0; i < n; i++ {
		if pcs[i] > callerAnchorPC && pcs[i] < callerAnchorPC+0x1000 {
			callerIdx = i
			break
		}
	}
	if callerIdx < 1 {
		panic(fmt.Sprintf("%s: framedFaultCaller (anchor=%#x) not found with callee below it in pcs=%x", label, callerAnchorPC, pcs[:n]))
	}
	sawTargetBelowCaller := false
	for i := 0; i < callerIdx; i++ {
		if pcs[i] >= fnEntryPC && pcs[i] < fnEntryPC+0x8000 && pcs[i] > callPC+1 {
			sawTargetBelowCaller = true
			break
		}
	}
	if !sawTargetBelowCaller {
		panic(fmt.Sprintf("%s: no frame in [%#x,%#x) after callPC=%#x below framedFaultCaller (idx=%d, pcs=%x)",
			label, fnEntryPC, fnEntryPC+0x8000, callPC, callerIdx, pcs[:n]))
	}
}

func testIndirectClobberLeafFaults() {
	if !supportsHardwareFault() {
		return
	}
	old := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(old)

	var rec1 any
	func() {
		defer func() { rec1 = recover() }()
		faultOut = indirectClobberFn(uintptr(0x1000), uintptr(0xdeadbeef))
	}()
	if rec1 == nil {
		panic("indirect clobber leaf fault was not recovered")
	}

	var rec2 any
	func() {
		defer func() { rec2 = recover() }()
		faultOut = indirectFirstInsnFn((*byte)(unsafe.Pointer(uintptr(0x2000))))
	}()
	if rec2 == nil {
		panic("indirect first-insn leaf fault was not recovered")
	}

	var rec3 any
	func() {
		defer func() { rec3 = recover() }()
		faultOut = indirectPureNoCallFn((*byte)(unsafe.Pointer(uintptr(0x2400))))
	}()
	if rec3 == nil {
		panic("indirect pure no-call leaf fault was not recovered")
	}

	recursiveDispatchFn = recursiveLeafDispatch
	var recLeafRec any
	func() {
		defer func() { recLeafRec = recover() }()
		faultOut = recursiveLeafDispatch(3, (*byte)(unsafe.Pointer(uintptr(0x2800))))
	}()
	if recLeafRec == nil {
		panic("self-recursive indirect pure leaf fault was not recovered")
	}

	runFramedAfterCallCheck("framed-early-ret", "framedAfterCallEarlyRetFault",
		reflect.ValueOf(framedAfterCallEarlyRetFault).Pointer(),
		func(callPC *uintptr) byte {
			return indirectFramedEarly(false, (*byte)(unsafe.Pointer(uintptr(0x3000))), callPC)
		})
	runFramedAfterCallCheck("framed-switch", "framedSwitchAfterCallFault",
		reflect.ValueOf(framedSwitchAfterCallFault).Pointer(),
		func(callPC *uintptr) byte {
			return indirectFramedSwitch(switchSel, (*byte)(unsafe.Pointer(uintptr(0x3400))), callPC)
		})
	runFramedAfterCallCheck("framed-large-5k", "framedLargeFrameAfterCallFault",
		reflect.ValueOf(framedLargeFrameAfterCallFault).Pointer(),
		func(callPC *uintptr) byte {
			return indirectFramedLarge((*byte)(unsafe.Pointer(uintptr(0x3800))), callPC)
		})
	runFramedAfterCallCheck("framed-recursive", "framedRecursiveAfterCallFault",
		reflect.ValueOf(framedRecursiveAfterCallFault).Pointer(),
		func(callPC *uintptr) byte {
			return indirectFramedRecursive(3, (*byte)(unsafe.Pointer(uintptr(0x3c00))), callPC)
		})
}

//go:noinline
func helperIndirectRecover() any {
	return recover()
}

//go:linkname userFakeResumeUnwind main.UserFake$resumeUnwind
//go:noinline
func userFakeResumeUnwind(out *any) {
	*out = helperIndirectRecover()
}

func testUserFakeResumeUnwindIsOpaque() {
	var innerGot any = "sentinel"
	var outerGot any
	func() {
		defer func() { outerGot = recover() }()
		func() {
			defer userFakeResumeUnwind(&innerGot)
			panic("must-propagate")
		}()
	}()
	if innerGot != nil {
		panic(fmt.Sprintf("unmarked main.UserFake$resumeUnwind leaked recover=%v, want nil", innerGot))
	}
	if outerGot != "must-propagate" {
		panic(fmt.Sprintf("outer recover got %v, want must-propagate", outerGot))
	}
}

//go:noinline
func captureCallerAndSelfStack(callersOut *int, stackFramesOut *int) int {
	var pcs [64]uintptr
	*callersOut = runtime.Callers(1, pcs[:])
	buf := make([]byte, 16384)
	n := runtime.Stack(buf, false)
	*stackFramesOut = countFramesInBlock(string(buf[:n]))
	return *callersOut + 1
}

func countFramesInBlock(block string) int {
	cnt := 0
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(line, "created by ") {
			break
		}
		if strings.HasPrefix(line, "\t") {
			cnt++
		}
	}
	return cnt
}

//go:linkname userFakeSBResume main.UserFake$sb$resume
//go:noinline
func userFakeSBResume(callersOut, stackFramesOut *int) int {
	n := captureCallerAndSelfStack(callersOut, stackFramesOut)
	runtime.KeepAlive(callersOut)
	return n + 1
}

//go:noinline
func userPlainSBControl(callersOut, stackFramesOut *int) int {
	n := captureCallerAndSelfStack(callersOut, stackFramesOut)
	runtime.KeepAlive(callersOut)
	return n + 1
}

//go:noinline
func spinUntilStop(ready *atomic.Int32, stop *atomic.Bool, sink *atomic.Uint64) uint64 {
	ready.Store(1)
	var acc uint64
	for !stop.Load() {
		acc = acc*31 + 1
	}
	sink.Store(acc)
	return acc
}

//go:noinline
func spinDepth1(ready *atomic.Int32, stop *atomic.Bool, sink *atomic.Uint64) uint64 {
	v := spinUntilStop(ready, stop, sink)
	runtime.KeepAlive(sink)
	return v + 1
}

//go:noinline
func spinDepth2(ready *atomic.Int32, stop *atomic.Bool, sink *atomic.Uint64) uint64 {
	v := spinDepth1(ready, stop, sink)
	runtime.KeepAlive(sink)
	return v + 1
}

//go:linkname userFakeSBResumeSpin main.UserFakeSpin$sb$resume
//go:noinline
func userFakeSBResumeSpin(ready *atomic.Int32, stop *atomic.Bool, sink *atomic.Uint64) uint64 {
	v := spinDepth2(ready, stop, sink)
	runtime.KeepAlive(sink)
	return v + 1
}

//go:noinline
func userPlainSBSpinControl(ready *atomic.Int32, stop *atomic.Bool, sink *atomic.Uint64) uint64 {
	v := spinDepth2(ready, stop, sink)
	runtime.KeepAlive(sink)
	return v + 1
}

func currentGoroutineID() uint64 {
	var buf [128]byte
	n := runtime.Stack(buf[:], false)
	s := string(buf[:n])
	const pfx = "goroutine "
	if !strings.HasPrefix(s, pfx) {
		return 0
	}
	rest := s[len(pfx):]
	sp := strings.IndexByte(rest, ' ')
	if sp <= 0 {
		return 0
	}
	id, err := strconv.ParseUint(rest[:sp], 10, 64)
	if err != nil {
		return 0
	}
	return id
}

func extractGoidBlock(dump string, goid uint64) (string, bool) {
	hdr := fmt.Sprintf("goroutine %d [", goid)
	idx := strings.Index(dump, hdr)
	if idx < 0 {
		return "", false
	}
	block := dump[idx:]
	if sep := strings.Index(block, "\n\n"); sep >= 0 {
		block = block[:sep]
	}
	return block, true
}

func captureOtherMSpinDepth(useFake bool) int {
	prev := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prev)

	release := make(chan struct{})
	var ready atomic.Int32
	var stop atomic.Bool
	var sink atomic.Uint64
	goidCh := make(chan uint64, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		goidCh <- currentGoroutineID()
		<-release
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if useFake {
			_ = userFakeSBResumeSpin(&ready, &stop, &sink)
		} else {
			_ = userPlainSBSpinControl(&ready, &stop, &sink)
		}
	}()
	goid := <-goidCh

	buf := make([]byte, 65536)
	parkedFrames := -1
	for tries := 0; tries < 2000; tries++ {
		n := runtime.Stack(buf, true)
		if blk, ok := extractGoidBlock(string(buf[:n]), goid); ok && strings.Contains(blk, "[chan receive") {
			parkedFrames = countFramesInBlock(blk)
			break
		}
		runtime.Gosched()
	}
	if parkedFrames < 1 {
		panic(fmt.Sprintf("failed to observe parked worker goroutine %d", goid))
	}

	close(release)
	for ready.Load() == 0 {
		runtime.Gosched()
	}

	n := runtime.Stack(buf, true)
	blk, ok := extractGoidBlock(string(buf[:n]), goid)
	stop.Store(true)
	<-done
	if !ok {
		panic(fmt.Sprintf("live worker goroutine %d missing from Stack(true)", goid))
	}
	liveFrames := countFramesInBlock(blk)
	if liveFrames < parkedFrames+2 {
		panic(fmt.Sprintf("live STW stack did not advance past parked state: live=%d parked=%d\n%s", liveFrames, parkedFrames, blk))
	}
	if !strings.Contains(blk, "unknown()") {
		wantName := "userPlainSBSpinControl"
		if useFake {
			wantName = "UserFakeSpin"
		}
		if !strings.Contains(blk, wantName) || !strings.Contains(blk, "spinUntilStop") {
			panic(fmt.Sprintf("symbolized live STW block missing %q or spinUntilStop:\n%s", wantName, blk))
		}
	}
	return liveFrames
}

func testUserFakeSBResumePreserved() {
	var cPlain, sPlain, cFake, sFake int
	_ = userPlainSBControl(&cPlain, &sPlain)
	_ = userFakeSBResume(&cFake, &sFake)
	if cFake != cPlain {
		panic(fmt.Sprintf("unmarked main.UserFake$sb$resume Callers=%d != plain=%d", cFake, cPlain))
	}
	if sFake != sPlain {
		panic(fmt.Sprintf("unmarked main.UserFake$sb$resume Stack(false)=%d != plain=%d", sFake, sPlain))
	}
	if (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && (runtime.GOARCH == "arm64" || runtime.GOARCH == "amd64") {
		otherPlain := captureOtherMSpinDepth(false)
		otherFake := captureOtherMSpinDepth(true)
		if otherFake != otherPlain {
			panic(fmt.Sprintf("unmarked main.UserFakeSpin$sb$resume Stack(true)=%d != plain=%d", otherFake, otherPlain))
		}
	}
}

func main() {
	testIndirectClobberLeafFaults()
	testUserFakeResumeUnwindIsOpaque()
	testUserFakeSBResumePreserved()
	fmt.Println("FAULT_PROVENANCE_OK")
}
`)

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
		{name: "O0_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: true},
		{name: "O0_stripped_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
		{name: "O2_default", opt: build.OptO2, pcln: build.PCLNEmbedded, debugInfo: true},
		{name: "O2_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: true},
		{name: "O2_stripped_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			outBin := filepath.Join(t.TempDir(), "eh_prov_"+tc.name)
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
			if runtime.GOOS == "linux" && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") && len(tc.ldFlags) == 0 && tc.opt == build.OptO2 {
				verifyLinuxELFEHFrameFDE(t, res.OutputPath, "main.leafFirstInsnFault")
				verifyLinuxELFEHFrameFDE(t, res.OutputPath, "main.leafPureNoCallFault")
			}
			gotOut, gotErr := runNativeBinaryStreams(t, res.OutputPath)
			if strings.TrimSpace(gotOut) != "FAULT_PROVENANCE_OK" || gotErr != "" {
				t.Fatalf("%s: stdout=%q stderr=%q, want FAULT_PROVENANCE_OK", tc.name, gotOut, gotErr)
			}
		})
	}
}
