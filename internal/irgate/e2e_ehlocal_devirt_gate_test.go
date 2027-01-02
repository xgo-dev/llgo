package irgate_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

const ehLocalDevirtGateProgram = `package main

import "runtime"

type localTag struct {
	code int
}

//go:noinline
func localPanicRecover(x int) (res int) {
	defer func() {
		if r := recover(); r != nil {
			if lt, ok := r.(localTag); ok {
				res = lt.code + 100
			}
		}
	}()
	if x < 0 {
		panic(localTag{code: -x})
	}
	return x * 2
}

func failLocalTag(code int) {
	panic(localTag{code: code})
}

//go:noinline
func localHelperPanicRecover(x int) (res int) {
	defer func() {
		if r := recover(); r != nil {
			if lt, ok := r.(localTag); ok {
				res = lt.code + 200
			}
		}
	}()
	if x < 0 {
		failLocalTag(-x)
	}
	return x + 1
}

//go:noinline
func localPanicNilRecover(trigger bool) (gotNilErr bool) {
	defer func() {
		if r := recover(); r != nil {
			_, gotNilErr = r.(*runtime.PanicNilError)
		}
	}()
	if trigger {
		panic(nil)
	}
	return false
}

//go:noinline
func nonLocalPanicker(x int) {
	if x < 0 {
		panic(localTag{code: -x})
	}
}

//go:noinline
func escapingNonLocalRecover(x int) (res int) {
	defer func() {
		if r := recover(); r != nil {
			if lt, ok := r.(localTag); ok {
				res = lt.code + 300
			}
		}
	}()
	nonLocalPanicker(x)
	return x * 3
}

//go:noinline
func repanicNonMatching(v any) (res int) {
	defer func() {
		if r := recover(); r != nil {
			if lt, ok := r.(localTag); ok {
				res = lt.code + 400
			} else {
				panic(r)
			}
		}
	}()
	if v != nil {
		panic(v)
	}
	return 1
}

//go:noinline
func catchRepanic(v any) (caught any) {
	defer func() {
		caught = recover()
	}()
	_ = repanicNonMatching(v)
	return nil
}

func main() {
	if got := localPanicRecover(-7); got != 107 {
		panic("localPanicRecover panic mismatch")
	}
	if got := localPanicRecover(9); got != 18 {
		panic("localPanicRecover normal mismatch")
	}
	if got := localHelperPanicRecover(-5); got != 205 {
		panic("localHelperPanicRecover panic mismatch")
	}
	if got := localHelperPanicRecover(5); got != 6 {
		panic("localHelperPanicRecover normal mismatch")
	}
	if !localPanicNilRecover(true) || localPanicNilRecover(false) {
		panic("localPanicNilRecover mismatch")
	}
	if got := escapingNonLocalRecover(-4); got != 304 {
		panic("escapingNonLocalRecover panic mismatch")
	}
	if got := escapingNonLocalRecover(4); got != 12 {
		panic("escapingNonLocalRecover normal mismatch")
	}
	if got := repanicNonMatching(localTag{code: 6}); got != 406 {
		panic("repanicNonMatching match mismatch")
	}
	if got := catchRepanic("escape"); got != "escape" {
		panic("catchRepanic mismatch")
	}
	println("EHLOCAL_GATE_OK")
}
`

