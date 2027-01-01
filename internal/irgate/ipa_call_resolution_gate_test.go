package irgate_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

const ipaCallResolutionGateProgram = `package main

type doer interface {
	Do(int) int
}

type pureDoer struct{}

//go:noinline
func (pureDoer) Do(x int) int { return x + 4 }

type panicDoer struct{}

//go:noinline
func (panicDoer) Do(x int) int {
	if x < 0 {
		panic("iface-boom")
	}
	return x + 1
}

//go:noinline
func pureInc(x int) int { return x + 1 }

//go:noinline
func panicInc(x int) int {
	if x < 0 {
		panic("cb-boom")
	}
	return x + 2
}

//go:noinline
func recoverInc(x int) (res int) {
	defer func() {
		if recover() != nil {
			res = -1
		}
	}()
	if x < 0 {
		panic("rec-boom")
	}
	return x + 3
}

//go:noinline
func applyChecked(f func(int) int, x int) int {
	if f != nil {
		return f(x)
	}
	return x
}

//go:noinline
func runIfaceChecked(d doer, x int) int {
	if d != nil {
		return d.Do(x)
	}
	return x
}

//go:noinline
func makeStep(f func(int) int) func(int) int {
	return func(x int) int {
		if fn := f; fn != nil {
			return fn(x) + 1
		}
		return x
	}
}

var (
	pureHook        = pureInc
	deadHook        func(int) int
	globalPureStep  = makeStep(pureInc)
	globalPanicStep = makeStep(panicInc)
	sinkCleanDefer  int
)

//go:noinline
func cleanDefer(v int) { sinkCleanDefer += v }

//go:noinline
func callPureCB(x int) int { return applyChecked(pureInc, x) }

//go:noinline
func callPanicCB(x int) int { return applyChecked(panicInc, x) }

//go:noinline
func callRecoverCB(x int) int { return applyChecked(recoverInc, x) }

//go:noinline
func callPureIface(x int) int { return runIfaceChecked(pureDoer{}, x) }

//go:noinline
func callPanicIface(x int) int { return runIfaceChecked(panicDoer{}, x) }

//go:noinline
func callPureFactory(x int) int {
	if fn := globalPureStep; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func callPanicFactory(x int) int {
	if fn := globalPanicStep; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func callImmGlobalFunc(x int) int {
	if fn := pureHook; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func callImmNilFunc(x int) int {
	if fn := deadHook; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func deferAroundPureCB(x int) int {
	defer cleanDefer(1)
	return callPureCB(x)
}

//go:noinline
func deferAroundPanicCB(x int) (res int) {
	defer func() {
		if recover() != nil {
			res = 99
		}
	}()
	return callPanicCB(x)
}

func main() {
	if got := callPureCB(5); got != 6 {
		panic("callPureCB")
	}
	if got := callPanicCB(5); got != 7 {
		panic("callPanicCB")
	}
	if got := callRecoverCB(-1); got != -1 {
		panic("callRecoverCB")
	}
	if got := callPureIface(5); got != 9 {
		panic("callPureIface")
	}
	if got := callPanicIface(5); got != 6 {
		panic("callPanicIface")
	}
	if got := callPureFactory(5); got != 7 {
		panic("callPureFactory")
	}
	if got := callPanicFactory(5); got != 8 {
		panic("callPanicFactory")
	}
	if got := callImmGlobalFunc(5); got != 6 {
		panic("callImmGlobalFunc")
	}
	if got := callImmNilFunc(5); got != 5 {
		panic("callImmNilFunc")
	}
	if got := deferAroundPureCB(10); got != 11 || sinkCleanDefer != 1 {
		panic("deferAroundPureCB")
	}
	if got := deferAroundPanicCB(-1); got != 99 {
		panic("deferAroundPanicCB")
	}
	println("IPA_CALL_RES_GATE_OK")
}
`

