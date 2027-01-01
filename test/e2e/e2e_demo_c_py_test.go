package e2e

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func hasPkgConfig(name string) bool {
	pkgCfg, err := exec.LookPath("pkg-config")
	if err != nil {
		return false
	}
	return exec.Command(pkgCfg, "--exists", name).Run() == nil
}

// TestE2E_DemoC_Standalone verifies standalone _demo/c programs that do not
// require an unmerged external goplus/lib release: cabisret, cabi, and cgofull.
func TestE2E_DemoC_Standalone(t *testing.T) {
	t.Parallel()
	requireClang(t)
	demoCDir := filepath.Join(resolvedRepoRoot, "_demo", "c")

	t.Run("cabisret", func(t *testing.T) {
		t.Parallel()
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:      demoCDir,
			Output:   filepath.Join(t.TempDir(), "cabisret"),
			Opt:      "-O2",
			Patterns: []string{"./cabisret"},
		})
		out := runDemoBinaryCombined(t, binPath, demoCDir)
		if strings.TrimSpace(out) != "262145 2" {
			t.Fatalf("cabisret output = %q, want %q", strings.TrimSpace(out), "262145 2")
		}
	})

	t.Run("cabi", func(t *testing.T) {
		t.Parallel()
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:      demoCDir,
			Output:   filepath.Join(t.TempDir(), "cabi"),
			Opt:      "-O2",
			Patterns: []string{"./cabi"},
		})
		out := runDemoBinaryCombined(t, binPath, demoCDir)
		for _, want := range []string{
			"=> demo32 1124",
			"=> pt64 1024 -1024",
			"=> fd1 1 2",
			"=> fd2 1 2",
			"=> f2id 1 2 3.1",
			"=> export 1 2 8",
			"=> callback 1 2 8 1 2 1 2 3",
			"callback1 ret: 2,4",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("cabi output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("cgofull", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("python3-embed pkg-config smoke runs on Unix hosts")
		}
		if !hasPkgConfig("python3-embed") {
			t.Skip("pkg-config python3-embed not installed")
		}
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:      demoCDir,
			Output:   filepath.Join(t.TempDir(), "cgofull"),
			Opt:      "-O2",
			Patterns: []string{"./cgofull"},
		})
		out := runDemoBinaryCombined(t, binPath, demoCDir)
		for _, want := range []string{
			"print_foo: 1",
			"foo in bar: 1",
			"FOO is defined",
			"BAR is defined",
			"POSIX is defined",
			"35",
			"1.0.0",
			"305419896",
			"test_void",
			"cb result: 124",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("cgofull output missing %q:\n%s", want, out)
			}
		}
	})
}

// TestE2E_CGoMultiFilePreambles verifies per-file static C preamble isolation,
// package-wide #cgo CFLAGS propagation, and cold/warm L2 cache stability.
func TestE2E_CGoMultiFilePreambles(t *testing.T) {
	t.Parallel()
	requireClang(t)

	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cgo-multi-cache")
	writeTestFile(t, modDir, "go.mod", "module example.com/cgomulti\n\ngo 1.24\n")
	writeTestFile(t, modDir, "a.go", `package main

/*
#cgo CFLAGS: -DFLAG_A=10
static int helper(int x) {
	return x + FLAG_A + FLAG_B;
}
static int only_a(int x) {
	return x + 1;
}
*/
import "C"

func callA(x int) int {
	return int(C.helper(C.int(x))) + int(C.only_a(C.int(x)))
}
`)
	writeTestFile(t, modDir, "b.go", `package main

/*
#cgo CFLAGS: -DFLAG_B=20
static int helper(int x) {
	return x*100 + FLAG_A + FLAG_B;
}
*/
import "C"

func callB(x int) int {
	return int(C.helper(C.int(x)))
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import "fmt"

func main() {
	fmt.Printf("a=%d b=%d\n", callA(5), callB(5))
}
`)

	env := []string{"LLGO_CACHE=" + cacheDir}
	outBin := filepath.Join(t.TempDir(), "cgomulti")
	bin1, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: outBin,
		Opt:    "-O2",
		Env:    env,
	})
	if got := strings.TrimSpace(string(runNativeBinaryRaw(t, bin1))); got != "a=41 b=530" {
		t.Fatalf("cold multi-file cgo output = %q, want %q", got, "a=41 b=530")
	}

	// Rebuild from warm L2 disk cache to verify multi-unit companion C round-trip.
	outBin2 := filepath.Join(t.TempDir(), "cgomulti-warm")
	bin2, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: outBin2,
		Opt:    "-O2",
		Env:    env,
	})
	if got := strings.TrimSpace(string(runNativeBinaryRaw(t, bin2))); got != "a=41 b=530" {
		t.Fatalf("warm multi-file cgo output = %q, want %q", got, "a=41 b=530")
	}
}

