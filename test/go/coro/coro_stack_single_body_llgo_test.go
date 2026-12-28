//go:build llgo

package coro_test

import (
	"iter"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

//go:noinline
func recurseSingleBodyPanic(yield func(int) bool, depth int) int {
	a := depth + 1
	b := a * 2
	c := b + 3
	d := c * 4
	e := d + 5
	f := e * 6
	g := f + 7
	h := g * 8
	acc := a + b + c + d + e + f + g + h
	if acc < 0 {
		acc = -acc
	}
	if depth == 0 {
		if !yield(1) {
			return acc
		}
		panic("splice-single-body-boom")
	}
	if !yield(depth + 100) {
		return acc
	}
	acc += recurseSingleBodyPanic(yield, depth-1)
	runtime.KeepAlive(acc)
	return acc
}

//go:noinline
func spinUntilStopped(ready chan struct{}, stop *atomic.Bool) int {
	close(ready)
	acc := 1
	for !stop.Load() {
		acc++
		if acc > 1000000 {
			acc = 1
		}
	}
	runtime.KeepAlive(acc)
	return acc
}

//go:noinline
func spinDepth1(ready chan struct{}, stop *atomic.Bool) int {
	r := spinUntilStopped(ready, stop)
	runtime.KeepAlive(r)
	return r
}

//go:noinline
func spinDepth2(ready chan struct{}, stop *atomic.Bool) int {
	r := spinDepth1(ready, stop)
	runtime.KeepAlive(r)
	return r
}

//go:noinline
func spinDepth3(ready chan struct{}, stop *atomic.Bool) int {
	// 4 live-only physical frames (spinDepth3 -> spinDepth2 -> spinDepth1 ->
	// spinUntilStopped) that never exist in parked coroPCs, distinguishing a
	// genuine physical STW walk from a logical-only fallback even when stripped.
	r := spinDepth2(ready, stop)
	runtime.KeepAlive(r)
	return r
}

//go:noinline
func liveOtherMSingleBody(ready chan struct{}, stop *atomic.Bool, release chan struct{}) int {
	// Loop-free and defer-free with >=2 suspension sites and >=40 non-plumbing
	// instructions so Stage 5 unconditionally selects single-body ($sb$resume).
	a := 1
	b := 2
	c := 3
	d := 4
	e := 5
	f := 6
	g := 7
	h := 8
	acc := a + b + c + d + e + f + g + h
	acc = acc*3 + a*5 + b*7 + c*11 + d*13 + e*17 + f*19 + g*23 + h*29
	if acc < 0 {
		acc = -acc
	}
	<-release
	acc += spinDepth3(ready, stop)
	runtime.Gosched()
	acc += a*2 + b*3 + c*4 + d*5 + e*6 + f*7 + g*8 + h*9
	acc = acc*5 + a*31 + b*37 + c*41 + d*43 + e*47 + f*53 + g*59 + h*61
	runtime.KeepAlive(acc)
	return acc
}

//go:noinline
func liveOtherMDualBody(ready chan struct{}, stop *atomic.Bool, release chan struct{}) int {
	// Compact (<24 insts) so Stage 5 selects dual-body ($resume, no trampoline).
	<-release
	return spinDepth3(ready, stop)
}

//go:noinline
func parkedSingleBodyCoroutine(depth int, ready chan<- struct{}, hold chan<- struct{}) int {
	a := depth + 1
	b := a * 2
	c := b + 3
	d := c * 4
	e := d + 5
	f := e * 6
	g := f + 7
	h := g * 8
	acc := a + b + c + d + e + f + g + h
	acc = acc*3 + a*5 + b*7 + c*11 + d*13 + e*17 + f*19 + g*23 + h*29
	if acc < 0 {
		acc = -acc
	}
	if depth > 0 {
		acc += parkedSingleBodyCoroutine(depth-1, ready, hold)
		runtime.KeepAlive(acc)
		return acc
	}
	ready <- struct{}{}
	hold <- struct{}{}
	runtime.Gosched()
	acc += a*2 + b*3 + c*4 + d*5 + e*6 + f*7 + g*8 + h*9
	acc = acc*5 + a*31 + b*37 + c*41 + d*43 + e*47 + f*53 + g*59 + h*61
	runtime.KeepAlive(acc)
	return acc
}

func currentGoroutineID() string {
	var buf [128]byte
	n := runtime.Stack(buf[:], false)
	return parseGoroutineID(string(buf[:n]))
}

func parseGoroutineID(block string) string {
	const prefix = "goroutine "
	if !strings.HasPrefix(block, prefix) {
		return ""
	}
	rest := block[len(prefix):]
	sp := strings.IndexByte(rest, ' ')
	if sp <= 0 {
		return ""
	}
	return rest[:sp]
}

func countStackFrames(block string) int {
	lines := strings.Split(block, "\n")
	count := 0
	for i := 1; i < len(lines); i++ {
		ln := lines[i]
		if strings.HasPrefix(ln, "created by ") {
			break
		}
		if strings.HasSuffix(ln, "()") {
			count++
		}
	}
	return count
}

func supportsPhysicalSTWWalk() bool {
	if runtime.GOOS == "windows" {
		return runtime.GOARCH == "amd64"
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		return runtime.GOARCH == "arm64" || runtime.GOARCH == "amd64" || runtime.GOARCH == "386"
	}
	return false
}

// runSuspendedSingleBodyStackRetained verifies that parked single-body
// coroutine frames remain visible in runtime.Stack(buf, true) across all 6
// modes (including stripped -s -w). Worker reports its own goroutine ID so
// identification does not rely on created-by PCs.
func runSuspendedSingleBodyStackRetained(t *testing.T) {
	_, _, probeNames := captureRawCallersAndSkip(8)
	hasSymbols := len(probeNames) > 0 && probeNames[0] != ""

	idCh := make(chan string, 1)
	ready := make(chan struct{}, 1)
	hold := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		idCh <- currentGoroutineID()
		parkedSingleBodyCoroutine(4, ready, hold)
	}()
	workerID := <-idCh
	if workerID == "" {
		<-ready
		<-hold
		<-done
		t.Fatal("failed to read parked worker goroutine ID")
	}
	<-ready

	wantHeader := "goroutine " + workerID + " [chan send]:"
	buf := make([]byte, 64<<10)
	var foundBlock string
	for attempt := 0; attempt < 25; attempt++ {
		n := runtime.Stack(buf, true)
		if n <= 0 {
			<-hold
			<-done
			t.Fatalf("runtime.Stack(buf, true) returned n=%d, want > 0", n)
		}
		for _, block := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.HasPrefix(block, wantHeader) {
				foundBlock = block
				break
			}
		}
		if foundBlock != "" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	<-hold
	<-done

	if foundBlock == "" {
		t.Fatalf("runtime.Stack(buf, true) missed parked worker %q", wantHeader)
	}
	frames := countStackFrames(foundBlock)
	if frames < 6 {
		t.Fatalf("suspended single-body goroutine dropped frames: got %d frames (want >= 6):\n%s", frames, foundBlock)
	}
	if hasSymbols {
		cnt := strings.Count(foundBlock, "parkedSingleBodyCoroutine(") + strings.Count(foundBlock, "parkedSingleBodyCoroutine$sb$resume(")
		if cnt != 5 {
			t.Fatalf("suspended single-body goroutine had %d parkedSingleBodyCoroutine frames, want 5:\n%s", cnt, foundBlock)
		}
	}
}

