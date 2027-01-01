package irgate_test

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	reIRAttrDef = regexp.MustCompile(`^attributes\s+#([0-9]+)\s*=\s*\{\s*(.*?)\s*\}$`)
	reIRAttrRef = regexp.MustCompile(`#([0-9]+)`)
)

// parseIRAttrGroups extracts LLVM IR `attributes #N = { ... }` definitions.
func parseIRAttrGroups(ir string) map[string]string {
	groups := make(map[string]string)
	for _, line := range strings.Split(strings.ReplaceAll(ir, "\r\n", "\n"), "\n") {
		if m := reIRAttrDef.FindStringSubmatch(strings.TrimSpace(line)); len(m) == 3 {
			groups[m[1]] = m[2]
		}
	}
	return groups
}

// resolveIRFuncAttrs returns the canonical sorted attribute tokens attached to
// fn's define header so snapshots lock nounwind / uwtable(async) / absence of
// returns_twice deterministically across LLVM 22 and LLVM 23.
func resolveIRFuncAttrs(ir string, fn *parsedIRFunc) string {
	if fn == nil {
		return ""
	}
	groups := parseIRAttrGroups(ir)
	var toks []string
	for _, m := range reIRAttrRef.FindAllStringSubmatch(fn.header, -1) {
		body := groups[m[1]]
		if body == "" {
			continue
		}
		for _, field := range strings.Fields(body) {
			if strings.HasPrefix(field, `"frame-pointer"`) ||
				field == "nounwind" ||
				field == "returns_twice" ||
				field == "cold" ||
				field == "noinline" ||
				strings.HasPrefix(field, "uwtable") {
				toks = append(toks, field)
			}
		}
	}
	slices.Sort(toks)
	toks = slices.Compact(toks)
	return strings.Join(toks, " ")
}

func buildEHRetFlagSection(ir string, mod *parsedIRModule, funcNames []string) string {
	var b strings.Builder
	for _, name := range funcNames {
		fn, ok := mod.funcs[name]
		if !ok {
			fmt.Fprintf(&b, "; MISSING FUNCTION: %s\n\n", name)
			continue
		}
		fmt.Fprintf(&b, "; attrs(%s): %s\n", name, resolveIRFuncAttrs(ir, fn))
		b.WriteString(normalizeFuncBodyIR(fn.raw))
		b.WriteString("\n\n")
	}
	return b.String()
}

const ehRetFlagNativeSrc = `package main

var sink int

//go:noinline
func PureCompute(a, b int) int {
	sum := 0
	for i := 0; i < b; i++ {
		sum += a*3 + i
	}
	return sum
}

//go:noinline
func MayPanicLeaf(x int) int {
	if x < 0 {
		panic("neg")
	}
	return x + 1
}

//go:noinline
func PureGoDeferNoRecover(x int) int {
	defer func() {
		sink += x
	}()
	return MayPanicLeaf(x)
}

//go:noinline
func PureGoDeferRecover(x int) (res int) {
	defer func() {
		if r := recover(); r != nil {
			res = -1
		}
	}()
	return MayPanicLeaf(x)
}

func main() {
	sink += PureCompute(7, 4)
	sink += PureGoDeferNoRecover(sink)
	sink += PureGoDeferRecover(sink - 10)
}
`

const ehRetFlagCoroSrc = `package main

var coroSink int

//go:noinline
func mayPanicStep(fail bool) int {
	if fail {
		panic("coro-boom")
	}
	return 7
}

//go:noinline
func CoroPlainUnwind(ch chan int, fail bool) int {
	v := <-ch
	return v + mayPanicStep(fail)
}

//go:noinline
func CoroDeferUnwind(ch chan int, fail bool) (out int) {
	defer func() {
		coroSink += out
	}()
	v := <-ch
	out = v + mayPanicStep(fail)
	return out
}

func main() {
	ch := make(chan int, 2)
	ch <- 1
	ch <- 2
	coroSink += CoroPlainUnwind(ch, coroSink < 0)
	coroSink += CoroDeferUnwind(ch, coroSink < 0)
}
`

