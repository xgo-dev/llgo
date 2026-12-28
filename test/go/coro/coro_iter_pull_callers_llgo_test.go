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
func captureRawCallersAndSkip(maxFrames int) (callersN, callerSkipN int, names []string) {
	pcs := make([]uintptr, maxFrames)
	callersN = runtime.Callers(1, pcs)
	frames := runtime.CallersFrames(pcs[:callersN])
	for {
		fr, more := frames.Next()
		names = append(names, fr.Function)
		if !more {
			break
		}
	}
	for skip := 0; skip < maxFrames; skip++ {
		if _, _, _, ok := runtime.Caller(skip); !ok {
			break
		}
		callerSkipN++
	}
	return callersN, callerSkipN, names
}

//go:noinline
func recurseAndCapture(depth, maxFrames int) (int, int, []string) {
	if depth <= 0 {
		c, s, n := captureRawCallersAndSkip(maxFrames)
		runtime.KeepAlive(depth)
		return c, s, n
	}
	c, s, n := recurseAndCapture(depth-1, maxFrames)
	// Prevent tail-call optimization so every recursive frame stays on stack.
	runtime.KeepAlive(depth)
	return c, s, n
}

//go:noinline
func checkCallerBoundaryLeaf(lastSkip int) (okLast, okPast bool) {
	_, _, _, okLast = runtime.Caller(lastSkip)
	_, _, _, okPast = runtime.Caller(lastSkip + 1)
	return okLast, okPast
}

//go:noinline
func recurseAndCheckBoundary(depth, lastSkip int) (bool, bool) {
	if depth <= 0 {
		okLast, okPast := checkCallerBoundaryLeaf(lastSkip)
		runtime.KeepAlive(depth)
		return okLast, okPast
	}
	okLast, okPast := recurseAndCheckBoundary(depth-1, lastSkip)
	runtime.KeepAlive(depth)
	return okLast, okPast
}

//go:noinline
func makeSingleYieldParityProducer(v1, depth, maxFrames int, preC, preS, postC, postS *int) iter.Seq[int] {
	return func(yield func(int) bool) {
		*preC, *preS, _ = recurseAndCapture(depth, maxFrames)
		if !yield(v1) {
			return
		}
		*postC, *postS, _ = recurseAndCapture(depth, maxFrames)
	}
}

//go:noinline
func makeDeferStopProducer(v1, v2 int, preC, preS, postC, postS, stopC, stopS *int, postNames *[]string) iter.Seq[int] {
	return func(yield func(int) bool) {
		defer func() {
			*stopC, *stopS, _ = captureRawCallersAndSkip(32)
		}()
		*preC, *preS, _ = captureRawCallersAndSkip(32)
		if !yield(v1) {
			return
		}
		*postC, *postS, *postNames = captureRawCallersAndSkip(32)
		if !yield(v2) {
			return
		}
	}
}

//go:noinline
func recurseSingleBodyYield(yield func(int) bool, depth int, callersN *int, callerOK *[]bool, callerPast *bool) {
	defer func() {}()
	if depth <= 0 {
		if !yield(1) {
			return
		}
		pcs := make([]uintptr, 128)
		n := runtime.Callers(1, pcs)
		*callersN = n
		oks := make([]bool, n)
		for skip := 0; skip < n; skip++ {
			_, _, _, oks[skip] = runtime.Caller(skip)
		}
		*callerOK = oks
		_, _, _, *callerPast = runtime.Caller(n)
		if !yield(2) {
			return
		}
		return
	}
	if !yield(depth + 100) {
		return
	}
	recurseSingleBodyYield(yield, depth-1, callersN, callerOK, callerPast)
	runtime.KeepAlive(depth)
}

//go:noinline
func recurseDualBodyResume(yield func(int) bool, depth, topDepth int, preTopN, post0N *int, post0Names *[]string) {
	if depth == topDepth {
		*preTopN, _, _ = captureRawCallersAndSkip(64)
	}
	if depth > 0 {
		if !yield(depth) {
			return
		}
		recurseDualBodyResume(yield, depth-1, topDepth, preTopN, post0N, post0Names)
		runtime.KeepAlive(depth)
		return
	}
	*post0N, _, *post0Names = captureRawCallersAndSkip(64)
	runtime.KeepAlive(depth)
}

