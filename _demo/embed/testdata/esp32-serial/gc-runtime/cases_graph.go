package main

// 15. testDeepReferenceChain
// Covers: deep linked list that may overflow the mark stack (markStackSize=8
// pointers), triggering markStackOverflow and finishMark rescan.
// ---------------------------------------------------------------------------

func buildDeepChain(chainLen int) {
	deepChainRoot = &node{id: 2000}
	cur := deepChainRoot
	for i := 1; i < chainLen; i++ {
		cur.next = &node{id: 2000 + i}
		cur = cur.next
	}
}

func verifyDeepChain(chainLen int) bool {
	cur := deepChainRoot
	for i := 0; i < chainLen; i++ {
		if cur == nil {
			return fail("deep chain truncated at link")
		}
		if cur.id != 2000+i {
			return fail("deep chain node has wrong id")
		}
		cur = cur.next
	}
	if cur != nil {
		return fail("deep chain has unexpected extra node")
	}
	return true
}

func testDeepReferenceChain() bool {
	deepChainRoot = nil
	_, base := collectAndPrint("deep-base")

	const chainLen = 30 // well beyond markStackSize (8)
	buildDeepChain(chainLen)
	_, after := collectAndPrint("deep-after")

	if !verifyDeepChain(chainLen) {
		return false
	}
	if after.Mallocs <= base.Mallocs {
		return fail("deep chain did not allocate objects")
	}

	deepChainRoot = nil
	_, afterDrop := collectAndPrint("deep-drop")
	expectedFrees := after.Frees + uint64(chainLen)
	if afterDrop.Frees < expectedFrees {
		return fail("clearing deep chain did not free all nodes")
	}
	if afterDrop.Alloc >= after.Alloc {
		return fail("heap usage did not shrink after clearing deep chain")
	}
	return true
}

// ---------------------------------------------------------------------------
// 16. testUnreachableOrphanCollection
// Covers: objects allocated but never rooted are collected as garbage.
// ---------------------------------------------------------------------------

func buildOrphanSlice() {
	orphanSlice = make([]*node, 5)
	for i := range orphanSlice {
		orphanSlice[i] = &node{id: 3000 + i}
	}
}

func testUnreachableOrphanCollection_build() (bool, gcStats) {
	orphanSlice = nil
	_, base := collectAndPrint("orphan-base")

	buildOrphanSlice()
	_, afterBuild := collectAndPrint("orphan-built")

	if afterBuild.Mallocs <= base.Mallocs {
		fail("orphan allocation did not increase malloc count")
		return false, afterBuild
	}
	return true, afterBuild
}

func testUnreachableOrphanCollection_drop(afterBuild gcStats) bool {
	orphanSlice = nil
	_, afterDrop := collectAndPrint("orphan-drop")
	if afterDrop.Frees < afterBuild.Frees+6 {
		return fail("orphaned objects were not collected")
	}
	if afterDrop.Alloc >= afterBuild.Alloc {
		return fail("heap usage did not shrink after orphan collection")
	}
	return true
}

// ---------------------------------------------------------------------------
// 17. testGCIdempotency
// Covers: running GC twice on a stable heap must not free additional objects.
// ---------------------------------------------------------------------------

func testGCIdempotency() bool {
	globalRoot = &node{id: 4000}
	globalRoot.next = &node{id: 4001}
	_, first := collectAndPrint("idempotent-first")

	_, second := collectAndPrint("idempotent-second")

	if second.Frees != first.Frees {
		return fail("second GC on stable heap freed extra objects")
	}
	if second.Mallocs != first.Mallocs {
		return fail("second GC on stable heap changed malloc count")
	}
	if second.Alloc != first.Alloc {
		return fail("Alloc changed between idempotent GC cycles")
	}

	globalRoot = nil
	collectAndPrint("idempotent-cleanup")
	return true
}

// ---------------------------------------------------------------------------
// 18. testAllocAfterGCReclaim
// Covers: after GC frees objects, the allocator can reuse freed space.
// ---------------------------------------------------------------------------

