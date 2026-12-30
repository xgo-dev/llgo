package main

import "runtime"

// scrubStack overwrites the caller's stack frame spill area with zeros.
// On RISC-V, callee register values are spilled into the caller's stack frame.
// After a build function returns, these stale heap pointers remain on the stack
// and the conservative GC treats them as live roots. This function allocates a
// large local array that overlaps the spill area, clearing those stale values.
//
//go:noinline
func scrubStack() {
	var buf [256]uintptr
	for i := range buf {
		buf[i] = 0
	}
	// Prevent the compiler from optimizing away the array.
	if buf[0] != 0 {
		println("unreachable")
	}
}

const debugGC = true

type gcStats struct {
	Alloc      uint64
	TotalAlloc uint64
	Sys        uint64
	Mallocs    uint64
	Frees      uint64
	HeapAlloc  uint64
	HeapSys    uint64
	HeapIdle   uint64
	HeapInuse  uint64
	StackInuse uint64
	StackSys   uint64
	GCSys      uint64
}

func gcCollect() uintptr {
	runtime.GC()
	return 0
}

func readGCStats() gcStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return gcStats{
		Alloc:      m.Alloc,
		TotalAlloc: m.TotalAlloc,
		Sys:        m.Sys,
		Mallocs:    m.Mallocs,
		Frees:      m.Frees,
		HeapAlloc:  m.HeapAlloc,
		HeapSys:    m.HeapSys,
		HeapIdle:   m.HeapIdle,
		HeapInuse:  m.HeapInuse,
		StackInuse: m.StackInuse,
		StackSys:   m.StackSys,
		GCSys:      m.GCSys,
	}
}

func fail(msg string) bool {
	println("FAIL:", msg)
	return false
}

func printStats(label string, freeBytes uintptr, s gcStats) {
	if !debugGC {
		return
	}
	println(
		"GC",
		label,
		"free", freeBytes,
		"alloc", s.Alloc,
		"total", s.TotalAlloc,
		"mallocs", s.Mallocs,
		"frees", s.Frees,
		"heapAlloc", s.HeapAlloc,
		"heapSys", s.HeapSys,
		"heapIdle", s.HeapIdle,
		"heapInuse", s.HeapInuse,
		"stackInuse", s.StackInuse,
		"stackSys", s.StackSys,
		"gcSys", s.GCSys,
	)
}

func collectAndPrint(label string) (uintptr, gcStats) {
	freeBytes := gcCollect()
	stats := readGCStats()
	printStats(label, freeBytes, stats)
	return freeBytes, stats
}

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

type node struct {
	next *node
	alt  *node
	data [4]uintptr
	id   int
}

type tinyObj struct {
	v int
}

type largeObj struct {
	data [32]uintptr
	id   int
}

type nested struct {
	child *nested
	leaf  *node
	id    int
}

// ---------------------------------------------------------------------------
// Global roots
// ---------------------------------------------------------------------------

var roots []*node
var cycleRoot *node
var pressureRoots []*node
var pressureExtra []*node
var globalRoot *node
var globalSlice []*node
var globalNested *nested
var globalIface any
var globalAppendSlice []*node
var deepChainRoot *node
var orphanSlice []*node
var globalLarge *largeObj
var partialRoot *node
var cycleA *node
var cycleB *node
var mixedSmall []*tinyObj
var mixedMedium []*node
var mixedLargeSlice []*largeObj

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func buildGlobalPointerRoot() {
	globalRoot = &node{id: 550}
	globalRoot.next = &node{id: 551}
}

func checkGlobalPointerRoot() bool {
	return globalRoot != nil &&
		globalRoot.id == 550 &&
		globalRoot.next != nil &&
		globalRoot.next.id == 551
}

func buildGlobalSliceRoot() {
	globalSlice = make([]*node, 2)
	globalSlice[0] = &node{id: 600}
	globalSlice[1] = &node{id: 601}
}

func checkGlobalSliceRoot() bool {
	return len(globalSlice) == 2 &&
		globalSlice[0] != nil &&
		globalSlice[1] != nil &&
		globalSlice[0].id == 600 &&
		globalSlice[1].id == 601
}

func buildReachabilityGraph() {
	roots = make([]*node, 2)
	roots[0] = &node{id: 1}
	roots[1] = &node{id: 2}
	roots[0].next = &node{id: 3}
	roots[0].alt = &node{id: 4}
	roots[0].next.next = &node{id: 5}
	roots[0].alt.next = roots[0].next.next
	roots[0].next.next.next = roots[0].alt
}

func checkReachabilityGraph() bool {
	return len(roots) == 2 &&
		roots[0] != nil &&
		roots[0].next != nil &&
		roots[0].alt != nil &&
		roots[0].next.next != nil &&
		roots[0].next.next.id == 5 &&
		roots[0].alt.next != nil &&
		roots[0].alt.next.id == 5
}

func buildRootedCycle() {
	cycleRoot = &node{id: 200}
	cycleRoot.next = &node{id: 201}
	cycleRoot.next.next = &node{id: 202}
	cycleRoot.next.next.next = &node{id: 203}
	cycleRoot.next.next.next.next = &node{id: 204}
	cycleRoot.next.next.next.next.next = cycleRoot
}