//go:noinline
func recurseSingleBodyDeepCapture(yield func(int) bool, depth int, callersN *int, okLast, okPast *bool) int {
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
		pcs := make([]uintptr, 512)
		n := runtime.Callers(1, pcs)
		*callersN = n
		_, _, _, *okLast = runtime.Caller(n - 1)
		_, _, _, *okPast = runtime.Caller(n)
		if !yield(2) {
			return acc
		}
		return acc
	}
	if !yield(depth + 100) {
		return acc
	}
	acc += recurseSingleBodyDeepCapture(yield, depth-1, callersN, okLast, okPast)
	runtime.KeepAlive(acc)
	return acc
}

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
func liveOtherMSingleBody(ready chan struct{}, stop *atomic.Bool, release chan struct{}) int {
	a := 1
	b := 2
	c := 3
	d := 4
	e := 5
	f := 6
	g := 7
	h := 8
	acc := a + b + c + d + e + f + g + h
	if acc < 0 {
		acc = -acc
	}
	<-release
	close(ready)
	for !stop.Load() {
		acc += a
		if acc > 1000000 {
			acc = 1
		}
	}
	runtime.Gosched()
	acc += a*2 + b*3 + c*4 + d*5 + e*6 + f*7 + g*8 + h*9
	runtime.KeepAlive(acc)
	return acc
}

//go:noinline
func parkedSingleBodyCoroutine(ready, release chan struct{}) int {
	a := 1
	b := 2
	c := 3
	d := 4
	e := 5
	f := 6
	g := 7
	h := 8
	acc := a + b + c + d + e + f + g + h
	if acc < 0 {
		acc = -acc
	}
	close(ready)
	<-release
	runtime.Gosched()
	acc += a*2 + b*3 + c*4 + d*5 + e*6 + f*7 + g*8 + h*9
	runtime.KeepAlive(acc)
	return acc
}

func hasFramePastRtCallRawFn1(names []string) bool {
	for _, fn := range names {
		if strings.Contains(fn, "runtime.rtStepGRunInitial") ||
			strings.Contains(fn, "runtime.rtStepGResume") ||
			strings.Contains(fn, "runtime.rtRunCoroChain") ||
			strings.Contains(fn, "runtime.rtWorkerLoop") ||
			strings.Contains(fn, "runtime.rtRunMain") ||
			strings.Contains(fn, "runtime.main") ||
			strings.Contains(fn, "runtime.goexit") {
			return true
		}
	}
	return false
}

