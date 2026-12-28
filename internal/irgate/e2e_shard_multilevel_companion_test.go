package irgate_test

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_ShardMultiLevelCompanionLinkname verifies that a large sharded Go
// package using //go:linkname to define a suspending function named
// "main.F$resume" (which single-body lowers into a 3rd-level companion
// "main.F$resume$sb$resume") compiles, links, and executes identically to Go
// at both -O0 and -O2.
func TestE2E_ShardMultiLevelCompanionLinkname(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	var sb strings.Builder
	sb.WriteString(`package main

import (
	"fmt"
	"time"
	_ "unsafe"
)

//go:noinline
func F(x int) int {
	return x + 10
}

//go:linkname fResume main.F$resume
//go:noinline
func fResume(ch chan int) int {
	var extra int
	defer func() {
		extra++
	}()
	a := <-ch
	time.Sleep(200 * time.Microsecond)
	b := <-ch
	return a + b + extra
}
`)
	// Generate 80 non-trivial functions (> DefaultMinFuncsToShard=48 and heavy
	// enough to exceed DefaultTargetShardWeight) so production PlanShards
	// genuinely splits the package across multiple code shards.
	const numHelpers = 80
	for i := range numHelpers {
		fmt.Fprintf(&sb, "\n//go:noinline\nfunc helper%02d(x int) int {\n", i)
		fmt.Fprintf(&sb, "\ts := x + %d\n", i+1)
		for k := range 16 {
			fmt.Fprintf(&sb, "\ts = (s*3 + %d) ^ (s >> 1)\n", k+i)
		}
		sb.WriteString("\treturn s\n}\n")
	}
	sb.WriteString("\nfunc runHelpers(x int) int {\n\ts := x\n")
	for i := range numHelpers {
		fmt.Fprintf(&sb, "\ts += helper%02d(x + %d)\n", i, i)
	}
	sb.WriteString("\treturn s\n}\n")
	sb.WriteString(`
func main() {
	r1 := F(5)

	ch2 := make(chan int, 2)
	go func() {
		time.Sleep(200 * time.Microsecond)
		ch2 <- 20
		time.Sleep(200 * time.Microsecond)
		ch2 <- 22
	}()
	r2 := fResume(ch2)

	h := runHelpers(7)
	fmt.Printf("SHARD_LINKNAME_OK r1=%d r2=%d h=%d\n", r1, r2, h)
}
`)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/shardlinkname\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", sb.String())

	goCmd := exec.Command("go", "run", ".")
	goCmd.Dir = modDir
	goOutBytes, err := goCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go run . failed: %v\n%s", err, goOutBytes)
	}
	wantOut := string(goOutBytes)
	if !strings.HasPrefix(strings.TrimSpace(wantOut), "SHARD_LINKNAME_OK r1=15 r2=42 h=") {
		t.Fatalf("unexpected Go reference stdout: %q", wantOut)
	}

	for _, tc := range []struct {
		name string
		opt  build.OptLevel
	}{
		{name: "O0", opt: build.OptO0},
		{name: "O2", opt: build.OptO2},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			outBin := filepath.Join(t.TempDir(), "shard_linkname_"+tc.name)
			if spec.IsWindows() {
				outBin += ".exe"
			}
			cfg := build.Config{
				Dir:        modDir,
				OutputPath: outBin,
				Target:     spec,
				Mode:       build.ModeExe,
				OptLevel:   tc.opt,
				GCProfile:  "precise",
				CoroMode:   "stackless",
			}
			res, err := drv.Build(context.Background(), cfg, ".")
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}
			gotOut, gotErr := runNativeBinaryStreams(t, res.OutputPath)
			if gotErr != "" || strings.TrimSpace(gotOut) != strings.TrimSpace(wantOut) {
				t.Fatalf("%s mismatch:\ngot:  %q (stderr=%q)\nwant: %q", tc.name, gotOut, gotErr, wantOut)
			}
		})
	}
}
