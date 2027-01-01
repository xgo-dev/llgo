package irgate_test

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

const allocTLABUninitCopyShowcaseSrc = `package main

type tlabObj32Scan struct {
	a, b, c, d *int
}

type tlabObj32MixedScan struct {
	p       *int
	a, b, c int64
}

type tlabObj64NoScan struct {
	d [8]uint64
}

type tlabObj512NoScan struct {
	d [64]uint64
}

type tlabObj1024NoScan struct {
	d [128]uint64
}

var tlabAnchor = 7

//go:noinline
func ShowcaseTLABAlloc32Scan(p *int) *tlabObj32Scan {
	return &tlabObj32Scan{a: &tlabAnchor, b: p, c: &tlabAnchor, d: p}
}

//go:noinline
func ShowcaseTLABAlloc32MixedScan(i int64) *tlabObj32MixedScan {
	return &tlabObj32MixedScan{p: &tlabAnchor, a: i, b: i + 1, c: i + 2}
}

//go:noinline
func ShowcaseTLABAlloc64NoScan(i uint64) *tlabObj64NoScan {
	o := &tlabObj64NoScan{}
	o.d[0] = i
	o.d[7] = i * 3
	return o
}

//go:noinline
func ShowcaseTLABAlloc512NoScan(i uint64) *tlabObj512NoScan {
	o := &tlabObj512NoScan{}
	o.d[0] = i
	o.d[63] = i * 7
	return o
}

//go:noinline
func ShowcaseTLABAlloc1024NoScan(i uint64) *tlabObj1024NoScan {
	o := &tlabObj1024NoScan{}
	o.d[0] = i
	return o
}

//go:noinline
func ShowcaseUninitMakeCopyBytes(src []byte) []byte {
	dst := make([]byte, len(src))
	copy(dst, src)
	return dst
}

//go:noinline
func ShowcaseUninitMakeCopyString(s string) []byte {
	dst := make([]byte, len(s))
	copy(dst, s)
	return dst
}

//go:noinline
func ShowcaseUninitMakeCopyInt64(src []int64) []int64 {
	dst := make([]int64, len(src))
	copy(dst, src)
	return dst
}

//go:noinline
func ShowcaseUninitMakeCopyConstGuarded(src []byte) []byte {
	if len(src) >= 4096 {
		dst := make([]byte, 4096)
		copy(dst, src)
		return dst
	}
	return nil
}

//go:noinline
func ShowcaseGuardPartialCopy(src []byte) []byte {
	dst := make([]byte, len(src)+1)
	copy(dst, src)
	return dst
}

//go:noinline
func ShowcaseGuardInterveningRead(src []byte) ([]byte, byte) {
	dst := make([]byte, len(src))
	var first byte
	if len(dst) > 0 {
		first = dst[0]
	}
	copy(dst, src)
	return dst, first
}

//go:noinline
func ShowcaseGuardPointerElem(src []*int) []*int {
	dst := make([]*int, len(src))
	copy(dst, src)
	return dst
}

func main() {
	_ = ShowcaseTLABAlloc32Scan(&tlabAnchor)
	_ = ShowcaseTLABAlloc32MixedScan(1)
	_ = ShowcaseTLABAlloc64NoScan(2)
	_ = ShowcaseTLABAlloc512NoScan(3)
	_ = ShowcaseTLABAlloc1024NoScan(4)
	b := []byte("hello world")
	_ = ShowcaseUninitMakeCopyBytes(b)
	_ = ShowcaseUninitMakeCopyString("hello world")
	_ = ShowcaseUninitMakeCopyInt64([]int64{1, 2, 3})
	_ = ShowcaseUninitMakeCopyConstGuarded(b)
	_ = ShowcaseGuardPartialCopy(b)
	_, _ = ShowcaseGuardInterveningRead(b)
	_ = ShowcaseGuardPointerElem([]*int{&tlabAnchor})
}
`

func runLLVMOptO2(t *testing.T, clangPath, irText string) (string, bool) {
	t.Helper()
	var optPath string
	for _, cand := range llvmToolCandidates("opt", clangPath, "") {
		if p, err := exec.LookPath(cand); err == nil {
			optPath = p
			break
		}
	}
	if optPath == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, optPath, "-passes=default<O2>", "-S", "-o", "-")
	cmd.Stdin = strings.NewReader(irText)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("opt -passes=default<O2> failed: %v\n%s", err, stderr.String())
	}
	return out.String(), true
}