func testAllocAfterGCReclaim() bool {
	globalSlice = make([]*node, 10)
	for i := range globalSlice {
		globalSlice[i] = &node{id: 5000 + i}
	}
	_, before := collectAndPrint("reclaim-before")

	globalSlice = nil
	collectAndPrint("reclaim-freed")

	// Re-allocate the same amount. If GC reclaimed the old objects,
	// the allocator can reuse that space.
	globalSlice = make([]*node, 10)
	for i := range globalSlice {
		globalSlice[i] = &node{id: 6000 + i}
	}
	_, afterReuse := collectAndPrint("reclaim-reuse")

	for i := range globalSlice {
		if globalSlice[i] == nil || globalSlice[i].id != 6000+i {
			return fail("reclaim: reused allocation corrupted")
		}
	}
	if afterReuse.Mallocs <= before.Mallocs {
		return fail("reclaim: new allocations did not advance malloc count")
	}

	globalSlice = nil
	collectAndPrint("reclaim-cleanup")
	return true
}

// ---------------------------------------------------------------------------
// 19. testNestedStructPointers
// Covers: recursive marking through nested struct pointer fields (child and
// leaf), verifying the full tree survives GC and is freed when unrooted.
// ---------------------------------------------------------------------------

func testNestedStructPointers() bool {
	globalNested = nil
	_, base := collectAndPrint("nested-base")

	globalNested = &nested{id: 100}
	globalNested.leaf = &node{id: 101}
	globalNested.child = &nested{id: 102}
	globalNested.child.leaf = &node{id: 103}
	globalNested.child.child = &nested{id: 104}
	globalNested.child.child.leaf = &node{id: 105}
	_, after := collectAndPrint("nested-after")

	if globalNested == nil || globalNested.id != 100 {
		return fail("nested root lost")
	}
	if globalNested.leaf == nil || globalNested.leaf.id != 101 {
		return fail("nested root leaf lost")
	}
	if globalNested.child == nil || globalNested.child.id != 102 {
		return fail("nested child lost")
	}
	if globalNested.child.leaf == nil || globalNested.child.leaf.id != 103 {
		return fail("nested child leaf lost")
	}
	if globalNested.child.child == nil || globalNested.child.child.id != 104 {
		return fail("nested grandchild lost")
	}
	if globalNested.child.child.leaf == nil || globalNested.child.child.leaf.id != 105 {
		return fail("nested grandchild leaf lost")
	}
	if after.Mallocs <= base.Mallocs {
		return fail("nested struct allocation did not increase malloc count")
	}

	globalNested = nil
	// This collector scans stack words conservatively. On Xtensa, a dead
	// register-window spill can keep the deepest nested pointer alive for one
	// cycle. The first collection also overwrites that spill, so verify complete
	// reclamation after a settling cycle instead of requiring precise-GC behavior.
	collectAndPrint("nested-drop-first")
	_, afterDrop := collectAndPrint("nested-drop")
	// 3 nested + 3 node = 6 objects (at minimum)
	if afterDrop.Frees < after.Frees+6 {
		return fail("clearing nested struct did not free all objects")
	}
	if afterDrop.Alloc >= after.Alloc {
		return fail("heap usage did not shrink after clearing nested struct")
	}
	return true
}

// ---------------------------------------------------------------------------
// 20. testTotalAllocMonotonicity
// Covers: TotalAlloc is cumulative and must never decrease after GC.
// ---------------------------------------------------------------------------

func testTotalAllocMonotonicity() bool {
	_, s1 := collectAndPrint("mono-s1")

	globalRoot = &node{id: 7000}
	globalRoot.next = &node{id: 7001}
	_, s2 := collectAndPrint("mono-s2")

	if s2.TotalAlloc <= s1.TotalAlloc {
		return fail("TotalAlloc did not increase after allocation")
	}

	globalRoot = nil
	_, s3 := collectAndPrint("mono-s3")

	if s3.TotalAlloc < s2.TotalAlloc {
		return fail("TotalAlloc decreased after GC (should be monotonic)")
	}

	globalRoot = &node{id: 7002}
	_, s4 := collectAndPrint("mono-s4")

	if s4.TotalAlloc <= s3.TotalAlloc {
		return fail("TotalAlloc did not increase after further allocation")
	}

	globalRoot = nil
	collectAndPrint("mono-cleanup")
	return true
}

