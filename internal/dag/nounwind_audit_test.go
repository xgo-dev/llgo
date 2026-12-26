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

const builtinPanicSink = "<builtin:panic>"

// unwindSinks enumerates runtime functions and builtins that initiate DWARF EH
// unwinding (as opposed to fatal aborts via rtFatalWrite + osExit).
var unwindSinks = map[string]bool{
	builtinPanicSink:                  true,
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

	auditSets := []struct {
		name string
		syms []string
	}{
		{"lower.NoUnwindRuntimeCalls", lower.NoUnwindRuntimeCalls()},
		{"goir.NonPanicRuntimeSyms", goir.NonPanicRuntimeSyms()},
		{"lower.DirectFlagNoUnwindCalls", directLowerSyms},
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

func safeLeaf() int { return 42 }
`
		g, err := buildRuntimeCallGraph([]auditSourceFile{{pkgPath: "runtime", name: "synth.go", src: []byte(synthSrc)}})
		if err != nil {
			t.Fatalf("buildRuntimeCallGraph(synth): %v", err)
		}
		for _, tc := range []struct{ sym, wantSink string }{
			{"runtime.directBuiltinPanic", builtinPanicSink},
			{"runtime.transitiveHelper", "runtime.rtRuntimeErrorPanic"},
			{"runtime.aliasedPanic", "runtime.gopanic"},
		} {
			path := g.findUnwindPath(tc.sym)
			if len(path) == 0 || path[len(path)-1] != tc.wantSink {
				t.Fatalf("mutant %s: got path=%v, want terminal sink %s", tc.sym, path, tc.wantSink)
			}
		}
		if path := g.findUnwindPath("runtime.safeLeaf"); len(path) != 0 {
			t.Fatalf("safeLeaf falsely flagged: %v", path)
		}
	})
}