func buildPressureRoots(total int) {
	pressureRoots = make([]*node, total)
	for i := 0; i < total; i++ {
		pressureRoots[i] = &node{id: 300 + i*2}
		pressureRoots[i].data[0] = uintptr(i*2 + 1)
	}
}

func buildPressureExtra(total int) {
	pressureExtra = make([]*node, total)
	for i := 0; i < total; i++ {
		pressureExtra[i] = &node{id: 500 + i}
		pressureExtra[i].data[0] = uintptr(i + 1)
	}
}

func checkPressureRoots() bool {
	if len(pressureRoots) != 96 {
		return false
	}
	for i, p := range pressureRoots {
		if p == nil || p.id != 300+i*2 || p.data[0] != uintptr(i*2+1) {
			return false
		}
	}
	return true
}

func checkPressureExtra() bool {
	if len(pressureExtra) != 48 {
		return false
	}
	for i, p := range pressureExtra {
		if p == nil || p.id != 500+i || p.data[0] != uintptr(i+1) {
			return false
		}
	}
	return true
}

func sumCycle(head *node) (int, bool) {
	cur := head
	sum := 0
	for i := 0; i < 5; i++ {
		if cur == nil {
			return 0, false
		}
		sum += cur.id
		cur = cur.next
	}
	return sum, cur == head
}

func newDeferredNode(id int) *node {
	return &node{id: id}
}

// ---------------------------------------------------------------------------
func main() {
	ok := true

	if !runTest("BasicAllocationAndStats", testBasicAllocationAndStats) {
		ok = false
	}
	if !runTest("StatsConsistency", testStatsConsistency) {
		ok = false
	}
	if !runTest("GlobalPointerRoot", testGlobalPointerRoot) {
		ok = false
	}

	// Split tests: scrubStack() between build/drop phases clears stale
	// RISC-V register spills from the caller's stack frame so the
	// conservative GC does not treat them as live roots.
	{
		buildOk, _, afterStats := testGlobalSliceRoot_build()
		scrubStack()
		if buildOk && testGlobalSliceRoot_drop(afterStats) {
			if debugGC {
				println("PASS: GlobalSliceRoot")
			}
		} else {
			ok = false
		}
	}
	if !runTest("DeferClosureLiveness", testDeferClosureLiveness) {
		ok = false
	}
	if !runTest("DeferArgumentLiveness", testDeferArgumentLiveness) {
		ok = false
	}
	{
		buildOk, midStats := testReachabilityGraph_build()
		scrubStack()
		if buildOk && testReachabilityGraph_drop(midStats) {
			if debugGC {
				println("PASS: ReachabilityGraph")
			}
		} else {
			ok = false
		}
	}
	if !runTest("CircularReferences", testCircularReferences) {
		ok = false
	}
	{
		buildOk, extraStats := testMemoryPressure_build()
		scrubStack()
		if buildOk && testMemoryPressure_drop(extraStats) {
			if debugGC {
				println("PASS: MemoryPressure")
			}
		} else {
			ok = false
		}
	}
	if !runTest("ZeroSizeAllocation", testZeroSizeAllocation) {
		ok = false
	}
	if !runTest("LargeObjectMultiBlock", testLargeObjectMultiBlock) {
		ok = false
	}
	if !runTest("SliceElementLiveness", testSliceElementLiveness) {
		ok = false
	}
	if !runTest("RegisterRootProbe", testRegisterRootProbe) {
		ok = false
	}
	if !runTest("InterfaceLiveness", testInterfaceLiveness) {
		ok = false
	}
	if !runTest("SliceAppendGrowth", testSliceAppendGrowth) {
		ok = false
	}
	if !runTest("DeepReferenceChain", testDeepReferenceChain) {
		ok = false
	}
	{
		buildOk, buildStats := testUnreachableOrphanCollection_build()
		scrubStack()
		if buildOk && testUnreachableOrphanCollection_drop(buildStats) {
			if debugGC {
				println("PASS: UnreachableOrphanCollection")
			}
		} else {
			ok = false
		}
	}
	if !runTest("GCIdempotency", testGCIdempotency) {
		ok = false
	}
	if !runTest("AllocAfterGCReclaim", testAllocAfterGCReclaim) {
		ok = false
	}
	if !runTest("NestedStructPointers", testNestedStructPointers) {
		ok = false
	}
	if !runTest("TotalAllocMonotonicity", testTotalAllocMonotonicity) {
		ok = false
	}
	if !runTest("StatsConsistencyAfterMultipleGCCycles", testStatsConsistencyAfterMultipleGCCycles) {
		ok = false
	}
	if !runTest("DeferInLoopLiveness", testDeferInLoopLiveness) {
		ok = false
	}
	if !runTest("PartialGraphUnlinking", testPartialGraphUnlinking) {
		ok = false
	}
	if !runTest("MultipleCyclesDisjoint", testMultipleCyclesDisjoint) {
		ok = false
	}
	if !runTest("MixedObjectSizes", testMixedObjectSizes) {
		ok = false
	}

	if ok {
		println("OK")
	}
}
