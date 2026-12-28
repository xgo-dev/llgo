package irgate_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_EHFaultClobberAndLinknameProvenance verifies in all 6 modes
// (-O0/-O2 x default / -pclntab=none / -pclntab=none -ldflags="-s -w"):
//  1. Indirect (blr) frameless leaf hardware faults that clobber x8 and
//     pointer argument registers before faulting (including a pure non-nil
//     pointer deref that relies on HasPanicOnFault() keeping Linux .eh_frame
//     FDEs for _Unwind_FindEnclosingFunction) recover cleanly without crashing.
//  2. Positive compiler provenance for runtime frame classification:
//     - An unmarked user function //go:linkname'd as "main.UserFake$resumeUnwind"
//     must remain opaque (indirect recover() through it returns nil and the
//     panic propagates in both symbolized and stripped builds).
//     - An unmarked user function //go:linkname'd as "main.UserFake$sb$resume"
//     must NEVER be dropped from runtime.Callers or runtime.Stack(buf, false)
//     or runtime.Stack(buf, true) on another M (exact parity with an
//     identical normal user function).
func TestE2E_EHFaultClobberAndLinknameProvenance(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ehprov\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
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
)

//go:noinline
func leafClobberIndirectFault(base uintptr, salt uintptr) byte {
	// Load mutable globals to clobber scratch registers (including arm64 x8
	// used by indirect blr x8) inside a frameless shrink-wrapped leaf before
	// dereferencing the faulting address.
	m := clobberMask
	z := clobberZero
	addr := (((base ^ salt) ^ m) ^ (salt ^ m)) + z
	return *(*byte)(unsafe.Pointer(addr))
}

//go:noinline
func leafFirstInsnFault(p *byte) byte {
	// Pure non-nil-checked dereference whose faulting load can sit at the very
	// first instruction of the function (verifying _Unwind_FindEnclosingFunction
	// uses faultPC+1 on libgcc_s AND HasPanicOnFault() keeps Linux .eh_frame).
	return *p
}

//go:noinline
func priorCallHelper(x uint64) uint64 {
	callSink ^= x
	return x + 1
}

//go:noinline
func framedAfterCallEarlyRetFault(early bool, p *byte) byte {
	// Framed function that already made a prior bl call (overwriting x30 so
	// [callerFP+8] != origLR) AND has an early return branch before the fault.
	_ = priorCallHelper(uint64(uintptr(unsafe.Pointer(p))))
	if early {
		return 0
	}
	v := *p
	return byte(priorCallHelper(uint64(v)))
}

var indirectClobberFn func(uintptr, uintptr) byte = leafClobberIndirectFault
var indirectFirstInsnFn func(*byte) byte = leafFirstInsnFault
var indirectFramedCallFn func(bool, *byte) byte = framedAfterCallEarlyRetFault

func supportsHardwareFault() bool {
	if runtime.GOOS == "windows" {
		return runtime.GOARCH == "amd64"
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		return runtime.GOARCH == "arm64" || runtime.GOARCH == "amd64"
	}
	return false
}

func testIndirectClobberLeafFaults() {
	if !supportsHardwareFault() {
		return
	}
	old := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(old)

	var rec1 any
	func() {
		defer func() {
			rec1 = recover()
		}()
		faultOut = indirectClobberFn(uintptr(0x1000), uintptr(0xdeadbeef))
	}()
	if rec1 == nil {
		panic("indirect clobber leaf fault was not recovered")
	}

	var rec2 any
	func() {
		defer func() {
			rec2 = recover()
		}()
		p := (*byte)(unsafe.Pointer(uintptr(0x2000)))
		faultOut = indirectFirstInsnFn(p)
	}()
	if rec2 == nil {
		panic("indirect first-insn leaf fault was not recovered")
	}

	var rec3 any
	func() {
		defer func() {
			rec3 = recover()
		}()
		p := (*byte)(unsafe.Pointer(uintptr(0x3000)))
		faultOut = indirectFramedCallFn(false, p)
	}()
	if rec3 == nil {
		panic("framed-after-call early-ret fault was not recovered")
	}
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
		defer func() {
			outerGot = recover()
		}()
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
	*stackFramesOut = countFramesInSingleStack(string(buf[:n]))
	return *callersOut + 1
}

func countFramesInSingleStack(s string) int {
	cnt := 0
	for _, line := range strings.Split(s, "\n") {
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

//go:linkname userFakeSBResumeSpin main.UserFakeSpin$sb$resume
//go:noinline
func userFakeSBResumeSpin(ready *atomic.Int32, stop *atomic.Bool, sink *atomic.Uint64) uint64 {
	ready.Store(1)
	var acc uint64
	for !stop.Load() {
		acc = acc*31 + 1
	}
	sink.Store(acc)
	return acc
}

//go:noinline
func userPlainSBSpinControl(ready *atomic.Int32, stop *atomic.Bool, sink *atomic.Uint64) uint64 {
	ready.Store(1)
	var acc uint64
	for !stop.Load() {
		acc = acc*31 + 1
	}
	sink.Store(acc)
	return acc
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

func countFramesForGoid(dump string, goid uint64) int {
	hdr := fmt.Sprintf("goroutine %d [", goid)
	idx := strings.Index(dump, hdr)
	if idx < 0 {
		return -1
	}
	block := dump[idx:]
	if sep := strings.Index(block, "\n\n"); sep >= 0 {
		block = block[:sep]
	}
	cnt := 0
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(line, "\t") {
			cnt++
		}
	}
	return cnt
}

func captureOtherMSpinDepth(useFake bool) int {
	prev := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prev)

	var ready atomic.Int32
	var stop atomic.Bool
	var sink atomic.Uint64
	goidCh := make(chan uint64, 1)
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		goidCh <- currentGoroutineID()
		if useFake {
			_ = userFakeSBResumeSpin(&ready, &stop, &sink)
		} else {
			_ = userPlainSBSpinControl(&ready, &stop, &sink)
		}
	}()
	goid := <-goidCh
	for ready.Load() == 0 {
		runtime.Gosched()
	}
	buf := make([]byte, 65536)
	n := runtime.Stack(buf, true)
	frames := countFramesForGoid(string(buf[:n]), goid)
	stop.Store(true)
	<-done
	return frames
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
		if otherPlain < 2 || otherFake != otherPlain {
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

	for _, tc := range []struct {
		name      string
		opt       build.OptLevel
		pcln      build.PCLNMode
		debugInfo bool
		ldFlags   []string
	}{
		{name: "O0_default", opt: build.OptO0, pcln: build.PCLNEmbedded, debugInfo: true},
		{name: "O0_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: true},
		{name: "O0_stripped_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
		{name: "O2_default", opt: build.OptO2, pcln: build.PCLNEmbedded, debugInfo: true},
		{name: "O2_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: true},
		{name: "O2_stripped_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
	} {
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
				DebugInfo:  tc.debugInfo,
				LDFlags:    tc.ldFlags,
			}
			res, err := drv.Build(context.Background(), cfg, ".")
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}
			gotOut, gotErr := runNativeBinaryStreams(t, res.OutputPath)
			if strings.TrimSpace(gotOut) != "FAULT_PROVENANCE_OK" || gotErr != "" {
				t.Fatalf("%s: stdout=%q stderr=%q, want FAULT_PROVENANCE_OK", tc.name, gotOut, gotErr)
			}
		})
	}
}
