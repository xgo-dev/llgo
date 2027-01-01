package audit_test

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

const (
	builtinPanicSink         = "<builtin:panic>"
	indirectCallSink         = "<indirect-call>"
	unresolvedImportCallSink = "<unresolved-import-call>"
	implicitStringConcatSink = "<implicit:string-concat>"
	implicitStringToRuneSink = "<implicit:stringtoslicerune>"
	implicitRuneToStringSink = "<implicit:slicerunetostring>"
	implicitIntDivSink       = "<implicit:int-div>"
	implicitSignedShiftSink  = "<implicit:signed-shift>"
	implicitTypeAssertSink   = "<implicit:type-assert>"
	implicitMakeSink         = "<implicit:make>"
	implicitAppendSink       = "<implicit:append>"
	implicitCloseSink        = "<implicit:close>"
	implicitChanSendSink     = "<implicit:chan-send>"
	implicitMapAssignSink    = "<implicit:map-assign>"
	implicitMapDeleteSink    = "<implicit:map-delete>"
	implicitMapClearSink     = "<implicit:map-clear>"
	implicitUnsafeSliceSink  = "<implicit:unsafe.Slice>"
	implicitUnsafeStringSink = "<implicit:unsafe.String>"
	implicitSliceToArraySink = "<implicit:slice-to-array>"
	implicitBoundsCheckSink  = "<implicit:bounds-check>"
)

// unwindSinks enumerates runtime functions, builtins, unresolved indirect or
// imported calls, and compiler-generated implicit panic operations that can
// initiate DWARF EH unwinding (as opposed to fatal aborts via rtFatalWrite + osExit).
var unwindSinks = map[string]bool{
	builtinPanicSink:                   true,
	indirectCallSink:                   true,
	unresolvedImportCallSink:           true,
	implicitStringConcatSink:           true,
	implicitStringToRuneSink:           true,
	implicitRuneToStringSink:           true,
	implicitIntDivSink:                 true,
	implicitSignedShiftSink:            true,
	implicitTypeAssertSink:             true,
	implicitMakeSink:                   true,
	implicitAppendSink:                 true,
	implicitCloseSink:                  true,
	implicitChanSendSink:               true,
	implicitMapAssignSink:              true,
	implicitMapDeleteSink:              true,
	implicitMapClearSink:               true,
	implicitUnsafeSliceSink:            true,
	implicitUnsafeStringSink:           true,
	implicitSliceToArraySink:           true,
	implicitBoundsCheckSink:            true,
	"runtime.gopanic":                  true,
	"runtime.rtRuntimeErrorPanic":      true,
	"runtime.rtRangeFuncPanic":         true,
	"runtime.ehRaisePanicVal":          true,
	"runtime.ehRaiseGoexit":            true,
	"runtime.ehRethrow":                true,
	"runtime.ehBridgeRaiseNative":      true,
	"runtime.ehBridgeResumeFault":      true,
	"runtime.ehResumeFaultOrSetUnwind": true,
	"runtime.ehFaultAnchor":            true,
	"runtime.unwindRaiseException":     true,
	"runtime.unwindForcedUnwind":       true,
	"runtime.unwindResume":             true,
	"C._Unwind_ForcedUnwind":           true,
	"C._Unwind_RaiseException":         true,
	"C._Unwind_Resume":                 true,
	"runtime.checkNil":                 true,
	"runtime.panicNil":                 true,
	"runtime.checkBounds":              true,
	"runtime.checkSliceBounds":         true,
	"runtime.panicBoundsCode":          true,
	"runtime.panicdivide":              true,
	"runtime.panicoverflow":            true,
	"runtime.panicshift":               true,
	"runtime.panicSliceConvert":        true,
	"runtime.panicunsafeslicelen":      true,
	"runtime.panicunsafeslicenilptr":   true,
	"runtime.panicunsafestringlen":     true,
	"runtime.panicunsafestringnilptr":  true,
	"runtime.rtPanicSendClosed":        true,
	"runtime.rtPanicCloseNil":          true,
	"runtime.rtPanicCloseClosed":       true,
	"runtime.rtPanicMakeChanSize":      true,
	"runtime.rtPanicTypeAssertion":     true,
	"runtime.rtPanicAssertIface":       true,
	"runtime.rtPanicWrap":              true,
	"runtime.rtPanicFault":             true,
	"runtime.panicUncomparable":        true,
	"runtime.panicUnhashable":          true,
	"runtime.Goexit":                   true,
}

