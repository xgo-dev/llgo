//go:build llgo

package coro_test

import (
	"iter"
	"runtime"
	"strings"
	"testing"
)

//go:noinline
func captureRawCallersAndSkip() (callersN, callerSkipN int, names []string) {
	var pcs [32]uintptr
	callersN = runtime.Callers(1, pcs[:])
	frames := runtime.CallersFrames(pcs[:callersN])
	for {
		fr, more := frames.Next()
		names = append(names, fr.Function)
		if !more {
			break
		}
	}
	for skip := 0; skip < 32; skip++ {
		if _, _, _, ok := runtime.Caller(skip); !ok {
			break
		}
		callerSkipN++
	}
	return callersN, callerSkipN, names
}

//go:noinline
func makeSingleYieldParityProducer(v1 int, preC, preS, postC, postS *int) iter.Seq[int] {
	return func(yield func(int) bool) {
		*preC, *preS, _ = captureRawCallersAndSkip()
		if !yield(v1) {
			return
		}
		*postC, *postS, _ = captureRawCallersAndSkip()
	}
}

//go:noinline
func makeDeferStopProducer(v1, v2 int, preC, preS, postC, postS, stopC, stopS *int) iter.Seq[int] {
	return func(yield func(int) bool) {
		defer func() {
			*stopC, *stopS, _ = captureRawCallersAndSkip()
		}()
		*preC, *preS, _ = captureRawCallersAndSkip()
		if !yield(v1) {
			return
		}
		*postC, *postS, _ = captureRawCallersAndSkip()
		if !yield(v2) {
			return
		}
	}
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

// TestCoroIterPullCallersLLGoParityAndNoTruncation verifies two LLGo-specific
// guarantees across default, -pclntab=none, and stripped -pclntab=none builds:
//  1. Pre-yield (initial) and post-yield (resumed) iter.Pull producers return
//     the exact same PC count for both Callers and Caller(skip) (zero leaked
//     rtCallResume / rtCallCoroFn bridge PCs), and stop-defer adds exactly +1
//     above post-yield.
//  2. Ordinary non-iter.Pull goroutines walk past runtime.rtCallRawFn1 without
//     premature truncation from compact-unwind entry aliasing.
func TestCoroIterPullCallersLLGoParityAndNoTruncation(t *testing.T) {
	t.Run("PreYieldPostYieldAndStopDeferParity", func(t *testing.T) {
		directC, _, _ := captureRawCallersAndSkip()

		// 1. Single-yield producer (dual-body $resume): pre and post MUST match
		// exact PC count 1:1 across default, -pclntab=none, and stripped builds.
		var sPreC, sPreS, sPostC, sPostS int
		sNext, sStop := iter.Pull(makeSingleYieldParityProducer(1, &sPreC, &sPreS, &sPostC, &sPostS))
		if v, ok := consumerMarkerStep(sNext); !ok || v != 1 {
			t.Fatalf("single-yield next 1 = (%d,%v), want (1,true)", v, ok)
		}
		if _, ok := consumerMarkerStep(sNext); ok {
			t.Fatalf("single-yield next 2 unexpectedly ok")
		}
		consumerMarkerStop(sStop)

		// Nested single-yield iter.Pull: inner pre and post MUST match single-yield.
		var nsPreC, nsPreS, nsPostC, nsPostS int
		nInner := makeSingleYieldParityProducer(10, &nsPreC, &nsPreS, &nsPostC, &nsPostS)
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

		// 2. Two-yield producer with stop-triggered defer: stop adds +1 over post
		// (zero leaked rtCallResume bridge PCs) and matches nested producer.
		var preC, preS, postC, postS, stopC, stopS int
		next, stop := iter.Pull(makeDeferStopProducer(1, 2, &preC, &preS, &postC, &postS, &stopC, &stopS))
		if v, ok := consumerMarkerStep(next); !ok || v != 1 {
			t.Fatalf("first next = (%d,%v), want (1,true)", v, ok)
		}
		if v, ok := consumerMarkerStep(next); !ok || v != 2 {
			t.Fatalf("second next = (%d,%v), want (2,true)", v, ok)
		}
		consumerMarkerStop(stop)

		var nPreC, nPreS, nPostC, nPostS, nStopC, nStopS int
		innerSeq := makeDeferStopProducer(10, 20, &nPreC, &nPreS, &nPostC, &nPostS, &nStopC, &nStopS)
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

		if sPreC == 0 || sPreC != sPostC || sPreS != sPostS {
			t.Fatalf("single-yield pre/post PC count mismatch (leaked rtCallResume bridge PC?): pre=(%d,%d) post=(%d,%d)",
				sPreC, sPreS, sPostC, sPostS)
		}
		if nsPreC != nsPostC || nsPreS != nsPostS || nsPreC != sPreC || nsPreS != sPreS {
			t.Fatalf("nested single-yield pre/post PC count mismatch: nestedPre=(%d,%d) nestedPost=(%d,%d) singlePre=(%d,%d)",
				nsPreC, nsPreS, nsPostC, nsPostS, sPreC, sPreS)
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

	t.Run("OrdinaryGoroutineReachesPastRtCallRawFn1", func(t *testing.T) {
		directN, directSkipN, directNames := captureRawCallersAndSkip()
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
			n, skipN, names := captureRawCallersAndSkip()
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
