package dag_test

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestE2E_HybridCGUShardingParallelBuildAndWarmEdit(t *testing.T) {
	spec, err := target.Resolve("", "", "")
	if err != nil {
		t.Skipf("host target resolve failed: %v", err)
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil || be.ClangPath() == "" {
		if be != nil {
			_ = be.Close()
		}
		t.Skipf("clang/LLVM unavailable: %v", err)
	}

	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	outBin := filepath.Join(t.TempDir(), "sharded-app")

	writeSrc := func(f00Delta int) {
		var sb strings.Builder
		sb.WriteString("package main\n\n")
		sb.WriteString("var sharedBase = 100\n\n")
		sb.WriteString("//go:noinline\n")
		sb.WriteString("func helper(x int) int { return x + sharedBase }\n\n")

		sb.WriteString("//go:noinline\n")
		sb.WriteString("func GiantCompute(x int) int {\n")
		sb.WriteString("\tacc := x\n")
		for i := range 60 {
			fmt.Fprintf(&sb, "\tacc = acc + %d\n", (i%7)+1)
			fmt.Fprintf(&sb, "\tacc = acc ^ %d\n", (i%5)+3)
		}
		sb.WriteString("\treturn helper(acc)\n")
		sb.WriteString("}\n\n")

		for i := range 12 {
			delta := i + 1
			if i == 0 {
				delta = f00Delta
			}
			sb.WriteString("//go:noinline\n")
			fmt.Fprintf(&sb, "func F%02d(x int) int { return helper(x + %d) }\n", i, delta)
		}

		sb.WriteString("\nfunc main() {\n")
		sb.WriteString("\tsum := GiantCompute(1)\n")
		for i := range 12 {
			fmt.Fprintf(&sb, "\tsum += F%02d(%d)\n", i, i)
		}
		sb.WriteString("\tprintln(\"sharded:\", sum)\n")
		sb.WriteString("}\n")

		writeTestFile(t, modDir, "go.mod", "module example.com/sharded\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", sb.String())
	}

	writeSrc(10)

	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
		ShardOptions: lir.ShardOptions{
			TargetShardWeight: 80,
			SoloFuncWeight:    150,
			MaxShards:         4,
			MinFuncsToShard:   6,
			FixedBuckets:      3,
		},
	})
	if err != nil {
		_ = be.Close()
		t.Fatalf("NewDriver failed: %v", err)
	}
	defer drv.Close()

	cfg := build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO2,
		OutputPath: outBin,
	}

	// 1. Cold build compiles multiple shards in parallel on the single session scheduler.
	_, m1, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("cold sharded BuildWithMetrics failed: %v", err)
	}
	if m1.CGUsRebuilt < 4 {
		t.Fatalf("expected >= 4 shards compiled on cold build, got CGUsRebuilt=%d", m1.CGUsRebuilt)
	}
	out1, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("run cold sharded binary failed: %v\n%s", err, out1)
	}

	// 2. Warm no-edit build hits manifest + all shard objects (0 rebuilds).
	_, m2, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("warm no-edit BuildWithMetrics failed: %v", err)
	}
	if m2.CGUsRebuilt != 0 || m2.CGUsCacheHit < 4 {
		t.Fatalf("warm no-edit expected 0 rebuilds and >=4 shard hits, got rebuilt=%d hits=%d",
			m2.CGUsRebuilt, m2.CGUsCacheHit)
	}

	// 3. Edit ONLY F00 body: ONLY 1 bucket shard recompiles; #solo, #data, and siblings hit L3!
	writeSrc(25)
	_, m3, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("warm single-func edit BuildWithMetrics failed: %v", err)
	}
	if m3.CGUsRebuilt != 1 {
		t.Fatalf("editing 1 ordinary function expected CGUsRebuilt=1, got rebuilt=%d hits=%d",
			m3.CGUsRebuilt, m3.CGUsCacheHit)
	}
	if m3.CGUsCacheHit < 3 {
		t.Fatalf("expected >= 3 unchanged shards to hit L3 cache, got hits=%d", m3.CGUsCacheHit)
	}

	out3, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("run updated sharded binary failed: %v\n%s", err, out3)
	}
	if string(out1) == string(out3) {
		t.Fatalf("expected output to change after F00 edit, both printed %q", string(out1))
	}
	if !strings.HasPrefix(string(out3), "sharded: ") {
		t.Fatalf("unexpected binary output: %q", string(out3))
	}
	t.Logf("E2E Hybrid CGU Sharding verified: cold=%d shards, no-edit hits=%d, 1-func edit rebuilt=%d hits=%d (%q -> %q)",
		m1.CGUsRebuilt, m2.CGUsCacheHit, m3.CGUsRebuilt, m3.CGUsCacheHit,
		strings.TrimSpace(string(out1)), strings.TrimSpace(string(out3)))
}
