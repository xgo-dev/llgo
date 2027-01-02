package irgate_test

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

const sizeIPAEHGoldenGateProgram = `package main

import "unsafe"

type efaceHdr struct {
	typ  unsafe.Pointer
	word unsafe.Pointer
}

type typeInfo struct {
	kind uint8
}

//go:noinline
func (t *typeInfo) Kind() uint8 {
	return t.kind
}

//go:noinline
func DirectBareRecover() any {
	return recover()
}

//go:noinline
func CallerOfBareRecover() any {
	return DirectBareRecover()
}

//go:noinline
func mayPanicHelper(x int) int {
	if x < 0 {
		panic("self-boom")
	}
	return x + 1
}

//go:noinline
func SelfContainedDefer(x int) (res int) {
	defer func() {
		if recover() != nil {
			res = -1
		}
	}()
	return mayPanicHelper(x)
}

//go:noinline
func CallerOfSelfContained(x int) int {
	return SelfContainedDefer(x) + 10
}

//go:noinline
func DirectDeferBuiltinRecover(x int) int {
	defer recover()
	if x < 0 {
		panic("direct-defer-boom")
	}
	return x + 2
}

//go:noinline
func CallerOfDeferBuiltinRecover(x int) int {
	return DirectDeferBuiltinRecover(x) + 20
}

//go:noinline
func MakeConstByteSlice() []byte {
	b := make([]byte, 16)
	b[0] = 7
	return b
}

//go:noinline
func ConcatBounded(cond bool, r rune) string {
	s := "a"
	if cond {
		s = "bb"
	}
	return s + string(r)
}

//go:noinline
func HasPrefixLike(s, prefix string) bool {
	return len(s) >= len(prefix) && s[0:len(prefix)] == prefix
}

//go:noinline
func TypePtrOfLike(a any) unsafe.Pointer {
	e := (*efaceHdr)(unsafe.Pointer(&a))
	return e.typ
}

//go:noinline
func CheckedKindLike(t *typeInfo) uint8 {
	if t == nil {
		return 0
	}
	return t.Kind()
}

//go:noinline
func CallNoPanicHelpers(s, p string, a any, t *typeInfo) int {
	n := 0
	if HasPrefixLike(s, p) {
		n += 1
	}
	if TypePtrOfLike(a) != nil {
		n += 2
	}
	return n + int(CheckedKindLike(t))
}

var (
	sinkSlice []byte
	sinkStr   string
	sinkInt   int
)

type ptrBox struct {
	p *int
}

func wbStoreHelper(dst *ptrBox, v *int) {
	dst.p = v
}

//go:noinline
func sinkCall(x int) int {
	return x ^ 0x55
}

func callWrapHelper(x int) int {
	y := (x + 1) ^ 3
	z := y * 5
	return sinkCall(z) + 7
}

func tinyPureLeaf(x int) int {
	return x + 3
}

//go:noinline
func SizeCallerA(dst *ptrBox, v *int, x int) int {
	wbStoreHelper(dst, v)
	return tinyPureLeaf(callWrapHelper(x))
}

//go:noinline
func SizeCallerB(dst *ptrBox, v *int, x int) int {
	wbStoreHelper(dst, v)
	return tinyPureLeaf(callWrapHelper(x + 1))
}

//go:noinline
func nestedOuterPanicWithSelfContainedDefer() (caught any) {
	defer func() {
		caught = recover()
	}()
	defer func() {
		if SelfContainedDefer(5) != 6 {
			panic("bad-self-contained")
		}
	}()
	panic("outer-1")
}

//go:noinline
func nestedOuterPanicWithDirectDeferRecover() (caught any) {
	defer func() {
		caught = recover()
	}()
	defer func() {
		if DirectDeferBuiltinRecover(5) != 7 {
			panic("bad-direct-defer")
		}
	}()
	panic("outer-2")
}

func main() {
	if CallerOfBareRecover() != nil {
		panic("bare")
	}
	if CallerOfSelfContained(-1) != 9 || CallerOfSelfContained(4) != 15 {
		panic("self")
	}
	if CallerOfDeferBuiltinRecover(4) != 26 {
		panic("defer-builtin")
	}
	if got := nestedOuterPanicWithSelfContainedDefer(); got != "outer-1" {
		panic("nested-self")
	}
	if got := nestedOuterPanicWithDirectDeferRecover(); got != "outer-2" {
		panic("nested-direct-defer")
	}
	sinkSlice = MakeConstByteSlice()
	if len(sinkSlice) != 16 || sinkSlice[0] != 7 {
		panic("makeslice")
	}
	sinkStr = ConcatBounded(true, 'Z')
	if sinkStr != "bbZ" {
		panic("concat")
	}
	ti := &typeInfo{kind: 9}
	sinkInt = CallNoPanicHelpers("hello", "he", 42, ti)
	if sinkInt != 12 {
		panic("nopanic")
	}
	v := 11
	box := &ptrBox{}
	if SizeCallerA(box, &v, 2)+SizeCallerB(box, &v, 3) == 0 || box.p != &v {
		panic("size-inline")
	}
	println("SIZE_IPA_EH_GOLDENGATE_OK")
}
`

