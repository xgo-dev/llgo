package dag_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
)

// TestRegression_O2DebugReflectShardedBuild reproduces the -O2 -g ShardCGU
// failure ("defined debug subprogram \"runtime.gcPop\" has no owning shard")
// on a real program importing reflect whose CGUs are sharded with replicated
// inline runtime helpers attached.
func TestRegression_O2DebugReflectShardedBuild(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/o2dbgreflect\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"reflect"
)

type Sample struct {
	A int
	B string
}

func main() {
	tv := reflect.TypeOf(Sample{A: 7, B: "ok"})
	fmt.Println(tv.Name(), tv.NumField())
}
`)

	binPath := filepath.Join(t.TempDir(), "o2dbgreflect")
	res, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		DebugInfo:  true,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("BuildWithMetrics(-O2 -g reflect) failed: %v", err)
	}
	if got := strings.TrimSpace(string(runNativeBinaryWithEnv(t, res.OutputPath, nil, 15*time.Second))); got != "Sample 2" {
		t.Fatalf("output = %q, want %q", got, "Sample 2")
	}
}

func buildStaticCArchive(t *testing.T, clangPath, workDir, archivePath string, version int) {
	t.Helper()
	cSrc := filepath.Join(workDir, fmt.Sprintf("ext_v%d.c", version))
	obj := filepath.Join(workDir, fmt.Sprintf("ext_v%d.o", version))
	code := fmt.Sprintf("int ext_archive_version(void) { return %d; }\n", version)
	if err := os.WriteFile(cSrc, []byte(code), 0o644); err != nil {
		t.Fatalf("write C source: %v", err)
	}
	if out, err := exec.Command(clangPath, "-c", "-O2", cSrc, "-o", obj).CombinedOutput(); err != nil {
		t.Fatalf("clang -c failed: %v\n%s", err, string(out))
	}
	_ = os.Remove(archivePath)
	arTool := "ar"
	if p, err := exec.LookPath("llvm-ar"); err == nil && p != "" {
		arTool = p
	}
	if out, err := exec.Command(arTool, "rcs", archivePath, obj).CombinedOutput(); err != nil {
		t.Fatalf("%s rcs failed: %v\n%s", arTool, err, string(out))
	}
}

// TestRegression_L4LinkCacheExternalStaticArchive verifies that replacing an
// external static archive (.a) in place at the same path invalidates the L4
// link cache and forces a relink on both -Wl,-force_load (Darwin) /
// -Wl,--whole-archive (Linux) and -L<dir> -l<name> forms, while leaving the
// archive unchanged still hits the L4 link cache.
func TestRegression_L4LinkCacheExternalStaticArchive(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX static archive test runs on darwin/linux")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	modDir := t.TempDir()
	libDir := t.TempDir()
	archivePath := filepath.Join(libDir, "libextver.a")

	writeTestFile(t, modDir, "go.mod", "module example.com/extarchive\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

/*
extern int ext_archive_version(void);
*/
import "C"

func main() {
	println("ver:", int(C.ext_archive_version()))
}
`)

	var forceFlags []string
	if runtime.GOOS == "darwin" {
		forceFlags = []string{"-Wl,-force_load," + archivePath}
	} else {
		forceFlags = []string{"-Wl,--whole-archive," + archivePath + ",--no-whole-archive"}
	}

	// 1. Build with archive V1 via -Wl,-force_load / --whole-archive.
	buildStaticCArchive(t, be.ClangPath(), libDir, archivePath, 1)
	bin1 := filepath.Join(t.TempDir(), "app1")
	res1, m1, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin1,
		Target:     spec,
		OptLevel:   build.OptO2,
		LDFlags:    forceFlags,
	}, ".")
	if err != nil {
		t.Fatalf("Build 1 (V1 force_load) failed: %v", err)
	}
	if !m1.Relinked {
		t.Fatal("Build 1 expected cold relink")
	}
	if got := runNativeBinary(t, res1.OutputPath); got != "ver: 1" {
		t.Fatalf("Build 1 output = %q, want %q", got, "ver: 1")
	}

	// 2. Warm rebuild with identical archive V1 must still hit L4 link cache.
	bin1Hit := filepath.Join(t.TempDir(), "app1_hit")
	res1Hit, m1Hit, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin1Hit,
		Target:     spec,
		OptLevel:   build.OptO2,
		LDFlags:    forceFlags,
	}, ".")
	if err != nil {
		t.Fatalf("Build 1 hit check failed: %v", err)
	}
	if m1Hit.Relinked {
		t.Fatal("Build 1 repeat expected L4 link cache hit (Relinked=false)")
	}
	if got := runNativeBinary(t, res1Hit.OutputPath); got != "ver: 1" {
		t.Fatalf("Build 1 repeat output = %q, want %q", got, "ver: 1")
	}

	// 3. Replace archive IN PLACE at the exact same path with V2.
	buildStaticCArchive(t, be.ClangPath(), libDir, archivePath, 2)
	bin2 := filepath.Join(t.TempDir(), "app2")
	res2, m2, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin2,
		Target:     spec,
		OptLevel:   build.OptO2,
		LDFlags:    forceFlags,
	}, ".")
	if err != nil {
		t.Fatalf("Build 2 (V2 force_load) failed: %v", err)
	}
	if !m2.Relinked {
		t.Fatal("Build 2 after in-place .a replacement expected L4 cache miss (Relinked=true)")
	}
	if got := runNativeBinary(t, res2.OutputPath); got != "ver: 2" {
		t.Fatalf("Build 2 output = %q, want %q (stale L4 cache reused V1?)", got, "ver: 2")
	}

	// 4. Also verify -L<dir> -lextver resolves and invalidates on in-place V2 -> V3.
	libFlags := []string{"-L" + libDir, "-lextver"}
	bin3a := filepath.Join(t.TempDir(), "app3a")
	res3a, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin3a,
		Target:     spec,
		OptLevel:   build.OptO2,
		LDFlags:    libFlags,
	}, ".")
	if err != nil {
		t.Fatalf("Build 3a (-L -l V2) failed: %v", err)
	}
	if got := runNativeBinary(t, res3a.OutputPath); got != "ver: 2" {
		t.Fatalf("Build 3a output = %q, want %q", got, "ver: 2")
	}

	buildStaticCArchive(t, be.ClangPath(), libDir, archivePath, 3)
	bin3b := filepath.Join(t.TempDir(), "app3b")
	res3b, m3b, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin3b,
		Target:     spec,
		OptLevel:   build.OptO2,
		LDFlags:    libFlags,
	}, ".")
	if err != nil {
		t.Fatalf("Build 3b (-L -l V3) failed: %v", err)
	}
	if !m3b.Relinked {
		t.Fatal("Build 3b after in-place -L/-l .a replacement expected L4 cache miss (Relinked=true)")
	}
	if got := runNativeBinary(t, res3b.OutputPath); got != "ver: 3" {
		t.Fatalf("Build 3b output = %q, want %q (stale L4 cache reused V2?)", got, "ver: 3")
	}
}

