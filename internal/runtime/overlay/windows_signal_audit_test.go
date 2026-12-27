package overlay_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestWindowsSignalOverlaySelectionAndSwiftSelfSafety(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64", "386"} {
		spec := resolveSpec(t, "windows", arch)
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:       spec,
			GoMinor:      27,
			Freestanding: false,
		})
		if err != nil {
			t.Fatalf("Resolve(windows/%s): %v", arch, err)
		}
		var names []string
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
		}
		wantHelper := "signal_windows_64.go"
		forbidHelper := "signal_windows_386.go"
		if arch == "386" {
			wantHelper = "signal_windows_386.go"
			forbidHelper = "signal_windows_64.go"
		}
		for _, want := range []string{"signal_windows.go", wantHelper} {
			if !slices.Contains(names, want) {
				t.Fatalf("windows/%s missing %s in %v", arch, want, names)
			}
		}
		for _, forbid := range []string{"signal_other.go", "signal_unix.go", forbidHelper} {
			if slices.Contains(names, forbid) {
				t.Fatalf("windows/%s must not include %s", arch, forbid)
			}
		}
	}

	// Verify compiled Windows/amd64 runtime.rtSigHandler keeps a raw 1-arg Win32
	// signature (no swiftself parameter) and never touches runtime.gTLS.
	cgu := getSharedRuntimePipeline(t, resolveSpec(t, "windows", "amd64"), fullClosedO2Config()).cgu
	sigFn := cgu.Func("runtime.rtSigHandler")
	if sigFn == nil {
		t.Fatal("windows/amd64 runtime missing runtime.rtSigHandler")
	}
	if len(sigFn.Spec.Sig.Params) != 1 {
		t.Fatalf("windows/amd64 runtime.rtSigHandler params = %+v, want 1 (ctrlType uint32)", sigFn.Spec.Sig.Params)
	}
	if sigFn.Spec.Sig.Params[0].IsSwiftSelf() {
		t.Fatalf("windows/amd64 runtime.rtSigHandler must not carry swiftself param: %+v", sigFn.Spec.Sig.Params)
	}
	for bi := range sigFn.NumBlocks() {
		b := sigFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if strings.Contains(v.AuxSym, "gTLS") || strings.Contains(v.AuxSym, "tlsPtr") {
				t.Fatalf("windows/amd64 runtime.rtSigHandler must not reference TLS (found %s)", v.AuxSym)
			}
		}
	}
}
