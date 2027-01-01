package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func buildTestLLGOBin(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "llgo")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build llgo: %v\n%s", err, out)
	}
	return bin
}

func extractWorkDir(log string) string {
	for line := range strings.Lines(log) {
		if suffix, ok := strings.CutPrefix(line, "WORK="); ok {
			return strings.TrimSpace(suffix)
		}
	}
	return ""
}

func TestToolReduceCompileActionE2E(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Unix E2E test")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not available on PATH")
	}

	dir := t.TempDir()
	llgo := buildTestLLGOBin(t, dir)
	src := filepath.Join(dir, "src")
	cache := filepath.Join(dir, "cache")
	if err := os.MkdirAll(filepath.Join(src, "dep"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(src, rel)
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("go.mod", "module example.com/reduceme\n\ngo 1.24\n")
	write("dep/dep.go", `package dep
func Tag(n int) string {
	if n > 0 {
		return "pos"
	}
	return "neg"
}
func Extra(a, b int) int { return a*b + 1 }
`)
	write("extra1.go", `package main
import "example.com/reduceme/dep"
type NoiseA struct { X, Y int }
func noiseA1(n int) int { return dep.Extra(n, 2) }
func noiseA2(n int) int { return noiseA1(n) + 1 }
func noiseA3(n int) int { return noiseA2(n) + 2 }
`)
	write("extra2.go", `package main
var (
	noiseVar1 = 101
	noiseVar2 = 202
	noiseVar3 = 303
)
func noiseB1() int { return noiseVar1 + noiseVar2 + noiseVar3 }
func noiseB2() int { return noiseB1() * 2 }
`)
	write("extra3.go", `package main
const (
	noiseConst1 = 1
	noiseConst2 = 2
	noiseConst3 = 3
)
func noiseC1(x int) int { return x + noiseConst1 + noiseConst2 + noiseConst3 }
`)
	write("main.go", `package main

import (
	"runtime"
	"example.com/reduceme/dep"
)

func unusedMain1(a int) int { return a + noiseA3(a) }
func unusedMain2() int      { return noiseB2() + noiseC1(5) }

//go:noinline
func helper(n int) string {
	v := n + 1
	w := v * 2
	runtime.Gosched()
	return dep.Tag(w)
}

func trigger(n int) {
	a := n + 10
	b := a * 3
	println(a)
	println(b)
	var bad int = helper(n)
	_ = bad
}

func main() {
	println(unusedMain1(1), unusedMain2())
	trigger(7)
}
`)

	// 1. Capture a real failing compile action via `llgo build -x -work`.
	buildCmd := exec.CommandContext(t.Context(), llgo, "build", "-x", "-work", "-o", filepath.Join(dir, "app"), ".")
	buildCmd.Dir = src
	buildCmd.Env = append(os.Environ(), "GOWORK=off", "LLGO_CACHE="+cache, "TMPDIR="+dir)
	buildOut, buildErr := buildCmd.CombinedOutput()
	if buildErr == nil {
		t.Fatalf("expected failing build, succeeded:\n%s", buildOut)
	}
	workDir := extractWorkDir(string(buildOut))
	if workDir == "" {
		t.Fatalf("missing WORK= in build output:\n%s", buildOut)
	}

	// Find the captured main package manifest.
	manifests, err := filepath.Glob(filepath.Join(workDir, "*-package.json"))
	if err != nil || len(manifests) == 0 {
		t.Fatalf("missing captured package manifests in %s: %v", workDir, err)
	}
	var mainManifest string
	for _, p := range manifests {
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			t.Fatal(rerr)
		}
		var m struct{ Package, Action string }
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if m.Package == "main" && m.Action == "package" {
			mainManifest = p
			break
		}
	}
	if mainManifest == "" {
		t.Fatalf("missing main package manifest in %v", manifests)
	}
	origManifestData, err := os.ReadFile(mainManifest)
	if err != nil {
		t.Fatal(err)
	}

	// Delete the entire original source tree and build cache to prove sourceless reduction!
	for _, p := range []string{src, cache} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Run `llgo tool reduce` directly on the -work directory (tests auto-discovery too!).
	outDir := filepath.Join(dir, "reduced-compile")
	reduceCmd := exec.CommandContext(t.Context(), llgo,
		"tool", "reduce",
		"-action", workDir,
		"-match", "cannot use helper(n)",
		"-out", outDir,
		"-max-steps", "200",
	)
	reduceCmd.Dir = dir
	reduceCmd.Env = append(os.Environ(), "GOWORK=off", "TMPDIR="+dir)
	reduceOut, err := reduceCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llgo tool reduce failed: %v\n%s", err, reduceOut)
	}
	t.Logf("E2E compile reduce report:\n%s", reduceOut)

	report := string(reduceOut)
	if !strings.Contains(report, "files:       4 -> 1") {
		t.Errorf("expected files 4 -> 1 in report:\n%s", report)
	}
	if !strings.Contains(report, "dep_exports:") || !strings.Contains(report, "-> 0") {
		t.Errorf("expected dep_exports pruned to 0 in report:\n%s", report)
	}

	// Check repro.go dropped unrelated files/functions and hollowed helper.
	reproBytes, err := os.ReadFile(filepath.Join(outDir, "repro.go"))
	if err != nil {
		t.Fatalf("read repro.go: %v", err)
	}
	repro := string(reproBytes)
	t.Logf("Minimized repro.go:\n%s", repro)
	for _, dropped := range []string{"noiseA1", "noiseB1", "noiseC1", "unusedMain1", "unusedMain2", "runtime.Gosched", "dep.Tag", "println(a)", "println(b)"} {
		if strings.Contains(repro, dropped) {
			t.Errorf("minimized repro.go still contains %q:\n%s", dropped, repro)
		}
	}

	// 3. Verify `llgo tool compile -replay <reduced>/action.json` STILL reproduces the exact failure!
	replayOutPath := filepath.Join(dir, "replayed.out")
	replayCmd := exec.CommandContext(t.Context(), llgo,
		"tool", "compile",
		"-replay", filepath.Join(outDir, "action.json"),
		"-emit=package",
		"-o", replayOutPath,
	)
	replayOut, replayErr := replayCmd.CombinedOutput()
	if replayErr == nil || !strings.Contains(string(replayOut), "cannot use helper(n)") {
		t.Fatalf("reduced action replay did not reproduce failure: err=%v\n%s", replayErr, replayOut)
	}

	// 4. Verify generated replay.sh reproduces the exact failure as well!
	shCmd := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(outDir, "replay.sh"))
	shCmd.Env = append(os.Environ(), "LLGO="+llgo)
	shOut, shErr := shCmd.CombinedOutput()
	if shErr == nil || !strings.Contains(string(shOut), "cannot use helper(n)") {
		t.Fatalf("replay.sh did not reproduce failure: err=%v\n%s", shErr, shOut)
	}

	// 5. Verify original captured manifest was untouched.
	afterOrig, err := os.ReadFile(mainManifest)
	if err != nil || !bytes.Equal(origManifestData, afterOrig) {
		t.Fatal("original input manifest was modified")
	}
}