type builtConfigGraph struct {
	label        string
	freestanding bool
	g            *runtimeCallGraph
}

func buildConfigCallGraph(t *testing.T, label string, cfg overlay.Config) builtConfigGraph {
	t.Helper()
	ps, err := overlay.Resolve("runtime", cfg)
	if err != nil {
		t.Fatalf("overlay.Resolve(%s): %v", label, err)
	}
	sources := make([]auditSourceFile, 0, len(ps.Sources)+48)
	for _, sf := range ps.Sources {
		sources = append(sources, auditSourceFile{pkgPath: "runtime", name: sf.Name, src: sf.Src})
	}
	if !ps.Freestanding && cfg.GOROOT != "" {
		for _, stdPkg := range []string{
			"internal/abi",
			"internal/runtime/maps",
			"internal/runtime/sys",
			"internal/runtime/math",
			"internal/race",
			"internal/asan",
			"internal/msan",
			"internal/chacha8rand",
			"internal/cpu",
			"internal/goarch",
			"internal/goexperiment",
			"math/bits",
		} {
			sources = append(sources, loadGOROOTPkgSources(t, cfg.GOROOT, stdPkg, cfg.Target, ps.GoMinor)...)
		}
	}
	g, err := buildRuntimeCallGraph(sources)
	if err != nil {
		t.Fatalf("buildRuntimeCallGraph(%s): %v", label, err)
	}
	return builtConfigGraph{label: label, freestanding: ps.Freestanding, g: g}
}

func auditNoUnwindListAgainstGraph(
	bg builtConfigGraph,
	syms []string,
	intrinsics map[string]string,
) (violations []string, seen map[string]bool, missingBodies []string) {
	seen = make(map[string]bool, len(syms))
	for _, sym := range syms {
		auditTarget := sym
		if mapped, ok := intrinsics[sym]; ok {
			seen[sym] = true
			if mapped == "" {
				// Pure inline IR intrinsic (e.g. crypto/internal/constanttime.boolToUint8 -> OpZExt).
				continue
			}
			auditTarget = mapped
		}
		if bg.g.declared[auditTarget] {
			seen[sym] = true
		}
		if !bg.freestanding && bg.g.declared[auditTarget] && !bg.g.hasDefinedBody(auditTarget) {
			missingBodies = append(missingBodies, fmt.Sprintf("[%s] %s declared without a resolved Go body", bg.label, sym))
		}
		if path := bg.g.findUnwindPath(auditTarget); len(path) > 0 {
			violations = append(violations, fmt.Sprintf("[%s] %s reaches unwind sink: %s", bg.label, sym, strings.Join(path, " -> ")))
		}
	}
	return violations, seen, missingBodies
}

