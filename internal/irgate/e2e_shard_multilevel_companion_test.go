package irgate_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_ShardMultiLevelCompanionLinkname verifies that a genuinely sharded Go
// package (>=2 production shards confirmed via DebugTrace) using //go:linkname
// to define a suspending function named "main.F$resume" that single-body lowers
// into the 3rd-level companion "main.F$resume$sb$resume" (confirmed via nm):
//  1. Compiles, shards, and links cleanly at both -O0 and -O2.
//  2. Works identically to Go for direct calls AND escaping indirect funcval
//     calls (verifying OpFuncAddr emits a Go funcval for user $resume symbols).
func TestE2E_ShardMultiLevelCompanionLinkname(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)

	var sb strings.Builder
	sb.WriteString(`package main

import (
	"fmt"
	"runtime"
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
	// Loop-free and defer-free with >=2 suspension sites and >=40 non-plumbing
	// instructions so Stage 5 unconditionally selects single-body ($sb$resume),
	// creating the 3rd-level companion main.F$resume$sb$resume.
	a := <-ch
	x1 := a + 1
	x2 := x1*3 + 2
	x3 := x2*5 + 3
	x4 := x3*7 + 4
	x5 := x4*11 + 5
	x6 := x5*13 + 6
	x7 := x6*17 + 7
	x8 := x7*19 + 8
	acc := (x1 + x2 + x3 + x4 + x5 + x6 + x7 + x8) & 15
	time.Sleep(200 * time.Microsecond)
	b := <-ch
	runtime.Gosched()
	y1 := b + acc
	y2 := y1*3 + 1
	y3 := y2*5 + 2
	y4 := y3*7 + 3
	y5 := y4*11 + 4
	y6 := y5*13 + 5
	y7 := y6*17 + 6
	y8 := y7*19 + 7
	rem := (y1 + y2 + y3 + y4 + y5 + y6 + y7 + y8) & 15
	return a + b + (acc-acc) + (rem-rem)
}

//go:noinline
func getFResume() func(chan int) int {
	return fResume
}
`)
	// Generate 240 non-trivial functions (> DefaultMinFuncsToShard and total
	// weight > DefaultTargetShardWeight) so production PlanShards
	// genuinely splits main across >=2 code shards.
	const numHelpers = 240
	for i := range numHelpers {
		fmt.Fprintf(&sb, "\n//go:noinline\nfunc helper%03d(x int) int {\n", i)
		fmt.Fprintf(&sb, "\ts := x + %d\n", i+1)
		for k := range 40 {
			fmt.Fprintf(&sb, "\ts = (s*3 + %d) ^ (s >> 1)\n", k+i)
		}
		sb.WriteString("\treturn s\n}\n")
	}
	sb.WriteString("\nfunc runHelpers(x int) int {\n\ts := x\n")
	for i := range numHelpers {
		fmt.Fprintf(&sb, "\ts += helper%03d(x + %d)\n", i, i)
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

	ch3 := make(chan int, 2)
	go func() {
		time.Sleep(200 * time.Microsecond)
		ch3 <- 100
		time.Sleep(200 * time.Microsecond)
		ch3 <- 23
	}()
	fn := getFResume()
	r3 := fn(ch3)

	h := runHelpers(7)
	fmt.Printf("SHARD_LINKNAME_OK r1=%d r2=%d r3=%d h=%d\n", r1, r2, r3, h)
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
	wantOut := strings.TrimSpace(string(goOutBytes))
	if !strings.HasPrefix(wantOut, "SHARD_LINKNAME_OK r1=15 r2=42 r3=123 h=") {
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
			t.Parallel()
			// Use an isolated cold cache subdirectory (created 0700 by diskcache
			// even under umask 0002 on Linux CI) so shared L3 cache hits can never
			// bypass compileAndCachePlannedShard and omit shard DebugTrace IDs.
			coldDrv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
			tmp := t.TempDir()
			outBin := filepath.Join(tmp, "shard_linkname_"+tc.name)
			if spec.IsWindows() {
				outBin += ".exe"
			}
			tracePath := filepath.Join(tmp, "trace.json")
			cfg := build.Config{
				Dir:        modDir,
				OutputPath: outBin,
				Target:     spec,
				Mode:       build.ModeExe,
				OptLevel:   tc.opt,
				GCProfile:  "precise",
				CoroMode:   "stackless",
				DebugTrace: tracePath,
			}
			res, err := coldDrv.Build(context.Background(), cfg, ".")
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}

			// 1. Confirm main genuinely sharded into >=2 shards (not bypassed).
			traceBytes, err := os.ReadFile(tracePath)
			if err != nil {
				t.Fatalf("read DebugTrace: %v", err)
			}
			traceText := string(traceBytes)
			if !strings.Contains(traceText, "main#s0") || !strings.Contains(traceText, "main#s1") {
				t.Fatalf("%s: expected main to shard into >=2 shards (main#s0 + main#s1), trace lacked shard markers", tc.name)
			}

			// 2. Confirm 3rd-level single-body companion main.F$resume$sb$resume
			//    was emitted in the built binary (on Unix where nm is available).
			if nmBin, err := exec.LookPath("nm"); err == nil {
				nmOut, err := exec.Command(nmBin, res.OutputPath).CombinedOutput()
				if err != nil {
					t.Fatalf("nm(%s): %v\n%s", tc.name, err, nmOut)
				}
				if !strings.Contains(string(nmOut), "main.F$resume$sb$resume") {
					t.Fatalf("%s: built binary missing expected 3rd-level companion main.F$resume$sb$resume", tc.name)
				}
			}

			// 3. Confirm direct and indirect funcval calls produce exact Go output.
			gotOut, gotErr := runNativeBinaryStreams(t, res.OutputPath)
			if gotErr != "" || strings.TrimSpace(gotOut) != wantOut {
				t.Fatalf("%s mismatch:\ngot:  %q (stderr=%q)\nwant: %q", tc.name, gotOut, gotErr, wantOut)
			}
		})
	}
}
