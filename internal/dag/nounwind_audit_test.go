package dag_test

import (
	"fmt"
	"runtime"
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
	implicitUnsafeSliceSink  = "<implicit:unsafe.Slice>"
	implicitUnsafeStringSink = "<implicit:unsafe.String>"
	implicitSliceToArraySink = "<implicit:slice-to-array>"
	implicitBoundsCheckSink  = "<implicit:bounds-check>"
)

// unwindSinks enumerates runtime functions, builtins, unresolved indirect
// calls, and compiler-generated implicit panic operations that can initiate
// DWARF EH unwinding (as opposed to fatal aborts via rtFatalWrite + osExit).
var unwindSinks = map[string]bool{
	builtinPanicSink:                  true,
	indirectCallSink:                  true,
	implicitStringConcatSink:          true,
	implicitStringToRuneSink:          true,
	implicitRuneToStringSink:          true,
	implicitIntDivSink:                true,
	implicitSignedShiftSink:           true,
	implicitTypeAssertSink:            true,
	implicitMakeSink:                  true,
	implicitAppendSink:                true,
	implicitCloseSink:                 true,
	implicitChanSendSink:              true,
	implicitMapAssignSink:             true,
	implicitUnsafeSliceSink:           true,
	implicitUnsafeStringSink:          true,
	implicitSliceToArraySink:          true,
	implicitBoundsCheckSink:           true,
	"runtime.gopanic":                 true,
	"runtime.rtRuntimeErrorPanic":     true,
	"runtime.ehRaisePanicVal":         true,
	"runtime.ehRaiseGoexit":           true,
	"runtime.ehRethrow":               true,
	"runtime.unwindForcedUnwind":      true,
	"C._Unwind_ForcedUnwind":          true,
	"C._Unwind_RaiseException":        true,
	"C._Unwind_Resume":                true,
	"runtime.checkNil":                true,
	"runtime.checkBounds":             true,
	"runtime.checkSliceBounds":        true,
	"runtime.panicBoundsCode":         true,
	"runtime.panicdivide":             true,
	"runtime.panicshift":              true,
	"runtime.panicSliceConvert":       true,
	"runtime.panicunsafeslicelen":     true,
	"runtime.panicunsafeslicenilptr":  true,
	"runtime.panicunsafestringlen":    true,
	"runtime.panicunsafestringnilptr": true,
	"runtime.rtPanicSendClosed":       true,
	"runtime.rtPanicCloseNil":         true,
	"runtime.rtPanicCloseClosed":      true,
	"runtime.rtPanicMakeChanSize":     true,
	"runtime.rtPanicTypeAssertion":    true,
	"runtime.rtPanicAssertIface":      true,
	"runtime.rtPanicWrap":             true,
	"runtime.rtPanicFault":            true,
	"runtime.panicUncomparable":       true,
	"runtime.panicUnhashable":         true,
	"runtime.Goexit":                  true,
}

func auditNoUnwindListAgainstConfig(t *testing.T, label string, cfg overlay.Config, syms []string) ([]string, map[string]bool) {
	t.Helper()
	ps, err := overlay.Resolve("runtime", cfg)
	if err != nil {
		t.Fatalf("overlay.Resolve(%s): %v", label, err)
	}
	sources := make([]auditSourceFile, 0, len(ps.Sources)+16)
	for _, sf := range ps.Sources {
		sources = append(sources, auditSourceFile{pkgPath: "runtime", name: sf.Name, src: sf.Src})
	}
	if !ps.Freestanding && cfg.GOROOT != "" {
		sources = append(sources, loadGOROOTPkgSources(t, cfg.GOROOT, "internal/abi", cfg.Target, ps.GoMinor)...)
		sources = append(sources, loadGOROOTPkgSources(t, cfg.GOROOT, "internal/runtime/maps", cfg.Target, ps.GoMinor)...)
	}
	g, err := buildRuntimeCallGraph(sources)
	if err != nil {
		t.Fatalf("buildRuntimeCallGraph(%s): %v", label, err)
	}
	var violations []string
	seen := make(map[string]bool, len(syms))
	for _, sym := range syms {
		if !strings.HasPrefix(sym, "runtime.") && !strings.HasPrefix(sym, "__llgo_") {
			continue
		}
		if g.declared[sym] {
			seen[sym] = true
		}
		if path := g.findUnwindPath(sym); len(path) > 0 {
			violations = append(violations, fmt.Sprintf("[%s] %s reaches unwind sink: %s", label, sym, strings.Join(path, " -> ")))
		}
	}
	return violations, seen
}