// TestE2E_IPACallResolutionIRGate locks down end-to-end LLVM IR codegen for
// unified IPA call-target resolution across ParamCallMask, ParamIfaceCalls,
// FactoryClosureCalls (via ImmutableGlobalFactory), and immutable globals:
//  1. Pure callers emit nounwind call sites with zero runtime.gcPush* and zero
//     EH unwind checks around defer (deferAroundPureCB).
//  2. Panicking/recovering callbacks and interface receivers omit call-site
//     nounwind and preserve Tier-1 return-flag unwind edges (deferAroundPanicCB).
func TestE2E_IPACallResolutionIRGate(t *testing.T) {
	t.Parallel()
	drv, be := sharedTestDriverWithBackend(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ipacallresgate\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", ipaCallResolutionGateProgram)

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

	mod := parseIRModule(mainArt.IR)
	snap := buildFullIRSnapshot(mod, []string{
		"main.callPureCB",
		"main.callPanicCB",
		"main.callRecoverCB",
		"main.callPureIface",
		"main.callPanicIface",
		"main.callPureFactory",
		"main.callPanicFactory",
		"main.callImmGlobalFunc",
		"main.callImmNilFunc",
		"main.deferAroundPureCB",
		"main.deferAroundPanicCB",
	})
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "ipa_call_resolution.ir.snap"), snap)

	for _, sym := range []string{
		"main.callPureCB",
		"main.callPureIface",
		"main.callPureFactory",
		"main.callImmGlobalFunc",
		"main.callImmNilFunc",
	} {
		fnIR := llvm.ExtractFuncIR(mainArt.IR, sym)
		if fnIR == "" {
			t.Fatalf("missing IR for %s", sym)
		}
		if !irFuncHasAttr(mainArt.IR, fnIR, "nounwind") {
			t.Errorf("%s expected nounwind attribute:\n%s", sym, fnIR)
		}
		for _, forbidden := range []string{"runtime.gcPush", "invoke ", "landingpad "} {
			if strings.Contains(fnIR, forbidden) {
				t.Errorf("%s unexpectedly retained %q:\n%s", sym, forbidden, fnIR)
			}
		}
	}

	deferPureIR := llvm.ExtractFuncIR(mainArt.IR, "main.deferAroundPureCB")
	if deferPureIR == "" {
		t.Fatal("missing IR for main.deferAroundPureCB")
	}
	if !strings.Contains(deferPureIR, `call i64 @"main.callPureCB"`) || !strings.Contains(deferPureIR, `) nounwind`) {
		t.Errorf("main.deferAroundPureCB expected nounwind direct call to main.callPureCB:\n%s", deferPureIR)
	}
	if strings.Contains(deferPureIR, `invoke i64 @"main.callPureCB"`) {
		t.Errorf("main.deferAroundPureCB must NOT emit invoke around pure callback caller:\n%s", deferPureIR)
	}

	for _, tc := range []struct {
		sym      string
		callFrag string
	}{
		{"main.callPanicCB", `call i64 @"main.applyChecked"`},
		{"main.callRecoverCB", `call i64 @"main.applyChecked"`},
		{"main.callPanicIface", `call i64 @"main.runIfaceChecked"`},
		{"main.callPanicFactory", `call i64 (i64, ptr)`},
	} {
		fnIR := llvm.ExtractFuncIR(mainArt.IR, tc.sym)
		if fnIR == "" {
			t.Fatalf("missing IR for %s", tc.sym)
		}
		found := false
		for _, line := range strings.Split(fnIR, "\n") {
			if strings.Contains(line, tc.callFrag) {
				found = true
				if strings.Contains(line, "nounwind") {
					t.Errorf("%s call site must NOT carry nounwind:\n%s", tc.sym, fnIR)
				}
			}
		}
		if !found {
			t.Errorf("%s missing expected call %q:\n%s", tc.sym, tc.callFrag, fnIR)
		}
	}

	deferPanicIR := llvm.ExtractFuncIR(mainArt.IR, "main.deferAroundPanicCB")
	if deferPanicIR == "" || !strings.Contains(deferPanicIR, `runtime.ehTakeUnwind`) {
		t.Errorf("main.deferAroundPanicCB must retain Tier-1 return-flag unwind check:\n%s", deferPanicIR)
	}
	foundPanicCall := false
	for _, line := range strings.Split(deferPanicIR, "\n") {
		if strings.Contains(line, `call i64 @"main.callPanicCB"`) {
			foundPanicCall = true
			if strings.Contains(line, "nounwind") {
				t.Errorf("main.deferAroundPanicCB callPanicCB call must NOT carry nounwind:\n%s", deferPanicIR)
			}
		}
	}
	if !foundPanicCall {
		t.Errorf("main.deferAroundPanicCB missing call to main.callPanicCB:\n%s", deferPanicIR)
	}

	if runtime.GOOS != "windows" && runtime.GOARCH != "wasm" {
		hostSpec, _ := requireNativeToolchain(t)
		hostCfg := cfg
		hostCfg.Target = hostSpec
		hostCfg.OutputPath = filepath.Join(t.TempDir(), "ipa_call_res_gate")
		res, err := drv.Build(context.Background(), hostCfg, ".")
		if err != nil {
			t.Fatalf("Build(-O2): %v", err)
		}
		if got := runNativeBinary(t, res.OutputPath); got != "IPA_CALL_RES_GATE_OK" {
			t.Fatalf("expected IPA_CALL_RES_GATE_OK, got %q", got)
		}
	}
}

func irFuncHasAttr(fullIR, fnIR, attr string) bool {
	header := strings.SplitN(fnIR, "\n", 2)[0]
	for _, tok := range strings.Fields(header) {
		if tok == attr {
			return true
		}
		if strings.HasPrefix(tok, "#") {
			prefix := "attributes " + tok + " = {"
			for _, line := range strings.Split(fullIR, "\n") {
				if strings.HasPrefix(line, prefix) {
					for _, f := range strings.Fields(strings.TrimSuffix(strings.TrimPrefix(line, prefix), "}")) {
						if f == attr {
							return true
						}
					}
				}
			}
		}
	}
	return false
}
