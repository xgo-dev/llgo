package irgate_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_EHLinknameProvenanceAndCoroOwner verifies positive compiler
// provenance across all 6 modes (-O0/-O2 x default / -pclntab=none /
// -pclntab=none -ldflags="-s -w") plus Darwin -O2 -lto=thin:
//  1. Unmarked //go:linkname "main.UserFake$resumeUnwind", "main.Fake$expr",
//     and "main.Fake.helperIndirectRecover$expr" remain opaque (indirect
//     recover() returns nil, while genuine compiler-synthesized method-expr
//     `defer (ExprRecv).Rec(r)` recovers normally).
//  2. A suspending //go:linkname "main.F$sb" (whose dual-body resume is
//     "main.F$sb$resume") preserves exact owner metadata (OrigSym="main.F$sb",
//     IsSingleBody=false), returning recovered named results intact and
//     keeping "main.F$sb$resume" visible in stack traces.
//  3. Unmarked "main.UserFake$sb$resume" / "main.UserFakeSpin$sb$resume" are
//     preserved identically to normal functions in Callers, Stack(false), and
//     live cross-M STW Stack(true).
func TestE2E_EHLinknameProvenanceAndCoroOwner(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ehlinkprov\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	_ "unsafe"
)

//go:noinline
func helperIndirectRecover() any {
	return recover()
}