const ehRetFlagCOnlySrc = `package main

//go:linkname cOnlyLeaf C.c_only_leaf
//llgo:nonblocking
func cOnlyLeaf(x int32) int32

//go:linkname cOnlyBlocking C.c_only_blocking
func cOnlyBlocking(x int32) int32

var cOnlySink int32

//go:noinline
func COnlyWithDefer(x int32) int32 {
	defer func() {
		cOnlySink += x
	}()
	return cOnlyLeaf(x) + cOnlyBlocking(x)
}

func main() {
	cOnlySink += COnlyWithDefer(cOnlySink)
}
`

const ehRetFlagCppBridgeSrc = `package main

//llgo:cdecl
type CppCB func(int32) int32

//go:linkname cppMayThrow C.cpp_may_throw
func cppMayThrow(cb CppCB, x int32) int32

var cppSink int32

//go:noinline
func GoPureLeafCB(x int32) int32 {
	return x*2 + 1
}

//go:noinline
func GoMayPanicCB(x int32) int32 {
	if x < 0 {
		panic("cb-boom")
	}
	return x + 3
}

//go:noinline
func GoCppBoundaryCaller(x int32) int32 {
	defer func() {
		cppSink += x
	}()
	return cppMayThrow(CppCB(GoMayPanicCB), x)
}

//go:noinline
func GoOuterPureCaller(x int32) (res int32) {
	defer func() {
		if r := recover(); r != nil {
			res = -1
		}
	}()
	return GoCppBoundaryCaller(x)
}

func main() {
	cppSink += cppMayThrow(CppCB(GoPureLeafCB), 1)
	cppSink += GoOuterPureCaller(cppSink)
}
`

const ehRetFlagNoFaultSrc = `package main

var noFaultSink int

//go:noinline
func mayPanicNoFault(x int) int {
	if x < 0 {
		panic("nf")
	}
	return x + 1
}

//go:noinline
func DeferNoFault(ptr *int, x int) (out int) {
	defer func() {
		if r := recover(); r != nil {
			out = -1
		}
	}()
	return *ptr + mayPanicNoFault(x)
}

func main() {
	v := 3
	noFaultSink += DeferNoFault(&v, noFaultSink)
}
`

const ehRetFlagFaultB1Src = `package main

import "runtime/debug"

var faultSink int

//go:noinline
func mayPanicFault(x int) int {
	if x < 0 {
		panic("f")
	}
	return x + 1
}

//go:noinline
func LeafReadFault(ptr *int) int {
	return *ptr + 1
}

//go:noinline
func DeferWithFault(ptr *int, x int) (out int) {
	defer func() {
		if r := recover(); r != nil {
			out = -1
		}
	}()
	return LeafReadFault(ptr) + mayPanicFault(x)
}

func main() {
	debug.SetPanicOnFault(true)
	v := 5
	faultSink += DeferWithFault(&v, faultSink)
}
`

