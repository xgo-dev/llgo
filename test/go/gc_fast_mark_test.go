//go:build !wasm && !baremetal && !nogc

package gotest

import (
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
	"weak"
)

type fastMarkNode struct {
	left  *fastMarkNode
	right *fastMarkNode
}

// fastMarkWide64 is a 64-word small scan object (512B on 64-bit, <= 64*gcPtrSize)
// handled by gcDrainSameSpanSmall; chaining >= 10 of these pushes > 600 pending
// sibling slots simultaneously, overflowing a 508-entry gcMarkChunk.
type fastMarkWide64 struct {
	next   *fastMarkWide64
	leaves [63]*fastMarkNode
}

type fastMarkInteriorLeaf struct {
	fakeA       uintptr
	interiorTag *uint64
	fakeB       [3]uint64
	next        *fastMarkNode
}

type fastMarkLargeTarget struct {
	padA [2048]uint64
	tag  uint64
	padB [2048]uint64
}

func makeFastMarkTree(depth int) *fastMarkNode {
	if depth <= 0 {
		return &fastMarkNode{}
	}
	return &fastMarkNode{
		left:  makeFastMarkTree(depth - 1),
		right: makeFastMarkTree(depth - 1),
	}
}

func checkFastMarkTree(n *fastMarkNode) int {
	if n == nil {
		return 0
	}
	if n.left == nil {
		return 1
	}
	return 1 + checkFastMarkTree(n.left) + checkFastMarkTree(n.right)
}

//go:noinline
func makeFastMarkInteriorOnlyLeaf(deadAddr uintptr, tag uint64) (*fastMarkInteriorLeaf, weak.Pointer[fastMarkLargeTarget]) {
	liveObj := &fastMarkLargeTarget{tag: tag}
	wp := weak.Make(liveObj)
	lf := &fastMarkInteriorLeaf{
		fakeA:       deadAddr,
		interiorTag: &liveObj.tag,
		fakeB:       [3]uint64{uint64(deadAddr) + 8, uint64(deadAddr) + 64, uint64(deadAddr) + 128},
		next:        makeFastMarkTree(5),
	}
	return lf, wp
}

