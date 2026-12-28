//go:build llgo

package coro_test

import (
	"iter"
	"runtime"
	"strconv"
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
func spinUntilStopped(ready chan struct{}, stop *atomic.Bool, livePC *atomic.Uintptr) int {
	pc, _, _, _ := runtime.Caller(0)
	livePC.Store(pc)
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
func liveOtherMSingleBody(ready chan struct{}, stop *atomic.Bool, release chan struct{}, livePC *atomic.Uintptr) int {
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
	acc += spinUntilStopped(ready, stop, livePC)
	runtime.Gosched()
	acc += a*2 + b*3 + c*4 + d*5 + e*6 + f*7 + g*8 + h*9
	acc = acc*5 + a*31 + b*37 + c*41 + d*43 + e*47 + f*53 + g*59 + h*61
	runtime.KeepAlive(acc)
	return acc
}

//go:noinline
func liveOtherMDualBody(ready chan struct{}, stop *atomic.Bool, release chan struct{}, livePC *atomic.Uintptr) int {
	// Compact (<24 insts) so Stage 5 selects dual-body ($resume, no trampoline).
	<-release
	return spinUntilStopped(ready, stop, livePC)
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

func countStackFramesAndPCs(block string) (int, []uintptr) {
	lines := strings.Split(block, "\n")
	count := 0
	var pcs []uintptr
	for i := 1; i < len(lines); i++ {
		ln := lines[i]
		if strings.HasPrefix(ln, "created by ") {
			break
		}
		if strings.HasSuffix(ln, "()") {
			count++
		} else if idx := strings.LastIndex(ln, "+0x"); idx >= 0 {
			if v, err := strconv.ParseUint(strings.TrimSpace(ln[idx+3:]), 16, 64); err == nil {
				pcs = append(pcs, uintptr(v))
			}
		}
	}
	return count, pcs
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

// runSuspendedSingleBodyStackRetained verifies that parked single-body
// coroutine frames remain visible in runtime.Stack(buf, true) across all 6
// modes (including stripped -s -w). Unbuffered chan send yields a unique
// [chan send]: block created by this test goroutine whose frame count (>= 6
// for 5 nested frames + launcher) is hard-asserted.
func runSuspendedSingleBodyStackRetained(t *testing.T) {
	_, _, probeNames := captureRawCallersAndSkip(8)
	hasSymbols := len(probeNames) > 0 && probeNames[0] != ""

	ready := make(chan struct{}, 1)
	hold := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		parkedSingleBodyCoroutine(4, ready, hold)
	}()
	<-ready

	buf := make([]byte, 64<<10)
	var foundBlock string
	for attempt := 0; attempt < 25; attempt++ {
		n := runtime.Stack(buf, true)
		if n <= 0 {
			<-hold
			<-done
			t.Fatalf("runtime.Stack(buf, true) returned n=%d, want > 0", n)
		}
		blocks := strings.Split(string(buf[:n]), "\n\n")
		selfID := parseGoroutineID(blocks[0])
		createdTag := " in goroutine " + selfID
		for bi := 1; bi < len(blocks); bi++ {
			block := blocks[bi]
			if strings.Contains(block, " [chan send]:") && (selfID == "" || strings.Contains(block, createdTag)) {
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
		t.Fatal("runtime.Stack(buf, true) missed parked single-body [chan send] goroutine")
	}
	frames, _ := countStackFramesAndPCs(foundBlock)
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
// while another M is running inside a resumed single-body function hard-asserts
// worker observation AND matches frame count against an identical dual-body
// resumed worker (catching leaked $sb$resume trampolines even when stripped).
func runLiveOtherMSingleBodyStackNoDuplicate(t *testing.T) {
	prev := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prev)
	_, _, probeNames := captureRawCallersAndSkip(8)
	hasSymbols := len(probeNames) > 0 && probeNames[0] != ""

	sampleRunningOtherM := func(label, sym string, run func(chan struct{}, *atomic.Bool, chan struct{}, *atomic.Uintptr) int) (int, string) {
		ready := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		var stopFlag atomic.Bool
		var livePC atomic.Uintptr
		go func() {
			defer close(done)
			run(ready, &stopFlag, release, &livePC)
		}()
		time.Sleep(time.Millisecond)
		close(release)
		<-ready
		targetPC := livePC.Load()

		buf := make([]byte, 64<<10)
		var matched, lastStack string
		var matchedFrames int
		for attempt := 0; attempt < 40; attempt++ {
			n := runtime.Stack(buf, true)
			if n <= 0 {
				stopFlag.Store(true)
				<-done
				t.Fatalf("%s: runtime.Stack(buf, true) returned n=%d, want > 0", label, n)
			}
			lastStack = string(buf[:n])
			blocks := strings.Split(lastStack, "\n\n")
			selfID := parseGoroutineID(blocks[0])
			createdTag := " in goroutine " + selfID
			for bi := 1; bi < len(blocks); bi++ {
				block := blocks[bi]
				if !strings.Contains(block, " [running]:") {
					continue
				}
				if selfID != "" && !strings.Contains(block, createdTag) {
					continue
				}
				if hasSymbols && !strings.Contains(block, sym) {
					continue
				}
				frames, _ := countStackFramesAndPCs(block)
				if frames < 2 {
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
			t.Fatalf("%s: failed to observe live other-M [running] goroutine (targetPC=%#x)\nlast stack:\n%s", label, targetPC, lastStack)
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
