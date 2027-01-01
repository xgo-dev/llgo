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

	"github.com/xgo-dev/llgo/build"
)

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
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX static archive test runs on darwin/linux")
	}
	spec, _ := requireNativeToolchain(t)
	drv, be := sharedTestDriverWithBackend(t)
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

	cacheDir := filepath.Join(t.TempDir(), "cache")
	// 1. Build with archive V1 via -Wl,-force_load / --whole-archive.
	buildStaticCArchive(t, be.ClangPath(), libDir, archivePath, 1)
	bin1 := filepath.Join(t.TempDir(), "app1")
	res1, m1, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		CacheDir:   cacheDir,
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
		CacheDir:   cacheDir,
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
		CacheDir:   cacheDir,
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
		CacheDir:   cacheDir,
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
		CacheDir:   cacheDir,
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

// TestE2E_Plan9Asm_NativeRunAndCache compiles a Go package backed by Plan 9
// assembly (.s), executes it natively, and verifies that the warm rebuild hits
// the pre-assembled Plan9Asm cache (StageDurations.Plan9Asm == 0).
func TestE2E_Plan9Asm_NativeRunAndCache(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	if spec.GOARCH != "arm64" && spec.GOARCH != "amd64" {
		t.Skipf("plan9asm native test requires arm64 or amd64 host, got %s", spec.GOARCH)
	}
	drv := sharedTestDriver(t)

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

// TestOverlaySingleFileEditInvalidatesOnlyTouchedPackage verifies that passing
// -overlay with a 1-comment edit to one file invalidates only that package
// instead of invalidating the entire build graph, while a semantic edit in an
// overlaid dependency propagates cleanly to the built binary.
func TestOverlaySingleFileEditInvalidatesOnlyTouchedPackage(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)
	cacheDir := filepath.Join(t.TempDir(), "cache")
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/ovinc\n\ngo 1.24\n")
	writeTestFile(t, modDir, "dep/dep.go", "package dep\n\nfunc Value() string { return \"orig\" }\n")
	mainBody := "package main\n\nimport \"example.com/ovinc/dep\"\n\nfunc main() { println(dep.Value()) }\n"
	writeTestFile(t, modDir, "main.go", mainBody)

	binPath := filepath.Join(t.TempDir(), "ovinc")
	baseCfg := build.Config{
		Dir:        modDir,
		CacheDir:   cacheDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
	}
	resCold, _, err := drv.BuildWithMetrics(context.Background(), baseCfg, ".")
	if err != nil {
		t.Fatalf("cold build failed: %v", err)
	}
	if got := runNativeBinary(t, resCold.OutputPath); got != "orig" {
		t.Fatalf("cold output = %q, want %q", got, "orig")
	}

	// Touch 1 comment in main.go via -overlay: only main should recompile.
	touchedMain := filepath.Join(t.TempDir(), "main_comment.go")
	if err := os.WriteFile(touchedMain, []byte(mainBody+"// overlay comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ovComment := filepath.Join(modDir, "overlay_comment.json")
	if err := os.WriteFile(ovComment, []byte(fmt.Sprintf(`{"Replace": {"main.go": %q}}`, touchedMain)), 0o644); err != nil {
		t.Fatal(err)
	}
	ovCfg := baseCfg
	ovCfg.OverlayFile = ovComment
	resComment, mComment, err := drv.BuildWithMetrics(context.Background(), ovCfg, ".")
	if err != nil {
		t.Fatalf("comment overlay build failed: %v", err)
	}
	if mComment.PackagesCompiledStage2 != 1 {
		t.Fatalf("1-comment -overlay edit compiled %d packages, want strictly 1 (main only)", mComment.PackagesCompiledStage2)
	}
	if !mComment.PlanCacheHit || mComment.DepSummariesDecoded != 0 {
		t.Fatalf("1-comment -overlay edit expected PlanCacheHit=true and DepSummariesDecoded=0, got hit=%v decoded=%d",
			mComment.PlanCacheHit, mComment.DepSummariesDecoded)
	}
	if got := runNativeBinary(t, resComment.OutputPath); got != "orig" {
		t.Fatalf("comment overlay output = %q, want %q", got, "orig")
	}

	// Change dep/dep.go value via -overlay: must rebuild dep and update output.
	touchedDep := filepath.Join(t.TempDir(), "dep_edit.go")
	if err := os.WriteFile(touchedDep, []byte("package dep\n\nfunc Value() string { return \"overlaid\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ovDep := filepath.Join(modDir, "overlay_dep.json")
	if err := os.WriteFile(ovDep, []byte(fmt.Sprintf(`{"Replace": {"dep/dep.go": %q}}`, touchedDep)), 0o644); err != nil {
		t.Fatal(err)
	}
	ovDepCfg := baseCfg
	ovDepCfg.OverlayFile = ovDep
	resDep, mDep, err := drv.BuildWithMetrics(context.Background(), ovDepCfg, ".")
	if err != nil {
		t.Fatalf("dep overlay build failed: %v", err)
	}
	if mDep.PackagesCompiledStage2 != 1 {
		t.Fatalf("dep body -overlay edit compiled %d packages, want 1 (dep only)", mDep.PackagesCompiledStage2)
	}
	if got := runNativeBinary(t, resDep.OutputPath); got != "overlaid" {
		t.Fatalf("dep overlay output = %q, want %q", got, "overlaid")
	}
}

// TestE2E_Plan9Asm_RuntimeMemmove verifies that Plan 9 assembly functions
// calling runtime.memmove(SB) and runtime.memclrNoHeapPointers(SB) via ABI0
// outgoing stack slots (without local Go declarations) copy/clear exact bytes
// while preserving spilled locals and return values (regression for #2555).
func TestE2E_Plan9Asm_RuntimeMemmove(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	if spec.GOARCH != "arm64" && spec.GOARCH != "amd64" {
		t.Skipf("plan9asm native test requires arm64 or amd64 host, got %s", spec.GOARCH)
	}
	drv := sharedTestDriver(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/asmmemmove\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "unsafe"

func copyAndZeroTail(dst, src unsafe.Pointer, copyLen, clearOff, clearLen, magic uintptr) uintptr

func main() {
	src := make([]byte, 160)
	for i := range src {
		src[i] = byte((i*7 + 3) & 0xff)
	}
	dst := make([]byte, 192)
	for i := range dst {
		dst[i] = 0xAA
	}
	gotMagic := copyAndZeroTail(
		unsafe.Pointer(&dst[8]),
		unsafe.Pointer(&src[0]),
		152,
		152,
		16,
		0x12345678,
	)
	ok := gotMagic == 0x12345678+152
	for i := 0; i < 8; i++ {
		if dst[i] != 0xAA {
			ok = false
		}
	}
	for i := 0; i < 152; i++ {
		if dst[8+i] != src[i] {
			ok = false
		}
	}
	for i := 160; i < 176; i++ {
		if dst[i] != 0 {
			ok = false
		}
	}
	for i := 176; i < len(dst); i++ {
		if dst[i] != 0xAA {
			ok = false
		}
	}
	println("ok:", ok, "magic:", gotMagic)
}
`)
	const midDot = "\u00b7"
	writeTestFile(t, modDir, "memmove_arm64.s", strings.ReplaceAll(`#include "textflag.h"

TEXT MIDDOTcopyAndZeroTail(SB), NOSPLIT, $64-56
	MOVD dst+0(FP), R7
	MOVD src+8(FP), R6
	MOVD copyLen+16(FP), R4
	MOVD magic+40(FP), R5
	MOVD R7, 8(RSP)
	MOVD R6, 16(RSP)
	MOVD R4, 24(RSP)
	MOVD R7, 32(RSP)
	MOVD R4, 40(RSP)
	MOVD R5, 48(RSP)
	CALL runtimeMIDDOTmemmove(SB)
	MOVD 32(RSP), R7
	MOVD clearOff+24(FP), R2
	ADD  R2, R7, R7
	MOVD clearLen+32(FP), R3
	MOVD R7, 8(RSP)
	MOVD R3, 16(RSP)
	CALL runtimeMIDDOTmemclrNoHeapPointers(SB)
	MOVD 40(RSP), R4
	MOVD 48(RSP), R5
	ADD  R4, R5, R0
	MOVD R0, ret+48(FP)
	RET
`, "MIDDOT", midDot))
	writeTestFile(t, modDir, "memmove_amd64.s", strings.ReplaceAll(`#include "textflag.h"

TEXT MIDDOTcopyAndZeroTail(SB), NOSPLIT, $56-56
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ copyLen+16(FP), CX
	MOVQ magic+40(FP), BX
	MOVQ DI, 0(SP)
	MOVQ SI, 8(SP)
	MOVQ CX, 16(SP)
	MOVQ DI, 24(SP)
	MOVQ CX, 32(SP)
	MOVQ BX, 40(SP)
	CALL runtimeMIDDOTmemmove(SB)
	MOVQ 24(SP), DI
	ADDQ clearOff+24(FP), DI
	MOVQ clearLen+32(FP), CX
	MOVQ DI, 0(SP)
	MOVQ CX, 8(SP)
	CALL runtimeMIDDOTmemclrNoHeapPointers(SB)
	MOVQ 32(SP), CX
	MOVQ 40(SP), BX
	ADDQ CX, BX
	MOVQ BX, ret+48(FP)
	RET
`, "MIDDOT", midDot))

	cfg := build.Config{
		Dir:        modDir,
		OutputPath: filepath.Join(t.TempDir(), "asmmemmove"),
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}
	res, _, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("Plan9Asm runtime.memmove BuildWithMetrics failed: %v", err)
	}
	const want = "ok: true magic: 305420048"
	if got := runNativeBinary(t, res.OutputPath); got != want {
		t.Fatalf("Plan9Asm runtime.memmove output = %q, want %q", got, want)
	}
}
