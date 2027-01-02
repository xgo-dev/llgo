package overlay_test

import (
	"fmt"
	"go/ast"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func auditNetpollBatchDemandPruning(sources map[string]string) []string {
	idx, err := parseHookAuditSources(sources)
	if err != nil {
		return []string{err.Error()}
	}
	var errs []string
	forbiddenCalls := map[string]string{
		"netpollPollDispatch":   "rtInvokeNetpollPollDispatchHook",
		"rtNextTimerDeadlineNs": "rtInvokeNextTimerDeadlineHook",
		"rtTimersPoll":          "rtInvokeTimersPollHook",
		"netpollSpinNonBlock":   "rtInvokeNetpollSpinNonBlockHook",
	}
	for name, fn := range idx.funcs {
		if idx.files[name] != "netpoll_batch.go" || fn == nil || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee := hookCallName(ce.Fun)
			if hook, bad := forbiddenCalls[callee]; bad {
				errs = append(errs, fmt.Sprintf("netpoll_batch.go:%s directly calls %s (must invoke %s so optional subsystems dead-strip)", name, callee, hook))
			}
			return true
		})
	}
	return errs
}

// TestDemandPruningInvariants enforces two binary-size hygiene invariants:
//  1. netpoll_batch.go routes all optional netpoll/timer/worker-spin calls
//     through demand hooks instead of eager direct references.
//  2. Non-freestanding WebAssembly targets resolve pclntab_wasm.go and never
//     compile the native compact PCLN decoder, Huffman tables, or panic rings.
func TestDemandPruningInvariants(t *testing.T) {
	t.Parallel()
	hostedTargets := []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"darwin", "amd64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"windows", "amd64"},
		{"wasip1", "wasm"},
		{"js", "wasm"},
	}
	for _, tc := range hostedTargets {
		t.Run("netpoll_batch/"+tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			sources := resolveOverlaySources(t, overlay.Config{
				Target:    &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
				GoMinor:   27,
				GCProfile: "precise",
				Scheduler: "stackless",
			})
			if errs := auditNetpollBatchDemandPruning(sources); len(errs) > 0 {
				t.Fatalf("%s/%s demand-pruning violations:\n  %s",
					tc.goos, tc.goarch, strings.Join(errs, "\n  "))
			}
		})
	}

	// Verify WebAssembly excludes native PCLN decoder/tables/external/panic files.
	forbiddenWasmPCLN := []string{
		"pclntab.go",
		"pclntab_decode.go",
		"pclntab_tables.go",
		"pclntab_sym.go",
		"pclntab_external.go",
		"pclntab_external_validate.go",
		"pclntab_external_other.go",
		"pclntab_panic.go",
	}
	for _, goos := range []string{"wasip1", "js"} {
		t.Run("wasm_pcln/"+goos, func(t *testing.T) {
			t.Parallel()
			sources := resolveOverlaySources(t, overlay.Config{
				Target:    &target.Spec{GOOS: goos, GOARCH: "wasm"},
				GOROOT:    runtime.GOROOT(),
				GoMinor:   27,
				GCProfile: "linear",
				Scheduler: "cooperative",
			})
			if _, ok := sources["pclntab_wasm.go"]; !ok {
				t.Fatalf("%s/wasm missing pclntab_wasm.go", goos)
			}
			for _, f := range forbiddenWasmPCLN {
				if _, present := sources[f]; present {
					t.Errorf("%s/wasm unexpectedly compiled native PCLN file %s", goos, f)
				}
			}
			if _, err := parseHookAuditSources(sources); err != nil {
				t.Fatalf("parse %s/wasm overlay: %v", goos, err)
			}
		})
	}

	// Synthetic-AST negative mutant proving direct netpollPollDispatch regression fails.
	base := resolveOverlaySources(t, overlay.Config{
		Target:    &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		GoMinor:   27,
		GCProfile: "precise",
		Scheduler: "stackless",
	})
	mut := make(map[string]string, len(base))
	for k, v := range base {
		mut[k] = v
	}
	const oldCall = "rtInvokeNetpollPollDispatchHook(delayNs, rtCurrentM(), false)"
	const badCall = "netpollPollDispatch(delayNs, rtCurrentM(), false)"
	if !strings.Contains(mut["netpoll_batch.go"], oldCall) {
		t.Fatalf("mutant setup failed: netpoll_batch.go missing %q", oldCall)
	}
	mut["netpoll_batch.go"] = strings.Replace(mut["netpoll_batch.go"], oldCall, badCall, 1)
	errs := auditNetpollBatchDemandPruning(mut)
	if !slices.ContainsFunc(errs, func(s string) bool { return strings.Contains(s, "netpollPollDispatch") }) {
		t.Fatalf("synthetic mutant was not caught: got %v", errs)
	}
}
