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

type fastMarkMixedLeaf struct {
	fakeA uintptr
	real  *fastMarkLargeTarget
	fakeB [3]uint64
	next  *fastMarkNode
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

// TestGCFastSTWMarkBinaryTreeAndCrossSpan verifies the STW fast mark drain
// path across deep 2-pointer trees (same-span DFS + chunk overflow), cross-span
// mixed pointer/scalar objects, interior pointers into large spans, and exact
// dead-object reclamation under default GOGC=100.
func TestGCFastSTWMarkBinaryTreeAndCrossSpan(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)
	origGOGC := debug.SetGCPercent(100)
	defer debug.SetGCPercent(origGOGC)

	// Build a long-lived binary tree (depth 12 -> 8191 nodes, multiple 16B spans
	// and mark-stack chunk overflows) plus a deep unary spine (> 1024 depth).
	longLived := makeFastMarkTree(12)
	const wantTreeNodes = (1 << 13) - 1

	var spine *fastMarkNode
	for i := 0; i < 1200; i++ {
		spine = &fastMarkNode{left: spine}
	}

	// Build mixed small objects holding both real cross-span/large/interior
	// pointers and fake scalar addresses of dead probes.
	deadCleaned := make([]*atomic.Bool, 16)
	deadWeaks := make([]weak.Pointer[fastMarkLargeTarget], 16)
	deadAddrs := make([]uintptr, 16)
	leaves := make([]*fastMarkMixedLeaf, 16)
	interiorTags := make([]*uint64, 16)

	for i := range leaves {
		deadObj := &fastMarkLargeTarget{tag: uint64(9000 + i)}
		flag := &atomic.Bool{}
		runtime.AddCleanup(deadObj, func(f *atomic.Bool) { f.Store(true) }, flag)
		deadCleaned[i] = flag
		deadWeaks[i] = weak.Make(deadObj)
		deadAddrs[i] = uintptr(unsafe.Pointer(deadObj))

		liveObj := &fastMarkLargeTarget{tag: uint64(1000 + i)}
		interiorTags[i] = &liveObj.tag
		leaves[i] = &fastMarkMixedLeaf{
			fakeA: deadAddrs[i],
			real:  liveObj,
			fakeB: [3]uint64{uint64(deadAddrs[i]) + 8, uint64(deadAddrs[i]) + 64, uint64(deadAddrs[i]) + 128},
			next:  makeFastMarkTree(5),
		}
	}

	// Allocate short-lived trees to trigger automatic GOGC=100 STW collections.
	var msBefore, msAfter runtime.MemStats
	runtime.ReadMemStats(&msBefore)
	acc := 0
	for i := 0; i < 64; i++ {
		tmp := makeFastMarkTree(10)
		acc += checkFastMarkTree(tmp)
	}
	if acc != 64*((1<<11)-1) {
		t.Fatalf("short-lived tree checksum = %d, want %d", acc, 64*((1<<11)-1))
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
	runtime.ReadMemStats(&msAfter)
	if msAfter.NumGC <= msBefore.NumGC {
		t.Fatalf("expected GC cycles to advance: before=%d after=%d", msBefore.NumGC, msAfter.NumGC)
	}

	// Verify all live structures survived intact.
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
	for i, lf := range leaves {
		if lf.fakeA != deadAddrs[i] || lf.fakeB[0] != uint64(deadAddrs[i])+8 {
			t.Fatalf("leaf[%d] scalar fields corrupted", i)
		}
		if lf.real == nil || lf.real.tag != uint64(1000+i) || *interiorTags[i] != uint64(1000+i) {
			t.Fatalf("leaf[%d] live/interior pointer corrupted", i)
		}
		if got := checkFastMarkTree(lf.next); got != (1<<6)-1 {
			t.Fatalf("leaf[%d] subtree nodes = %d, want %d", i, got, (1<<6)-1)
		}
	}
	runtime.KeepAlive(longLived)
	runtime.KeepAlive(spine)
	runtime.KeepAlive(leaves)
	runtime.KeepAlive(interiorTags)
}