// TestFormalNoUnwindRuntimeAudit parses the real Go AST of every resolved
// runtime overlay configuration (plus GOROOT internal/runtime/maps and its
// companion internal packages for hosted targets), builds the static call graph
// including 1-arg and 2-arg //go:linkname bridges, method calls, closure
// literals, unresolved indirect/imported calls, and compiler-generated implicit
// panic operations, and verifies that ZERO symbols in:
//   - lower.NoUnwindRuntimeCalls()
//   - goir.NonPanicRuntimeSyms() (including non-runtime intrinsic contracts)
//   - direct FlagNoUnwind runtime call sites across internal/lower/...
//   - finalized LIR OpCall FlagNoUnwind sites emitted by the real frontend ->
//     goir -> ipa -> lower pipeline
//
// can transitively reach any panic or DWARF EH unwind sink or pass vacuously
// without a resolved implementation body.
func TestFormalNoUnwindRuntimeAudit(t *testing.T) {
	goroot := runtime.GOROOT()
	const goMinor = 27
	cases := []struct {
		name string
		cfg  overlay.Config
	}{
		{"linux/amd64", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"linux/amd64+mprof-pruned", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless", DisableMemProfile: true}},
		{"linux/amd64+san", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless", Sanitizer: true}},
		{"linux/arm64", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "arm64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"darwin/arm64", overlay.Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"darwin/arm64+mprof-pruned", overlay.Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless", DisableMemProfile: true}},
		{"darwin/amd64", overlay.Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"windows/amd64", overlay.Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"windows/amd64+mprof-pruned", overlay.Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless", DisableMemProfile: true}},
		{"wasip1/wasm+freestanding", overlay.Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, GoMinor: goMinor, Freestanding: true, GCProfile: "compact", Scheduler: "cooperative"}},
		{"baremetal/arm+freestanding", overlay.Config{Target: &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}, GoMinor: goMinor, Freestanding: true, GCProfile: "none", Scheduler: "none"}},
	}

	intrinsics := collectLoweredIntrinsicContracts(t)
	directLowerSyms := collectDirectLowerNoUnwindRuntimeCalls(t)
	if len(directLowerSyms) == 0 {
		t.Fatal("collectDirectLowerNoUnwindRuntimeCalls found 0 symbols")
	}
	pipelineNoUnwindSyms := collectLoweredPipelineNoUnwindCalls(t)
	if len(pipelineNoUnwindSyms) == 0 {
		t.Fatal("collectLoweredPipelineNoUnwindCalls found 0 symbols")
	}

	auditSets := []struct {
		name string
		syms []string
	}{
		{"lower.NoUnwindRuntimeCalls", lower.NoUnwindRuntimeCalls()},
		{"goir.NonPanicRuntimeSyms", goir.NonPanicRuntimeSyms()},
		{"lower.DirectFlagNoUnwindCalls", directLowerSyms},
		{"lower.RealPipelineFlagNoUnwindCalls", pipelineNoUnwindSyms},
	}

	// Build the overlay + GOROOT call graph once per config and reuse it across
	// every audit set and the real-overlay negative self-test.
	builtGraphs := make([]builtConfigGraph, len(cases))
	var darwinArm64Graph builtConfigGraph
	for i, tc := range cases {
		builtGraphs[i] = buildConfigCallGraph(t, tc.name, tc.cfg)
		if tc.name == "darwin/arm64" {
			darwinArm64Graph = builtGraphs[i]
		}
	}

	for _, aset := range auditSets {
		if len(aset.syms) == 0 {
			t.Fatalf("%s returned empty symbol list", aset.name)
		}
		seenAny := make(map[string]bool, len(aset.syms))
		var allViolations, allMissing []string
		for _, bg := range builtGraphs {
			viols, seen, missing := auditNoUnwindListAgainstGraph(bg, aset.syms, intrinsics)
			allViolations = append(allViolations, viols...)
			allMissing = append(allMissing, missing...)
			for s := range seen {
				seenAny[s] = true
			}
		}
		for _, sym := range aset.syms {
			if !seenAny[sym] {
				t.Errorf("%s: symbol %q was never resolved in any runtime overlay or verified intrinsic contract (stale/unchecked entry)", aset.name, sym)
			}
		}
		for _, m := range allMissing {
			t.Errorf("%s vacuous-pass guard: %s", aset.name, m)
		}
		for _, v := range allViolations {
			t.Errorf("%s violation: %s", aset.name, v)
		}
		t.Logf("%s audited %d symbols across %d configs: %d violations, %d missing bodies",
			aset.name, len(aset.syms), len(cases), len(allViolations), len(allMissing))
	}

	t.Run("NegativeSelfTest_RealPanickingOverlayHelpers", func(t *testing.T) {
		// Include genuinely panicking helpers (string/rune/slice overflow,
		// nil-map assignment, generic/fast map deletion, indirect trampolines)
		// plus runtime.mapclear (conservatively kept off the allowlist because
		// SwissMap's table.Clear reaches table.maxGrowthLeft -> panic).
		want := []struct {
			sym      string
			wantSink string
		}{
			{"runtime.concatstrings", "runtime.rtRuntimeErrorPanic"},
			{"runtime.stringtoslicerune", "runtime.rtRuntimeErrorPanic"},
			{"runtime.slicerunetostring", "runtime.rtRuntimeErrorPanic"},
			{"runtime.makeslice", "runtime.rtRuntimeErrorPanic"},
			{"runtime.mapassign", builtinPanicSink},
			{"runtime.mapassign_faststr", builtinPanicSink},
			{"runtime.mapclear", builtinPanicSink},
			{"runtime.makemap", "internal/runtime/maps.NewMap"},
			{"runtime.mapdelete", builtinPanicSink},
			{"runtime.mapdelete_faststr", builtinPanicSink},
			{"runtime.rtCallFuncVal0", indirectCallSink},
			{"runtime.rtCallRawFn1", indirectCallSink},
		}
		injected := make([]string, len(want))
		for i, w := range want {
			injected[i] = w.sym
		}
		viols, _, _ := auditNoUnwindListAgainstGraph(darwinArm64Graph, injected, intrinsics)
		for _, w := range want {
			found := false
			for _, v := range viols {
				if strings.Contains(v, w.sym+" reaches unwind sink:") && strings.Contains(v, w.wantSink) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected audit to catch %s -> %s, got violations=%v", w.sym, w.wantSink, viols)
			}
		}
	})

	t.Run("NegativeSelfTest_SyntheticMutants", func(t *testing.T) {
		runSyntheticNoUnwindMutantTests(t)
	})
}