// TestFormalNoUnwindRuntimeAudit parses the real Go AST of every resolved
// runtime overlay configuration (plus GOROOT internal/runtime/maps for hosted
// targets), builds the static call graph including //go:linkname bridges and
// method calls, and verifies that ZERO symbols in lower.NoUnwindRuntimeCalls(),
// goir.NonPanicRuntimeSyms(), or direct FlagNoUnwind runtime call sites in
// internal/lower can transitively reach any panic or DWARF EH unwind sink.
func TestFormalNoUnwindRuntimeAudit(t *testing.T) {
	goroot := runtime.GOROOT()
	const goMinor = 27
	cases := []struct {
		name string
		cfg  overlay.Config
	}{
		{"linux/amd64", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"linux/amd64+san", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless", Sanitizer: true}},
		{"linux/arm64", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "arm64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"darwin/arm64", overlay.Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"darwin/amd64", overlay.Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"windows/amd64", overlay.Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, GOROOT: goroot, GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless"}},
		{"wasip1/wasm+freestanding", overlay.Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, GoMinor: goMinor, Freestanding: true, GCProfile: "compact", Scheduler: "cooperative"}},
		{"baremetal/arm+freestanding", overlay.Config{Target: &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}, GoMinor: goMinor, Freestanding: true, GCProfile: "none", Scheduler: "none"}},
	}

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

	for _, aset := range auditSets {
		if len(aset.syms) == 0 {
			t.Fatalf("%s returned empty symbol list", aset.name)
		}
		seenAny := make(map[string]bool, len(aset.syms))
		var allViolations []string
		for _, tc := range cases {
			viols, seen := auditNoUnwindListAgainstConfig(t, tc.name, tc.cfg, aset.syms)
			allViolations = append(allViolations, viols...)
			for s := range seen {
				seenAny[s] = true
			}
		}
		for _, sym := range aset.syms {
			if (strings.HasPrefix(sym, "runtime.") || strings.HasPrefix(sym, "__llgo_")) && !seenAny[sym] {
				t.Errorf("%s: symbol %q was never declared in any resolved runtime overlay (stale entry)", aset.name, sym)
			}
		}
		for _, v := range allViolations {
			t.Errorf("%s violation: %s", aset.name, v)
		}
		t.Logf("%s audited %d symbols across %d configs: %d violations", aset.name, len(aset.syms), len(cases), len(allViolations))
	}

	t.Run("NegativeSelfTest_RealPanickingOverlayHelpers", func(t *testing.T) {
		cfg := overlay.Config{
			Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, GOROOT: goroot,
			GoMinor: goMinor, GCProfile: "precise", Scheduler: "stackless",
		}
		want := []struct {
			sym      string
			wantSink string
		}{
			{"runtime.concatstrings", "runtime.rtRuntimeErrorPanic"},
			{"runtime.stringtoslicerune", "runtime.rtRuntimeErrorPanic"},
			{"runtime.slicerunetostring", "runtime.rtRuntimeErrorPanic"},
			{"runtime.makeslice", "runtime.rtRuntimeErrorPanic"},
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
		viols, _ := auditNoUnwindListAgainstConfig(t, "negative-real", cfg, injected)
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
		const synthSrc = `package runtime

import "unsafe"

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

func implicitConcat(a, b string) string {
	return a + b
}

func implicitToRunes(s string) []rune {
	return []rune(s)
}

func implicitFromRunes(rs []rune) string {
	return string(rs)
}

func implicitDiv(a, b int) int {
	return a / b
}

func implicitSignedShift(a, n int) int {
	return a << n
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

func safeLeaf() int { return 42 }

func safeConstDiv(a int) int { return a / 10 }

func safeUnsignedShift(a int, n uint) int { return a << n }

func safeCommaOK(x any) (int, bool) {
	v, ok := x.(int)
	return v, ok
}

//go:nosplit
func safeNoSplitIndex(s []byte, i int) byte {
	return s[i]
}

func safeCatchBoundary(fn func()) {
	defer ehCatchGoexit()
	fn()
}
`
		g, err := buildRuntimeCallGraph([]auditSourceFile{{pkgPath: "runtime", name: "synth.go", src: []byte(synthSrc)}})
		if err != nil {
			t.Fatalf("buildRuntimeCallGraph(synth): %v", err)
		}
		for _, tc := range []struct{ sym, wantSink string }{
			{"runtime.directBuiltinPanic", builtinPanicSink},
			{"runtime.transitiveHelper", "runtime.rtRuntimeErrorPanic"},
			{"runtime.aliasedPanic", "runtime.gopanic"},
			{"runtime.indirectParamCall", indirectCallSink},
			{"runtime.indirectLocalCall", indirectCallSink},
			{"runtime.indirectFieldCall", indirectCallSink},
			{"runtime.indirectSliceCall", indirectCallSink},
			{"runtime.implicitConcat", implicitStringConcatSink},
			{"runtime.implicitToRunes", implicitStringToRuneSink},
			{"runtime.implicitFromRunes", implicitRuneToStringSink},
			{"runtime.implicitDiv", implicitIntDivSink},
			{"runtime.implicitSignedShift", implicitSignedShiftSink},
			{"runtime.implicitTypeAssert", implicitTypeAssertSink},
			{"runtime.implicitMake", implicitMakeSink},
			{"runtime.implicitUnsafeString", implicitUnsafeStringSink},
			{"runtime.implicitSliceIndex", implicitBoundsCheckSink},
		} {
			path := g.findUnwindPath(tc.sym)
			if len(path) == 0 || path[len(path)-1] != tc.wantSink {
				t.Fatalf("mutant %s: got path=%v, want terminal sink %s", tc.sym, path, tc.wantSink)
			}
		}
		for _, safeSym := range []string{
			"runtime.safeLeaf",
			"runtime.safeConstDiv",
			"runtime.safeUnsignedShift",
			"runtime.safeCommaOK",
			"runtime.safeNoSplitIndex",
			"runtime.safeCatchBoundary",
		} {
			if path := g.findUnwindPath(safeSym); len(path) != 0 {
				t.Fatalf("%s falsely flagged: %v", safeSym, path)
			}
		}
	})
}
