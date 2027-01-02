package irgate_test

import (
	"context"
	"debug/macho"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

const sizeBackendDataConstGateProgram = `package main

import (
	"reflect"
	"runtime"
	"strings"
)

var sinkStr string

//go:noinline
func recordCall(a, b, c int) (int, int) {
	_, _, line, ok := runtime.Caller(1)
	if !ok {
		panic("caller failed")
	}
	return a + b + c, line
}

//go:noinline
func repeatedCallerA() (int, int, int) {
	s1, l1 := recordCall(100, 200, 300)
	s2, l2 := recordCall(101, 201, 301)
	return s1 + s2, l1, l2
}

//go:noinline
func repeatedCallerB() (int, int, int) {
	s1, l1 := recordCall(100, 200, 300)
	s2, l2 := recordCall(101, 201, 301)
	return s1 + s2, l1, l2
}

func inlinedCallerHelper(x int) (int, int) {
	return recordCall(x, x+1, x+2)
}

//go:noinline
func callInlinedSite() (int, int) {
	return inlinedCallerHelper(10)
}

//go:noinline
func identicalFnA(x int) int {
	return x*3 + 7
}

//go:noinline
func identicalFnB(x int) int {
	return x*3 + 7
}

//go:noinline
func useDupStringsA() string {
	return "shared-backend-const-dedup-literal-payload"
}

//go:noinline
func useDupStringsB() string {
	return "shared-backend-const-dedup-literal-payload"
}

//go:noinline
func panicAtKnownLine() {
	panic("known-oz-panic")
}

//go:noinline
func recoverStackLine() (int, string) {
	var line int
	var name string
	func() {
		defer func() {
			if recover() == nil {
				panic("expected panic")
			}
			var pcs [32]uintptr
			n := runtime.Callers(1, pcs[:])
			frames := runtime.CallersFrames(pcs[:n])
			for {
				f, more := frames.Next()
				if strings.HasSuffix(f.Function, ".panicAtKnownLine") {
					line = f.Line
					name = f.Function
					return
				}
				if !more {
					break
				}
			}
		}()
		panicAtKnownLine()
	}()
	return line, name
}

func main() {
	sumA, a1, a2 := repeatedCallerA()
	sumB, b1, b2 := repeatedCallerB()
	if sumA != 1203 || sumB != 1203 {
		panic("bad sum")
	}
	if a1 == a2 || a2 != a1+1 || b1 == b2 || b2 != b1+1 || a1 == b1 {
		panic("bad outlined caller line numbers")
	}
	sumInl, inlLine := callInlinedSite()
	if sumInl != 33 || inlLine == 0 {
		panic("bad inlined caller line")
	}
	if reflect.ValueOf(identicalFnA).Pointer() == reflect.ValueOf(identicalFnB).Pointer() {
		panic("function pointer identity broken")
	}
	if useDupStringsA() != useDupStringsB() {
		panic("dedup string mismatch")
	}
	sinkStr = useDupStringsA()
	pLine, pName := recoverStackLine()
	if pLine == 0 || !strings.HasSuffix(pName, ".panicAtKnownLine") {
		panic("bad panic stack trace")
	}
	println("SIZE_BACKEND_DATA_CONST_GATE_OK")
}
`

func TestE2E_SizeBackendDataConstGate(t *testing.T) {
	t.Parallel()
	drv, be := sharedTestDriverWithBackend(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/sizebackendgate\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", sizeBackendDataConstGateProgram)

	// 1. Inspect IR under -Oz vs -O2 on Darwin ARM64.
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve(darwin/arm64): %v", err)
	}
	cfgOz := build.Config{
		Dir:       modDir,
		Mode:      build.ModeExe,
		Target:    darwinSpec,
		OptLevel:  build.OptOz,
		GCProfile: "precise",
		CoroMode:  "stackless",
		LDFlags:   []string{"-s", "-w"},
	}
	artsOz, _, err := drv.InspectSelectedPackages(context.Background(), cfgOz, false, map[string]bool{"main": true}, ".")
	if err != nil {
		t.Fatalf("InspectSelectedPackages(-Oz): %v", err)
	}
	mainOz := artsOz["main"]
	if mainOz == nil || mainOz.IR == "" {
		t.Fatal("missing main -Oz IR")
	}
	if err := verifyArtifactsParallel(be.ClangPath(), artsOz); err != nil {
		t.Fatalf("LLVM IR verification (-Oz) failed: %v", err)
	}

	// Verify content-addressed constant dedup ($lc$) + Mach-O __TEXT,__llgo_ro1 under -Oz.
	if !strings.Contains(mainOz.IR, `= linkonce_odr hidden unnamed_addr constant`) ||
		!strings.Contains(mainOz.IR, `"$lc$1.`) ||
		!strings.Contains(mainOz.IR, `section "__TEXT,__llgo_ro1"`) {
		t.Fatalf("-Oz Darwin IR missing $lc$ dedup or __TEXT,__llgo_ro1:\n%s", mainOz.IR)
	}
	// Verify Darwin ARM64 default frame-pointer=non-leaf for compact unwind.
	if !strings.Contains(mainOz.IR, `"frame-pointer"="non-leaf"`) {
		t.Fatalf("-Oz Darwin IR missing frame-pointer=non-leaf:\n%s", mainOz.IR)
	}

	// 2. Verify -O2 IR has ZERO .loc anchors and ZERO $lc$ promotion (zero -O2 impact).
	cfgO2 := cfgOz
	cfgO2.OptLevel = build.OptO2
	cfgO2.LDFlags = nil
	artsO2, _, err := drv.InspectSelectedPackages(context.Background(), cfgO2, false, map[string]bool{"main": true}, ".")
	if err != nil {
		t.Fatalf("InspectSelectedPackages(-O2): %v", err)
	}
	mainO2 := artsO2["main"]
	if mainO2 == nil || mainO2.IR == "" {
		t.Fatal("missing main -O2 IR")
	}
	if strings.Contains(mainO2.IR, `"$lc$`) {
		t.Fatalf("-O2 IR unexpectedly emitted $lc$ constant dedup:\n%s", mainO2.IR)
	}
	if fnIR := llvm.ExtractFuncIR(mainO2.IR, "main.repeatedCallerA"); strings.Contains(fnIR, "asm sideeffect") {
		t.Fatalf("-O2 IR unexpectedly emitted .loc anchor:\n%s", fnIR)
	}

	// 3. Build and execute the host -Oz -s -w binary to verify end-to-end soundness.
	hostSpec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve(host): %v", err)
	}
	outBin := filepath.Join(modDir, "size_backend_gate")
	if runtime.GOOS == "windows" {
		outBin += ".exe"
	}
	hostCfg := build.Config{
		Dir:        modDir,
		Mode:       build.ModeExe,
		OutputPath: outBin,
		Target:     hostSpec,
		OptLevel:   build.OptOz,
		GCProfile:  "precise",
		CoroMode:   "stackless",
		LDFlags:    []string{"-s", "-w"},
	}
	if _, err := drv.Build(context.Background(), hostCfg, "."); err != nil {
		t.Fatalf("host -Oz -s -w Build: %v", err)
	}
	out, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("host -Oz -s -w binary failed (%v):\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "SIZE_BACKEND_DATA_CONST_GATE_OK") {
		t.Fatalf("unexpected binary output:\n%s", string(out))
	}
	if runtime.GOOS == "darwin" {
		mf, err := macho.Open(outBin)
		if err != nil {
			t.Fatalf("macho.Open: %v", err)
		}
		defer mf.Close()
		if sec := mf.Section("__llgo_ro1"); sec == nil || sec.Size == 0 {
			t.Fatalf("Darwin -Oz binary missing non-empty __TEXT,__llgo_ro1 section")
		}
	}
}
