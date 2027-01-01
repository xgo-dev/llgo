package irgate_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const clangParityGateSrc = `package main

import _ "unsafe"

//llgo:nonblocking
//go:linkname cNoopTick C.c_noop_tick
func cNoopTick(x int64) int64

//go:linkname cBlockTick C.c_block_tick
func cBlockTick(x int64) int64

// 1. Binary-search midpoint BCE: zero bounds checks.
//go:noinline
func BSearchMidpointBCE(xs []int64, target int64) int {
	i, j := 0, len(xs)
	for i < j {
		h := int(uint(i+j) >> 1)
		if xs[h] < target {
			i = h + 1
		} else {
			j = h
		}
	}
	return i
}

// 2. Counted C-FFI loops: //llgo:nonblocking strip-mined (chunk=1024) vs blocking latch poll.
//go:noinline
func NonBlockCCallLoop(n int64) int64 {
	var acc int64
	for i := int64(0); i < n; i++ {
		acc = cNoopTick(acc)
	}
	return acc
}

//go:noinline
func BlockCCallLatchPollLoop(n int64) int64 {
	var acc int64
	for i := int64(0); i < n; i++ {
		acc = cBlockTick(acc)
	}
	return acc
}

// 3. Pure scalar leaf //export (zero guard) vs global-reading //export (guarded).
var exportBias int32 = 7

//export ExportPureScalarLeaf
func ExportPureScalarLeaf(a, b int32) int32 {
	return a*3 + b
}

//export ExportGlobalGuarded
func ExportGlobalGuarded(a int32) int32 {
	return a + exportBias
}

// 4. Fresh heap allocation return dereference (direct + //go:noinline helper): zero checkNil.
type allocBox struct {
	val int64
	pad [3]int64
}

var boxSink *allocBox

//go:noinline
func newAllocBox(v int64) *allocBox {
	return &allocBox{val: v}
}

//go:noinline
func FreshHeapAllocDeref(v int64) int64 {
	a := &allocBox{val: v}
	boxSink = a
	b := newAllocBox(v + 1)
	boxSink = b
	return a.val + b.val
}

func main() {
	xs := []int64{1, 3, 5, 7, 9}
	_ = BSearchMidpointBCE(xs, 5)
	_ = NonBlockCCallLoop(16)
	_ = BlockCCallLatchPollLoop(4)
	_ = ExportPureScalarLeaf(2, 5)
	_ = ExportGlobalGuarded(3)
	_ = FreshHeapAllocDeref(11)
}
`

func TestClangParityBCEPollCBGoldenGate(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/clangparity\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", clangParityGateSrc)

	arts := env.inspectO2(t, dir)
	verifyErr := verifyArtifactsParallel(env.clangPath, arts)
	mod := parseIRModule(arts["main"].IR)
	poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"clangParityO2": mod})

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}
	add("clang_parity:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
	add("clang_parity:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))

	bsPos := mod.funcs["main.BSearchMidpointBCE"]
	add("clang_parity:bsearch_midpoint_zero_bounds_check",
		bsPos != nil &&
			!strings.Contains(bsPos.raw, "runtime.checkBounds") &&
			!strings.Contains(bsPos.raw, "runtime.panicIndex"),
		"BSearchMidpointBCE must eliminate all bounds checks")

	nbLoop := mod.funcs["main.NonBlockCCallLoop"]
	blkLoop := mod.funcs["main.BlockCCallLatchPollLoop"]
	add("clang_parity:nonblock_ccall_loop_stripmined",
		nbLoop != nil &&
			slices.Contains(nbLoop.calls, "c_noop_tick") &&
			strings.Contains(nbLoop.raw, ", 1023") &&
			!strings.Contains(nbLoop.raw, "runtime.entersyscall") &&
			!strings.Contains(nbLoop.raw, "runtime.exitsyscall") &&
			!strings.Contains(nbLoop.raw, "and i64"),
		"NonBlockCCallLoop must strip-mine with chunk 1024 (step 1023) and emit bare c_noop_tick call")
	add("clang_parity:block_ccall_loop_latch_poll_cold",
		blkLoop != nil &&
			slices.Contains(blkLoop.calls, "c_block_tick") &&
			strings.Contains(blkLoop.raw, "and i64") &&
			strings.Contains(blkLoop.raw, "1023") &&
			strings.Contains(blkLoop.raw, "!prof"),
		"BlockCCallLatchPollLoop must use latch strided poll with !prof cold metadata")

	expLeaf := mod.funcs["ExportPureScalarLeaf"]
	expGlob := mod.funcs["ExportGlobalGuarded"]
	add("clang_parity:export_pure_scalar_leaf_zero_guard",
		expLeaf != nil &&
			!strings.Contains(expLeaf.raw, "runtime.cgocallbackEnter") &&
			!strings.Contains(expLeaf.raw, "runtime.cgocallbackExit") &&
			!strings.Contains(expLeaf.raw, "runtime.cgocallbackUnwind") &&
			!strings.Contains(expLeaf.raw, "landingpad"),
		"ExportPureScalarLeaf must emit zero callback guard / EH overhead")
	add("clang_parity:export_global_keeps_guard",
		expGlob != nil &&
			strings.Contains(expGlob.raw, `call i32 @"runtime.cgocallbackEnter"(i32 0,`) &&
			strings.Contains(expGlob.raw, "runtime.cgocallbackExit"),
		"ExportGlobalGuarded must keep cgocallbackEnter(0)/cgocallbackExit")

	freshDeref := mod.funcs["main.FreshHeapAllocDeref"]
	add("clang_parity:fresh_heap_alloc_deref_zero_checknil",
		freshDeref != nil && !strings.Contains(freshDeref.raw, "runtime.checkNil"),
		"FreshHeapAllocDeref must emit zero runtime.checkNil calls")
	add("clang_parity:allocator_decl_nonnull_return",
		strings.Contains(arts["main"].IR, `declare nonnull ptr @"runtime.gcAllocNoScan"(`),
		"runtime.gcAllocNoScan declaration must carry nonnull return attribute")

	snap := buildFullIRSnapshot(mod, []string{
		"main.BSearchMidpointBCE",
		"main.NonBlockCCallLoop",
		"main.BlockCCallLatchPollLoop",
		"ExportPureScalarLeaf",
		"ExportGlobalGuarded",
		"main.newAllocBox",
		"main.FreshHeapAllocDeref",
	})
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "clang_parity_bce_poll_cb.ir.snap"), snap)
	enforceIRRatchet(t, "Clang Parity Gate: bce_poll_cb", checks, nil)
}
