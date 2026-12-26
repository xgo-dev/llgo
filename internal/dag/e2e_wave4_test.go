package dag_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func runNativeBinaryRaw(t *testing.T, binPath string) []byte {
	t.Helper()
	cmd := exec.Command(binPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", binPath, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr for stdout binary %s, got stderr=%q", binPath, stderr.String())
	}
	return stdout.Bytes()
}

func runStockGoRunRaw(t *testing.T, modDir string) []byte {
	t.Helper()
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = modDir
	env := append(os.Environ(), "GOWORK=off")
	if os.Getenv("CC") == "" {
		if _, err := exec.LookPath("gcc"); err != nil {
			if clang, cerr := exec.LookPath("clang"); cerr == nil {
				env = append(env, "CGO_ENABLED=1", "CC="+clang)
			}
		}
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("stock `go run .` in %s failed: %v\nstdout:\n%s\nstderr:\n%s", modDir, err, stdout.String(), stderr.String())
	}
	return stdout.Bytes()
}

// TestE2E_Stage15_Specialize_FmtBinaryJSON verifies Stage 1.5 specialization and
// stdlib subgraph pruning across fmt-literal, binary-fixed, and json-flat.
func TestE2E_Stage15_Specialize_FmtBinaryJSON(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	cases := []struct {
		name      string
		mainSrc   string
		minRew    int
		wantPrune bool
	}{
		{
			name: "fmt-literal",
			mainSrc: `package main

import "fmt"

func main() {
	fmt.Println("hello newgen")
	fmt.Printf("rev=%d ok=%t\n", 42, true)
}
`,
			minRew:    2,
			wantPrune: true,
		},
		{
			name: "binary-fixed",
			mainSrc: `package main

import (
	"encoding/binary"
	"fmt"
)

func main() {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint64(buf, 0x0102030405060708)
	hi := binary.BigEndian.Uint32(buf[0:4])
	lo := binary.BigEndian.Uint32(buf[4:8])
	fmt.Printf("hi=%d lo=%d\n", hi, lo)
}
`,
			minRew:    4,
			wantPrune: true,
		},
		{
			name: "json-flat",
			mainSrc: `package main

import (
	"encoding/json"
	"fmt"
)

type Resp struct {
	Name string ` + "`json:\"name\"`" + `
	Rev  int    ` + "`json:\"rev\"`" + `
	OK   bool   ` + "`json:\"ok\"`" + `
}

func main() {
	raw, err := json.Marshal(Resp{
		Name: "a<b>\"c\"",
		Rev:  42,
		OK:   true,
	})
	if err != nil {
		panic("json marshal error")
	}
	fmt.Println(string(raw))
}
`,
			minRew:    2,
			wantPrune: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
			modDir := t.TempDir()
			writeTestFile(t, modDir, "go.mod", "module example.com/spec-"+tc.name+"\n\ngo 1.24\n")
			writeTestFile(t, modDir, "main.go", tc.mainSrc)

			wantOut := runStockGoRunRaw(t, modDir)

			binPath := filepath.Join(t.TempDir(), "spec-"+tc.name)
			cfg := build.Config{
				Dir:        modDir,
				OutputPath: binPath,
				Target:     spec,
				OptLevel:   build.OptO2,
				GCProfile:  "precise",
				CoroMode:   "stackless",
			}

			resCold, mCold, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
			if err != nil {
				t.Fatalf("cold BuildWithMetrics(%s) failed: %v", tc.name, err)
			}
			if mCold.SpecializeRewrites < tc.minRew {
				t.Fatalf("%s: SpecializeRewrites = %d, want >= %d", tc.name, mCold.SpecializeRewrites, tc.minRew)
			}
			if tc.wantPrune && mCold.SpecializePackagesPruned <= 0 {
				t.Fatalf("%s: SpecializePackagesPruned = %d, want > 0", tc.name, mCold.SpecializePackagesPruned)
			}
			if mCold.PackagesCompiledStage2 != 1 {
				t.Fatalf("%s: PackagesCompiledStage2 = %d, want 1", tc.name, mCold.PackagesCompiledStage2)
			}

			gotOut := runNativeBinaryRaw(t, resCold.OutputPath)
			if !bytes.Equal(gotOut, wantOut) {
				t.Fatalf("%s: stdout mismatch:\ngot : %q\nwant: %q", tc.name, string(gotOut), string(wantOut))
			}

			_, mWarm, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
			if err != nil {
				t.Fatalf("warm BuildWithMetrics(%s) failed: %v", tc.name, err)
			}
			if !mWarm.PlanCacheHit || mWarm.CGUsRebuilt != 0 || mWarm.Relinked {
				t.Fatalf("%s: warm rebuild expected PlanCacheHit=true CGUsRebuilt=0 Relinked=false, got %+v", tc.name, mWarm)
			}

			t.Logf("Stage15/%s OK: rewrites=%d pruned=%d size=%dB cold=%s warm=%s",
				tc.name, mCold.SpecializeRewrites, mCold.SpecializePackagesPruned,
				mCold.ArtifactSizeBytes, mCold.StageDurations.Total, mWarm.StageDurations.Total)
		})
	}
}