// TestCoroIterPullCallersLLGoParityAndNoTruncation verifies LLGo-specific
// Callers/Caller guarantees across default, -pclntab=none, and stripped builds:
//  1. Pre-yield (initial) and post-yield (resumed) iter.Pull producers match
//     PC counts cleanly (including across the rtSmallUnwindFrames lookahead
//     boundary and single-body 2-yield-with-defer producers with zero duplicate
//     wrapper frames).
//  2. Ordinary non-iter.Pull goroutines walk past runtime.rtCallRawFn1 without
//     premature truncation from compact-unwind entry aliasing.
func TestCoroIterPullCallersLLGoParityAndNoTruncation(t *testing.T) {
	t.Run("PreYieldPostYieldAndStopDeferParity", func(t *testing.T) {
		directC, _, _ := captureRawCallersAndSkip(32)

		// 1. Single-yield producer (dual-body $resume): pre and post MUST match
		// exact PC count 1:1 across default, -pclntab=none, and stripped builds.
		var sPreC, sPreS, sPostC, sPostS int
		sNext, sStop := iter.Pull(makeSingleYieldParityProducer(1, 0, 32, &sPreC, &sPreS, &sPostC, &sPostS))
		if v, ok := consumerMarkerStep(sNext); !ok || v != 1 {
			t.Fatalf("single-yield next 1 = (%d,%v), want (1,true)", v, ok)
		}
		if _, ok := consumerMarkerStep(sNext); ok {
			t.Fatalf("single-yield next 2 unexpectedly ok")
		}
		consumerMarkerStop(sStop)

		var nsPreC, nsPreS, nsPostC, nsPostS int
		nInner := makeSingleYieldParityProducer(10, 0, 32, &nsPreC, &nsPreS, &nsPostC, &nsPostS)
		nOuter := func(yield func(int) bool) {
			innerNext, innerStop := iter.Pull(nInner)
			defer innerStop()
			outerPullProducerMarker(innerNext, yield)
		}
		nsNext, nsStop := iter.Pull(nOuter)
		if v, ok := consumerMarkerStep(nsNext); !ok || v != 10 {
			t.Fatalf("nested single-yield next 1 = (%d,%v), want (10,true)", v, ok)
		}
		if _, ok := consumerMarkerStep(nsNext); ok {
			t.Fatalf("nested single-yield next 2 unexpectedly ok")
		}
		consumerMarkerStop(nsStop)

		// 2. Two-yield producer with stop-triggered defer (single-body):
		// FlagSkip on single-body $resume eliminates duplicate producer frames
		// so pre == post and stop == post + 1 whenever PCLN or symbols exist.
		var preC, preS, postC, postS, stopC, stopS int
		var postNames []string
		next, stop := iter.Pull(makeDeferStopProducer(1, 2, &preC, &preS, &postC, &postS, &stopC, &stopS, &postNames))
		if v, ok := consumerMarkerStep(next); !ok || v != 1 {
			t.Fatalf("first next = (%d,%v), want (1,true)", v, ok)
		}
		if v, ok := consumerMarkerStep(next); !ok || v != 2 {
			t.Fatalf("second next = (%d,%v), want (2,true)", v, ok)
		}
		consumerMarkerStop(stop)

		var nPreC, nPreS, nPostC, nPostS, nStopC, nStopS int
		var nPostNames []string
		innerSeq := makeDeferStopProducer(10, 20, &nPreC, &nPreS, &nPostC, &nPostS, &nStopC, &nStopS, &nPostNames)
		outerSeq := func(yield func(int) bool) {
			innerNext, innerStop := iter.Pull(innerSeq)
			defer innerStop()
			outerPullProducerMarker(innerNext, yield)
		}
		nNext, nStop := iter.Pull(outerSeq)
		if v, ok := consumerMarkerStep(nNext); !ok || v != 10 {
			t.Fatalf("nested next 1 = (%d,%v), want (10,true)", v, ok)
		}
		if v, ok := consumerMarkerStep(nNext); !ok || v != 20 {
			t.Fatalf("nested next 2 = (%d,%v), want (20,true)", v, ok)
		}
		consumerMarkerStop(nStop)

		t.Logf("PC counts: 1yield pre=(%d,%d) post=(%d,%d) nested1yield pre=(%d,%d) post=(%d,%d) | 2yield pre=(%d,%d) post=(%d,%d) stop=(%d,%d) nested2yield=(%d,%d,%d) direct=%d",
			sPreC, sPreS, sPostC, sPostS, nsPreC, nsPreS, nsPostC, nsPostS,
			preC, preS, postC, postS, stopC, stopS, nPreC, nPostC, nStopC, directC)

		hasSymbols := len(postNames) > 0 && postNames[0] != ""

		if sPreC == 0 || sPreC != sPostC || sPreS != sPostS {
			t.Fatalf("single-yield pre/post PC count mismatch: pre=(%d,%d) post=(%d,%d)",
				sPreC, sPreS, sPostC, sPostS)
		}
		if nsPreC != nsPostC || nsPreS != nsPostS || nsPreC != sPreC || nsPreS != sPreS {
			t.Fatalf("nested single-yield pre/post PC count mismatch: nestedPre=(%d,%d) nestedPost=(%d,%d) singlePre=(%d,%d)",
				nsPreC, nsPreS, nsPostC, nsPostS, sPreC, sPreS)
		}
		if preC != postC || preS != postS {
			t.Fatalf("2-yield pre/post PC count mismatch (duplicate $sb$resume trampoline?): pre=(%d,%d) post=(%d,%d) postNames=%v",
				preC, preS, postC, postS, postNames)
		}
		if hasSymbols {
			for i := 1; i < len(postNames); i++ {
				if postNames[i] == postNames[i-1] && postNames[i] != "" {
					t.Fatalf("duplicate consecutive frame %q in resumed 2-yield producer stack: %v", postNames[i], postNames)
				}
			}
		}
		if stopC != postC+1 || stopS != postS+1 {
			t.Fatalf("stop-defer PC count mismatch: stop=(%d,%d), want (%d,%d)",
				stopC, stopS, postC+1, postS+1)
		}
		if nPreC != preC || nPostC != postC || nStopC != stopC || nPreS != preS || nPostS != postS || nStopS != stopS {
			t.Fatalf("nested 2-yield PC count mismatch: nested=(%d,%d,%d) single=(%d,%d,%d)",
				nPreC, nPostC, nStopC, preC, postC, stopC)
		}
		if sPreC >= directC || postC >= directC {
			t.Fatalf("producer Callers leaked consumer frames: sPreC=%d postC=%d >= directC=%d", sPreC, postC, directC)
		}
	})

	// Exercise deep recursion spanning rtSmallUnwindFrames (32) and exact
	// len(pc) / Caller(skip) boundary limits across both small and heap buffers.
	t.Run("DeepBoundaryParity", func(t *testing.T) {
		for _, tc := range []struct {
			depth, maxFrames int
		}{
			{depth: 26, maxFrames: 32},
			{depth: 28, maxFrames: 32},
			{depth: 30, maxFrames: 64},
			{depth: 34, maxFrames: 64},
		} {
			var preC, preS, postC, postS int
			next, stop := iter.Pull(makeSingleYieldParityProducer(7, tc.depth, tc.maxFrames, &preC, &preS, &postC, &postS))
			if v, ok := consumerMarkerStep(next); !ok || v != 7 {
				t.Fatalf("depth=%d next 1 = (%d,%v), want (7,true)", tc.depth, v, ok)
			}
			if _, ok := consumerMarkerStep(next); ok {
				t.Fatalf("depth=%d next 2 unexpectedly ok", tc.depth)
			}
			consumerMarkerStop(stop)
			if preC != postC || preS != postS || preC < tc.depth+3 {
				t.Fatalf("depth=%d max=%d lookahead boundary mismatch: pre=(%d,%d) post=(%d,%d)",
					tc.depth, tc.maxFrames, preC, preS, postC, postS)
			}
			// Exact boundary Caller(skip) test right at last producer frame & next.
			// Uses matching //go:noinline helpers so physical and logical frame
			// depths match postS-1 / postS identically across PCLN and -pclntab=none.
			var okLast, okPast bool
			bNext, bStop := iter.Pull(func(yield func(int) bool) {
				if !yield(1) {
					return
				}
				okLast, okPast = recurseAndCheckBoundary(tc.depth, postS-1)
			})
			_, _ = consumerMarkerStep(bNext)
			_, _ = consumerMarkerStep(bNext)
			consumerMarkerStop(bStop)
			if !okLast || okPast {
				t.Fatalf("depth=%d Caller boundary at skip=%d/%d: okLast=%v okPast=%v, want true/false",
					tc.depth, postS-1, postS, okLast, okPast)
			}
		}
	})

	// 20-deep recursive single-body coroutine producer (21 invocations -> 21
	// $sb$resume trampolines) must grow raw unwind capture when skipped frames
	// exhaust want = skip + len(pc) + 8 AND skip all 21 $sb$resume trampolines
	// across ALL modes (default PCLN, unstripped -pclntab=none, AND stripped
	// -pclntab=none -ldflags="-s -w") via mp.ehWrap FP identity: exact 23 frames.
	t.Run("DeepSingleBodySkippedWrappersCallerParity", func(t *testing.T) {
		const depth = 20

		var callersN int
		var callerOK []bool
		var callerPast bool
		next, stop := iter.Pull(func(yield func(int) bool) {
			recurseSingleBodyYield(yield, depth, &callersN, &callerOK, &callerPast)
		})
		for i := 0; i < depth+2; i++ {
			if _, ok := consumerMarkerStep(next); !ok {
				t.Fatalf("step %d unexpectedly stopped", i)
			}
		}
		consumerMarkerStop(stop)
		wantExact := depth + 3
		if callersN != wantExact {
			t.Fatalf("deep single-body Callers(1) = %d, want exact %d ($sb$resume trampolines must be skipped in all modes)",
				callersN, wantExact)
		}
		for skip, ok := range callerOK {
			if !ok {
				t.Fatalf("Caller(%d) returned ok=false with callersN=%d (skipped $sb$resume wrappers exhausted initial capture?)",
					skip, callersN)
			}
		}
		if callerPast {
			t.Fatalf("Caller(%d) returned ok=true past producer boundary (callersN=%d)", callersN, callersN)
		}
	})

	// Codex P2 #5: deep 200-level single-body recursion forces mp.ehWrap overflow
	// growth (>4 inline slots) and verifies O(N + M) linear cursor filtering
	// returns exact depth+3 frames across all 6 modes (including stripped -s -w).
	t.Run("DeepSingleBodyLinearCursor200", func(t *testing.T) {
		const depth = 200
		var callersN int
		var okLast, okPast bool
		next, stop := iter.Pull(func(yield func(int) bool) {
			recurseSingleBodyDeepCapture(yield, depth, &callersN, &okLast, &okPast)
		})
		for i := 0; i < depth+2; i++ {
			if _, ok := consumerMarkerStep(next); !ok {
				t.Fatalf("depth=%d step %d unexpectedly stopped", depth, i)
			}
		}
		consumerMarkerStop(stop)
		wantExact := depth + 3
		if callersN != wantExact || !okLast || okPast {
			t.Fatalf("depth=%d single-body Callers=%d (want %d) okLast=%v okPast=%v",
				depth, callersN, wantExact, okLast, okPast)
		}
	})

	// Codex P2 #1: parked single-body coroutine frames MUST remain visible in
	// runtime.Stack(buf, true) (only active physical $sb$resume trampolines are
	// skipped, never suspended coroPCs where hdr.resume is the sole PC).
	t.Run("SuspendedSingleBodyStackRetained", func(t *testing.T) {
		_, _, probeNames := captureRawCallersAndSkip(8)
		hasSymbols := len(probeNames) > 0 && probeNames[0] != ""

		ready := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			parkedSingleBodyCoroutine(ready, release)
		}()
		<-ready
		time.Sleep(2 * time.Millisecond)

		buf := make([]byte, 64<<10)
		n := runtime.Stack(buf, true)
		stackText := string(buf[:n])
		close(release)
		<-done

		if hasSymbols && !strings.Contains(stackText, "parkedSingleBodyCoroutine") {
			t.Fatalf("runtime.Stack(buf, true) dropped suspended single-body frame:\n%s", stackText)
		}
	})

	// Codex P2 #1: runtime.Callers inside a defer BEFORE recover() during an
	// active panic on depth-20 single-body recursion must filter $sb$resume
	// frames from BOTH the active defer half and the captured panic-origin half
	// across ALL 6 modes (including stripped -pclntab=none -ldflags="-s -w").
	t.Run("DeferBeforeRecoverSplicedSingleBodyNoDuplicate", func(t *testing.T) {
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
		// Filtered spliced stack must match default PCLN exact count (25:
		// defer + gopanic + 21 recurseSingleBodyPanic + producer + iter.Pull)
		// across ALL 6 modes including stripped -pclntab=none -ldflags="-s -w"
		// (neither $sb$resume trampolines nor runtime.ehRaisePanicVal may leak).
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
	})

	// Codex P2 #3: runtime.Stack(buf, true) while another M is actively running
	// inside a resumed single-body function must filter that other M's live
	// $sb$resume trampoline so liveOtherMSingleBody is never duplicated.
	t.Run("LiveOtherMSingleBodyStackNoDuplicate", func(t *testing.T) {
		prev := runtime.GOMAXPROCS(2)
		defer runtime.GOMAXPROCS(prev)
		_, _, probeNames := captureRawCallersAndSkip(8)
		hasSymbols := len(probeNames) > 0 && probeNames[0] != ""

		ready := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		var stopFlag atomic.Bool
		go func() {
			defer close(done)
			liveOtherMSingleBody(ready, &stopFlag, release)
		}()
		time.Sleep(time.Millisecond)
		close(release)
		<-ready

		buf := make([]byte, 64<<10)
		var sawLive bool
		for attempt := 0; attempt < 10; attempt++ {
			n := runtime.Stack(buf, true)
			stackText := string(buf[:n])
			for _, block := range strings.Split(stackText, "\n\n") {
				if !strings.Contains(block, "liveOtherMSingleBody") {
					continue
				}
				sawLive = true
				cnt := strings.Count(block, "liveOtherMSingleBody(") + strings.Count(block, "liveOtherMSingleBody$sb$resume(")
				if cnt > 1 {
					stopFlag.Store(true)
					<-done
					t.Fatalf("other-M live single-body stack duplicated frame (%d occurrences):\n%s", cnt, block)
				}
			}
			if sawLive {
				break
			}
			time.Sleep(time.Millisecond)
		}
		stopFlag.Store(true)
		<-done
		if hasSymbols && !sawLive {
			t.Log("note: worker goroutine was not observed inside liveOtherMSingleBody during STW samples")
		}
	})

	// Codex P2 #2 & P2 #4: recursive dual-body F$resume -> F must preserve ALL
	// d+1 recursive frames across depths 1, 2, 5, 17 in default PCLN, unstripped
	// -pclntab=none, and stripped -pclntab=none.
	t.Run("RecursiveDualBodyResumePreservesBothFrames", func(t *testing.T) {
		for _, depth := range []int{1, 2, 5, 17} {
			var preTopN, post0N int
			var post0Names []string
			next, stop := iter.Pull(func(yield func(int) bool) {
				recurseDualBodyResume(yield, depth, depth, &preTopN, &post0N, &post0Names)
			})
			for i := depth; i >= 1; i-- {
				if v, ok := consumerMarkerStep(next); !ok || v != i {
					t.Fatalf("depth=%d step=%d next = (%d,%v), want (%d,true)", depth, i, v, ok, i)
				}
			}
			if _, ok := consumerMarkerStep(next); ok {
				t.Fatalf("depth=%d final next unexpectedly ok", depth)
			}
			consumerMarkerStop(stop)
			if preTopN == 0 || post0N != preTopN+depth {
				t.Fatalf("depth=%d recursive dual-body F$resume -> F dropped frames: preTopN=%d post0N=%d (want %d) names=%v",
					depth, preTopN, post0N, preTopN+depth, post0Names)
			}
		}
	})

	// Codex P2 #3: shallow Callers(16384, onePC) and Callers(2, buf32) must probe
	// the stack-allocated [32]uintptr buffer first and do 0 heap allocations.
	t.Run("ShallowCallersZeroHeapBufferAlloc", func(t *testing.T) {
		var onePC [1]uintptr
		var buf32 [32]uintptr
		// Warm up any one-time PCLN / resolved-PC caches.
		_ = runtime.Callers(16384, onePC[:])
		_ = runtime.Callers(2, buf32[:])

		allocsLargeSkip := testing.AllocsPerRun(20, func() {
			if n := runtime.Callers(16384, onePC[:]); n != 0 {
				t.Fatalf("Callers(16384, onePC) = %d, want 0", n)
			}
		})
		allocsBuf32 := testing.AllocsPerRun(20, func() {
			if n := runtime.Callers(2, buf32[:]); n == 0 || n >= 32 {
				t.Fatalf("Callers(2, buf32) = %d, want shallow stack count in (0,32)", n)
			}
		})
		t.Logf("shallow Callers allocs/run: skip16384=%.1f buf32=%.1f", allocsLargeSkip, allocsBuf32)
		if allocsLargeSkip != 0 {
			t.Fatalf("Callers(16384, onePC) allocated %.1f times/run, want 0", allocsLargeSkip)
		}
		if allocsBuf32 != 0 {
			t.Fatalf("Callers(2, buf32) allocated %.1f times/run, want 0", allocsBuf32)
		}
	})

	t.Run("OrdinaryGoroutineReachesPastRtCallRawFn1", func(t *testing.T) {
		directN, directSkipN, directNames := captureRawCallersAndSkip(32)
		if directN < 6 || directSkipN < 6 {
			t.Fatalf("direct goroutine Callers truncated (at rtCallRawFn1?): n=%d skipN=%d names=%v",
				directN, directSkipN, directNames)
		}
		if len(directNames) > 0 && directNames[0] != "" && !hasFramePastRtCallRawFn1(directNames) {
			t.Fatalf("direct goroutine Callers missing frame past rtCallRawFn1: names=%v", directNames)
		}

		type res struct {
			n, skipN int
			names    []string
		}
		ch := make(chan res, 1)
		var leaf, mid func()
		leaf = func() {
			n, skipN, names := captureRawCallersAndSkip(32)
			ch <- res{n: n, skipN: skipN, names: names}
		}
		mid = func() { leaf() }
		go func() { mid() }()
		got := <-ch
		t.Logf("ordinary goroutine PC counts: direct=(%d,%d) spawned=(%d,%d)",
			directN, directSkipN, got.n, got.skipN)
		if got.n < 6 || got.skipN < 6 {
			t.Fatalf("spawned goroutine Callers truncated (at rtCallRawFn1?): n=%d skipN=%d names=%v",
				got.n, got.skipN, got.names)
		}
		if len(got.names) > 0 && got.names[0] != "" && !hasFramePastRtCallRawFn1(got.names) {
			t.Fatalf("spawned goroutine Callers missing frame past rtCallRawFn1: names=%v", got.names)
		}
	})
}

// TestCoroDeferSuspendRecoverSingleProc verifies that a recovering defer that
// parks on a channel under GOMAXPROCS=1 still recovers the exact panic value
// after a 20ms delay before unblocking.
func TestCoroDeferSuspendRecoverSingleProc(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	entered := make(chan struct{})
	ch := make(chan struct{})
	got := make(chan any, 1)
	go func() {
		defer func() {
			close(entered)
			<-ch
			got <- recover()
		}()
		panic(42)
	}()
	<-entered
	time.Sleep(20 * time.Millisecond)
	close(ch)
	if v := <-got; v != 42 {
		t.Fatalf("recover() = %v, want 42", v)
	}
}