// TestEHRetFlagSnapshots locks deterministic normalized LLVM IR snapshots for
// all 4 critical 3-Tier Hybrid EH facilities across Linux LLVM 22, macOS
// LLVM 23, and Windows LLVM 22:
//  1. eh_retflag_native.ir.snap     - !MayPanic nounwind + MayPanic Tier-2 swiftself %tls+60 + IPA-pruned ehCallDepth
//  2. eh_retflag_coro.ir.snap       - stackless coroutine $resume unwind -> CoroUnwind (2) with 0 landingpad/invoke
//  3. eh_retflag_cpp_bridge.ir.snap - Tier-3 C++ invoke/ehBridgeCatchNative + callback ehBridgeRaiseNative isolation
//  4. eh_retflag_fault_b1.ir.snap   - Decision B1 HasPanicOnFault toggle (uwtable(async) + fault-only LP, 0 setjmp)
func TestEHRetFlagSnapshots(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)

	t.Run("eh_retflag_native", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/ehretflagnative\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", ehRetFlagNativeSrc)

		arts := env.inspectO2(t, dir)
		verifyErr := verifyArtifactsParallel(env.clangPath, arts)
		ir := arts["main"].IR
		mod := parseIRModule(ir)
		poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"native": mod})

		pureFn := mod.funcs["main.PureCompute"]
		noRecFn := mod.funcs["main.PureGoDeferNoRecover"]
		recFn := mod.funcs["main.PureGoDeferRecover"]
		recClos := mod.funcs["main.PureGoDeferRecover$func1"]

		var checks []irCheckResult
		add := func(id string, passed bool, detail string) {
			checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
		}
		add("eh_retflag_native:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
		add("eh_retflag_native:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))
		add("eh_retflag_native:pure_compute_nounwind_zero_eh",
			pureFn != nil &&
				strings.Contains(resolveIRFuncAttrs(ir, pureFn), "nounwind") &&
				!strings.Contains(pureFn.raw, "i64 60") &&
				!strings.Contains(pureFn.raw, "invoke ") &&
				!strings.Contains(pureFn.raw, "landingpad") &&
				!strings.Contains(pureFn.raw, "__llgo_eh_personality"),
			"PureCompute must be nounwind with 0 ehPending checks and 0 invoke/landingpad")
		noRecNorm := ""
		if noRecFn != nil {
			noRecNorm = normalizeFuncBodyIR(noRecFn.raw)
		}
		recClosNorm := ""
		if recClos != nil {
			recClosNorm = normalizeFuncBodyIR(recClos.raw)
		}
		add("eh_retflag_native:defer_no_recover_zero_lpad_and_pruned_depth",
			noRecFn != nil &&
				strings.Contains(noRecNorm, "getelementptr i8, ptr %arg1, i64 60") &&
				strings.Contains(noRecFn.raw, "runtime.ehTakeUnwind") &&
				!strings.Contains(noRecFn.raw, "invoke ") &&
				!strings.Contains(noRecFn.raw, "landingpad") &&
				!strings.Contains(noRecFn.raw, "__llgo_eh_personality") &&
				!strings.Contains(noRecNorm, "getelementptr i8, ptr %arg1, i64 16"),
			"PureGoDeferNoRecover must use %tls+60 Return-Flag with 0 invoke/landingpad and IPA-pruned m.ehCallDepth")
		add("eh_retflag_native:defer_recover_retflag_and_depth_tracking",
			recFn != nil && recClos != nil &&
				strings.Contains(recFn.raw, "i64 60") &&
				strings.Contains(recFn.raw, "runtime.ehTakeUnwind") &&
				strings.Contains(recFn.raw, "__llgo_eh_end_catch") &&
				!strings.Contains(recFn.raw, "invoke ") &&
				!strings.Contains(recFn.raw, "landingpad") &&
				!strings.Contains(recFn.raw, "__llgo_eh_personality") &&
				strings.Contains(recClos.raw, "runtime.gorecover") &&
				strings.Contains(recClosNorm, "getelementptr i8, ptr %arg1, i64 16"),
			"PureGoDeferRecover must use %tls+60 Return-Flag (0 invoke/landingpad) and track m.ehCallDepth in recover closure")

		snap := "; LLGo Canonical Normalized LLVM IR Snapshot (target: linux/amd64, -O2)\n" +
			"; Regenerate intentionally with: go test ./internal/irgate -run TestEHRetFlagSnapshots -update-ir-snapshots\n\n" +
			buildEHRetFlagSection(ir, mod, []string{
				"main.PureCompute",
				"main.MayPanicLeaf",
				"main.PureGoDeferNoRecover",
				"main.PureGoDeferRecover",
				"main.PureGoDeferRecover$func1",
			})
		assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "eh_retflag_native.ir.snap"), snap)
		enforceIRRatchet(t, "EH RetFlag: native", checks, nil)
	})

	t.Run("eh_retflag_coro", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/ehretflagcoro\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", ehRetFlagCoroSrc)

		arts := env.inspectO2(t, dir)
		verifyErr := verifyArtifactsParallel(env.clangPath, arts)
		ir := arts["main"].IR
		mod := parseIRModule(ir)
		poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"coro": mod})

		plainRes := mod.funcs["main.CoroPlainUnwind$resume"]
		deferRes := mod.funcs["main.CoroDeferUnwind$resume"]

		var checks []irCheckResult
		add := func(id string, passed bool, detail string) {
			checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
		}
		add("eh_retflag_coro:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
		add("eh_retflag_coro:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))
		add("eh_retflag_coro:plain_resume_returns_coro_unwind_2_zero_lpad",
			plainRes != nil &&
				strings.Contains(plainRes.raw, "i64 60") &&
				strings.Contains(plainRes.raw, "ret i32 2") &&
				!strings.Contains(plainRes.raw, "invoke ") &&
				!strings.Contains(plainRes.raw, "landingpad") &&
				!strings.Contains(plainRes.raw, "_Unwind_Resume"),
			"CoroPlainUnwind$resume must check %tls+60 and return CoroUnwind (2) with 0 invoke/landingpad/_Unwind_Resume")
		add("eh_retflag_coro:defer_resume_returns_coro_unwind_2_zero_lpad",
			deferRes != nil &&
				strings.Contains(deferRes.raw, "i64 60") &&
				strings.Contains(deferRes.raw, "runtime.ehTakeUnwind") &&
				strings.Contains(deferRes.raw, "ret i32 2") &&
				!strings.Contains(deferRes.raw, "invoke ") &&
				!strings.Contains(deferRes.raw, "landingpad") &&
				!strings.Contains(deferRes.raw, "_Unwind_Resume"),
			"CoroDeferUnwind$resume must drain defer via Return-Flag and return CoroUnwind (2) with 0 invoke/landingpad/_Unwind_Resume")

		snap := "; LLGo Canonical Normalized LLVM IR Snapshot (target: linux/amd64, -O2)\n" +
			"; Regenerate intentionally with: go test ./internal/irgate -run TestEHRetFlagSnapshots -update-ir-snapshots\n\n" +
			buildEHRetFlagSection(ir, mod, []string{
				"main.CoroPlainUnwind",
				"main.CoroPlainUnwind$resume",
				"main.CoroDeferUnwind",
				"main.CoroDeferUnwind$resume",
			})
		assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "eh_retflag_coro.ir.snap"), snap)
		enforceIRRatchet(t, "EH RetFlag: coro", checks, nil)
	})

	t.Run("eh_retflag_cpp_bridge", func(t *testing.T) {
		t.Parallel()
		cOnlyDir := t.TempDir()
		writeTestFile(t, cOnlyDir, "go.mod", "module example.com/ehconly\n\ngo 1.24\n")
		writeTestFile(t, cOnlyDir, "main.go", ehRetFlagCOnlySrc)
		cOnlyArts := env.inspectO2(t, cOnlyDir)
		cOnlyVerifyErr := verifyArtifactsParallel(env.clangPath, cOnlyArts)
		cOnlyIR := cOnlyArts["main"].IR
		cOnlyMod := parseIRModule(cOnlyIR)

		cppDir := t.TempDir()
		writeTestFile(t, cppDir, "go.mod", "module example.com/ehcppbridge\n\ngo 1.24\n")
		writeTestFile(t, cppDir, "main.go", ehRetFlagCppBridgeSrc)
		cppArts := env.inspectO2(t, cppDir)
		cppVerifyErr := verifyArtifactsParallel(env.clangPath, cppArts)
		cppIR := cppArts["main"].IR
		cppMod := parseIRModule(cppIR)

		poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"cOnly": cOnlyMod, "cpp": cppMod})

		cOnlyFn := cOnlyMod.funcs["main.COnlyWithDefer"]
		outerFn := cppMod.funcs["main.GoOuterPureCaller"]
		boundFn := cppMod.funcs["main.GoCppBoundaryCaller"]
		leafCB := cppMod.funcs["main.GoPureLeafCB$ctram.cdecl"]
		panicCB := cppMod.funcs["main.GoMayPanicCB$ctram.cdecl"]

		var checks []irCheckResult
		add := func(id string, passed bool, detail string) {
			checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
		}
		add("eh_retflag_cpp_bridge:opt_verify_c_only_O2", cOnlyVerifyErr == nil, fmt.Sprintf("%v", cOnlyVerifyErr))
		add("eh_retflag_cpp_bridge:opt_verify_cpp_O2", cppVerifyErr == nil, fmt.Sprintf("%v", cppVerifyErr))
		add("eh_retflag_cpp_bridge:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))
		add("eh_retflag_cpp_bridge:c_only_no_callback_zero_lpad",
			cOnlyFn != nil &&
				!strings.Contains(cOnlyFn.raw, "invoke ") &&
				!strings.Contains(cOnlyFn.raw, "landingpad") &&
				!strings.Contains(cOnlyFn.raw, "ehBridgeCatchNative"),
			"!HasCCallback C-only calls must emit 0 invoke/landingpad/ehBridgeCatchNative")
		add("eh_retflag_cpp_bridge:outer_go_caller_zero_lpad",
			outerFn != nil &&
				!strings.Contains(outerFn.raw, "invoke ") &&
				!strings.Contains(outerFn.raw, "landingpad") &&
				strings.Contains(outerFn.raw, "i64 60"),
			"pure-Go outer caller of C++ boundary must remain Tier-2 Return-Flag with 0 invoke/landingpad")
		add("eh_retflag_cpp_bridge:boundary_c_call_keeps_tier3_catch",
			boundFn != nil &&
				strings.Contains(boundFn.raw, "invoke ") &&
				strings.Contains(boundFn.raw, "landingpad") &&
				strings.Contains(boundFn.raw, "runtime.ehBridgeCatchNative"),
			"GoCppBoundaryCaller must keep 0-normal-cost Tier-3 invoke + ehBridgeCatchNative ONLY at C++ boundary")
		add("eh_retflag_cpp_bridge:pure_leaf_cb_zero_guard",
			leafCB != nil &&
				strings.Contains(resolveIRFuncAttrs(cppIR, leafCB), "nounwind") &&
				!strings.Contains(leafCB.raw, "cgocallbackEnter") &&
				!strings.Contains(leafCB.raw, "ehBridgeRaiseNative") &&
				!strings.Contains(leafCB.raw, "i64 60"),
			"pure-leaf C callback must keep cbGuardZeroDirect (0 guard insns, 0 ehPending, 0 ehBridgeRaiseNative)")
		add("eh_retflag_cpp_bridge:maypanic_cb_retflag_to_tier3_raise",
			panicCB != nil &&
				strings.Contains(panicCB.raw, "i64 60") &&
				strings.Contains(panicCB.raw, "runtime.ehTakeUnwind") &&
				strings.Contains(panicCB.raw, "runtime.ehBridgePrepareNative") &&
				strings.Contains(panicCB.raw, "runtime.cgocallbackUnwind") &&
				strings.Contains(panicCB.raw, "runtime.ehBridgeRaiseNative") &&
				!strings.Contains(panicCB.raw, "landingpad") &&
				!strings.Contains(panicCB.raw, "resume "),
			"MayPanic C callback must check %tls+60 and call ehTakeUnwind -> ehBridgePrepareNative -> cgocallbackUnwind -> ehBridgeRaiseNative with 0 landingpad")

		snap := "; LLGo Canonical Normalized LLVM IR Snapshot (target: linux/amd64, -O2)\n" +
			"; Regenerate intentionally with: go test ./internal/irgate -run TestEHRetFlagSnapshots -update-ir-snapshots\n\n" +
			"; --- Module A: !HasCCallback C-only call (0 invoke / 0 landingpad) ---\n\n" +
			buildEHRetFlagSection(cOnlyIR, cOnlyMod, []string{
				"main.COnlyWithDefer",
			}) +
			"; --- Module B: HasCCallback Tier-3 C++ boundary & callbacks ---\n\n" +
			buildEHRetFlagSection(cppIR, cppMod, []string{
				"main.GoOuterPureCaller",
				"main.GoCppBoundaryCaller",
				"main.GoPureLeafCB$ctram.cdecl",
				"main.GoMayPanicCB$ctram.cdecl",
			})
		assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "eh_retflag_cpp_bridge.ir.snap"), snap)
		enforceIRRatchet(t, "EH RetFlag: cpp_bridge", checks, nil)
	})

	t.Run("eh_retflag_fault_b1", func(t *testing.T) {
		t.Parallel()
		noFaultDir := t.TempDir()
		writeTestFile(t, noFaultDir, "go.mod", "module example.com/ehnofault\n\ngo 1.24\n")
		writeTestFile(t, noFaultDir, "main.go", ehRetFlagNoFaultSrc)
		noFaultArts := env.inspectO2(t, noFaultDir)
		noFaultVerifyErr := verifyArtifactsParallel(env.clangPath, noFaultArts)
		noFaultIR := noFaultArts["main"].IR
		noFaultMod := parseIRModule(noFaultIR)

		faultDir := t.TempDir()
		writeTestFile(t, faultDir, "go.mod", "module example.com/ehfaultb1\n\ngo 1.24\n")
		writeTestFile(t, faultDir, "main.go", ehRetFlagFaultB1Src)
		faultArts := env.inspectO2(t, faultDir)
		faultVerifyErr := verifyArtifactsParallel(env.clangPath, faultArts)
		faultIR := faultArts["main"].IR
		faultMod := parseIRModule(faultIR)

		poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"noFault": noFaultMod, "fault": faultMod})

		nfDefer := noFaultMod.funcs["main.DeferNoFault"]
		fLeaf := faultMod.funcs["main.LeafReadFault"]
		fDefer := faultMod.funcs["main.DeferWithFault"]

		var checks []irCheckResult
		add := func(id string, passed bool, detail string) {
			checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
		}
		add("eh_retflag_fault_b1:opt_verify_no_fault_O2", noFaultVerifyErr == nil, fmt.Sprintf("%v", noFaultVerifyErr))
		add("eh_retflag_fault_b1:opt_verify_fault_O2", faultVerifyErr == nil, fmt.Sprintf("%v", faultVerifyErr))
		add("eh_retflag_fault_b1:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))
		add("eh_retflag_fault_b1:no_fault_zero_uwtable_async_and_zero_lpad",
			nfDefer != nil &&
				!strings.Contains(resolveIRFuncAttrs(noFaultIR, nfDefer), "uwtable(async)") &&
				!strings.Contains(nfDefer.raw, "invoke ") &&
				!strings.Contains(nfDefer.raw, "landingpad") &&
				!strings.Contains(nfDefer.raw, "ehFaultAnchor") &&
				!strings.Contains(nfDefer.raw, "setjmp"),
			"!HasPanicOnFault defer frame must have 0 uwtable(async), 0 fault LP, 0 ehFaultAnchor, 0 setjmp")
		add("eh_retflag_fault_b1:fault_non_defer_leaf_uwtable_async_zero_lpad",
			fLeaf != nil &&
				strings.Contains(resolveIRFuncAttrs(faultIR, fLeaf), "uwtable(async)") &&
				!strings.Contains(fLeaf.raw, "invoke ") &&
				!strings.Contains(fLeaf.raw, "landingpad") &&
				!strings.Contains(fLeaf.raw, "ehFaultAnchor") &&
				!strings.Contains(fLeaf.raw, "setjmp"),
			"HasPanicOnFault non-defer frame must carry uwtable(async) with 0 invoke/landingpad/setjmp")
		add("eh_retflag_fault_b1:fault_defer_single_fault_lp_zero_setjmp",
			fDefer != nil &&
				strings.Contains(resolveIRFuncAttrs(faultIR, fDefer), "uwtable(async)") &&
				!strings.Contains(resolveIRFuncAttrs(faultIR, fDefer), "returns_twice") &&
				strings.Count(fDefer.raw, "landingpad") == 1 &&
				strings.Count(fDefer.raw, "invoke ") == 1 &&
				strings.Contains(fDefer.raw, "runtime.ehFaultAnchor") &&
				strings.Contains(fDefer.raw, "runtime.ehResumeFaultOrSetUnwind") &&
				strings.Contains(fDefer.raw, "i64 60") &&
				!strings.Contains(fDefer.raw, "setjmp") &&
				!strings.Contains(fDefer.raw, "sigsetjmp"),
			"HasPanicOnFault defer frame must have uwtable(async), exactly 1 fault-only LP via ehFaultAnchor, Tier-2 %tls+60 for normal panics, and 0 setjmp/returns_twice")

		snap := "; LLGo Canonical Normalized LLVM IR Snapshot (target: linux/amd64, -O2)\n" +
			"; Regenerate intentionally with: go test ./internal/irgate -run TestEHRetFlagSnapshots -update-ir-snapshots\n\n" +
			"; --- Module A: !HasPanicOnFault (0 uwtable(async) / 0 fault LP) ---\n\n" +
			buildEHRetFlagSection(noFaultIR, noFaultMod, []string{
				"main.DeferNoFault",
			}) +
			"; --- Module B: HasPanicOnFault (Decision B1: uwtable(async) + single fault-only LP, 0 setjmp) ---\n\n" +
			buildEHRetFlagSection(faultIR, faultMod, []string{
				"main.LeafReadFault",
				"main.DeferWithFault",
			})
		assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "eh_retflag_fault_b1.ir.snap"), snap)
		enforceIRRatchet(t, "EH RetFlag: fault_b1", checks, nil)
	})
}