// TestE2E_Stage15_CGo_DirectABI_NativeRun compiles a real `import "C"` program
// through Stage 1.5 internal/cgo and Stages 2-7, links natively, and runs it.
func TestE2E_Stage15_CGo_DirectABI_NativeRun(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cgodemo\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

/*
#include <stdlib.h>
#include <stdio.h>

static int add_scaled(int a, int b) {
	return a*10 + b;
}
*/
import "C"
import "unsafe"

func main() {
	cs := C.CString("hello-cgo-direct-abi")
	C.puts(cs)
	a := C.abs(-42)
	s := C.add_scaled(3, 7)
	rt := C.GoString(cs)
	C.free(unsafe.Pointer(cs))
	println("abs:", a, "scaled:", s, "rt:", rt)
}
`)

	binPath := filepath.Join(t.TempDir(), "cgodemo")
	cfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}

	resCold, mCold, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("cold CGo BuildWithMetrics failed: %v", err)
	}
	gotOut, gotErr := runNativeBinaryStreams(t, resCold.OutputPath)
	wantOut := "hello-cgo-direct-abi"
	wantErr := "abs: 42 scaled: 37 rt: hello-cgo-direct-abi"
	if gotOut != wantOut || gotErr != wantErr {
		t.Fatalf("CGo native output mismatch:\ngot  stdout=%q stderr=%q\nwant stdout=%q stderr=%q", gotOut, gotErr, wantOut, wantErr)
	}

	resWarm, mWarm, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("warm CGo BuildWithMetrics failed: %v", err)
	}
	if !mWarm.PlanCacheHit || mWarm.CGUsRebuilt != 0 || mWarm.Relinked {
		t.Fatalf("warm CGo rebuild expected PlanCacheHit=true CGUsRebuilt=0 Relinked=false, got %+v", mWarm)
	}
	if wOut, wErr := runNativeBinaryStreams(t, resWarm.OutputPath); wOut != wantOut || wErr != wantErr {
		t.Fatalf("warm CGo output mismatch: got (%q, %q), want (%q, %q)", wOut, wErr, wantOut, wantErr)
	}

	t.Logf("Stage15_CGo OK: size=%dB cold=%s (cgo=%s) warm=%s",
		mCold.ArtifactSizeBytes, mCold.StageDurations.Total, mCold.StageDurations.CGo, mWarm.StageDurations.Total)
}

// TestE2E_Stage7_Plan9Asm_NativeRun compiles a Go package backed by Plan 9
// assembly (.s) through Stage 7 internal/plan9asm, runs it natively, and checks
// that the warm rebuild caches plan9asm compilation (StageDurations.Plan9Asm == 0).
func TestE2E_Stage7_Plan9Asm_NativeRun(t *testing.T) {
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
	r1 := addMulAsm(7, 28)
	r2 := addMulAsm(10, 5)
	s := sumToAsm(10)
	println("addMulAsm:", r1, r2, "sumToAsm:", s)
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

	binPath := filepath.Join(t.TempDir(), "asmdemo")
	cfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}

	resCold, mCold, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("cold Plan9Asm BuildWithMetrics failed: %v", err)
	}
	got := runNativeBinary(t, resCold.OutputPath)
	want := "addMulAsm: 42 25 sumToAsm: 55"
	if got != want {
		t.Fatalf("Plan9Asm output = %q, want %q", got, want)
	}

	resWarm, mWarm, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("warm Plan9Asm BuildWithMetrics failed: %v", err)
	}
	if !mWarm.PlanCacheHit || mWarm.CGUsRebuilt != 0 || mWarm.Relinked {
		t.Fatalf("warm Plan9Asm rebuild expected PlanCacheHit=true CGUsRebuilt=0 Relinked=false, got %+v", mWarm)
	}
	if mWarm.StageDurations.Plan9Asm != 0 {
		t.Fatalf("warm Plan9Asm rebuild must hit pre-asm cache (Plan9Asm=0), got %s", mWarm.StageDurations.Plan9Asm)
	}
	if gotWarm := runNativeBinary(t, resWarm.OutputPath); gotWarm != want {
		t.Fatalf("warm Plan9Asm output = %q, want %q", gotWarm, want)
	}

	t.Logf("Stage7_Plan9Asm OK (%s/%s): size=%dB cold=%s (asm=%s) warm=%s (asm=%s)",
		spec.GOOS, spec.GOARCH, mCold.ArtifactSizeBytes,
		mCold.StageDurations.Total, mCold.StageDurations.Plan9Asm,
		mWarm.StageDurations.Total, mWarm.StageDurations.Plan9Asm)
}

// TestE2E_RealRepoDemos_GoParity compiles, links, and executes real standalone
// repository regression programs from `_demo/go` and `_cmptest` and checks
// exact stdout/stderr parity against stock `go run`.
func TestE2E_RealRepoDemos_GoParity(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go binary not available on PATH")
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	cases := []struct {
		name   string
		modRel string
		pkg    string
	}{
		{name: "demo_issue1538", modRel: "_demo/go", pkg: "./issue1538"},
		{name: "demo_linkname", modRel: "_demo/go", pkg: "./linkname"},
		{name: "cmptest_defer", modRel: ".", pkg: "./_cmptest/defer"},
		{name: "cmptest_errors", modRel: ".", pkg: "./_cmptest/errors"},
		{name: "cmptest_interf", modRel: ".", pkg: "./_cmptest/interf"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := filepath.Join(repoRoot, filepath.FromSlash(tc.modRel))
			if _, err := os.Stat(filepath.Join(modDir, "go.mod")); err != nil {
				t.Skipf("module %s not present: %v", modDir, err)
			}

			goCmd := exec.Command("go", "run", tc.pkg)
			goCmd.Dir = modDir
			goCmd.Env = append(os.Environ(), "GOWORK=off")
			var wantOut, wantErr bytes.Buffer
			goCmd.Stdout = &wantOut
			goCmd.Stderr = &wantErr
			if err := goCmd.Run(); err != nil {
				t.Fatalf("stock `go run %s` failed: %v\nstdout:\n%s\nstderr:\n%s", tc.pkg, err, wantOut.String(), wantErr.String())
			}

			binPath := filepath.Join(t.TempDir(), tc.name)
			res, m, err := drv.BuildWithMetrics(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: binPath,
				Target:     spec,
				OptLevel:   build.OptO2,
				GCProfile:  "precise",
				CoroMode:   "stackless",
			}, tc.pkg)
			if err != nil {
				t.Fatalf("NewGen build %s/%s failed: %v", tc.modRel, tc.pkg, err)
			}

			llgoCmd := exec.Command(res.OutputPath)
			var gotOut, gotErr bytes.Buffer
			llgoCmd.Stdout = &gotOut
			llgoCmd.Stderr = &gotErr
			if err := llgoCmd.Run(); err != nil {
				t.Fatalf("NewGen binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", tc.name, err, gotOut.String(), gotErr.String())
			}
			if gotOut.String() != wantOut.String() || gotErr.String() != wantErr.String() {
				t.Fatalf("%s parity mismatch:\ngot  stdout=%q stderr=%q\nwant stdout=%q stderr=%q",
					tc.name, gotOut.String(), gotErr.String(), wantOut.String(), wantErr.String())
			}
			t.Logf("%s OK: size=%dB total=%s", tc.name, m.ArtifactSizeBytes, m.StageDurations.Total)
		})
	}
}