// TestRegression_CleanupStopAfterQueued verifies Go's runtime.Cleanup.Stop
// contract: once a cleanup has been queued for execution, Stop must be a no-op
// and the cleanup must still execute exactly once (including when the pending
// ring buffer head is non-zero).
func TestRegression_CleanupStopAfterQueued(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/rtstd-cleanupstop\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"runtime"
	"time"
)

type Box struct{ ID int }

func main() {
	// Advance pending queue head with two completed cleanups first so
	// gcFinPendHead > 0 when target is queued.
	warm := make(chan int, 2)
	func() {
		a := &Box{ID: 1}
		b := &Box{ID: 2}
		runtime.AddCleanup(a, func(id int) { warm <- id }, 1)
		runtime.AddCleanup(b, func(id int) { warm <- id }, 2)
	}()
	runtime.GC()
	<-warm
	<-warm

	// Park the finalizer/cleanup worker on a blocking cleanup so target
	// remains queued in gcFinPendPtr deterministically.
	started := make(chan struct{})
	release := make(chan struct{})
	func() {
		blocker := &Box{ID: 3}
		runtime.AddCleanup(blocker, func(ch chan struct{}) {
			close(ch)
			<-release
		}, started)
	}()
	runtime.GC()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		panic("blocker cleanup did not start")
	}

	// Queue target cleanup while worker is parked, then call Stop() AFTER
	// it is already queued; it must still execute exactly once once unblocked.
	ran := 0
	done := make(chan struct{}, 2)
	var c runtime.Cleanup
	func() {
		target := &Box{ID: 4}
		c = runtime.AddCleanup(target, func(ch chan struct{}) {
			ran++
			ch <- struct{}{}
		}, done)
	}()
	runtime.GC()
	c.Stop()
	close(release)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		panic("queued cleanup was improperly cancelled by Stop()")
	}
	runtime.GC()
	runtime.Gosched()
	fmt.Println("cleanup_stop_after_queue:", ran)
}
`)

	binPath := filepath.Join(t.TempDir(), "rtstd-cleanupstop")
	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build(cleanup_stop_after_queued) failed: %v", err)
	}
	got := strings.TrimSpace(string(runNativeBinaryWithEnv(t, res.OutputPath, nil, 15*time.Second)))
	if got != "cleanup_stop_after_queue: 1" {
		t.Fatalf("cleanup_stop_after_queued = %q, want %q", got, "cleanup_stop_after_queue: 1")
	}
}

// TestE2E_Plan9Asm_NativeRunAndCache compiles a Go package backed by Plan 9
// assembly (.s), executes it natively, and verifies that the warm rebuild hits
// the pre-assembled Plan9Asm cache (StageDurations.Plan9Asm == 0).
func TestE2E_Plan9Asm_NativeRunAndCache(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	if spec.GOARCH != "arm64" && spec.GOARCH != "amd64" {
		t.Skipf("plan9asm native test requires arm64 or amd64 host, got %s", spec.GOARCH)
	}
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/asmdemo\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

func addMulAsm(a, b int64) int64
func sumToAsm(n int64) int64

func main() {
	println("addMulAsm:", addMulAsm(7, 28), addMulAsm(10, 5), "sumToAsm:", sumToAsm(10))
}
`)
	const midDot = "\u00b7"
	writeTestFile(t, modDir, "addmul_arm64.s", strings.ReplaceAll(`#include "textflag.h"

TEXT MIDDOTaddMulAsm(SB), NOSPLIT, $0-24
	MOVD a+0(FP), R0
	MOVD b+8(FP), R1
	ADD  R0, R0, R0
	ADD  R1, R0, R0
	MOVD R0, ret+16(FP)
	RET

TEXT MIDDOTsumToAsm(SB), NOSPLIT, $0-16
	MOVD n+0(FP), R0
	MOVD $0, R1
loop:
	CBZ  R0, done
	ADD  R0, R1, R1
	SUB  $1, R0, R0
	B    loop
done:
	MOVD R1, ret+8(FP)
	RET
`, "MIDDOT", midDot))
	writeTestFile(t, modDir, "addmul_amd64.s", strings.ReplaceAll(`#include "textflag.h"

TEXT MIDDOTaddMulAsm(SB), NOSPLIT, $0-24
	MOVQ a+0(FP), AX
	MOVQ b+8(FP), BX
	ADDQ AX, AX
	ADDQ BX, AX
	MOVQ AX, ret+16(FP)
	RET

TEXT MIDDOTsumToAsm(SB), NOSPLIT, $0-16
	MOVQ n+0(FP), CX
	XORQ AX, AX
loop:
	CMPQ CX, $0
	JLE  done
	ADDQ CX, AX
	DECQ CX
	JMP  loop
done:
	MOVQ AX, ret+8(FP)
	RET
`, "MIDDOT", midDot))

	cfg := build.Config{
		Dir:        modDir,
		OutputPath: filepath.Join(t.TempDir(), "asmdemo"),
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}
	resCold, _, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("cold Plan9Asm BuildWithMetrics failed: %v", err)
	}
	const want = "addMulAsm: 42 25 sumToAsm: 55"
	if got := runNativeBinary(t, resCold.OutputPath); got != want {
		t.Fatalf("Plan9Asm output = %q, want %q", got, want)
	}
	resWarm, mWarm, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("warm Plan9Asm BuildWithMetrics failed: %v", err)
	}
	if !mWarm.PlanCacheHit || mWarm.CGUsRebuilt != 0 || mWarm.Relinked || mWarm.StageDurations.Plan9Asm != 0 {
		t.Fatalf("warm Plan9Asm rebuild expected full cache hit with Plan9Asm=0, got %+v", mWarm)
	}
	if got := runNativeBinary(t, resWarm.OutputPath); got != want {
		t.Fatalf("warm Plan9Asm output = %q, want %q", got, want)
	}
}