// runDeferBeforeRecoverSplicedSingleBodyNoDuplicate verifies runtime.Callers
// inside a defer BEFORE recover() during an active panic on depth-20
// single-body recursion filters $sb$resume frames from BOTH halves across all
// 6 modes (including stripped -pclntab=none -ldflags="-s -w").
func runDeferBeforeRecoverSplicedSingleBodyNoDuplicate(t *testing.T) {
	const depth = 20
	var splicedN int
	var splicedNames []string
	var recovered any
	next, stop := iter.Pull(func(yield func(int) bool) {
		defer func() {
			pcs := make([]uintptr, 128)
			splicedN = runtime.Callers(1, pcs)
			frames := runtime.CallersFrames(pcs[:splicedN])
			for {
				fr, more := frames.Next()
				splicedNames = append(splicedNames, fr.Function)
				if !more {
					break
				}
			}
			recovered = recover()
		}()
		recurseSingleBodyPanic(yield, depth)
	})
	for i := 0; i < depth+1; i++ {
		if _, ok := consumerMarkerStep(next); !ok {
			t.Fatalf("step %d unexpectedly stopped", i)
		}
	}
	if _, ok := consumerMarkerStep(next); ok {
		t.Fatal("expected producer completion after recovered panic")
	}
	consumerMarkerStop(stop)
	if recovered != "splice-single-body-boom" {
		t.Fatalf("recovered = %v, want splice-single-body-boom", recovered)
	}
	wantSpliced := depth + 5
	t.Logf("spliced defer-before-recover Callers(1) = %d (want %d)", splicedN, wantSpliced)
	if splicedN != wantSpliced {
		t.Fatalf("spliced defer-before-recover Callers(1) = %d, want exact %d (leaked $sb$resume or ehRaisePanicVal?), names=%v",
			splicedN, wantSpliced, splicedNames)
	}
	for _, fn := range splicedNames {
		if strings.HasSuffix(fn, "$sb$resume") {
			t.Fatalf("spliced stack leaked $sb$resume frame %q: %v", fn, splicedNames)
		}
	}
}

