package irgate_test

import (
	"context"
	"fmt"
	"os"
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
		// llvm-dwarfdump --eh-frame prints both ".debug_frame contents:" and
		// ".eh_frame contents:"; slice strictly to ".eh_frame contents:" so
		// .debug_frame entries can never satisfy this check.
		const ehHeader = ".eh_frame contents:"
		text := string(frameOut)
		ehIdx := strings.Index(text, ehHeader)
		if ehIdx < 0 {
			t.Fatalf("%s: missing %q in llvm-dwarfdump --eh-frame output for %s", symName, ehHeader, binPath)
		}
		ehSection := text[ehIdx+len(ehHeader):]
		if nextSec := strings.Index(ehSection, " contents:"); nextSec >= 0 {
			ehSection = ehSection[:nextSec]
		}
		rePC := regexp.MustCompile(`pc=([0-9a-fA-F]+)\.\.\.?([0-9a-fA-F]+)`)
		for _, m := range rePC.FindAllStringSubmatch(ehSection, -1) {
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
	if rec == nil {
		panic(label + ": fault was not recovered")
	}
	if callPC == 0 || fnEntryPC == 0 || wantCallerPC == 0 {
		panic(fmt.Sprintf("%s: missing PCs callPC=%#x fnEntry=%#x wantCallerPC=%#x", label, callPC, fnEntryPC, wantCallerPC))
	}
	for i := 0; i < n; i++ {
		if pcs[i] == callPC+1 {
			panic(fmt.Sprintf("%s: panic trace stuck at priorCallHelper return PC %#x (pcs=%x)", label, pcs[i], pcs[:n]))
		}
	}

	// Match framedFaultCaller by exact return PC (wantCallerPC+1 captured by
	// priorCallHelper before the fault) and inspect targetIdx = callerIdx - 1 - extraDepth.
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
	if targetPC < fnEntryPC || targetPC <= callPC+1 || targetPC-callPC >= 0x400 {
		panic(fmt.Sprintf("%s: targetPC=%#x (idx=%d) out of expected range for fnEntry=%#x callPC=%#x (pcs=%x)",
			label, targetPC, targetIdx, fnEntryPC, callPC, pcs[:n]))
	}
	for k := 1; k <= extraDepth; k++ {
		rpc := pcs[callerIdx-k]
		if rpc != pcs[callerIdx-1] || rpc < fnEntryPC || rpc == targetPC {
			panic(fmt.Sprintf("%s: recursive frame[%d]=%#x mismatch (outer=%#x fnEntry=%#x target=%#x)",
				label, k, rpc, pcs[callerIdx-1], fnEntryPC, targetPC))
		}
	}

	// Symbolized check (default PCLN / unstripped -pclntab=none): verify the
	// exact frames at callerIdx and targetIdx. CallersFrames.Next() already
	// subtracts 1, so fr.PC == callPC+1 is valid on amd64 when the faulting
	// load sits immediately after the call instruction; only fr.PC <= callPC
	// indicates a stale call site.
	hasLocalSyms := false
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if strings.Contains(fr.Function, "runFramedAfterCallCheck") {
			hasLocalSyms = true
			break
		}
		if !more {
			break
		}
	}
	if hasLocalSyms {
		cfr, _ := runtime.CallersFrames(pcs[callerIdx : callerIdx+1]).Next()
		if !strings.Contains(cfr.Function, "framedFaultCaller") {
			panic(fmt.Sprintf("%s: callerIdx=%d resolved to %q, want framedFaultCaller", label, callerIdx, cfr.Function))
		}
		tfr, _ := runtime.CallersFrames(pcs[targetIdx : targetIdx+1]).Next()
		if !strings.Contains(tfr.Function, wantFuncName) {
			panic(fmt.Sprintf("%s: targetIdx=%d resolved to %q, want %q", label, targetIdx, tfr.Function, wantFuncName))
		}
		if tfr.PC <= callPC {
			panic(fmt.Sprintf("%s: target frame %q had PC=%#x <= callPC=%#x", label, tfr.Function, tfr.PC, callPC))
		}
	}
}

func testIndirectClobberLeafFaults() {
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
		if rec == nil {
			panic(label + ": fault was not recovered")
		}
	}
	recoverCall("indirect-clobber", func() { faultOut = indirectClobberFn(0x1000, 0xdeadbeef) })
	recoverCall("indirect-first-insn", func() { faultOut = indirectFirstInsnFn((*byte)(unsafe.Pointer(uintptr(0x2000)))) })
	recoverCall("indirect-pure-nocall", func() { faultOut = indirectPureNoCallFn((*byte)(unsafe.Pointer(uintptr(0x2400)))) })
	recursiveDispatchFn = recursiveLeafDispatch
	indirectFramedRecursive = framedRecursiveAfterCallFault
	recoverCall("self-recursive-pure-leaf", func() { faultOut = recursiveLeafDispatch(3, (*byte)(unsafe.Pointer(uintptr(0x2800)))) })

	runFramedAfterCallCheck("framed-early-ret", "framedAfterCallEarlyRetFault",
		reflect.ValueOf(framedAfterCallEarlyRetFault).Pointer(), 0, 0)
	runFramedAfterCallCheck("framed-switch", "framedSwitchAfterCallFault",
		reflect.ValueOf(framedSwitchAfterCallFault).Pointer(), 1, 0)
	runFramedAfterCallCheck("framed-large-5k", "framedLargeFrameAfterCallFault",
		reflect.ValueOf(framedLargeFrameAfterCallFault).Pointer(), 2, 0)
	runFramedAfterCallCheck("framed-recursive", "framedRecursiveAfterCallFault",
		reflect.ValueOf(framedRecursiveAfterCallFault).Pointer(), 3, 3)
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
	if runtime.GOOS == "darwin" && spec.IsDarwin() {
		var ltoLDFlags []string
		if cp := be.ClangPath(); cp != "" {
			libLTO := filepath.Join(filepath.Dir(filepath.Dir(cp)), "lib", "libLTO.dylib")
			if _, err := os.Stat(libLTO); err == nil {
				ltoLDFlags = []string{fmt.Sprintf("-extldflags=%q", "-Wl,-lto_library,"+libLTO)}
			}
		}
		cases = append(cases, modeCase{
			name:      "O2_thinlto",
			opt:       build.OptO2,
			pcln:      build.PCLNEmbedded,
			lto:       "thin",
			debugInfo: true,
			ldFlags:   ltoLDFlags,
		})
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