// TestGCFastSTWMarkBinaryTreeAndCrossSpan verifies the STW fast mark drain
// path across deep 2-pointer trees, wide fanout graphs that overflow 508-entry
// mark chunks, large objects kept alive solely via interior pointers in small
// scanned objects, dead-probe reclamation, and automatic GOGC=100 collection.
func TestGCFastSTWMarkBinaryTreeAndCrossSpan(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)
	origGOGC := debug.SetGCPercent(100)
	defer debug.SetGCPercent(origGOGC)

	// Build a long-lived binary tree (depth 12 -> 8191 nodes) plus a deep unary spine.
	longLived := makeFastMarkTree(12)
	const wantTreeNodes = (1 << 13) - 1

	var spine *fastMarkNode
	for i := 0; i < 1200; i++ {
		spine = &fastMarkNode{left: spine}
	}

	// Build wide fanout graphs exceeding gcMarkChunkCap (508) pending entries at
	// once to force gcMarkPushChunkOverflow through both slice scanning and
	// gcDrainSameSpanSmall / gcShadeCrossSpanSTW.
	const wideSliceLen = 700
	wideSlice := make([]*fastMarkNode, wideSliceLen)
	for i := range wideSlice {
		wideSlice[i] = makeFastMarkTree(2)
	}
	const wideChainLen = 12 // 12 * 63 = 756 live child nodes > 508
	var wideHead *fastMarkWide64
	for i := 0; i < wideChainLen; i++ {
		w := &fastMarkWide64{next: wideHead}
		for j := range w.leaves {
			w.leaves[j] = makeFastMarkTree(1)
		}
		wideHead = w
	}

	// Build small mixed objects holding ONLY an interior pointer to a large
	// object (no base pointer kept anywhere) alongside fake scalar addresses of
	// dead probes.
	deadCleaned := make([]*atomic.Bool, 16)
	deadWeaks := make([]weak.Pointer[fastMarkLargeTarget], 16)
	deadAddrs := make([]uintptr, 16)
	leaves := make([]*fastMarkInteriorLeaf, 16)
	liveWeaks := make([]weak.Pointer[fastMarkLargeTarget], 16)

	for i := range leaves {
		deadObj := &fastMarkLargeTarget{tag: uint64(9000 + i)}
		flag := &atomic.Bool{}
		runtime.AddCleanup(deadObj, func(f *atomic.Bool) { f.Store(true) }, flag)
		deadCleaned[i] = flag
		deadWeaks[i] = weak.Make(deadObj)
		deadAddrs[i] = uintptr(unsafe.Pointer(deadObj))
		leaves[i], liveWeaks[i] = makeFastMarkInteriorOnlyLeaf(deadAddrs[i], uint64(1000+i))
	}

	// Allocate > 8 MiB of short-lived trees (exceeding the 4 MiB min heap floor)
	// and assert automatic GOGC=100 collection advances BEFORE any explicit GC.
	var msBefore, msAuto runtime.MemStats
	runtime.ReadMemStats(&msBefore)
	acc := 0
	for i := 0; i < 16; i++ {
		tmp := makeFastMarkTree(14)
		acc += checkFastMarkTree(tmp)
	}
	if acc != 16*((1<<15)-1) {
		t.Fatalf("short-lived tree checksum = %d, want %d", acc, 16*((1<<15)-1))
	}
	runtime.ReadMemStats(&msAuto)
	if msAuto.NumGC <= msBefore.NumGC {
		t.Fatalf("expected automatic GOGC=100 GC before explicit runtime.GC: before=%d auto=%d", msBefore.NumGC, msAuto.NumGC)
	}

	// Verify dead probes referenced only by non-pointer scalar fields are collected.
	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		runtime.Gosched()
		allCleared := true
		for i := range deadWeaks {
			if deadWeaks[i].Value() != nil || !deadCleaned[i].Load() {
				allCleared = false
				break
			}
		}
		if allCleared {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("dead probes pinned by non-pointer fields during fast STW mark")
		}
		time.Sleep(time.Millisecond)
	}

	// Verify all live structures, chunk-overflow graphs, and interior-pointer-only
	// large objects survived intact.
	if got := checkFastMarkTree(longLived); got != wantTreeNodes {
		t.Fatalf("longLived nodes = %d, want %d", got, wantTreeNodes)
	}
	spineLen := 0
	for cur := spine; cur != nil; cur = cur.left {
		spineLen++
	}
	if spineLen != 1200 {
		t.Fatalf("spine len = %d, want 1200", spineLen)
	}
	for i, n := range wideSlice {
		if got := checkFastMarkTree(n); got != (1<<3)-1 {
			t.Fatalf("wideSlice[%d] nodes = %d, want %d", i, got, (1<<3)-1)
		}
	}
	chainCount := 0
	for cur := wideHead; cur != nil; cur = cur.next {
		for j, n := range cur.leaves {
			if got := checkFastMarkTree(n); got != (1<<2)-1 {
				t.Fatalf("wideHead[%d].leaves[%d] nodes = %d, want %d", chainCount, j, got, (1<<2)-1)
			}
		}
		chainCount++
	}
	if chainCount != wideChainLen {
		t.Fatalf("wideHead chain len = %d, want %d", chainCount, wideChainLen)
	}
	for i, lf := range leaves {
		if lf.fakeA != deadAddrs[i] || lf.fakeB[0] != uint64(deadAddrs[i])+8 {
			t.Fatalf("leaf[%d] scalar fields corrupted", i)
		}
		if liveWeaks[i].Value() == nil {
			t.Fatalf("leaf[%d] large target reclaimed despite live interior pointer", i)
		}
		if lf.interiorTag == nil || *lf.interiorTag != uint64(1000+i) {
			t.Fatalf("leaf[%d] interior pointer target corrupted", i)
		}
		if got := checkFastMarkTree(lf.next); got != (1<<6)-1 {
			t.Fatalf("leaf[%d] subtree nodes = %d, want %d", i, got, (1<<6)-1)
		}
	}
	runtime.KeepAlive(longLived)
	runtime.KeepAlive(spine)
	runtime.KeepAlive(wideSlice)
	runtime.KeepAlive(wideHead)
	runtime.KeepAlive(leaves)
}