// ---------------------------------------------------------------------------
// 21. testStatsConsistencyAfterMultipleGCCycles
// Covers: ReadGCStats invariants hold after several allocation/collection
// cycles with varying live set sizes.
// ---------------------------------------------------------------------------

func testStatsConsistencyAfterMultipleGCCycles() bool {
	globalSlice = nil
	collectAndPrint("multi-gc-init")

	for round := 0; round < 3; round++ {
		n := 8 + round*4
		globalSlice = make([]*node, n)
		for i := 0; i < n; i++ {
			globalSlice[i] = &node{id: 8000 + round*100 + i}
		}
		_, stats := collectAndPrint("multi-gc-round")

		if stats.Alloc != stats.HeapAlloc {
			return fail("Alloc != HeapAlloc after multi-GC round")
		}
		if stats.HeapSys != stats.HeapInuse+stats.HeapIdle {
			return fail("HeapSys inconsistent after multi-GC round")
		}
		if stats.Mallocs < stats.Frees {
			return fail("Mallocs < Frees after multi-GC round")
		}
		if stats.StackInuse > stats.StackSys {
			return fail("StackInuse > StackSys after multi-GC round")
		}
	}

	globalSlice = nil
	collectAndPrint("multi-gc-cleanup")
	return true
}

// ---------------------------------------------------------------------------
// 22. testDeferInLoopLiveness
// Covers: defer inside a loop -- each iteration's deferred closure captures
// a different heap object. All must survive GC executed mid-loop.
// ---------------------------------------------------------------------------

func runDeferInLoopScenario() bool {
	results := make([]int, 4)
	func() {
		for i := 0; i < 4; i++ {
			n := &node{id: 9000 + i}
			defer func(p *node, pos int) {
				results[pos] = p.id
			}(n, i)

			if i == 2 {
				gcCollect()
				gcCollect()
			}
		}
		gcCollect()
	}()
	// results[i] = 9000+i for each i
	for i := 0; i < 4; i++ {
		if results[i] != 9000+i {
			return false
		}
	}
	return true
}

func testDeferInLoopLiveness() bool {
	if !runDeferInLoopScenario() {
		return fail("defer in loop lost heap object after GC")
	}
	return true
}

// ---------------------------------------------------------------------------
// 23. testPartialGraphUnlinking
// Covers: removing a reference edge from a rooted graph makes a subgraph
// unreachable; GC must collect only the unreachable part.
// ---------------------------------------------------------------------------

func buildPartialGraph() {
	// Build: root -> a -> b -> c
	partialRoot = &node{id: 10000}
	a := &node{id: 10001}
	b := &node{id: 10002}
	cNode := &node{id: 10003}
	partialRoot.next = a
	a.next = b
	b.next = cNode
}

func unlinkPartialGraph() {
	// Unlink b from a: b and c become unreachable via global root.
	partialRoot.next.next = nil
}

func testPartialGraphUnlinking() bool {
	partialRoot = nil
	_, base := collectAndPrint("partial-base")

	buildPartialGraph()
	_, afterBuild := collectAndPrint("partial-build")

	if afterBuild.Mallocs <= base.Mallocs {
		return fail("partial graph did not allocate")
	}

	unlinkPartialGraph()
	// Allocator register spills can retain b or c as conservative stack roots
	// after unlinking. Clear stale stack values before checking reclamation.
	scrubStack()
	_, afterUnlink := collectAndPrint("partial-unlink")

	if partialRoot == nil || partialRoot.id != 10000 {
		return fail("partial graph root lost after unlink")
	}
	if partialRoot.next == nil || partialRoot.next.id != 10001 {
		return fail("partial graph node a lost after unlink")
	}
	// b and c were freed.
	if afterUnlink.Frees < afterBuild.Frees+2 {
		return fail("partial graph unlink did not free unreachable subgraph")
	}

	partialRoot = nil
	collectAndPrint("partial-cleanup")
	return true
}

