package irgate_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_CoopPreemptZeroOverheadMinimalHello verifies that a single-goroutine
// minimal binary (even with a loop) keeps LoopPreemptActive == false and emits
// zero preemptCheck or sysmon references.
func TestE2E_CoopPreemptZeroOverheadMinimalHello(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	const src = `package main

func sum(n int) int {
	s := 0
	for i := 0; i < n; i++ {
		s += i
	}
	return s
}

func main() {
	println("hello", sum(10))
}
`
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module example.com/minloop\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := build.Config{
		Dir:       srcDir,
		Mode:      build.ModeExe,
		Target:    spec,
		OptLevel:  build.OptO2,
		GCProfile: "precise",
		CoroMode:  "stackless",
	}
	arts, _, err := drv.InspectPackages(context.Background(), cfg, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages: %v", err)
	}
	mainArt := arts["main"]
	if mainArt == nil || mainArt.IR == "" {
		t.Fatal("missing main package IR")
	}
	if mainArt.Facts == nil || mainArt.Facts.LoopPreemptActive() {
		t.Fatalf("expected ProgramFacts.LoopPreemptActive() == false, got facts=%v active=%v",
			mainArt.Facts != nil, mainArt.Facts != nil && mainArt.Facts.LoopPreemptActive())
	}
	mainIR := mainArt.IR
	for _, forbid := range []string{"runtime.preemptCheck", "runtime.preemptPoll", "runtime.rtPreemptFlag", "runtime.rtSysmonEntry", "$resume"} {
		if strings.Contains(mainIR, forbid) {
			t.Fatalf("single-goroutine minimal binary must not reference %q:\n%s", forbid, mainIR)
		}
	}
}
