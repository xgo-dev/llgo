package reduce

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestDDMin(t *testing.T) {
	t.Run("single_target_logarithmic", func(t *testing.T) {
		items := make([]int, 64)
		for i := range items {
			items[i] = i
		}
		calls := 0
		got, err := DDMin(items, 1, func(cand []int) (bool, error) {
			calls++
			return slices.Contains(cand, 47), nil
		})
		if err != nil {
			t.Fatalf("DDMin: %v", err)
		}
		if !slices.Equal(got, []int{47}) {
			t.Fatalf("got %v, want [47]", got)
		}
		if calls > 20 {
			t.Fatalf("expected O(log N) evaluations <= 20, got %d", calls)
		}
	})

	t.Run("pair_dependency", func(t *testing.T) {
		items := make([]int, 32)
		for i := range items {
			items[i] = i
		}
		got, err := DDMin(items, 0, func(cand []int) (bool, error) {
			return slices.Contains(cand, 5) && slices.Contains(cand, 29), nil
		})
		if err != nil {
			t.Fatalf("DDMin: %v", err)
		}
		if !slices.Equal(got, []int{5, 29}) {
			t.Fatalf("got %v, want [5 29]", got)
		}
	})

	t.Run("empty_fast_path", func(t *testing.T) {
		calls := 0
		got, err := DDMin([]int{1, 2, 3, 4}, 0, func([]int) (bool, error) {
			calls++
			return true, nil
		})
		if err != nil {
			t.Fatalf("DDMin: %v", err)
		}
		if len(got) != 0 || calls != 1 {
			t.Fatalf("got %v in %d calls, want [] in 1 call", got, calls)
		}
	})

	t.Run("budget_returns_best_so_far", func(t *testing.T) {
		items := []int{0, 1, 2, 3, 4, 5, 6, 7}
		calls := 0
		got, err := DDMin(items, 1, func(cand []int) (bool, error) {
			calls++
			if calls > 3 {
				return false, errBudgetReached
			}
			return slices.Contains(cand, 1), nil
		})
		if !errors.Is(err, errBudgetReached) {
			t.Fatalf("expected errBudgetReached, got %v", err)
		}
		if len(got) >= len(items) || !slices.Contains(got, 1) {
			t.Fatalf("expected partial reduction containing 1, got %v", got)
		}
	})
}

type funcOracle func(ctx context.Context, manifestPath, action string) (OracleResult, error)

func (f funcOracle) Check(ctx context.Context, manifestPath, action string) (OracleResult, error) {
	return f(ctx, manifestPath, action)
}

