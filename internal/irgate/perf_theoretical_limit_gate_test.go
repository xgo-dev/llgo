package irgate_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const perfTheoreticalLimitShowcaseSrc = `package main

type zstdTableHolder struct {
	table [65536]uint32
	small [4096]uint32
	ptrs  [32]*int
	sink  int
}

//go:noinline
func ShowcaseLargeZeroArrayAssign(h *zstdTableHolder) {
	h.table = [65536]uint32{}
}

//go:noinline
func ShowcaseLargeZeroLocalCopy(h *zstdTableHolder) {
	var z [4096]uint32
	h.small = z
}

//go:noinline
func ShowcaseGuardPtrArrayZeroAssign(h *zstdTableHolder) {
	h.ptrs = [32]*int{}
}

type bsNode struct {
	key int64
	val int64
}

type bsHolder struct {
	nodes []*bsNode
}

//go:noinline
func ShowcaseReadOnlyBinarySearch(h *bsHolder, target int64) int {
	lo, hi := 0, len(h.nodes)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if h.nodes[mid].key < target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

//go:noinline
func ShowcaseGuardMutatingLoopSearch(h *bsHolder, target int64) int {
	lo, hi := 0, len(h.nodes)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if h.nodes[mid].key < target {
			h.nodes[mid].val++
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

type rtInterval struct {
	lo, hi int64
}

type rtNode struct {
	val   int64
	child *rtTree
}

type rtNodes []*rtNode

type rtTree struct {
	nodes rtNodes
}

//go:noinline
func (ns rtNodes) visitRange(lo, hi int64, fn func(*rtNode) bool) {
	for i := 0; i < len(ns); i++ {
		n := ns[i]
		if n.val < lo {
			continue
		}
		if n.val > hi {
			return
		}
		if !fn(n) {
			return
		}
	}
}

//go:noinline
func (t *rtTree) applyRec(iv rtInterval, fn func(int64) bool) {
	if t == nil {
		return
	}
	t.nodes.visitRange(iv.lo, iv.hi, func(n *rtNode) bool {
		if n.child != nil {
			n.child.applyRec(iv, fn)
			return true
		}
		return fn(n.val)
	})
}

//go:noinline
func ShowcaseRecursiveClosureApply(t *rtTree, iv rtInterval) int64 {
	var sum int64
	t.applyRec(iv, func(v int64) bool {
		sum += v
		return true
	})
	return sum
}

var escapedClosureSink func(*rtNode) bool

//go:noinline
func ShowcaseGuardEscapingClosureApply(t *rtTree, iv rtInterval) {
	escapedClosureSink = func(n *rtNode) bool {
		return n != nil && n.val >= iv.lo && n.val <= iv.hi
	}
}

//go:noinline
func invokeNoEscape(f func(int64) int64, x int64) int64 {
	return f(x)
}

//go:noinline
func ShowcaseByValZeroInitClosure(a int64, cond bool) int64 {
	var delta int64
	delta = a + 7
	if !cond {
		return 0
	}
	return invokeNoEscape(func(x int64) int64 {
		return x + delta
	}, a)
}

func main() {
	var h zstdTableHolder
	ShowcaseLargeZeroArrayAssign(&h)
	ShowcaseLargeZeroLocalCopy(&h)
	ShowcaseGuardPtrArrayZeroAssign(&h)

	n1 := &bsNode{key: 10, val: 1}
	n2 := &bsNode{key: 20, val: 2}
	bh := &bsHolder{nodes: []*bsNode{n1, n2}}
	_ = ShowcaseReadOnlyBinarySearch(bh, 15)
	_ = ShowcaseGuardMutatingLoopSearch(bh, 15)

	tr := &rtTree{nodes: rtNodes{&rtNode{val: 5}, &rtNode{val: 15}}}
	_ = ShowcaseRecursiveClosureApply(tr, rtInterval{lo: 1, hi: 20})
	ShowcaseGuardEscapingClosureApply(tr, rtInterval{lo: 1, hi: 20})
	_ = ShowcaseByValZeroInitClosure(3, true)
}
`

