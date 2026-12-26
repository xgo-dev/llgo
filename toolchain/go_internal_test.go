package toolchain

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestFindVersionedGoRoot(t *testing.T) {
	mkGoRoot := func(base, dirName, version string, withRuntime bool) string {
		t.Helper()
		root := filepath.Join(base, dirName)
		if withRuntime {
			if err := os.MkdirAll(filepath.Join(root, "src", "runtime"), 0o755); err != nil {
				t.Fatal(err)
			}
		} else if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if version != "" {
			if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte(version+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}

	// Non-existent parent directories and unsupported / incomplete Go dirs are skipped.
	base := t.TempDir()
	mkGoRoot(base, "go-1.22", "go1.22.5", true)    // below MinGoMinor
	mkGoRoot(base, "go-1.25", "go1.25.0", false)   // missing src/runtime
	mkGoRoot(base, "go-1.26", "", true)            // missing VERSION
	mkGoRoot(base, "go-1.27", "go1.23.0", true)    // VERSION contradicts dir name
	mkGoRoot(base, "go-1.bogus", "go1.24.0", true) // invalid dir name
	mkGoRoot(base, "other-dir", "go1.24.0", true)  // unrelated dir
	want124 := mkGoRoot(base, "go-1.24", "go1.24.13", true)

	got, ok := findVersionedGoRoot([]string{filepath.Join(base, "missing"), base})
	if !ok || got != want124 {
		t.Fatalf("findVersionedGoRoot = (%q, %v), want (%q, true)", got, ok, want124)
	}

	// Highest valid minor wins when multiple valid versioned Go roots exist.
	want126 := mkGoRoot(base, "go-1.26", "go1.26.2", true)
	got, ok = findVersionedGoRoot([]string{base})
	if !ok || got != want126 {
		t.Fatalf("findVersionedGoRoot highest = (%q, %v), want (%q, true)", got, ok, want126)
	}

	// Tie-break on same minor across two parent dirs is deterministic.
	base2 := t.TempDir()
	mkGoRoot(base2, "go-1.26", "go1.26.1", true)
	gotTie, ok := findVersionedGoRoot([]string{base2, base})
	if !ok || (gotTie != want126 && gotTie != filepath.Join(base2, "go-1.26")) {
		t.Fatalf("findVersionedGoRoot tie-break = (%q, %v)", gotTie, ok)
	}

	// Returns false when no valid versioned Go root exists.
	if gotEmpty, ok := findVersionedGoRoot([]string{t.TempDir()}); ok || gotEmpty != "" {
		t.Fatalf("findVersionedGoRoot empty = (%q, %v), want (\"\", false)", gotEmpty, ok)
	}

	// On Linux with empty PATH/GOROOT, findGOROOT exercises the well-known fallback.
	if runtime.GOOS == "linux" {
		prev := wellKnownLinuxGoRootParents
		wellKnownLinuxGoRootParents = []string{base}
		t.Cleanup(func() { wellKnownLinuxGoRootParents = prev })
		t.Setenv("PATH", t.TempDir())
		t.Setenv("GOROOT", "")
		t.Setenv("GOTOOLCHAIN", "")
		if _, err := findGOROOT(GoOptions{}); err != nil {
			t.Fatalf("linux findGOROOT fallback failed: %v", err)
		}
	}
}