func writeTestCompileBundle(t *testing.T, dir, manifestName string, req *compiler.CompileRequest) string {
	t.Helper()
	raw, err := EncodeCompileRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	reqID := hex.EncodeToString(sum[:])
	if err := os.WriteFile(filepath.Join(dir, reqID), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	m := Manifest{
		Version:  4,
		Compiler: "test-compiler",
		Action:   "package",
		Package:  req.PkgPath,
		Request:  reqID,
	}
	mBytes, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	mPath := filepath.Join(dir, manifestName)
	if err := os.WriteFile(mPath, append(mBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return mPath
}

func TestReduceCompileRequestAllPasses(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	mainSrc := `//go:build linux

package demo

import (
	"fmt"
	"strings"
	_ "net"
	"example.com/need"
)

type (
	UnusedTypeA struct{ X int }
	KeptType    struct{ V int }
)

const (
	ConstUnused1 = 1
	ConstUnused2 = 2
)

var (
	varUnused1 = 10
	varKept    = KeptType{V: 7}
	varUnused2 = 20
)

//go:noinline
func unusedFunc1() { fmt.Println(strings.ToUpper("drop")) }

func unusedFunc2(x int) int { return x + varUnused1 + varUnused2 }

//go:noinline
func helper(n int) int {
	a := n + 1
	b := a * 2
	fmt.Println(b)
	return b
}

func buggy(n int) {
	x := n + 1
	y := x * 2
	println(x)
	println(y)
	_ = helper(n)
	_ = need.Trigger(varKept.V)
}
`
	req := &compiler.CompileRequest{
		PkgPath:   "example.com/demo",
		GoVersion: "go1.24",
		Target:    spec,
		Files: []compiler.SourceFile{
			{Name: "/orig/unused1.go", Data: []byte("package demo\nfunc dropFile1() {}\n")},
			{Name: "/orig/unused2.go", Data: []byte("package demo\nfunc dropFile2() {}\n")},
			{Name: "/orig/main.go", Data: []byte(mainSrc)},
			{Name: "/orig/unused3.go", Data: []byte("package demo\nfunc dropFile3() {}\n")},
		},
		DepExports: map[string][]byte{
			"example.com/need":   []byte("need-export-data"),
			"fmt":                bytes.Repeat([]byte("f"), 512),
			"strings":            bytes.Repeat([]byte("s"), 512),
			"net":                bytes.Repeat([]byte("n"), 512),
			"example.com/extra1": bytes.Repeat([]byte("1"), 512),
			"example.com/extra2": bytes.Repeat([]byte("2"), 512),
		},
	}

	inDir := t.TempDir()
	manifestPath := writeTestCompileBundle(t, inDir, "0001-package.json", req)
	origManifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}

	// Deterministic fast oracle: requires valid Go syntax across all files,
	// presence of example.com/need in DepExports, KeptType & varKept,
	// helper with //go:noinline, and buggy calling helper + need.Trigger(varKept.V).
	oracle := funcOracle(func(_ context.Context, candManifest, action string) (OracleResult, error) {
		if action != "package" {
			return OracleResult{}, nil
		}
		b, err := LoadManifest(candManifest)
		if err != nil {
			return OracleResult{}, nil
		}
		creq, err := DecodeCompileRequest(b)
		if err != nil {
			return OracleResult{}, nil
		}
		if _, ok := creq.DepExports["example.com/need"]; !ok {
			return OracleResult{}, nil
		}
		var combined strings.Builder
		for _, sf := range creq.Files {
			fset := token.NewFileSet()
			if _, err := parser.ParseFile(fset, sf.Name, sf.Contents(), parser.ParseComments); err != nil {
				return OracleResult{}, nil
			}
			combined.Write(sf.Contents())
			combined.WriteByte('\n')
		}
		src := combined.String()
		interesting := strings.Contains(src, `"example.com/need"`) &&
			strings.Contains(src, "KeptType") &&
			strings.Contains(src, "varKept") &&
			strings.Contains(src, "//go:noinline\nfunc helper(") &&
			strings.Contains(src, "_ = helper(") &&
			strings.Contains(src, "need.Trigger(varKept.V)")
		return OracleResult{Interesting: interesting, ExitCode: 1}, nil
	})

	outDir := filepath.Join(t.TempDir(), "reduced")
	res, err := Run(t.Context(), Options{
		ActionPath: manifestPath,
		OutDir:     outDir,
		Oracle:     oracle,
		MaxSteps:   500,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if res.BeforeSource.Files != 4 || res.AfterSource.Files != 1 {
		t.Fatalf("files: got %d -> %d, want 4 -> 1", res.BeforeSource.Files, res.AfterSource.Files)
	}
	if res.AfterSource.DepExports != 1 {
		t.Fatalf("dep_exports: got %d -> %d, want -> 1", res.BeforeSource.DepExports, res.AfterSource.DepExports)
	}
	if res.AfterSource.Decls >= res.BeforeSource.Decls {
		t.Fatalf("expected decls to shrink: %d -> %d", res.BeforeSource.Decls, res.AfterSource.Decls)
	}
	if res.AfterSource.Lines >= res.BeforeSource.Lines/2 {
		t.Fatalf("expected lines to shrink by >50%%: %d -> %d", res.BeforeSource.Lines, res.AfterSource.Lines)
	}
	if res.AfterBytes >= res.BeforeBytes {
		t.Fatalf("expected bundle bytes to shrink: %d -> %d", res.BeforeBytes, res.AfterBytes)
	}

	reproBytes, err := os.ReadFile(res.ReproFile)
	if err != nil {
		t.Fatalf("read repro.go: %v", err)
	}
	repro := string(reproBytes)
	for _, want := range []string{"//go:build linux", "//go:noinline\nfunc helper(", "return 0", "need.Trigger(varKept.V)"} {
		if !strings.Contains(repro, want) {
			t.Errorf("repro.go missing %q:\n%s", want, repro)
		}
	}
	for _, unwanted := range []string{"unusedFunc1", "unusedFunc2", "UnusedTypeA", "ConstUnused1", "varUnused1", `"fmt"`, `"strings"`, `"net"`, "println(x)", "println(y)"} {
		if strings.Contains(repro, unwanted) {
			t.Errorf("repro.go still contains dropped token %q:\n%s", unwanted, repro)
		}
	}

	// Verify exported artifacts exist and original bundle was never modified.
	for _, path := range []string{res.ManifestPath, res.ReplayScript, res.SummaryPath, res.ReproFile} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected output artifact %s: %v", path, err)
		}
	}
	afterOrig, err := os.ReadFile(manifestPath)
	if err != nil || !bytes.Equal(origManifestBytes, afterOrig) {
		t.Fatal("input manifest was modified during reduction")
	}
}

func TestReduceBaselineMismatchAndSafety(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	req := &compiler.CompileRequest{
		PkgPath: "example.com/base",
		Target:  spec,
		Files:   []compiler.SourceFile{{Name: "a.go", Data: []byte("package base\nfunc F() {}\n")}},
	}
	inDir := t.TempDir()
	manifestPath := writeTestCompileBundle(t, inDir, "0001-package.json", req)

	t.Run("baseline_fails_fast", func(t *testing.T) {
		oracle := funcOracle(func(_ context.Context, _, _ string) (OracleResult, error) {
			return OracleResult{Interesting: false, ExitCode: 0, Output: "compile succeeded"}, nil
		})
		_, err := Run(t.Context(), Options{
			ActionPath: manifestPath,
			OutDir:     filepath.Join(t.TempDir(), "out"),
			Oracle:     oracle,
		})
		if err == nil || !strings.Contains(err.Error(), "did not reproduce predicate") {
			t.Fatalf("expected baseline mismatch error, got %v", err)
		}
	})

	t.Run("refuse_same_output_dir", func(t *testing.T) {
		oracle := funcOracle(func(_ context.Context, _, _ string) (OracleResult, error) {
			return OracleResult{Interesting: true, ExitCode: 1}, nil
		})
		_, err := Run(t.Context(), Options{
			ActionPath: manifestPath,
			OutDir:     inDir,
			Oracle:     oracle,
		})
		if err == nil || !strings.Contains(err.Error(), "must not be the same") {
			t.Fatalf("expected same-dir rejection, got %v", err)
		}
	})
}

func TestReduceWorkDirDiscovery(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	writeTestCompileBundle(t, workDir, "0001-package.json", &compiler.CompileRequest{
		PkgPath: "example.com/good",
		Target:  spec,
		Files:   []compiler.SourceFile{{Name: "good.go", Data: []byte("package good\nfunc OK() {}\n")}},
	})
	writeTestCompileBundle(t, workDir, "0002-package.json", &compiler.CompileRequest{
		PkgPath: "example.com/bad",
		Target:  spec,
		Files: []compiler.SourceFile{
			{Name: "noise.go", Data: []byte("package bad\nfunc Noise() {}\n")},
			{Name: "bug.go", Data: []byte("package bad\nfunc Unused() {}\nfunc Boom() { println(1); println(2) }\n")},
		},
	})

	oracle := funcOracle(func(_ context.Context, candManifest, _ string) (OracleResult, error) {
		b, err := LoadManifest(candManifest)
		if err != nil || b.Manifest.Package != "example.com/bad" {
			return OracleResult{Interesting: false}, nil
		}
		creq, err := DecodeCompileRequest(b)
		if err != nil {
			return OracleResult{Interesting: false}, nil
		}
		for _, sf := range creq.Files {
			if strings.Contains(string(sf.Contents()), "println(2)") {
				return OracleResult{Interesting: true, ExitCode: 1}, nil
			}
		}
		return OracleResult{Interesting: false}, nil
	})

	res, err := Run(t.Context(), Options{
		ActionPath: workDir,
		OutDir:     filepath.Join(t.TempDir(), "out"),
		Oracle:     oracle,
	})
	if err != nil {
		t.Fatalf("Run(workDir): %v", err)
	}
	if res.Package != "example.com/bad" || res.AfterSource.Files != 1 {
		t.Fatalf("unexpected discovery result: pkg=%q files=%d", res.Package, res.AfterSource.Files)
	}
}

func TestReduceCustomCmdOracle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script oracle test")
	}
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	inDir := t.TempDir()
	manifestPath := writeTestCompileBundle(t, inDir, "0001-package.json", &compiler.CompileRequest{
		PkgPath: "example.com/cmdtest",
		Target:  spec,
		Files: []compiler.SourceFile{
			{Name: "drop.go", Data: []byte("package cmdtest\nfunc DropMe() {}\n")},
			{Name: "keep.go", Data: []byte("package cmdtest\nfunc KeepMe() { _ = \"MAGIC_SENTINEL\" }\n")},
		},
	})
	scriptPath := filepath.Join(t.TempDir(), "oracle.sh")
	script := `#!/bin/sh
set -eu
test "$1" = "$LLGO_REDUCE_ACTION"
REQ=$(sed -n 's/.*"Request": "\([^"]*\)".*/\1/p' "$1")
grep -a -q "MAGIC_SENTINEL" "$(dirname "$1")/$REQ"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := Run(t.Context(), Options{
		ActionPath: manifestPath,
		OutDir:     filepath.Join(t.TempDir(), "out"),
		Predicate:  Predicate{Cmd: scriptPath},
	})
	if err != nil {
		t.Fatalf("Run(-cmd): %v", err)
	}
	if res.AfterSource.Files != 1 {
		t.Fatalf("expected 1 surviving file, got %d", res.AfterSource.Files)
	}
}

func TestReduceGoIRAction(t *testing.T) {
	p := goir.NewPackage("example.com/ir", 8, 8)
	intT := p.AddBasicType(goir.TypeInt)
	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	intSig := p.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)

	addVoid := func(sym string) {
		fb := p.NewFuncBuilder(sym, voidSig)
		b := fb.AddBlock()
		_ = fb.InitMem()
		fb.SetBlock(b, goir.BlockSpec{Kind: goir.BlockRet})
		p.AddFunc(fb)
	}
	addInt := func(sym string, v int64) {
		fb := p.NewFuncBuilder(sym, intSig)
		b := fb.AddBlock()
		_ = fb.InitMem()
		c := fb.AddConstInt(b, intT, v)
		fb.SetBlock(b, goir.BlockSpec{Kind: goir.BlockRet, Controls: []ssa.ValueID{c}})
		p.AddFunc(fb)
	}

	addVoid("example.com/ir.keep")
	addInt("example.com/ir.callee", 99)
	addVoid("example.com/ir.unused1")
	addVoid("example.com/ir.unused2")
	addVoid("example.com/ir.unused3")
	addVoid("example.com/ir.unused4")
	p.AddGlobal(goir.Global{Sym: "example.com/ir.gKeep", TypeID: intT})
	p.AddGlobal(goir.Global{Sym: "example.com/ir.gDrop1", TypeID: intT})
	p.AddGlobal(goir.Global{Sym: "example.com/ir.gDrop2", TypeID: intT})
	p.Freeze()

	goirRaw, err := goir.EncodePackage(p)
	if err != nil {
		t.Fatal(err)
	}
	inDir := t.TempDir()
	writeBlob := func(data []byte) string {
		sum := sha256.Sum256(data)
		id := hex.EncodeToString(sum[:])
		if err := os.WriteFile(filepath.Join(inDir, id), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return id
	}
	m := Manifest{
		Version:  4,
		Compiler: "test-compiler",
		Action:   "llvm",
		Package:  "example.com/ir",
		Request:  writeBlob([]byte("stub-codegen-request")),
		GoIR:     writeBlob(goirRaw),
		Facts:    writeBlob([]byte("stub-facts")),
		Bodies: map[string]string{
			"example.com/keepbody":  writeBlob(bytes.Repeat([]byte("k"), 256)),
			"example.com/emptybody": writeBlob(bytes.Repeat([]byte("e"), 256)),
			"example.com/dropbody":  writeBlob(bytes.Repeat([]byte("d"), 256)),
		},
	}
	mBytes, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(inDir, "0003-llvm.json")
	if err := os.WriteFile(manifestPath, append(mBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	oracle := funcOracle(func(_ context.Context, candManifest, action string) (OracleResult, error) {
		if action != "llvm" {
			return OracleResult{}, nil
		}
		b, err := LoadManifest(candManifest)
		if err != nil {
			return OracleResult{}, nil
		}
		pkg, _, err := DecodeGoIR(b)
		if err != nil {
			return OracleResult{}, nil
		}
		if !pkg.Func("example.com/ir.keep").IsDefined() {
			return OracleResult{}, nil
		}
		if !pkg.Func("example.com/ir.callee").Valid() {
			return OracleResult{}, nil
		}
		hasGlobal := false
		for i := range pkg.NumGlobals() {
			if pkg.Global(i).Sym == "example.com/ir.gKeep" {
				hasGlobal = true
				break
			}
		}
		if !hasGlobal {
			return OracleResult{}, nil
		}
		keepID, okKeep := b.Manifest.Bodies["example.com/keepbody"]
		_, okEmpty := b.Manifest.Bodies["example.com/emptybody"]
		if !okKeep || keepID == emptyBlobDigest() || !okEmpty {
			return OracleResult{}, nil
		}
		return OracleResult{Interesting: true, ExitCode: 1}, nil
	})

	res, err := Run(t.Context(), Options{
		ActionPath: manifestPath,
		OutDir:     filepath.Join(t.TempDir(), "out-llvm"),
		Oracle:     oracle,
	})
	if err != nil {
		t.Fatalf("Run(llvm): %v", err)
	}
	if res.BeforeGoIR.DefinedFuncs != 6 || res.AfterGoIR.DefinedFuncs != 1 {
		t.Fatalf("defined funcs: got %d -> %d, want 6 -> 1", res.BeforeGoIR.DefinedFuncs, res.AfterGoIR.DefinedFuncs)
	}
	if res.AfterGoIR.TotalFuncs != 2 {
		t.Fatalf("total funcs: got %d, want 2 (keep def + callee decl)", res.AfterGoIR.TotalFuncs)
	}
	if res.BeforeGoIR.Globals != 3 || res.AfterGoIR.Globals != 1 {
		t.Fatalf("globals: got %d -> %d, want 3 -> 1", res.BeforeGoIR.Globals, res.AfterGoIR.Globals)
	}
	if res.BeforeGoIR.Bodies != 3 || res.AfterGoIR.Bodies != 1 {
		t.Fatalf("non-empty bodies: got %d -> %d, want 3 -> 1", res.BeforeGoIR.Bodies, res.AfterGoIR.Bodies)
	}
	if res.AfterBytes >= res.BeforeBytes {
		t.Fatalf("expected bundle bytes to shrink: %d -> %d", res.BeforeBytes, res.AfterBytes)
	}
}
