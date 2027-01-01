package lower

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

func TestRuntimeIdleSpanCachesAreUnmanaged(t *testing.T) {
	for _, sym := range []string{
		"runtime.gcIdleSmall4K",
		"runtime.gcIdleSmall16K",
		"runtime.gcIdleSmall64K",
	} {
		entry, ok := runtimeGCRootRegistry[sym]
		if !ok {
			t.Fatalf("runtimeGCRootRegistry missing %s", sym)
		}
		if entry.Class != RuntimeGCRootUnmanaged {
			t.Fatalf("%s class = %s, want Unmanaged", sym, entry.Class)
		}
	}
}

func TestClassifyGCTrackedGlobalRejectsZeroOrInvalidClass(t *testing.T) {
	for _, tc := range []struct {
		name      string
		entry     RuntimeGCRootEntry
		wantTrack bool
		wantErr   bool
	}{
		{
			name:      "compiler",
			entry:     RuntimeGCRootEntry{Class: RuntimeGCRootCompiler, Reason: "ok"},
			wantTrack: true,
		},
		{
			name:      "explicit_scanner",
			entry:     RuntimeGCRootEntry{Class: RuntimeGCRootExplicitScanner, ScannerSym: "runtime.gcScanAllRoots", Reason: "ok"},
			wantTrack: false,
		},
		{
			name:      "unmanaged",
			entry:     RuntimeGCRootEntry{Class: RuntimeGCRootUnmanaged, Reason: "ok"},
			wantTrack: false,
		},
		{
			name:    "zero_unclassified",
			entry:   RuntimeGCRootEntry{Reason: "accidental zero class"},
			wantErr: true,
		},
		{
			name:    "out_of_range_class",
			entry:   RuntimeGCRootEntry{Class: RuntimeGCRootClass(99), Reason: "invalid class"},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classifyRuntimeGCRootEntry("runtime.rtClassCheckTest", tc.entry)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("classifyRuntimeGCRootEntry(%+v) = (%v, nil), want error", tc.entry, got)
				}
				if !strings.Contains(err.Error(), "invalid GC-root class") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("classifyRuntimeGCRootEntry(%+v) unexpected error: %v", tc.entry, err)
			}
			if got != tc.wantTrack {
				t.Fatalf("classifyRuntimeGCRootEntry(%+v) = %v, want %v", tc.entry, got, tc.wantTrack)
			}
		})
	}

	// End-to-end compile-time fail-closed verification: a zero-class entry in
	// runtimeGCRootRegistry must cause Run() to fail closed rather than silently
	// omitting the global from runtime.$gcRoots.
	const sym = "runtime.rtZeroClassRegistryTestPtr"
	runtimeGCRootRegistry[sym] = RuntimeGCRootEntry{Reason: "synthetic zero-class test entry"}
	defer delete(runtimeGCRootRegistry, sym)

	pkg := goir.NewPackage("runtime", 8, 8)
	unsafePtrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	pkg.AddGlobal(goir.Global{Sym: sym, TypeID: unsafePtrT})
	pkg.Freeze()

	if tracked, err := classifyGCTrackedGlobal(pkg, pkg.Global(0)); err == nil || tracked {
		t.Fatalf("classifyGCTrackedGlobal(zero-class) = (%v, %v), want (false, error)", tracked, err)
	}
	if _, err := Run(pkg, nil, Options{GCCaps: gc.ProfilePrecise.Caps()}); err == nil {
		t.Fatalf("Run(runtime with zero-class registry entry %s) unexpectedly succeeded", sym)
	} else if !strings.Contains(err.Error(), "invalid GC-root class") || !strings.Contains(err.Error(), sym) {
		t.Fatalf("unexpected compile error for zero-class entry: %v", err)
	}
}