// ---------------------------------------------------------------------------
// 24. testMultipleCyclesDisjoint
// Covers: two disjoint cycles rooted separately; clearing one root frees
// only that cycle while the other remains live.
// ---------------------------------------------------------------------------

func testMultipleCyclesDisjoint() bool {
	cycleA = nil
	cycleB = nil
	collectAndPrint("disjoint-base")

	// Cycle A: 3 nodes
	cycleA = &node{id: 11000}
	cycleA.next = &node{id: 11001}
	cycleA.next.next = &node{id: 11002}
	cycleA.next.next.next = cycleA

	// Cycle B: 2 nodes
	cycleB = &node{id: 12000}
	cycleB.next = &node{id: 12001}
	cycleB.next.next = cycleB

	_, afterBuild := collectAndPrint("disjoint-build")

	// Drop cycle A only.
	cycleA = nil
	_, afterDropA := collectAndPrint("disjoint-dropA")
	if afterDropA.Frees < afterBuild.Frees+3 {
		return fail("dropping cycle A did not free 3 nodes")
	}

	// Cycle B still alive.
	if cycleB == nil || cycleB.id != 12000 || cycleB.next == nil || cycleB.next.id != 12001 {
		return fail("cycle B was corrupted after dropping cycle A")
	}
	if cycleB.next.next != cycleB {
		return fail("cycle B lost its cycle link")
	}

	// Drop cycle B.
	cycleB = nil
	_, afterDropB := collectAndPrint("disjoint-dropB")
	if afterDropB.Frees < afterDropA.Frees+2 {
		return fail("dropping cycle B did not free 2 nodes")
	}
	return true
}

// ---------------------------------------------------------------------------
// 25. testMixedObjectSizes
// Covers: coexistence of small (tinyObj), medium (node), and large (largeObj)
// allocations; GC must correctly track and sweep all sizes.
// ---------------------------------------------------------------------------

func buildMixedSizes() {
	mixedSmall = make([]*tinyObj, 5)
	for i := range mixedSmall {
		mixedSmall[i] = &tinyObj{v: 13000 + i}
	}
	mixedMedium = make([]*node, 5)
	for i := range mixedMedium {
		mixedMedium[i] = &node{id: 14000 + i}
	}
	mixedLargeSlice = make([]*largeObj, 3)
	for i := range mixedLargeSlice {
		mixedLargeSlice[i] = &largeObj{id: 15000 + i}
	}
}

func checkMixedSizes() bool {
	for i, s := range mixedSmall {
		if s == nil || s.v != 13000+i {
			return false
		}
	}
	for i, m := range mixedMedium {
		if m == nil || m.id != 14000+i {
			return false
		}
	}
	for i, l := range mixedLargeSlice {
		if l == nil || l.id != 15000+i {
			return false
		}
	}
	return true
}

func testMixedObjectSizes() bool {
	mixedSmall = nil
	mixedMedium = nil
	mixedLargeSlice = nil
	_, base := collectAndPrint("mixed-base")

	buildMixedSizes()
	_, afterBuild := collectAndPrint("mixed-build")

	if !checkMixedSizes() {
		return fail("mixed objects corrupted")
	}
	if afterBuild.Mallocs <= base.Mallocs {
		return fail("mixed sizes did not allocate")
	}

	mixedSmall = nil
	mixedMedium = nil
	mixedLargeSlice = nil
	_, afterDrop := collectAndPrint("mixed-drop")
	if afterDrop.Frees <= afterBuild.Frees {
		return fail("mixed sizes were not collected")
	}
	if afterDrop.Alloc >= afterBuild.Alloc {
		return fail("heap did not shrink after clearing mixed sizes")
	}
	return true
}

// ---------------------------------------------------------------------------
// main -- run all tests in order
// ---------------------------------------------------------------------------

func runTest(name string, fn func() bool) bool {
	if !fn() {
		return false
	}
	if debugGC {
		println("PASS:", name)
	}
	return true
}