// TestPerfTheoreticalLimitIRGate locks the canonical normalized LLGo-emitted
// LLVM IR (linux/amd64, -O2) AND post-LLVM-O2 invariants for:
//  1. Zero-only large array assignment and read-only zero local copy lowering
//     to direct llvm.memset with zero gcAllocNoScan / large stack alloca,
//     plus pointer-bearing array guard retaining safe write-barrier clearing.
//  2. Strictly read-only natural loop load forwarding eliminating in-loop
//     runtime.checkBounds on pointer-element slice binary search.
//  3. Intra-package recursive closure capture-cell refinement eliminating
//     heap allocation and runtime.makeClosure for non-escaping recursive
//     closures, plus escaping closure negative guard.
//  4. Zero-initialized single-store scalar closure capture promoted by value.
func TestPerfTheoreticalLimitIRGate(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/perftheoreticallimit\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", perfTheoreticalLimitShowcaseSrc)

	arts := env.inspectO2(t, dir)
	verifyErr := verifyArtifactsParallel(env.clangPath, arts)
	mainIR := arts["main"].IR
	mod := parseIRModule(mainIR)
	poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"perfLimitO2": mod})

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}

	add("perf_limit:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
	add("perf_limit:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))

	// 1. Large zero array assignment & zero-only local copy -> direct memset, zero heap alloc or giant alloca.
	fnZeroArr := mod.funcs["main.ShowcaseLargeZeroArrayAssign"]
	add("zero_alloc_elim:large_array_assign",
		fnZeroArr != nil &&
			strings.Contains(fnZeroArr.raw, "llvm.memset.") &&
			!slices.Contains(fnZeroArr.calls, "runtime.gcAllocNoScan") &&
			!slices.Contains(fnZeroArr.calls, "runtime.gcAlloc") &&
			!strings.Contains(fnZeroArr.raw, "alloca [65536") &&
			!strings.Contains(fnZeroArr.raw, "alloca [262144"),
		"ShowcaseLargeZeroArrayAssign must lower directly to llvm.memset with zero gcAllocNoScan/alloca")

	fnZeroCopy := mod.funcs["main.ShowcaseLargeZeroLocalCopy"]
	add("zero_alloc_elim:large_zero_local_copy",
		fnZeroCopy != nil &&
			strings.Contains(fnZeroCopy.raw, "llvm.memset.") &&
			!slices.Contains(fnZeroCopy.calls, "runtime.gcAllocNoScan") &&
			!slices.Contains(fnZeroCopy.calls, "runtime.gcAlloc") &&
			!strings.Contains(fnZeroCopy.raw, "alloca [4096") &&
			!strings.Contains(fnZeroCopy.raw, "alloca [16384"),
		"ShowcaseLargeZeroLocalCopy must lower directly to llvm.memset with zero giant local alloca")

	fnPtrGuard := mod.funcs["main.ShowcaseGuardPtrArrayZeroAssign"]
	add("zero_alloc_elim:guard_ptr_array_retains_wb",
		fnPtrGuard != nil &&
			(slices.Contains(fnPtrGuard.calls, "__llgo.pm.gcWriteBarrierRange") ||
				slices.Contains(fnPtrGuard.calls, "runtime.gcWriteBarrier") ||
				slices.Contains(fnPtrGuard.calls, "__llgo.pm.gcWriteBarrierCheck") ||
				slices.Contains(fnPtrGuard.calls, "runtime.typedmemclr") ||
				slices.Contains(fnPtrGuard.calls, "runtime.gcWriteBarrierBulk")),
		"ShowcaseGuardPtrArrayZeroAssign (pointer-bearing array) must preserve GC write-barrier semantics")

	// 2. Strictly read-only loop load forwarding -> zero bounds checks in binary search.
	fnBS := mod.funcs["main.ShowcaseReadOnlyBinarySearch"]
	add("prove_pure_load_loop:readonly_bsearch_zero_bce",
		fnBS != nil &&
			!slices.Contains(fnBS.calls, "runtime.checkBounds"),
		"ShowcaseReadOnlyBinarySearch must eliminate all runtime.checkBounds inside read-only loop")

	// 3. Intra-package recursive closure capture-cell refinement -> zero heap alloc / makeClosure.
	for _, fnName := range []string{
		"(*main.rtTree).applyRec",
		"main.ShowcaseRecursiveClosureApply",
	} {
		fn := mod.funcs[fnName]
		add("pkg_refine:zero_heap_"+strings.TrimPrefix(fnName, "main."),
			fn != nil &&
				!slices.Contains(fn.calls, "runtime.makeClosure") &&
				!slices.Contains(fn.calls, "runtime.gcAlloc") &&
				!slices.Contains(fn.calls, "runtime.gcAllocNoScan") &&
				!slices.Contains(fn.calls, "__llgo.pm.gcAlloc") &&
				!slices.Contains(fn.calls, "__llgo.pm.gcAllocNoScan"),
			fnName+" must stack-allocate non-escaping recursive closure and capture cells with zero heap allocs")
	}

	fnEscGuard := mod.funcs["main.ShowcaseGuardEscapingClosureApply"]
	add("pkg_refine:guard_escaping_closure_heap",
		fnEscGuard != nil &&
			(slices.Contains(fnEscGuard.calls, "runtime.makeClosure") ||
				slices.Contains(fnEscGuard.calls, "runtime.gcAlloc") ||
				slices.Contains(fnEscGuard.calls, "runtime.gcAllocNoScan") ||
				slices.Contains(fnEscGuard.calls, "__llgo.pm.gcAlloc") ||
				slices.Contains(fnEscGuard.calls, "__llgo.pm.gcAllocNoScan")),
		"ShowcaseGuardEscapingClosureApply must keep heap allocation for escaping closure")

	// 4. Zero-initialized single-store scalar capture promoted by value (zero heap cell).
	fnByVal := mod.funcs["main.ShowcaseByValZeroInitClosure"]
	add("closure_byval:zero_init_single_store",
		fnByVal != nil &&
			!slices.Contains(fnByVal.calls, "runtime.makeClosure") &&
			!slices.Contains(fnByVal.calls, "runtime.gcAlloc") &&
			!slices.Contains(fnByVal.calls, "runtime.gcAllocNoScan"),
		"ShowcaseByValZeroInitClosure must promote zero-init single-store scalar capture with zero heap alloc")

	// Verify post-LLVM-O2 IR retains all core theoretical-limit invariants.
	if optIR, ok := runLLVMOptO2(t, env.clangPath, mainIR); ok {
		optMod := parseIRModule(optIR)
		if f := optMod.funcs["main.ShowcaseLargeZeroArrayAssign"]; f != nil {
			add("post_O2:large_zero_array_assign",
				strings.Contains(f.raw, "llvm.memset.") &&
					!slices.Contains(f.calls, "runtime.gcAllocNoScan") &&
					!strings.Contains(f.raw, "alloca [65536") &&
					!strings.Contains(f.raw, "alloca [262144"),
				"ShowcaseLargeZeroArrayAssign post-O2 must be a direct llvm.memset with zero heap alloc")
		}
		if f := optMod.funcs["main.ShowcaseReadOnlyBinarySearch"]; f != nil {
			add("post_O2:readonly_bsearch_zero_bce",
				!slices.Contains(f.calls, "runtime.checkBounds"),
				"ShowcaseReadOnlyBinarySearch post-O2 must have zero runtime.checkBounds")
		}
		if f := optMod.funcs["(*main.rtTree).applyRec"]; f != nil {
			add("post_O2:recursive_closure_zero_heap",
				!slices.Contains(f.calls, "runtime.makeClosure") &&
					!slices.Contains(f.calls, "runtime.gcAlloc") &&
					!slices.Contains(f.calls, "runtime.gcAllocNoScan"),
				"(*main.rtTree).applyRec post-O2 must have zero heap closure/cell allocations")
		}
	}

	snapFuncs := []string{
		"main.ShowcaseLargeZeroArrayAssign",
		"main.ShowcaseLargeZeroLocalCopy",
		"main.ShowcaseGuardPtrArrayZeroAssign",
		"main.ShowcaseReadOnlyBinarySearch",
		"main.ShowcaseGuardMutatingLoopSearch",
		"(*main.rtTree).applyRec",
		"main.ShowcaseRecursiveClosureApply",
		"main.ShowcaseGuardEscapingClosureApply",
		"main.ShowcaseByValZeroInitClosure",
	}
	snap := buildFullIRSnapshot(mod, snapFuncs)
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "perf_theoretical_limit_gate.ir.snap"), snap)
	enforceIRRatchet(t, "IR Gate: perf_theoretical_limit_gate", checks, nil)
}