// TestE2E_EHLocalDevirtIRGate permanently guards local panic/recover
// non-unwinding devirtualization at both pre-O2 and post-O2 LLVM IR levels:
//  1. Local defer+recover with direct panic or small always-panicking helper
//     compiles with ZERO calls to runtime.gopanic/runtime.gorecover and ZERO
//     invoke/landingpad/personality EH instructions (pure direct local branch).
//  2. Escaping/non-local panics through a //go:noinline callee still emit
//     runtime.gopanic, Tier-2 Return-Flag unwinding (runtime.ehTakeUnwind /
//     runtime.ehSetUnwind, 0 invoke/landingpad), and runtime.gorecover, while
//     repanic + Go 1.21+ panic(nil) preserve exact runtime semantics.
func TestE2E_EHLocalDevirtIRGate(t *testing.T) {
	t.Parallel()
	drv, be := sharedTestDriverWithBackend(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ehlocalgate\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", ehLocalDevirtGateProgram)

	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}
	cfg := build.Config{
		Dir:       modDir,
		Mode:      build.ModeExe,
		Target:    linSpec,
		OptLevel:  build.OptO2,
		GCProfile: "precise",
		CoroMode:  "stackless",
	}

	arts, _, err := drv.InspectSelectedPackages(context.Background(), cfg, false, map[string]bool{"main": true}, ".")
	if err != nil {
		t.Fatalf("InspectSelectedPackages(-O2): %v", err)
	}
	mainArt := arts["main"]
	if mainArt == nil || mainArt.IR == "" {
		t.Fatal("missing main package IR")
	}
	if err := verifyArtifactsParallel(be.ClangPath(), arts); err != nil {
		t.Fatalf("LLVM IR verification failed: %v", err)
	}

	// Lock exact LLGo-emitted normalized LLVM IR (deterministic across LLVM
	// versions and host OSes) in a dedicated golden snapshot.
	mod := parseIRModule(mainArt.IR)
	snap := buildFullIRSnapshot(mod, []string{
		"main.localPanicRecover",
		"main.localHelperPanicRecover",
		"main.localPanicNilRecover",
		"main.escapingNonLocalRecover",
		"main.escapingNonLocalRecover$func1",
		"main.repanicNonMatching",
	})
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "local_panic_recover_devirt.ir.snap"), snap)

	assertZeroUnwind := func(label, ir string) {
		t.Helper()
		for _, sym := range []string{"main.localPanicRecover", "main.localHelperPanicRecover"} {
			fnIR := llvm.ExtractFuncIR(ir, sym)
			if fnIR == "" {
				t.Fatalf("%s: missing IR for %s", label, sym)
			}
			for _, forbidden := range []string{
				"runtime.gopanic",
				"runtime.gorecover",
				"runtime.ehTakeUnwind",
				"invoke ",
				"landingpad ",
				"__llgo_eh_personality",
			} {
				if strings.Contains(fnIR, forbidden) {
					t.Errorf("%s: %s unexpectedly retained %q:\n%s", label, sym, forbidden, fnIR)
				}
			}
		}

		// Local panic(nil) must materialize *runtime.PanicNilError without unwinding.
		nilIR := llvm.ExtractFuncIR(ir, "main.localPanicNilRecover")
		if nilIR == "" {
			t.Fatalf("%s: missing IR for main.localPanicNilRecover", label)
		}
		for _, forbidden := range []string{"runtime.gopanic", "invoke ", "landingpad "} {
			if strings.Contains(nilIR, forbidden) {
				t.Errorf("%s: main.localPanicNilRecover unexpectedly retained %q:\n%s", label, forbidden, nilIR)
			}
		}
		if !strings.Contains(nilIR, "runtime.ehPanicNilError") {
			t.Errorf("%s: main.localPanicNilRecover missing runtime.ehPanicNilError:\n%s", label, nilIR)
		}

		// Negative check: non-local escaping panics must retain real EH unwinding.
		panickerIR := llvm.ExtractFuncIR(ir, "main.nonLocalPanicker")
		if panickerIR == "" || !strings.Contains(panickerIR, "runtime.gopanic") {
			t.Errorf("%s: main.nonLocalPanicker must retain runtime.gopanic:\n%s", label, panickerIR)
		}
		escIR := llvm.ExtractFuncIR(ir, "main.escapingNonLocalRecover")
		if escIR == "" || !strings.Contains(escIR, "runtime.ehTakeUnwind") || !strings.Contains(escIR, "runtime.ehSetUnwind") {
			t.Errorf("%s: main.escapingNonLocalRecover must retain Tier-2 Return-Flag unwind (ehTakeUnwind+ehSetUnwind) for non-local panics:\n%s", label, escIR)
		}
		if strings.Contains(escIR, "invoke ") || strings.Contains(escIR, "landingpad ") {
			t.Errorf("%s: main.escapingNonLocalRecover must use Tier-2 Return-Flag with 0 invoke/landingpad:\n%s", label, escIR)
		}
		escDeferIR := llvm.ExtractFuncIR(ir, "main.escapingNonLocalRecover$func1")
		if escDeferIR == "" || !strings.Contains(escDeferIR, "runtime.gorecover") {
			t.Errorf("%s: main.escapingNonLocalRecover$func1 must retain runtime.gorecover:\n%s", label, escDeferIR)
		}

		// Negative check: non-matching repanic path must still invoke runtime.gopanic.
		repanicIR := llvm.ExtractFuncIR(ir, "main.repanicNonMatching")
		if repanicIR == "" || !strings.Contains(repanicIR, "runtime.gopanic") {
			t.Errorf("%s: main.repanicNonMatching must retain runtime.gopanic on non-matching repanic:\n%s", label, repanicIR)
		}
	}

	assertZeroUnwind("pre-O2", mainArt.IR)

	if be.SupportsIR21Clang() {
		cmd := exec.Command(be.ClangPath(), "-target", "x86_64-unknown-linux-gnu", "-x", "ir", "-O2", "-S", "-emit-llvm", "-Wno-override-module", "-", "-o", "-")
		cmd.Stdin = strings.NewReader(mainArt.IR)
		var optOut, optErr bytes.Buffer
		cmd.Stdout = &optOut
		cmd.Stderr = &optErr
		if err := cmd.Run(); err != nil {
			t.Fatalf("clang -O2 -S -emit-llvm failed: %v\nstderr:\n%s", err, optErr.String())
		}
		assertZeroUnwind("post-O2", optOut.String())
	}

	// Execute end-to-end on native POSIX hosts to confirm exact runtime semantics.
	if runtime.GOOS != "windows" && runtime.GOARCH != "wasm" {
		hostSpec, _ := requireNativeToolchain(t)
		hostCfg := cfg
		hostCfg.Target = hostSpec
		hostCfg.OutputPath = filepath.Join(t.TempDir(), "ehlocal_gate")
		res, err := drv.Build(context.Background(), hostCfg, ".")
		if err != nil {
			t.Fatalf("Build(-O2): %v", err)
		}
		if got := runNativeBinary(t, res.OutputPath); got != "EHLOCAL_GATE_OK" {
			t.Fatalf("expected EHLOCAL_GATE_OK, got %q", got)
		}
	}
}