func runSyntheticNoUnwindMutantTests(t *testing.T) {
	t.Helper()
	const synthSrc = `package runtime

import (
	"math/bits"
	"unsafe"
)

type cbHolder struct {
	cb func()
}

func ehCatchGoexit() {}

func directBuiltinPanic() {
	panic("boom")
}

func leafHelper() {
	rtRuntimeErrorPanic("overflow")
}

func transitiveHelper() {
	leafHelper()
}

//go:linkname linkedPanic runtime.aliasedPanic
func linkedPanic() {
	gopanic("linked")
}

func indirectParamCall(fn func()) {
	fn()
}

func indirectLocalCall(p unsafe.Pointer) {
	f := *(*func())(p)
	f()
}

func indirectFieldCall(h *cbHolder) {
	h.cb()
}

func indirectSliceCall(fns []func(), i int) {
	fns[i]()
}

func unresolvedImportCall(n uint64) uint64 {
	q, _ := bits.Div64(0, 1, n)
	return q
}

func implicitConcat(a, b string) string {
	return a + b
}

func implicitCompoundConcat(a, tail string) string {
	a += tail
	return a
}

func implicitToRunes(s string) []rune {
	return []rune(s)
}

func implicitToInt32Slice(s string) []int32 {
	return []int32(s)
}

func implicitFromRunes(rs []rune) string {
	return string(rs)
}

func implicitDiv(a, b int) int {
	return a / b
}

func implicitCompoundDiv(a, b int) int {
	a /= b
	return a
}

func implicitZeroBranchDiv(n int) int {
	if n == 0 {
		return 20 / n
	}
	return 1
}

func implicitReassignedDiv(n int) int {
	if n == 0 {
		return 0
	}
	n = n - 1
	return 20 / n
}

func implicitLoopBreakDiv(n int) int {
	for i := 0; i < 2; i++ {
		if n == 0 {
			break
		}
	}
	return 10 / n
}

func implicitRangeBreakDiv(s []int, n int) int {
	for range s {
		if n == 0 {
			break
		}
	}
	return 10 / n
}

func implicitSignedShift(a, n int) int {
	return a << n
}

func implicitCompoundShift(a, n int) int {
	a <<= n
	return a
}

func implicitTypeAssert(x any) int {
	return x.(int)
}

func implicitMake(n int) []int {
	return make([]int, n)
}

func implicitUnsafeString(p *byte, n int) string {
	return unsafe.String(p, n)
}

func implicitSliceIndex(s []byte, i int) byte {
	return s[i]
}

func implicitRuneSliceIndex(rs []rune, i int) rune {
	return rs[i]
}

func implicitArrayPtrIndex(p *[24]byte, i int) byte {
	return p[i]
}

func implicitArrayVarIndex(i int) byte {
	var a [16]byte
	return a[i]
}

func implicitShiftTooWideIndex(x uint64) byte {
	var tab [64]byte
	return tab[x>>57]
}

func implicitSignedShiftIndex(x int64) byte {
	var tab [64]byte
	return tab[x>>58]
}

func implicitMaskTooWideIndex(x uint64) byte {
	var tab [64]byte
	return tab[x&64]
}

func implicitMapDelete(m map[any]int, k any) {
	delete(m, k)
}

func implicitMapClear(m map[string]int) {
	clear(m)
}

func implicitLocalMapAssign() {
	var m map[int]int
	m[1] = 2
}

func invokedPanicClosure() {
	func() {
		panic("invoked")
	}()
}

func invokedLocalPanicClosure() {
	f := func() {
		panic("local")
	}
	f()
}

func safeLeaf() int { return 42 }

func safeConstDiv(a int) int { return a / 10 }

func safeDominatedDiv(a, n int) int {
	if n == 0 {
		return 0
	}
	return a / n
}

func safePositiveBranchDiv(a, n int) int {
	if n > 0 {
		return a / n
	}
	return 0
}

func safeUnsignedShift(a int, n uint) int { return a << n }

func safeCommaOK(x any) (int, bool) {
	v, ok := x.(int)
	return v, ok
}

func safeRuneIdentityConv(rs []rune) []rune {
	return []rune(rs)
}

func safeClearSlice(s []int) {
	clear(s)
}

func safeConstArrayIndex() byte {
	var a [8]byte
	return a[3]
}

func safeBoundedShiftIndex(x uint64) byte {
	var tab [64]byte
	return tab[(x&-x)*0x03f79d71b4ca8b09>>(64-6)]
}

func safeBoundedMaskIndex(x uint64) byte {
	var tab [64]byte
	return tab[x&63]
}

//go:nosplit
func safeNoSplitIndex(s []byte, i int) byte {
	return s[i]
}

func safeCatchBoundary(fn func()) {
	defer ehCatchGoexit()
	fn()
}

func safeReturnedPanicClosure() func() {
	return func() {
		panic("deferred-to-caller")
	}
}
`
	g, err := buildRuntimeCallGraph([]auditSourceFile{{pkgPath: "runtime", name: "synth.go", src: []byte(synthSrc)}})
	if err != nil {
		t.Fatalf("buildRuntimeCallGraph(synth): %v", err)
	}
	mutants := []struct{ sym, wantSink string }{
		{"runtime.directBuiltinPanic", builtinPanicSink},
		{"runtime.transitiveHelper", "runtime.rtRuntimeErrorPanic"},
		{"runtime.aliasedPanic", "runtime.gopanic"},
		{"runtime.indirectParamCall", indirectCallSink},
		{"runtime.indirectLocalCall", indirectCallSink},
		{"runtime.indirectFieldCall", indirectCallSink},
		{"runtime.indirectSliceCall", indirectCallSink},
		{"runtime.unresolvedImportCall", unresolvedImportCallSink},
		{"runtime.implicitConcat", implicitStringConcatSink},
		{"runtime.implicitCompoundConcat", implicitStringConcatSink},
		{"runtime.implicitToRunes", implicitStringToRuneSink},
		{"runtime.implicitToInt32Slice", implicitStringToRuneSink},
		{"runtime.implicitFromRunes", implicitRuneToStringSink},
		{"runtime.implicitDiv", implicitIntDivSink},
		{"runtime.implicitCompoundDiv", implicitIntDivSink},
		{"runtime.implicitZeroBranchDiv", implicitIntDivSink},
		{"runtime.implicitReassignedDiv", implicitIntDivSink},
		{"runtime.implicitLoopBreakDiv", implicitIntDivSink},
		{"runtime.implicitRangeBreakDiv", implicitIntDivSink},
		{"runtime.implicitSignedShift", implicitSignedShiftSink},
		{"runtime.implicitCompoundShift", implicitSignedShiftSink},
		{"runtime.implicitTypeAssert", implicitTypeAssertSink},
		{"runtime.implicitMake", implicitMakeSink},
		{"runtime.implicitUnsafeString", implicitUnsafeStringSink},
		{"runtime.implicitSliceIndex", implicitBoundsCheckSink},
		{"runtime.implicitRuneSliceIndex", implicitBoundsCheckSink},
		{"runtime.implicitArrayPtrIndex", implicitBoundsCheckSink},
		{"runtime.implicitArrayVarIndex", implicitBoundsCheckSink},
		{"runtime.implicitShiftTooWideIndex", implicitBoundsCheckSink},
		{"runtime.implicitSignedShiftIndex", implicitBoundsCheckSink},
		{"runtime.implicitMaskTooWideIndex", implicitBoundsCheckSink},
		{"runtime.implicitMapDelete", implicitMapDeleteSink},
		{"runtime.implicitMapClear", implicitMapClearSink},
		{"runtime.implicitLocalMapAssign", implicitMapAssignSink},
		{"runtime.invokedPanicClosure", builtinPanicSink},
		{"runtime.invokedLocalPanicClosure", builtinPanicSink},
	}
	for _, tc := range mutants {
		path := g.findUnwindPath(tc.sym)
		if len(path) == 0 || path[len(path)-1] != tc.wantSink {
			t.Fatalf("mutant %s: got path=%v, want terminal sink %s", tc.sym, path, tc.wantSink)
		}
	}
	safeSyms := []string{
		"runtime.safeLeaf",
		"runtime.safeConstDiv",
		"runtime.safeDominatedDiv",
		"runtime.safePositiveBranchDiv",
		"runtime.safeUnsignedShift",
		"runtime.safeCommaOK",
		"runtime.safeRuneIdentityConv",
		"runtime.safeClearSlice",
		"runtime.safeConstArrayIndex",
		"runtime.safeBoundedShiftIndex",
		"runtime.safeBoundedMaskIndex",
		"runtime.safeNoSplitIndex",
		"runtime.safeCatchBoundary",
		"runtime.safeReturnedPanicClosure",
	}
	for _, safeSym := range safeSyms {
		if path := g.findUnwindPath(safeSym); len(path) != 0 {
			t.Fatalf("%s falsely flagged: %v", safeSym, path)
		}
	}

	// Verify 1-arg //go:linkname + goexperiment.swissmap tag evaluation.
	if !matchGoBuildConstraint([]byte("//go:build goexperiment.swissmap\npackage maps\n"), "linux", "amd64", 24) {
		t.Fatal("matchGoBuildConstraint must enable goexperiment.swissmap")
	}
	if matchGoBuildConstraint([]byte("//go:build !goexperiment.swissmap\npackage maps\n"), "linux", "amd64", 24) {
		t.Fatal("matchGoBuildConstraint must disable !goexperiment.swissmap")
	}
	if !slices.Contains(lower.NoUnwindRuntimeCalls(), "runtime.mapaccess1_fast64") {
		t.Fatal("sanity check: expected runtime.mapaccess1_fast64 in lower.NoUnwindRuntimeCalls()")
	}
}