func hasEHCallDepthIR(fnIR string) bool {
	if strings.Contains(fnIR, "m.ehCallDepth") {
		return true
	}
	// On 64-bit swiftself targets, m.ehCallDepth loads curM at [tls+16]
	// and updates [m+16] with add/sub i32 ..., 1.
	lines := strings.Split(fnIR, "\n")
	for i := 0; i+4 < len(lines); i++ {
		if strings.Contains(lines[i], "i64 16") &&
			strings.Contains(lines[i+1], "load ptr") &&
			strings.Contains(lines[i+2], "i64 16") &&
			strings.Contains(lines[i+3], "load i32") {
			return true
		}
	}
	return false
}

func hasEHPendingCheckIR(fnIR string) bool {
	return strings.Contains(fnIR, "i64 60") && strings.Contains(fnIR, "load i32")
}

// TestE2E_SizeIPAEHGoldenGate locks down Part 3A binary-size compiler gates:
//  1. IPA MayBareRecover elides m.ehCallDepth on callers of self-contained
//     defer-recover functions while keeping m.ehCallDepth on bare recover(),
//     self-contained defer owners, and direct `defer recover()` + its callers.
//  2. Call-site safe non-panicking checks + IPA MayPanic precision eliminate
//     ehPending checks on constant-bounded makeslice, bounded concatstrings,
//     and HasPrefix/TypeOf/checked-unpack helpers without stamping nounwind
//     on panicking runtime decls.
//  3. Size-aware GoIR inlining (-Os) refuses multi-caller WB and call-bearing
//     helpers while keeping -O2 unaffected.
func TestE2E_SizeIPAEHGoldenGate(t *testing.T) {
	t.Parallel()
	drv, be := sharedTestDriverWithBackend(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/sizeipaehgate\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", sizeIPAEHGoldenGateProgram)

	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}
	cfgOs := build.Config{
		Dir:       modDir,
		Mode:      build.ModeExe,
		Target:    linSpec,
		OptLevel:  build.OptOs,
		GCProfile: "precise",
		CoroMode:  "stackless",
	}
	artsOs, _, err := drv.InspectSelectedPackages(context.Background(), cfgOs, false, map[string]bool{"main": true}, ".")
	if err != nil {
		t.Fatalf("InspectSelectedPackages(-Os): %v", err)
	}
	mainOs := artsOs["main"]
	if mainOs == nil || mainOs.IR == "" {
		t.Fatal("missing main -Os IR")
	}
	if err := verifyArtifactsParallel(be.ClangPath(), artsOs); err != nil {
		t.Fatalf("LLVM IR verification (-Os) failed: %v", err)
	}

	cfgO2 := cfgOs
	cfgO2.OptLevel = build.OptO2
	artsO2, _, err := drv.InspectSelectedPackages(context.Background(), cfgO2, false, map[string]bool{"main": true}, ".")
	if err != nil {
		t.Fatalf("InspectSelectedPackages(-O2): %v", err)
	}
	mainO2 := artsO2["main"]
	if mainO2 == nil || mainO2.IR == "" {
		t.Fatal("missing main -O2 IR")
	}
	if err := verifyArtifactsParallel(be.ClangPath(), artsO2); err != nil {
		t.Fatalf("LLVM IR verification (-O2) failed: %v", err)
	}

	modOs := parseIRModule(mainOs.IR)
	snapOs := buildFullIRSnapshot(modOs, []string{
		"main.DirectBareRecover",
		"main.CallerOfBareRecover",
		"main.SelfContainedDefer",
		"main.CallerOfSelfContained",
		"main.DirectDeferBuiltinRecover",
		"main.CallerOfDeferBuiltinRecover",
		"main.MakeConstByteSlice",
		"main.ConcatBounded",
		"main.CallNoPanicHelpers",
		"main.SizeCallerA",
		"main.SizeCallerB",
	})
	modO2 := parseIRModule(mainO2.IR)
	snapO2 := buildFullIRSnapshot(modO2, []string{
		"main.SizeCallerA",
	})
	fullSnap := "; === -Os ===\n" + snapOs + "\n; === -O2 ===\n" + snapO2
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "size_ipa_eh_goldengate.ir.snap"), fullSnap)

	// 1. MayBareRecover ehCallDepth assertions.
	callerSelfIR := llvm.ExtractFuncIR(mainOs.IR, "main.CallerOfSelfContained")
	if callerSelfIR == "" {
		t.Fatal("missing IR for main.CallerOfSelfContained")
	}
	if hasEHCallDepthIR(callerSelfIR) {
		t.Errorf("main.CallerOfSelfContained must emit ZERO ehCallDepth instructions:\n%s", callerSelfIR)
	}
	for _, sym := range []string{
		"main.DirectBareRecover",
		"main.CallerOfBareRecover",
		"main.SelfContainedDefer",
		"main.DirectDeferBuiltinRecover",
		"main.CallerOfDeferBuiltinRecover",
	} {
		fnIR := llvm.ExtractFuncIR(mainOs.IR, sym)
		if fnIR == "" {
			t.Fatalf("missing IR for %s", sym)
		}
		if !hasEHCallDepthIR(fnIR) {
			t.Errorf("%s MUST retain ehCallDepth tracking for Go spec soundness:\n%s", sym, fnIR)
		}
	}

	// 2. Call-site safe non-panicking makeslice/concatstrings + IPA MayPanic assertions.
	mkIR := llvm.ExtractFuncIR(mainOs.IR, "main.MakeConstByteSlice")
	if !strings.Contains(mkIR, "runtime.makeslice") {
		t.Errorf("main.MakeConstByteSlice expected call to runtime.makeslice:\n%s", mkIR)
	}
	if hasEHPendingCheckIR(mkIR) {
		t.Errorf("main.MakeConstByteSlice must emit ZERO ehPending checks:\n%s", mkIR)
	}
	ccIR := llvm.ExtractFuncIR(mainOs.IR, "main.ConcatBounded")
	if !strings.Contains(ccIR, "runtime.concatstrings") {
		t.Errorf("main.ConcatBounded expected call to runtime.concatstrings:\n%s", ccIR)
	}
	if hasEHPendingCheckIR(ccIR) {
		t.Errorf("main.ConcatBounded must emit ZERO ehPending checks:\n%s", ccIR)
	}
	npIR := llvm.ExtractFuncIR(mainOs.IR, "main.CallNoPanicHelpers")
	if hasEHPendingCheckIR(npIR) {
		t.Errorf("main.CallNoPanicHelpers must emit ZERO ehPending checks:\n%s", npIR)
	}

	// 3. -Os refuses multi-caller WB & call bodies; -O2 stays unaffected.
	sizeAOs := llvm.ExtractFuncIR(mainOs.IR, "main.SizeCallerA")
	if !strings.Contains(sizeAOs, `"main.wbStoreHelper"`) || !strings.Contains(sizeAOs, `"main.callWrapHelper"`) {
		t.Errorf("-Os SizeCallerA must keep multi-caller wbStoreHelper and callWrapHelper out-of-line:\n%s", sizeAOs)
	}
	if strings.Contains(sizeAOs, `"main.tinyPureLeaf"`) {
		t.Errorf("-Os SizeCallerA expected tinyPureLeaf inlined:\n%s", sizeAOs)
	}
	sizeAO2 := llvm.ExtractFuncIR(mainO2.IR, "main.SizeCallerA")
	if strings.Contains(sizeAO2, `"main.wbStoreHelper"`) || strings.Contains(sizeAO2, `"main.callWrapHelper"`) {
		t.Errorf("-O2 SizeCallerA must remain unaffected and inline wbStoreHelper and callWrapHelper:\n%s", sizeAO2)
	}

	// 4. Native runtime soundness check (at -Os and -Oz).
	if runtime.GOOS != "windows" && runtime.GOARCH != "wasm" {
		hostSpec, _ := requireNativeToolchain(t)
		for _, optLvl := range []build.OptLevel{build.OptOs, build.OptOz, build.OptO2} {
			hostCfg := cfgOs
			hostCfg.Target = hostSpec
			hostCfg.OptLevel = optLvl
			hostCfg.OutputPath = filepath.Join(t.TempDir(), fmt.Sprintf("size_ipa_eh_gate_%d", optLvl))
			res, err := drv.Build(context.Background(), hostCfg, ".")
			if err != nil {
				t.Fatalf("Build(%v): %v", optLvl, err)
			}
			if got := runNativeBinary(t, res.OutputPath); got != "SIZE_IPA_EH_GOLDENGATE_OK" {
				t.Fatalf("Build(%v): expected SIZE_IPA_EH_GOLDENGATE_OK, got %q", optLvl, got)
			}
		}
	}
}