//go:linkname userFakeResumeUnwind main.UserFake$resumeUnwind
//go:noinline
func userFakeResumeUnwind(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeExpr main.Fake$expr
//go:noinline
func userFakeExpr(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeExprMatch main.Fake.helperIndirectRecover$expr
//go:noinline
func userFakeExprMatch(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeReflect reflect.callMethod$sb$resume
//go:noinline
func userFakeReflect(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeMval main.Fake$mval1
//go:noinline
func userFakeMval(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeMvalSB main.Fake$mval1$sb$resume
//go:noinline
func userFakeMvalSB(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeDefer main.Fake$defer1
//go:noinline
func userFakeDefer(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeDwrap main.Fake$dwrap1
//go:noinline
func userFakeDwrap(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeMakeFuncStub reflect.makeFuncStub$sb$resume
//go:noinline
func userFakeMakeFuncStub(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeMethodValCall reflect.methodValueCall$sb$resume
//go:noinline
func userFakeMethodValCall(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakePromoted rtti.promoted.fake
//go:noinline
func userFakePromoted(out *any) {
	*out = helperIndirectRecover()
}

//go:linkname userFakeDeferChain main.worker.$deferChain
//go:noinline
func userFakeDeferChain(callersOut *int, nameOut *string) int {
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	*callersOut = n
	if n > 0 {
		fr, _ := runtime.CallersFrames(pcs[:1]).Next()
		*nameOut = fr.Function
	}
	return n + 2
}

//go:linkname userFakeDeferUnwindResume main.F$deferUnwind$resume
//go:noinline
func userFakeDeferUnwindResume(callersOut *int, nameOut *string) int {
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	*callersOut = n
	if n > 0 {
		fr, _ := runtime.CallersFrames(pcs[:1]).Next()
		*nameOut = fr.Function
	}
	return n + 3
}

//go:linkname userFakeCoroBoundary runtime.rtCoroRunInitial$sb$resume
//go:noinline
func userFakeCoroBoundary(callersOut *int) int {
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	*callersOut = n
	return n + 4
}

//go:noinline
func userPlainDeferChainControl(callersOut *int, nameOut *string) int {
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	*callersOut = n
	if n > 0 {
		fr, _ := runtime.CallersFrames(pcs[:1]).Next()
		*nameOut = fr.Function
	}
	return n + 1
}

type exprRecv struct{ got *any }

//go:noinline
func (e exprRecv) Rec() {
	*e.got = recover()
}

func testOpaqueFakeWrappersAndRealExpr() {
	checkOpaque := func(label string, fn func(*any)) {
		var innerGot any = "sentinel"
		var outerGot any
		func() {
			defer func() { outerGot = recover() }()
			func() {
				defer fn(&innerGot)
				panic("must-propagate-" + label)
			}()
		}()
		if innerGot != nil {
			panic(fmt.Sprintf("%s leaked recover=%v, want nil", label, innerGot))
		}
		if outerGot != "must-propagate-"+label {
			panic(fmt.Sprintf("%s outer recover got %v, want must-propagate-%s", label, outerGot, label))
		}
	}
	checkOpaque("resumeUnwind", userFakeResumeUnwind)
	checkOpaque("fakeExpr", userFakeExpr)
	checkOpaque("fakeExprMatch", userFakeExprMatch)
	checkOpaque("fakeReflectBridge", userFakeReflect)
	checkOpaque("fakeMval", userFakeMval)
	checkOpaque("fakeMvalSB", userFakeMvalSB)
	checkOpaque("fakeDefer", userFakeDefer)
	checkOpaque("fakeDwrap", userFakeDwrap)
	checkOpaque("fakeMakeFuncStub", userFakeMakeFuncStub)
	checkOpaque("fakeMethodValCall", userFakeMethodValCall)
	checkOpaque("fakePromoted", userFakePromoted)

	// Positive control: genuine compiler-synthesized method-expression wrapper
	// and reflect.MakeFunc direct-defer MUST recover normally.
	var realGot any
	func() {
		defer (exprRecv).Rec(exprRecv{got: &realGot})
		panic("real-expr-ok")
	}()
	if realGot != "real-expr-ok" {
		panic(fmt.Sprintf("real method-expression defer recover got %v, want real-expr-ok", realGot))
	}
	var mfGot any
	mf := reflect.MakeFunc(reflect.TypeOf((func())(nil)), func([]reflect.Value) []reflect.Value {
		mfGot = recover()
		return nil
	}).Interface().(func())
	func() {
		defer mf()
		panic("real-makefunc-ok")
	}()
	if mfGot != "real-makefunc-ok" {
		panic(fmt.Sprintf("real reflect.MakeFunc defer recover got %v, want real-makefunc-ok", mfGot))
	}
}

func rangeOne(yield func(int) bool) {
	yield(1)
}

var (
	plainDeferCallersN int
	rangeDeferCallersN int
)

//go:noinline
func recordPlainDeferCallers() {
	var pcs [32]uintptr
	plainDeferCallersN = runtime.Callers(1, pcs[:])
}

//go:noinline
func recordRangeDeferCallers() {
	var pcs [32]uintptr
	rangeDeferCallersN = runtime.Callers(1, pcs[:])
}

//go:noinline
func plainDeferHost() {
	defer recordPlainDeferCallers()
}

//go:noinline
func rangeDeferHost() {
	for range rangeOne {
		defer recordRangeDeferCallers()
	}
}

func testDeferChainProvenance() {
	// Unmarked user function linknamed "main.worker.$deferChain" MUST stay
	// visible in runtime.Callers (exact frame count + name).
	var plainN, fakeN int
	var plainName, fakeName string
	_ = userPlainDeferChainControl(&plainN, &plainName)
	_ = userFakeDeferChain(&fakeN, &fakeName)
	if fakeN != plainN {
		panic(fmt.Sprintf("unmarked main.worker.$deferChain dropped from Callers: got=%d != plain=%d", fakeN, plainN))
	}
	if plainName == "main.userPlainDeferChainControl" && fakeName != "main.worker.$deferChain" {
		panic(fmt.Sprintf("unmarked main.worker.$deferChain name = %q, want main.worker.$deferChain", fakeName))
	}
	// Unmarked non-wrapper user function linknamed "main.F$deferUnwind$resume"
	// MUST stay visible in runtime.Callers (never skipped by suffix).
	var unwN int
	var unwName string
	_ = userFakeDeferUnwindResume(&unwN, &unwName)
	if unwN != plainN {
		panic(fmt.Sprintf("unmarked main.F$deferUnwind$resume dropped from Callers: got=%d != plain=%d", unwN, plainN))
	}
	if plainName == "main.userPlainDeferChainControl" && unwName != "main.F$deferUnwind$resume" && unwName != "main.F$deferUnwind" {
		panic(fmt.Sprintf("unmarked main.F$deferUnwind$resume name = %q, want main.F$deferUnwind[$resume]", unwName))
	}
	// Unmarked user function linknamed "runtime.rtCoroRunInitial$sb$resume"
	// MUST NOT truncate runtime.Callers via normalized display name.
	var coroFakeN int
	_ = userFakeCoroBoundary(&coroFakeN)
	if coroFakeN != plainN {
		panic(fmt.Sprintf("unmarked runtime.rtCoroRunInitial$sb$resume truncated Callers: got=%d != plain=%d", coroFakeN, plainN))
	}
	// Positive control: compiler-synthesized range-over-func .$deferChain MUST
	// remain hidden from runtime.Callers (same frame count as plain defer).
	plainDeferCallersN, rangeDeferCallersN = 0, 0
	plainDeferHost()
	rangeDeferHost()
	if rangeDeferCallersN == 0 || rangeDeferCallersN != plainDeferCallersN {
		panic(fmt.Sprintf("compiler .$deferChain leaked into Callers: rangeDeferN=%d != plainDeferN=%d", rangeDeferCallersN, plainDeferCallersN))
	}
}

// Non-panicking sibling main.F alongside panicking suspending main.F$sb:
// verifies CoroFrameMetaByResume resolves main.F$sb (not main.F) for both
// child-resume BlockInvoke preservation and PCLN GoName formatting.
//go:linkname plainNonPanickingF main.F
//go:noinline
func plainNonPanickingF(x int) int {
	return x + 1
}

//go:noinline
func suspendingChildPanic(delta int) int {
	time.Sleep(2 * time.Millisecond)
	if delta > 0 {
		panic("child-boom")
	}
	return delta
}

//go:linkname userSuspendingDollarSB main.F$sb
//go:noinline
func userSuspendingDollarSB(delta int, callersOut *int, frameNameOut *string) (out int, tag string) {
	out = 42
	tag = "kept-named"
	defer func() {
		_ = recover()
	}()
	time.Sleep(2 * time.Millisecond)
	out += delta
	var pcs [32]uintptr
	*callersOut = runtime.Callers(1, pcs[:])
	if *callersOut > 0 {
		fr, _ := runtime.CallersFrames(pcs[:1]).Next()
		*frameNameOut = fr.Function
	}
	_ = suspendingChildPanic(delta)
	return
}

//go:noinline
func userSuspendingPlainControl(delta int, callersOut *int, frameNameOut *string) (out int, tag string) {
	out = 42
	tag = "kept-named"
	defer func() {
		_ = recover()
	}()
	time.Sleep(2 * time.Millisecond)
	out += delta
	var pcs [32]uintptr
	*callersOut = runtime.Callers(1, pcs[:])
	if *callersOut > 0 {
		fr, _ := runtime.CallersFrames(pcs[:1]).Next()
		*frameNameOut = fr.Function
	}
	_ = suspendingChildPanic(delta)
	return
}

func testSuspendingDollarSBNamedRecover() {
	if plainNonPanickingF(6) != 7 {
		panic("main.F mismatch")
	}
	var plainN, gotN int
	var plainName, gotName string
	plainOut, plainTag := userSuspendingPlainControl(10, &plainN, &plainName)
	gotOut, gotTag := userSuspendingDollarSB(10, &gotN, &gotName)
	if plainOut != 52 || plainTag != "kept-named" {
		panic(fmt.Sprintf("plain control recovered named results = (%d, %q), want (52, \"kept-named\")", plainOut, plainTag))
	}
	if gotOut != 52 || gotTag != "kept-named" {
		panic(fmt.Sprintf("main.F$sb recovered named results = (%d, %q), want (52, \"kept-named\")", gotOut, gotTag))
	}
	if gotN != plainN {
		panic(fmt.Sprintf("main.F$sb$resume wrongly skipped in Callers: got=%d != plain=%d", gotN, plainN))
	}
	// When PCLN symbols are present (plainName formatted as "main.userSuspendingPlainControl"),
	// main.F$sb$resume must format as "main.F$sb" (never suffix-trimmed "main.F").
	if plainName == "main.userSuspendingPlainControl" && gotName != "main.F$sb" {
		panic(fmt.Sprintf("main.F$sb$resume formatted as %q, want \"main.F$sb\" (plain=%q)", gotName, plainName))
	}
	// Cross-M check: two identical worker goroutines must observe the exact same
	// logical Callers depth (including spliced ancestors + runtime.goexit) and
	// match plain vs main.F$sb regardless of which OS thread resumes them.
	runWorker := func(useDollarSB bool) int {
		ch := make(chan int, 1)
		go func() {
			var wN int
			var wName string
			if useDollarSB {
				_, _ = userSuspendingDollarSB(10, &wN, &wName)
			} else {
				_, _ = userSuspendingPlainControl(10, &wN, &wName)
			}
			ch <- wN
		}()
		return <-ch
	}
	wPlain := runWorker(false)
	wDollar := runWorker(true)
	if wPlain < 3 || wDollar != wPlain {
		panic(fmt.Sprintf("cross-M resumed Callers depth mismatch: dollar=%d plain=%d", wDollar, wPlain))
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

var (
	stwDeferReady *atomic.Int32
	stwDeferStop  *atomic.Bool
	stwDeferSink  *atomic.Uint64
)

//go:noinline
func stwDeferSpinPlain() {
	_ = spinUntilStop(stwDeferReady, stwDeferStop, stwDeferSink)
}

//go:noinline
func stwDeferSpinRange() {
	_ = spinUntilStop(stwDeferReady, stwDeferStop, stwDeferSink)
}

//go:noinline
func stwPlainDeferSpinHost() {
	defer stwDeferSpinPlain()
}

//go:noinline
func stwRangeDeferSpinHost() {
	for range rangeOne {
		defer stwDeferSpinRange()
	}
}

func captureOtherMDeferChainSpinDepth(useRange bool) int {
	prev := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prev)
	release := make(chan struct{})
	var ready atomic.Int32
	var stop atomic.Bool
	var sink atomic.Uint64
	stwDeferReady, stwDeferStop, stwDeferSink = &ready, &stop, &sink
	goidCh := make(chan uint64, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		goidCh <- currentGoroutineID()
		<-release
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if useRange {
			stwRangeDeferSpinHost()
		} else {
			stwPlainDeferSpinHost()
		}
	}()
	goid := <-goidCh
	buf := make([]byte, 65536)
	for tries := 0; tries < 2000; tries++ {
		n := runtime.Stack(buf, true)
		if blk, ok := extractGoidBlock(string(buf[:n]), goid); ok && strings.Contains(blk, "[chan receive") {
			break
		}
		runtime.Gosched()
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
		panic(fmt.Sprintf("live defer-chain worker %d missing from Stack(true)", goid))
	}
	if strings.Contains(blk, "$deferChain") {
		panic(fmt.Sprintf("Unix STW Stack(true) leaked .$deferChain:\n%s", blk))
	}
	return countFramesInBlock(blk)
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
		stwPlainDefer := captureOtherMDeferChainSpinDepth(false)
		stwRangeDefer := captureOtherMDeferChainSpinDepth(true)
		if stwRangeDefer != stwPlainDefer {
			panic(fmt.Sprintf("Unix STW Stack(true) defer-chain frame mismatch: range=%d != plain=%d", stwRangeDefer, stwPlainDefer))
		}
	}
}

func main() {
	testOpaqueFakeWrappersAndRealExpr()
	testDeferChainProvenance()
	testSuspendingDollarSBNamedRecover()
	testUserFakeSBResumePreserved()
	fmt.Println("LINKNAME_PROVENANCE_OK")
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
		cases = append(cases, modeCase{
			name:      "O2_thinlto",
			opt:       build.OptO2,
			pcln:      build.PCLNEmbedded,
			lto:       "thin",
			debugInfo: true,
			ldFlags:   darwinThinLTOLDFlags(be.ClangPath()),
		})
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outBin := filepath.Join(t.TempDir(), "eh_linkprov_"+tc.name)
			if spec.IsWindows() {
				outBin += ".exe"
			}
			res, err := drv.Build(context.Background(), build.Config{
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
			}, ".")
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}
			gotOut, gotErr := runNativeBinaryStreams(t, res.OutputPath)
			if strings.TrimSpace(gotOut) != "LINKNAME_PROVENANCE_OK" || gotErr != "" {
				t.Fatalf("%s: stdout=%q stderr=%q, want LINKNAME_PROVENANCE_OK", tc.name, gotOut, gotErr)
			}
		})
	}
}
