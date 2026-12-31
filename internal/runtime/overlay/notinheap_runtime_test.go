package overlay_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
)

// TestRuntimeUnmanagedStructsAdoptNotInHeap verifies that the five unmanaged
// osAllocPages runtime structs (pollDesc, gcSpan, cframeSlab, cframeLargeNode,
// mState) carry NotInHeap semantics across both full GOROOT and freestanding
// builds, with mState.cState pinned at offset 0, *T pointer-free, and gMainM
// still tracked as ExplicitScanner due to its outgoing Go-heap fields.
func TestRuntimeUnmanagedStructsAdoptNotInHeap(t *testing.T) {
	t.Parallel()
	spec := resolveSpec(t, "linux", "amd64")

	for _, tc := range []struct {
		name string
		cfg  runtimePipelineConfig
	}{
		{name: "full_goroot", cfg: fullOpenWorldConfig(backend.OptO2)},
		{name: "freestanding", cfg: freestandingClosedO2Config()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fe := getSharedRuntimeFrontend(t, spec, tc.cfg)
			pkg := fe.goPkg

			findNamed := func(name string) goir.Type {
				t.Helper()
				for i := range pkg.NumTypes() {
					tp := pkg.Type(goir.TypeID(i))
					if tp.Name() == name {
						return tp
					}
				}
				t.Fatalf("%s: missing GoIR type %s", tc.name, name)
				return goir.Type{}
			}
			findPtrTo := func(name string) goir.Type {
				t.Helper()
				for i := range pkg.NumTypes() {
					tp := pkg.Type(goir.TypeID(i))
					if tp.Kind() == goir.TypePointer && tp.Elem().Name() == name {
						return tp
					}
				}
				t.Fatalf("%s: missing GoIR pointer type *%s", tc.name, name)
				return goir.Type{}
			}

			for _, name := range []string{
				"runtime.pollDesc",
				"runtime.gcSpan",
				"runtime.cframeSlab",
				"runtime.cframeLargeNode",
				"runtime.mState",
			} {
				st := findNamed(name)
				if !st.IsNotInHeap() {
					t.Errorf("%s: %s.IsNotInHeap() = false, want true", tc.name, name)
				}
				pt := findPtrTo(name)
				if pt.HasPointers() {
					t.Errorf("%s: (*%s).HasPointers() = true, want false", tc.name, name)
				}
			}

			mT := findNamed("runtime.mState")
			if !mT.HasPointers() {
				t.Errorf("%s: runtime.mState.HasPointers() = false, want true (outgoing Go-heap fields)", tc.name)
			}
			foundCState := false
			for i := range mT.NumFields() {
				if f := mT.Field(i); f.Name == "cState" {
					foundCState = true
					if f.Offset != 0 {
						t.Errorf("%s: runtime.mState.cState offset = %d, want 0", tc.name, f.Offset)
					}
				}
			}
			if !foundCState {
				t.Errorf("%s: runtime.mState missing cState field", tc.name)
			}

			// Confirm gMainM remains a pointer-bearing global classified as ExplicitScanner.
			foundMainM := false
			for _, sym := range collectMutablePointerGlobals(pkg) {
				if sym == "runtime.gMainM" {
					foundMainM = true
					break
				}
			}
			if !foundMainM {
				t.Errorf("%s: runtime.gMainM missing from mutable pointer-bearing globals", tc.name)
			}
			entry, ok := lower.RuntimeGCRootRegistry()["runtime.gMainM"]
			if !ok || entry.Class != lower.RuntimeGCRootExplicitScanner {
				t.Errorf("%s: runtime.gMainM registry entry = (%+v, %v), want ExplicitScanner", tc.name, entry, ok)
			}
		})
	}
}