// TestE2E_ExternalLinknameGlobalAliases verifies that multiple Go globals
// binding the same external C symbol via //go:linkname and //llgo:link share
// a single native global declaration without duplicate-symbol lowering errors.
func TestE2E_ExternalLinknameGlobalAliases(t *testing.T) {
	t.Parallel()
	requireClang(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/extalias\n\ngo 1.24\n")
	writeTestFile(t, modDir, "native.c", `//go:build llgo
#include <stdint.h>

int32_t llgo_ext_alias_val = 42;

int32_t llgo_ext_alias_read(void) {
	return llgo_ext_alias_val;
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	_ "unsafe"
)

//go:linkname valA C.llgo_ext_alias_val
var valA int32

//llgo:link valB C.llgo_ext_alias_val
var valB int32

//go:linkname readNative C.llgo_ext_alias_read
func readNative() int32

func main() {
	if &valA != &valB {
		panic("external aliases have distinct addresses")
	}
	initA, initB := valA, valB
	valA = 99
	fmt.Printf("init=%d/%d updated=%d/%d/%d\n", initA, initB, valA, valB, readNative())
}
`)

	binPath, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: filepath.Join(t.TempDir(), "extalias"),
		Opt:    "-O2",
	})
	got := strings.TrimSpace(string(runNativeBinaryRaw(t, binPath)))
	want := "init=42/42 updated=99/99/99"
	if got != want {
		t.Fatalf("external global alias output = %q, want %q", got, want)
	}
}

// TestE2E_CPythonEmbedSmoke exercises the pure CPython C-API embedding pattern
// used by goplus/lib#76 (py/) and _demo/py/basic whenever python3-embed is
// available via pkg-config.
func TestE2E_CPythonEmbedSmoke(t *testing.T) {
	t.Parallel()
	requireClang(t)
	if runtime.GOOS == "windows" {
		t.Skip("python3-embed pkg-config smoke runs on Unix hosts")
	}
	if !hasPkgConfig("python3-embed") {
		t.Skip("pkg-config python3-embed not installed")
	}

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/pysmk\n\ngo 1.24\n")
	writeTestFile(t, modDir, "cgo_llgo.go", `//go:build llgo

package main

// #cgo pkg-config: python3-embed
import "C"
`)
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	_ "unsafe"
)

type pyObject struct{ _ [0]byte }

//llgo:link pyIsInit C.Py_IsInitialized
func pyIsInit() int32 { panic("llgo:link") }

//llgo:link pyInit C.Py_Initialize
func pyInit() { panic("llgo:link") }

//llgo:link pyImport C.PyImport_ImportModule
func pyImport(name *byte) *pyObject { panic("llgo:link") }

//llgo:link pyGetAttr C.PyObject_GetAttrString
func pyGetAttr(o *pyObject, name *byte) *pyObject { panic("llgo:link") }

//llgo:link pyCallOne C.PyObject_CallOneArg
func pyCallOne(fn, arg *pyObject) *pyObject { panic("llgo:link") }

//llgo:link pyFloatFrom C.PyFloat_FromDouble
func pyFloatFrom(v float64) *pyObject { panic("llgo:link") }

//llgo:link pyFloatAs C.PyFloat_AsDouble
func pyFloatAs(o *pyObject) float64 { panic("llgo:link") }

//llgo:link pyListNew C.PyList_New
func pyListNew(n int) *pyObject { panic("llgo:link") }

//llgo:link pyListSet C.PyList_SetItem
func pyListSet(list *pyObject, idx int, item *pyObject) int32 { panic("llgo:link") }

//llgo:link pyDecRef C.Py_DecRef
func pyDecRef(o *pyObject) { panic("llgo:link") }

func cstr(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

func main() {
	if pyIsInit() == 0 {
		pyInit()
	}
	mathMod := pyImport(cstr("math"))
	sqrtFn := pyGetAttr(mathMod, cstr("sqrt"))
	two := pyFloatFrom(2.0)
	res := pyCallOne(sqrtFn, two)
	sqrt2 := pyFloatAs(res)
	pyDecRef(res)
	pyDecRef(two)
	pyDecRef(sqrtFn)

	piObj := pyGetAttr(mathMod, cstr("pi"))
	pi := pyFloatAs(piObj)
	pyDecRef(piObj)
	pyDecRef(mathMod)

	statsMod := pyImport(cstr("statistics"))
	meanFn := pyGetAttr(statsMod, cstr("mean"))
	vals := []float64{1.0, 2.0, 3.0, 4.0, 4.0}
	list := pyListNew(len(vals))
	for i, v := range vals {
		pyListSet(list, i, pyFloatFrom(v))
	}
	meanObj := pyCallOne(meanFn, list)
	mean := pyFloatAs(meanObj)
	pyDecRef(meanObj)
	pyDecRef(list)
	pyDecRef(meanFn)
	pyDecRef(statsMod)

	fmt.Printf("sqrt=%.6f pi=%.6f mean=%.6f\n", sqrt2, pi, mean)
}
`)

	binPath, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: filepath.Join(t.TempDir(), "pysmk"),
		Opt:    "-O2",
	})
	got := strings.TrimSpace(string(runNativeBinaryRaw(t, binPath)))
	want := "sqrt=1.414214 pi=3.141593 mean=2.800000"
	if got != want {
		t.Fatalf("CPython embed output = %q, want %q", got, want)
	}
}

func runDemoBinaryCombined(t *testing.T, binPath, workDir string) string {
	t.Helper()
	var combined bytes.Buffer
	err := runWithETXTBSYRetry(context.Background(), func() error {
		combined.Reset()
		cmd := exec.Command(binPath)
		cmd.Dir = workDir
		cmd.Stdout = &combined
		cmd.Stderr = &combined
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("run %s failed: %v\noutput:\n%s", binPath, err, combined.String())
	}
	return combined.String()
}
