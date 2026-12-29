package dag

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/target"
)

func TestAutoPGOOptLevelPromotionFromLoadedEntryPkg(t *testing.T) {
	t.Parallel()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	modDir := t.TempDir()
	toolDir := filepath.Join(modDir, "cmd", "tool")
	if err := os.MkdirAll(toolDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.org/m\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	sched := drv.newSessionScheduler(1)
	baseCfg := build.Config{
		Dir:             modDir,
		Target:          spec,
		OptLevel:        build.OptOs,
		OptLevelAutoPGO: true,
		PGOProfile:      "auto",
	}

	// 1. Without default.pgo under cmd/tool, -pgo=auto keeps OptOs.
	prepNoPGO, err := drv.prepareFrontendAndIPA(context.Background(), baseCfg, []string{"example.org/m/cmd/tool"}, drv.diskCache, sched, &BuildMetrics{}, newTraceRecorder(false))
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA (no pgo): %v", err)
	}
	if prepNoPGO.pgoUnbind != nil {
		prepNoPGO.pgoUnbind()
	}
	if prepNoPGO.optLevel != build.OptOs {
		t.Fatalf("optLevel without default.pgo = %v, want OptOs", prepNoPGO.optLevel)
	}

	// 2. Add default.pgo inside cmd/tool (NOT module root) -> package-path build
	// from module root resolves entryNode.Dir and promotes OptOs -> OptO2.
	profBytes, err := pgo.EncodeSynthetic(pgo.SyntheticSpec{
		Gzip: true,
		Samples: []pgo.SyntheticSample{{
			Frames: []pgo.SyntheticFrame{{FuncName: "main.main"}},
			Value:  100,
		}},
	})
	if err != nil {
		t.Fatalf("pgo.EncodeSynthetic: %v", err)
	}
	if err := os.WriteFile(filepath.Join(toolDir, pgo.DefaultProfileFile), profBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	prepWithPGO, err := drv.prepareFrontendAndIPA(context.Background(), baseCfg, []string{"example.org/m/cmd/tool"}, drv.diskCache, sched, &BuildMetrics{}, newTraceRecorder(false))
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA (with pgo): %v", err)
	}
	if prepWithPGO.pgoUnbind != nil {
		prepWithPGO.pgoUnbind()
	}
	if prepWithPGO.optLevel != build.OptO2 {
		t.Fatalf("optLevel with cmd/tool/default.pgo = %v, want OptO2", prepWithPGO.optLevel)
	}

	// 3. Explicit -Os (OptLevelAutoPGO == false) must NOT be overridden even when default.pgo exists.
	explicitCfg := baseCfg
	explicitCfg.OptLevelAutoPGO = false
	prepExplicit, err := drv.prepareFrontendAndIPA(context.Background(), explicitCfg, []string{"example.org/m/cmd/tool"}, drv.diskCache, sched, &BuildMetrics{}, newTraceRecorder(false))
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA (explicit Os): %v", err)
	}
	if prepExplicit.pgoUnbind != nil {
		prepExplicit.pgoUnbind()
	}
	if prepExplicit.optLevel != build.OptOs {
		t.Fatalf("explicit OptOs with default.pgo = %v, want OptOs", prepExplicit.optLevel)
	}
}