// TestAllocTLABAndUninitMakeCopySnapshotGate locks the canonical normalized
// LLGo-emitted LLVM IR (linux/amd64, -O2) AND verifies post-LLVM-O2 IR
// instruction-level invariants for:
//  1. Inline %tls (swiftself) -> mcache TLAB bump fast path (<= 512 B) with
//     cold preserve_mostcc refill fallback and exact SoA field offsets.
//  2. Uninit make([]T, N) + copy(dst, src) lowering to runtime.gcAllocNoScanUninit
//     with zero makeslice / memclrNoHeapPointers calls, alongside core guards
//     (partial copy, intervening read, pointer elem) that retain runtime.makeslice.
func TestAllocTLABAndUninitMakeCopySnapshotGate(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/alloctlabuninit\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", allocTLABUninitCopyShowcaseSrc)

	arts := env.inspectO2(t, dir)
	verifyErr := verifyArtifactsParallel(env.clangPath, arts)
	mainIR := arts["main"].IR
	mod := parseIRModule(mainIR)
	poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"allocO2": mod})

	tlsOff := gc.TLSLayoutForTarget(8, 8).MCacheOffset
	bin32, _, _ := gc.TLABSmallBin(32, false)
	bin64, _, _ := gc.TLABSmallBin(64, true)
	bin512, _, _ := gc.TLABSmallBin(512, true)

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}

	add("alloc_tlab_uninit:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
	add("alloc_tlab_uninit:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))

	checkInlineTLAB := func(id, fnName string, bin int, pmSym, directSym string) {
		fn := mod.funcs[fnName]
		ok := fn != nil &&
			strings.Contains(fn.raw, "swiftself") &&
			strings.Contains(fn.raw, fmt.Sprintf("i64 %d", tlsOff)) &&
			strings.Contains(fn.raw, fmt.Sprintf("i64 %d", gc.TLABCurOffset(bin, 8))) &&
			strings.Contains(fn.raw, fmt.Sprintf("i64 %d", gc.TLABEndOffset(bin, 8))) &&
			strings.Contains(fn.raw, "icmp ult") &&
			strings.Contains(fn.raw, "store ptr") &&
			strings.Contains(fn.raw, "preserve_mostcc") &&
			!strings.Contains(fn.raw, "runtime.MemProfileRate") &&
			slices.Contains(fn.calls, pmSym) &&
			!slices.Contains(fn.calls, directSym)
		add(id, ok, fnName+" must emit pruned inline %tls->mcache TLAB bump (no MemProfileRate load) + cold "+pmSym)
	}
	checkInlineTLAB("alloc_tlab:inline_32B_scan", "main.ShowcaseTLABAlloc32Scan", bin32, "__llgo.pm.gcAlloc", "runtime.gcAlloc")
	checkInlineTLAB("alloc_tlab:inline_64B_noscan", "main.ShowcaseTLABAlloc64NoScan", bin64, "__llgo.pm.gcAllocNoScan", "runtime.gcAllocNoScan")
	checkInlineTLAB("alloc_tlab:inline_512B_noscan", "main.ShowcaseTLABAlloc512NoScan", bin512, "__llgo.pm.gcAllocNoScan", "runtime.gcAllocNoScan")

	fn32Mixed := mod.funcs["main.ShowcaseTLABAlloc32MixedScan"]
	add("alloc_tlab:mixed_scan_uses_precise_gcAlloc",
		fn32Mixed != nil &&
			slices.Contains(fn32Mixed.calls, "runtime.gcAlloc") &&
			!slices.Contains(fn32Mixed.calls, "__llgo.pm.gcAlloc"),
		"ShowcaseTLABAlloc32MixedScan (mixed ptr/scalar) must call runtime.gcAlloc for precise heapBits")

	fn1024 := mod.funcs["main.ShowcaseTLABAlloc1024NoScan"]
	add("alloc_tlab:gt512_uses_direct_alloc",
		fn1024 != nil &&
			slices.Contains(fn1024.calls, "runtime.gcAllocNoScan") &&
			!slices.Contains(fn1024.calls, "__llgo.pm.gcAllocNoScan"),
		"ShowcaseTLABAlloc1024NoScan (>512B) must call runtime.gcAllocNoScan directly")

	for _, posFn := range []string{
		"main.ShowcaseUninitMakeCopyBytes",
		"main.ShowcaseUninitMakeCopyString",
		"main.ShowcaseUninitMakeCopyInt64",
		"main.ShowcaseUninitMakeCopyConstGuarded",
	} {
		fn := mod.funcs[posFn]
		add("uninit_makecopy:pos_"+strings.TrimPrefix(posFn, "main."),
			fn != nil &&
				slices.Contains(fn.calls, "runtime.gcAllocNoScanUninit") &&
				!slices.Contains(fn.calls, "runtime.makeslice") &&
				!slices.Contains(fn.calls, "runtime.memclrNoHeapPointers"),
			posFn+" must lower to runtime.gcAllocNoScanUninit with zero makeslice/memclr")
	}

	guardFns := []string{
		"main.ShowcaseGuardPartialCopy",
		"main.ShowcaseGuardInterveningRead",
		"main.ShowcaseGuardPointerElem",
	}
	for _, fnName := range guardFns {
		fn := mod.funcs[fnName]
		add("uninit_makecopy:guard_"+strings.TrimPrefix(fnName, "main."),
			fn != nil &&
				slices.Contains(fn.calls, "runtime.makeslice") &&
				!slices.Contains(fn.calls, "runtime.gcAllocNoScanUninit") &&
				!slices.Contains(fn.calls, "runtime.makesliceNoScanUninit"),
			fnName+" must retain zeroing runtime.makeslice")
	}

	// Verify post-LLVM-O2 IR preserves inline TLAB bump + cold preserve_mostcc and uninit make+copy.
	if optIR, ok := runLLVMOptO2(t, env.clangPath, mainIR); ok {
		optMod := parseIRModule(optIR)
		for _, tc := range []struct {
			fnName, pmSym, directSym string
		}{
			{"main.ShowcaseTLABAlloc32Scan", "__llgo.pm.gcAlloc", "runtime.gcAlloc"},
			{"main.ShowcaseTLABAlloc64NoScan", "__llgo.pm.gcAllocNoScan", "runtime.gcAllocNoScan"},
		} {
			f := optMod.funcs[tc.fnName]
			passed := f != nil &&
				strings.Contains(f.raw, "swiftself") &&
				strings.Contains(f.raw, "load ptr") &&
				strings.Contains(f.raw, "icmp ult") &&
				(strings.Contains(f.raw, "getelementptr") || strings.Contains(f.raw, "add ")) &&
				strings.Contains(f.raw, "store ptr") &&
				strings.Contains(f.raw, "preserve_mostcc") &&
				slices.Contains(f.calls, tc.pmSym) &&
				!slices.Contains(f.calls, tc.directSym)
			add("post_O2:inline_tlab_"+strings.TrimPrefix(tc.fnName, "main."),
				passed, tc.fnName+" post-O2 IR must preserve inline TLAB bump + cold "+tc.pmSym)
		}

		fMakeCopy := optMod.funcs["main.ShowcaseUninitMakeCopyBytes"]
		add("post_O2:uninit_makecopy_bytes",
			fMakeCopy != nil &&
				slices.Contains(fMakeCopy.calls, "runtime.gcAllocNoScanUninit") &&
				!slices.Contains(fMakeCopy.calls, "runtime.makeslice") &&
				!slices.Contains(fMakeCopy.calls, "runtime.memclrNoHeapPointers"),
			"ShowcaseUninitMakeCopyBytes post-O2 IR must call gcAllocNoScanUninit with zero makeslice/memclr")

		for _, fnName := range guardFns {
			fGuard := optMod.funcs[fnName]
			add("post_O2:guard_"+strings.TrimPrefix(fnName, "main."),
				fGuard != nil &&
					slices.Contains(fGuard.calls, "runtime.makeslice") &&
					!slices.Contains(fGuard.calls, "runtime.gcAllocNoScanUninit") &&
					!slices.Contains(fGuard.calls, "runtime.makesliceNoScanUninit"),
				fnName+" post-O2 IR must retain zeroing runtime.makeslice")
		}
	}

	snapFuncs := []string{
		"main.ShowcaseTLABAlloc32Scan",
		"main.ShowcaseTLABAlloc32MixedScan",
		"main.ShowcaseTLABAlloc64NoScan",
		"main.ShowcaseTLABAlloc512NoScan",
		"main.ShowcaseTLABAlloc1024NoScan",
		"main.ShowcaseUninitMakeCopyBytes",
		"main.ShowcaseUninitMakeCopyString",
		"main.ShowcaseUninitMakeCopyInt64",
		"main.ShowcaseUninitMakeCopyConstGuarded",
		"main.ShowcaseGuardPartialCopy",
		"main.ShowcaseGuardInterveningRead",
		"main.ShowcaseGuardPointerElem",
	}
	snap := buildFullIRSnapshot(mod, snapFuncs)
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "alloc_tlab_uninit_copy.ir.snap"), snap)
	enforceIRRatchet(t, "IR Gate: alloc_tlab_uninit_copy", checks, nil)
}