func TestToolReduceLLVMActionE2E(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Unix E2E test")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not available on PATH")
	}

	dir := t.TempDir()
	llgo := buildTestLLGOBin(t, dir)
	src := filepath.Join(dir, "src")
	cache := filepath.Join(dir, "cache")
	if err := os.MkdirAll(filepath.Join(src, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module example.com/llvmred\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "lib", "lib.go"), []byte("package lib\nfunc Double(x int) int { return x+x }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mainGo := `package main
import "example.com/llvmred/lib"
var gKeep = 11
var gDrop1 = 22
var gDrop2 = 33
//go:noinline
func targetSentinel(x int) int { return x + gKeep }
//go:noinline
func unusedOne(x int) int { return lib.Double(x) + gDrop1 }
//go:noinline
func unusedTwo(x int) int { return unusedOne(x) + gDrop2 }
func main() { println(targetSentinel(1), unusedTwo(2)) }
`
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte(mainGo), 0o600); err != nil {
		t.Fatal(err)
	}

	buildCmd := exec.CommandContext(t.Context(), llgo, "build", "-compiler-mode=exec", "-O1", "-x", "-work", "-o", filepath.Join(dir, "app"), ".")
	buildCmd.Dir = src
	buildCmd.Env = append(os.Environ(), "GOWORK=off", "LLGO_CACHE="+cache, "TMPDIR="+dir)
	buildOut, err := buildCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llgo build -x -work failed: %v\n%s", err, buildOut)
	}
	workDir := extractWorkDir(string(buildOut))
	if workDir == "" {
		t.Fatalf("missing WORK= in build output:\n%s", buildOut)
	}

	manifests, err := filepath.Glob(filepath.Join(workDir, "*-llvm.json"))
	if err != nil || len(manifests) == 0 {
		t.Fatalf("missing llvm manifests in %s: %v", workDir, err)
	}
	var llvmManifest string
	for _, p := range manifests {
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			t.Fatal(rerr)
		}
		var m struct{ Package, Action string }
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if m.Package == "main" && m.Action == "llvm" {
			llvmManifest = p
			break
		}
	}
	if llvmManifest == "" {
		t.Fatalf("missing main llvm manifest in %v", manifests)
	}

	// Remove source & cache before reducing.
	for _, p := range []string{src, cache} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}

	// Custom oracle: replay LLVM action and verify targetSentinel is still defined in LLVM IR.
	oracleScript := filepath.Join(dir, "check_llvm.sh")
	script := `#!/bin/sh
set -eu
OUT="$1.ll"
"$LLGO_REDUCE_LLGO" tool compile -replay "$1" -emit=llvm -o "$OUT" >/dev/null 2>&1
grep -q "define .*main\.targetSentinel" "$OUT"
`
	if err := os.WriteFile(oracleScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(dir, "reduced-llvm")
	reduceCmd := exec.CommandContext(t.Context(), llgo,
		"tool", "reduce",
		"-action", llvmManifest,
		"-cmd", oracleScript,
		"-out", outDir,
		"-max-steps", "100",
	)
	reduceCmd.Dir = dir
	reduceCmd.Env = append(os.Environ(), "GOWORK=off", "TMPDIR="+dir)
	reduceOut, err := reduceCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llgo tool reduce (llvm) failed: %v\n%s", err, reduceOut)
	}
	t.Logf("E2E llvm reduce report:\n%s", reduceOut)

	// Replay the reduced llvm action and verify targetSentinel survives while unused functions are gone!
	llOut := filepath.Join(dir, "final.ll")
	replayCmd := exec.CommandContext(t.Context(), llgo,
		"tool", "compile",
		"-replay", filepath.Join(outDir, "action.json"),
		"-emit=llvm",
		"-o", llOut,
	)
	if out, err := replayCmd.CombinedOutput(); err != nil {
		t.Fatalf("replay reduced llvm action failed: %v\n%s", err, out)
	}
	irBytes, err := os.ReadFile(llOut)
	if err != nil {
		t.Fatal(err)
	}
	ir := string(irBytes)
	if !strings.Contains(ir, "main.targetSentinel") {
		t.Fatalf("reduced LLVM IR lost targetSentinel")
	}
	if strings.Contains(ir, "define ") && strings.Contains(ir, "main.unusedTwo") {
		t.Fatalf("expected unusedTwo pruned from reduced LLVM IR")
	}
}

func TestToolReduceCLIValidation(t *testing.T) {
	t.Run("tool_help_lists_reduce", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runCLI([]string{"tool", "-h"}, nil, &out, &errBuf); code != 0 {
			t.Fatalf("tool -h exit=%d stderr=%q", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "reduce") {
			t.Fatalf("tool -h missing reduce:\n%s", out.String())
		}
	})

	t.Run("missing_required_flags", func(t *testing.T) {
		for _, args := range [][]string{
			{"tool", "reduce"},
			{"tool", "reduce", "-action", "foo.json"},
			{"tool", "reduce", "-action", "foo.json", "-match", "err", "-timeout", "0s"},
			{"tool", "reduce", "-action", "foo.json", "-match", "err", "-max-steps", "-1"},
		} {
			var out, errBuf bytes.Buffer
			if code := runCLI(args, nil, &out, &errBuf); code != 2 {
				t.Errorf("runCLI(%v) = %d, want 2 (stderr=%q)", args, code, errBuf.String())
			}
		}
	})
}