// runLiveOtherMSingleBodyStackNoDuplicate verifies runtime.Stack(buf, true)
// while another M is running inside a resumed single-body function:
//  1. Identifies the worker by its own reported goroutine ID (no created-by reliance).
//  2. Observes the worker parked in [chan receive] BEFORE closing release
//     (guaranteeing resumption via $sb$resume / $resume and recording parkedFrames).
//  3. Requires frames >= parkedFrames + 4 in the [running] sample (proving the
//     4-deep live-only spinDepth3..spinUntilStopped physical chain was walked).
//  4. Asserts exact 1 occurrence of liveOtherMSingleBody( when symbolized AND
//     singleFrames == dualFrames across ALL 6 modes including stripped -s -w.
func runLiveOtherMSingleBodyStackNoDuplicate(t *testing.T) {
	if !supportsPhysicalSTWWalk() {
		t.Skipf("physical STW stack walk unsupported on %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	prev := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prev)
	_, _, probeNames := captureRawCallersAndSkip(8)
	hasSymbols := len(probeNames) > 0 && probeNames[0] != ""

	sampleRunningOtherM := func(label, sym string, run func(chan struct{}, *atomic.Bool, chan struct{}) int) (int, string) {
		idCh := make(chan string, 1)
		ready := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		var stopFlag atomic.Bool
		go func() {
			defer close(done)
			idCh <- currentGoroutineID()
			run(ready, &stopFlag, release)
		}()
		workerID := <-idCh
		if workerID == "" {
			close(release)
			stopFlag.Store(true)
			<-done
			t.Fatalf("%s: failed to read worker goroutine ID", label)
		}

		// 1. Poll runtime.Stack until worker is genuinely parked in [chan receive]
		//    and record its parked logical-only frame count.
		buf := make([]byte, 64<<10)
		wantParked := "goroutine " + workerID + " [chan receive]:"
		parkedFrames := 0
		for attempt := 0; attempt < 50; attempt++ {
			n := runtime.Stack(buf, true)
			if n <= 0 {
				close(release)
				stopFlag.Store(true)
				<-done
				t.Fatalf("%s: parked-check runtime.Stack returned n=%d, want > 0", label, n)
			}
			for _, block := range strings.Split(string(buf[:n]), "\n\n") {
				if strings.HasPrefix(block, wantParked) {
					parkedFrames = countStackFrames(block)
					break
				}
			}
			if parkedFrames > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if parkedFrames == 0 {
			close(release)
			stopFlag.Store(true)
			<-done
			t.Fatalf("%s: worker %s never observed parked in [chan receive]", label, workerID)
		}

		// 2. Wake the parked worker so it resumes through $sb$resume / $resume
		//    and enters the 4-deep live-only spinDepth3..spinUntilStopped chain.
		close(release)
		<-ready

		wantRunning := "goroutine " + workerID + " [running]:"
		var matched, lastStack string
		var matchedFrames int
		for attempt := 0; attempt < 50; attempt++ {
			n := runtime.Stack(buf, true)
			if n <= 0 {
				stopFlag.Store(true)
				<-done
				t.Fatalf("%s: runtime.Stack(buf, true) returned n=%d, want > 0", label, n)
			}
			lastStack = string(buf[:n])
			for _, block := range strings.Split(lastStack, "\n\n") {
				if !strings.HasPrefix(block, wantRunning) {
					continue
				}
				frames := countStackFrames(block)
				// Require >= parkedFrames + 4 live physical frames so a
				// logical-only fallback (when rtWalkSTWMStack returns 0) fails.
				if frames < parkedFrames+4 {
					continue
				}
				if hasSymbols && (!strings.Contains(block, sym) || !strings.Contains(block, "spinUntilStopped")) {
					continue
				}
				matched = block
				matchedFrames = frames
				break
			}
			if matched != "" {
				break
			}
			time.Sleep(time.Millisecond)
		}
		stopFlag.Store(true)
		<-done
		if matched == "" {
			t.Fatalf("%s: failed to observe live physical stack for %q (parkedFrames=%d, need >=%d)\nlast stack:\n%s",
				label, wantRunning, parkedFrames, parkedFrames+4, lastStack)
		}
		return matchedFrames, matched
	}

	dualFrames, dualBlock := sampleRunningOtherM("dual-body", "liveOtherMDualBody", liveOtherMDualBody)
	singleFrames, singleBlock := sampleRunningOtherM("single-body", "liveOtherMSingleBody", liveOtherMSingleBody)
	if hasSymbols {
		cnt := strings.Count(singleBlock, "liveOtherMSingleBody(") + strings.Count(singleBlock, "liveOtherMSingleBody$sb$resume(")
		if cnt != 1 {
			t.Fatalf("other-M live single-body stack had %d occurrences (want exact 1):\n%s", cnt, singleBlock)
		}
	}
	if singleFrames != dualFrames {
		t.Fatalf("other-M live single-body frames=%d != dual-body baseline=%d (leaked $sb$resume?):\nsingle:\n%s\ndual:\n%s",
			singleFrames, dualFrames, singleBlock, dualBlock)
	}
}
