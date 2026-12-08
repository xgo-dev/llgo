// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/frontcache"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssautil"
	"github.com/xgo-dev/llgo/types"
)

func TestConsumerInputsBeforeSSA(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := writeMultiBuildModule(t, map[string]string{
		"leaf/leaf.go": "",
		"user/user.go": `package user
import ("example.com/multibuild/leaf"; "unsafe")
//go:noinline
func Result() int { x := 7; return leaf.Compute(x) + leaf.Const + leaf.Inline(x) + leaf.Generic(x) + int(unsafe.Sizeof(leaf.Layout{})) + *leaf.Escape(&x) }`,
		"main.go": `package main
import "example.com/multibuild/user"
func main(){ println(user.Result()) }`,
	})
	source := func(operation string, c, inline, generic, size int, escape string) string {
		return fmt.Sprintf(`package leaf
type Count int
//go:noinline
func Compute(x int) int { if x < 0 { return -x }; return int(Count(x %s 3)) }
const Const = %d
func Inline(x int) int { return x + %d }
func Generic[T ~int](x T) int { return int(x) + %d }
type Layout [%d]byte
var Global = 99
//go:noinline
func Escape(x *int) *int { return %s }
`, operation, c, inline, generic, size, escape)
	}
	run := func(src string, want int, userSSA bool) {
		t.Helper()
		writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), src)
		cfg := NewDefaultConf(ModeBuild)
		cfg.OutFile = filepath.Join(dir, "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		assertBuiltProgram(t, cfg.OutFile, fmt.Sprint(want))
		raw, err := os.ReadFile(cfg.BuildTrace)
		if err != nil {
			t.Fatal(err)
		}
		var ev []buildTraceEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		var leafBuilt, userBuilt bool
		for _, e := range ev {
			switch e.Name {
			case "ssa example.com/multibuild/leaf":
				leafBuilt = true
			case "ssa example.com/multibuild/user":
				userBuilt = true
			}
		}
		if !leafBuilt || userBuilt != userSSA {
			t.Fatalf("SSA leaf=%v user=%v, want true/%v", leafBuilt, userBuilt, userSSA)
		}
	}
	run(source("+", 1, 2, 3, 4, "x"), 41, true)
	run(source("*", 1, 2, 3, 4, "x"), 52, false)
	run(source("*", 2, 2, 3, 4, "x"), 53, true)
	run(source("*", 2, 4, 3, 4, "x"), 55, true)
	run(source("*", 2, 4, 5, 4, "x"), 57, true)
	run(source("*", 2, 4, 5, 8, "x"), 61, true)
	run(source("*", 2, 4, 5, 8, "&Global"), 153, true)
}

func TestUnannotatedMethodConsumerInputs(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := writeMultiBuildModule(t, map[string]string{
		"leaf/leaf.go": "",
		"user/user.go": `package user
import "example.com/multibuild/leaf"
//go:noinline
func Value(x int) int { return leaf.Number(x).Decode() }`,
		"main.go": `package main
import "example.com/multibuild/user"
func main(){ println(user.Value(7)) }`,
	})
	run := func(level optlevel.Level, cases, delta int, wantSSA bool) {
		t.Helper()
		var body strings.Builder
		fmt.Fprint(&body, "package leaf\ntype Number int\nfunc (n Number) Decode() int {\n switch n {\n")
		for i := 0; i < cases; i++ {
			fmt.Fprintf(&body, " case %d: return %d\n", i, 100+i+delta)
		}
		body.WriteString(" }; return 0\n}\n")
		writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), body.String())
		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = level
		cfg.OutFile = filepath.Join(dir, "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		assertBuiltProgram(t, cfg.OutFile, fmt.Sprint(107+delta))
		raw, err := os.ReadFile(cfg.BuildTrace)
		if err != nil {
			t.Fatal(err)
		}
		var events []buildTraceEvent
		if err := json.Unmarshal(raw, &events); err != nil {
			t.Fatal(err)
		}
		got := false
		for _, e := range events {
			if e.Name == "ssa example.com/multibuild/user" {
				got = true
			}
		}
		if got != wantSSA {
			t.Fatalf("opt=%d cases=%d delta=%d, consumer SSA=%v, want %v", level, cases, delta, got, wantSSA)
		}
	}
	run(optlevel.Os, 64, 0, true)
	run(optlevel.Os, 64, 1, false)
	run(optlevel.Os, 8, 1, true)
	run(optlevel.Os, 8, 2, true)
	run(optlevel.O0, 8, 2, true)
	run(optlevel.O0, 8, 3, false)
	// Re-enter optimized mode with the same source and cache directory.
	// Its caller can embed the small method body and must see subsequent edits.
	run(optlevel.Os, 8, 3, true)
	run(optlevel.Os, 8, 4, true)
}

func TestConsumerInputsIncludeEffectiveOptLevel(t *testing.T) {
	seen := make(map[string]optlevel.Level)
	key := func(level optlevel.Level) string {
		ctx := &context{buildConf: &Config{OptLevel: level}}
		m := newManifestBuilder()
		ctx.collectCommonInputs(m)
		return m.Fingerprint()
	}
	for _, level := range []optlevel.Level{optlevel.O0, optlevel.O1, optlevel.O2, optlevel.O3, optlevel.Os, optlevel.Oz} {
		k := key(level)
		if other, ok := seen[k]; ok {
			t.Fatalf("%s and %s share package input %s", other, level, k)
		}
		seen[k] = level
	}
	if key(optlevel.Unset) != key(optlevel.Os) {
		t.Fatal("default optimization must share the explicit Os input")
	}
}

func TestConsumerScalarBodyAndCandidateEdgeCases(t *testing.T) {
	fset := token.NewFileSet()
	src := `package c
func Ok(a int) int { return ^a + 1 }
func Loop(n int) int { s := 0; for i := 0; i < n; i++ { s += i }; return s }
func Div(a, b int) int { return a / b }
func Deref(p *int) int { return *p }
func CallOther(a int) int { return Ok(a) }
func Variadic(a ...int) int { return len(a) }
func Closure(a int) int { f := func() int { return a }; return f() }
`
	file, err := parser.ParseFile(fset, "c.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
	}
	conf := types.Config{}
	checked, err := conf.Check("example.org/c", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	prog := ssa.NewProgram(fset, ssaBuildMode)
	ssaPkg := prog.CreatePackage(checked, []*ast.File{file}, info, true)
	ssaPkg.Build()

	if scalarSourceCandidate(&ast.BlockStmt{}, nil) {
		t.Fatal("nil TypesInfo should return false")
	}
	if !consumerScalarSignature(ssaPkg.Func("Ok").Signature) || !consumerScalarBody(ssaPkg.Func("Ok")) {
		t.Fatal("expected Ok to pass consumerScalarSignature and consumerScalarBody")
	}
	if consumerScalarSignature(ssaPkg.Func("Deref").Signature) {
		t.Fatal("pointer param should fail consumerScalarSignature")
	}
	if consumerScalarSignature(ssaPkg.Func("Variadic").Signature) {
		t.Fatal("variadic func should fail consumerScalarSignature")
	}
	for _, reject := range []string{"Loop", "Div", "Deref", "CallOther", "Closure"} {
		if consumerScalarBody(ssaPkg.Func(reject)) {
			t.Errorf("expected %s to fail consumerScalarBody", reject)
		}
	}
}

func TestPerSymbolInlineConsumerContract(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := writeMultiBuildModule(t, map[string]string{
		"leaf/leaf.go": "",
		"bystander/bystander.go": `package bystander
import (
	"example.com/multibuild/leaf"
	"reflect"
)
//go:noinline
func Keep(x int) int { _ = reflect.TypeOf(x); return leaf.Token(x).Other() }`,
		"caller/caller.go": `package caller
import "example.com/multibuild/leaf"
//go:noinline
func BigCall(x int) int { return leaf.Token(x).Precedence() }
func SmallCall(x int) int { return leaf.Token(x).Precedence() + 1 }`,
		"transnoinline/transnoinline.go": `package transnoinline
import "example.com/multibuild/caller"
//go:noinline
func Run(x int) int { return caller.BigCall(x) }`,
		"transinline/transinline.go": `package transinline
import "example.com/multibuild/caller"
//go:noinline
func Run(x int) int { return caller.SmallCall(x) }`,
		"devirt/devirt.go": `package devirt
import "example.com/multibuild/leaf"
type prec interface { Precedence() int }
//go:noinline
func Run(x int) int {
	var p prec = leaf.Token(x)
	return p.Precedence()
}`,
		"main.go": `package main
import (
	"example.com/multibuild/bystander"
	"example.com/multibuild/devirt"
	"example.com/multibuild/transinline"
	"example.com/multibuild/transnoinline"
)
func main() {
	println(bystander.Keep(2), transnoinline.Run(2), transinline.Run(2), devirt.Run(2))
}`,
	})

	run := func(leafSrc, wantOut string, wantSSA map[string]bool) {
		t.Helper()
		writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc)
		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.OutFile = filepath.Join(dir, "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		assertBuiltProgram(t, cfg.OutFile, wantOut)
		raw, err := os.ReadFile(cfg.BuildTrace)
		if err != nil {
			t.Fatal(err)
		}
		var events []buildTraceEvent
		if err := json.Unmarshal(raw, &events); err != nil {
			t.Fatal(err)
		}
		built := make(map[string]bool)
		for _, e := range events {
			if strings.HasPrefix(e.Name, "ssa example.com/multibuild/") {
				built[strings.TrimPrefix(e.Name, "ssa example.com/multibuild/")] = true
			}
		}
		for pkg, want := range wantSSA {
			if built[pkg] != want {
				t.Errorf("pkg %s SSA built=%v, want %v (built=%v)", pkg, built[pkg], want, built)
			}
		}
	}

	leafPure := func(prec int) string {
		return fmt.Sprintf(`package leaf
type Token int
func (t Token) Precedence() int {
	switch t {
	case 1, 2:
		return %d
	}
	return 0
}
func (t Token) Other() int { return int(t) + 10 }
`, prec)
	}

	// Cold build: all packages build SSA.
	run(leafPure(4), "12 4 5 4", map[string]bool{
		"leaf": true, "bystander": true, "caller": true,
		"transnoinline": true, "transinline": true, "devirt": true,
	})
	// Edit inlineable pure scalar Precedence(): bystander and transnoinline MUST skip SSA;
	// caller, transinline (via SmallCall), and devirt MUST rebuild and reflect new value 7.
	run(leafPure(7), "12 7 8 7", map[string]bool{
		"leaf": true, "bystander": false, "caller": true,
		"transnoinline": false, "transinline": true, "devirt": true,
	})
	// Second consecutive edit: same selectivity.
	run(leafPure(9), "12 9 10 9", map[string]bool{
		"leaf": true, "bystander": false, "caller": true,
		"transnoinline": false, "transinline": true, "devirt": true,
	})
	// Make Precedence() non-scalar (calls helper / reads global): bystander MUST rebuild.
	run(`package leaf
var base = 11
type Token int
func (t Token) Precedence() int { return base + int(t) }
func (t Token) Other() int { return int(t) + 10 }
`, "12 13 14 13", map[string]bool{
		"leaf": true, "bystander": true, "caller": true,
		"transnoinline": true, "transinline": true, "devirt": true,
	})
}

func TestTransitiveIntraPackageInlineConsumerContract(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := writeMultiBuildModule(t, map[string]string{
		"leaf/leaf.go": "",
		"client/client.go": `package client
import "example.com/multibuild/leaf"
//go:noinline
func Run(x int) int { return leaf.Exported(x) }`,
		"main.go": `package main
import "example.com/multibuild/client"
func main() { println(client.Run(10)) }`,
	})

	leafSrc := func(delta int) string {
		return fmt.Sprintf(`package leaf
func helper(x int) int { return x + %d }
func Exported(x int) int { return helper(x) + 3 }
`, delta)
	}

	buildAndCheck := func(forceRebuild bool, want string) {
		t.Helper()
		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.ForceRebuild = forceRebuild
		cfg.OutFile = filepath.Join(dir, "probe"+defaultAppExt(cfg))
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		assertBuiltProgram(t, cfg.OutFile, want)
	}

	// Cold build: 10 + 1 + 3 = 14.
	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc(1))
	buildAndCheck(false, "14")

	// Edit ONLY leaf.helper (pure scalar inside a leaf package with no local deps):
	// warm build must invalidate client and match -a rebuild (10 + 7 + 3 = 20).
	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc(7))
	buildAndCheck(false, "20")
	buildAndCheck(true, "20")
}

func TestVersionedBridgeToLocalInlineConsumerContract(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")

	// Publish a real versioned module example.com/bridge@v1.0.0 via a local
	// file:// GOPROXY so go list reports Module.Version == "v1.0.0" (Replace == nil),
	// while example.com/leaf is replaced locally.
	proxyDir := t.TempDir()
	modDir := filepath.Join(proxyDir, "example.com", "bridge", "@v")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bridgeMod := "module example.com/bridge\n\ngo 1.20\n\nrequire example.com/leaf v0.0.0\n"
	bridgeGo := `package bridge
import "example.com/leaf"
func Forward(x int) int { return leaf.Calc(x) + 3 }
`
	writeFile(t, filepath.Join(modDir, "list"), "v1.0.0\n")
	writeFile(t, filepath.Join(modDir, "v1.0.0.info"), `{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`)
	writeFile(t, filepath.Join(modDir, "v1.0.0.mod"), bridgeMod)
	zipFile, err := os.Create(filepath.Join(modDir, "v1.0.0.zip"))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zipFile)
	for name, body := range map[string]string{
		"example.com/bridge@v1.0.0/go.mod":    bridgeMod,
		"example.com/bridge@v1.0.0/bridge.go": bridgeGo,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipFile.Close(); err != nil {
		t.Fatal(err)
	}

	proxySrv := httptest.NewServer(http.FileServer(http.Dir(proxyDir)))
	defer proxySrv.Close()

	modCacheDir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(modCacheDir, func(path string, d os.DirEntry, err error) error {
			if err == nil {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	t.Setenv("GOPROXY", proxySrv.URL)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOMODCACHE", modCacheDir)

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), `module example.com/app

go 1.20

require (
	example.com/bridge v1.0.0
	example.com/leaf v0.0.0
)

replace example.com/leaf v0.0.0 => ./leaf
`)
	for _, sub := range []string{"leaf", "client"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(root, "leaf", "go.mod"), "module example.com/leaf\n\ngo 1.20\n")
	writeFile(t, filepath.Join(root, "client", "client.go"), `package client
import "example.com/bridge"
//go:noinline
func Run(x int) int { return bridge.Forward(x) }
`)
	writeFile(t, filepath.Join(root, "main.go"), `package main
import "example.com/app/client"
func main() { println(client.Run(10)) }
`)

	leafSrc := func(delta int) string {
		return fmt.Sprintf("package leaf\nfunc Calc(x int) int { return x + %d }\n", delta)
	}

	buildAndCheck := func(forceRebuild bool, want string) {
		t.Helper()
		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.ForceRebuild = forceRebuild
		cfg.OutFile = filepath.Join(root, "probe"+defaultAppExt(cfg))
		if _, err := Build(Invocation{Args: []string{"."}, Dir: root, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		assertBuiltProgram(t, cfg.OutFile, want)
	}

	// Cold build: 10 + 1 + 3 = 14.
	writeFile(t, filepath.Join(root, "leaf", "leaf.go"), leafSrc(1))
	tidy := exec.Command("go", "mod", "tidy")
	tidy.Dir = root
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy failed: %v\n%s", err, out)
	}
	buildAndCheck(false, "14")

	// Edit local leaf.Calc (behind versioned bridge@v1.0.0):
	// warm build must invalidate client and match -a rebuild (10 + 7 + 3 = 20).
	writeFile(t, filepath.Join(root, "leaf", "leaf.go"), leafSrc(7))
	buildAndCheck(false, "20")
	buildAndCheck(true, "20")
}

func buildUnitTestSSA(t *testing.T, pkgPath, pkgName, src string, importer types.Importer) (*token.FileSet, *ast.File, *types.Info, *ssa.Package) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", pkgPath, err)
	}
	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
	}
	pkg := types.NewPackage(pkgPath, pkgName)
	ssapkg, _, err := ssautil.BuildPackage(&types.Config{Importer: importer}, fset, pkg, []*ast.File{file}, ssa.SanityCheckFunctions|ssa.InstantiateGenerics)
	if err != nil {
		t.Fatalf("build ssa %s: %v", pkgPath, err)
	}
	// Populate types.Info via type-checking the same AST for scalarSourceCandidate checks.
	tpkg := types.NewPackage(pkgPath, pkgName)
	if err := types.NewChecker(&types.Config{Importer: importer}, fset, tpkg, info).Files([]*ast.File{file}); err != nil {
		t.Fatalf("typecheck %s: %v", pkgPath, err)
	}
	return fset, file, info, ssapkg
}

func TestContractFuncIDAndScalarPredicates(t *testing.T) {
	src := `package p
type Num int
type Pair struct{ A int }
func init() {}
func _() {}
func Plain(x int) int { return x + 1 }
func (n Num) Val(x int) int { return int(n) + x }
func (n *Num) Ptr(x int) int { return int(*n) + x }
func (p Pair) NonScalarRecv(x int) int { return p.A + x }
func Variadic(x ...int) int { return len(x) }
func NonScalarParam(s string) int { return len(s) }
func Loop(x int) int {
	for i := 0; i < x; i++ { x += i }
	return x
}
func DivOp(x, y int) int { return x / y }
func DerefOp(x int) int { p := &x; return *p }
func HasClosure(x int) int {
	f := func(y int) int { return x + y }
	return f(1)
}
func FloatOp(x float64) float64 { return x + 1.0 }
func FloatMid(x int) int { return int(float64(x) + 1.0) }
func WithCall(x int) int { return Plain(x) }
`
	_, file, info, ssapkg := buildUnitTestSSA(t, "example.com/pred", "p", src, nil)

	// contractFuncID edge cases.
	if got := contractFuncID("", ssapkg.Func("Plain")); got != "" {
		t.Fatalf("empty pkgID = %q", got)
	}
	if got := contractFuncID("example.com/pred", nil); got != "" {
		t.Fatalf("nil fn = %q", got)
	}
	if got := contractFuncID("example.com/pred", ssapkg.Func("init")); got != "" {
		t.Fatalf("init fn = %q", got)
	}
	if got := contractFuncID("example.com/pred", ssapkg.Func("Plain")); got != "example.com/pred.Plain" {
		t.Fatalf("Plain = %q", got)
	}
	numTyp := ssapkg.Pkg.Scope().Lookup("Num").Type()
	valM := ssapkg.Prog.MethodValue(ssapkg.Prog.MethodSets.MethodSet(numTyp).Lookup(ssapkg.Pkg, "Val"))
	if got := contractFuncID("example.com/pred", valM); got != "example.com/pred.(Num).Val" {
		t.Fatalf("Num.Val = %q", got)
	}
	ptrM := ssapkg.Prog.MethodValue(ssapkg.Prog.MethodSets.MethodSet(types.NewPointer(numTyp)).Lookup(ssapkg.Pkg, "Ptr"))
	if got := contractFuncID("example.com/pred", ptrM); got != "" {
		t.Fatalf("(*Num).Ptr = %q, want empty", got)
	}
	if af := ssapkg.Func("HasClosure").AnonFuncs[0]; contractFuncID("example.com/pred", af) != "" {
		t.Fatalf("closure should have empty contractFuncID")
	}

	// scalarSourceCandidate with nil info.
	if scalarSourceCandidate(&ast.BlockStmt{}, nil) {
		t.Fatal("scalarSourceCandidate(nil info) = true")
	}
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		if fd.Name.Name == "WithCall" && scalarSourceCandidate(fd.Body, info) {
			t.Fatal("WithCall should not be a scalarSourceCandidate")
		}
	}

	// consumerScalarSignature rejections.
	for _, name := range []string{"Variadic", "NonScalarParam", "FloatOp"} {
		if consumerScalarSignature(ssapkg.Func(name).Signature) {
			t.Fatalf("%s signature should not be scalar", name)
		}
	}
	pairTyp := ssapkg.Pkg.Scope().Lookup("Pair").Type()
	nsRecv := ssapkg.Prog.MethodValue(ssapkg.Prog.MethodSets.MethodSet(pairTyp).Lookup(ssapkg.Pkg, "NonScalarRecv"))
	if consumerScalarSignature(nsRecv.Signature) {
		t.Fatal("Pair.NonScalarRecv signature should not be scalar")
	}

	// consumerScalarBody rejections: empty blocks, closure, loop backedge, div binop, deref unop, call, float operand/value.
	if consumerScalarBody(&ssa.Function{}) {
		t.Fatal("empty blocks should not be scalar body")
	}
	for _, name := range []string{"HasClosure", "Loop", "DivOp", "DerefOp", "WithCall", "FloatOp", "FloatMid"} {
		if consumerScalarBody(ssapkg.Func(name)) {
			t.Fatalf("%s body should not be scalar", name)
		}
	}
	if !consumerScalarBody(ssapkg.Func("Plain")) {
		t.Fatal("Plain body should be scalar")
	}
}

func TestCalleeSetCacheAndCorruptInvalidation(t *testing.T) {
	cacheDir := t.TempDir()
	oldCacheRoot := cacheRootFunc
	cacheRootFunc = func() string { return cacheDir }
	t.Cleanup(func() { cacheRootFunc = oldCacheRoot })

	f := &frontendCache{
		ctx: &context{cacheManager: newCacheManager()},
	}
	if _, ok := f.loadCalleeSet(""); ok {
		t.Fatal("empty key should miss")
	}
	f.storeCalleeSet("", []string{"a.F"}) // no-op
	if _, ok := f.loadCalleeSet("missing-key"); ok {
		t.Fatal("missing key should miss")
	}

	// Round-trip stores sorted, deduplicated callees.
	f.storeCalleeSet("base1", []string{"b.G", "a.F", "b.G"})
	got, ok := f.loadCalleeSet("base1")
	if !ok || len(got) != 2 || got[0] != "a.F" || got[1] != "b.G" {
		t.Fatalf("loadCalleeSet(base1) = (%v, %v), want ([a.F b.G], true)", got, ok)
	}

	// Corrupt digest fails validation.
	certPath := filepath.Join(f.ctx.ensureCacheManager().root, "frontend", "callees-base1")
	raw, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)-1] ^= 0x01
	if err := os.WriteFile(certPath, tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.loadCalleeSet("base1"); ok {
		t.Fatal("tampered callee cert should fail digest check")
	}

	// Wrong version or mismatched base key fails validation even with valid digest.
	badCert, _ := json.Marshal(consumerCalleeCert{Version: frontendExportVersion + 99, Base: "base1", Callees: []string{"a.F"}})
	badRaw := append(badCert, frontendDigest(append([]byte("base1"), badCert...))...)
	if err := os.WriteFile(certPath, badRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.loadCalleeSet("base1"); ok {
		t.Fatal("wrong version callee cert should miss")
	}
}

func TestCollectPackageInlineCalleesEdgeCases(t *testing.T) {
	// Build two linked packages in one SSA program: dep (with scalar funcs,
	// bodyless stub, interface target, generic func) and user (calling them via
	// static call, interface devirt, nested closure, and generic instantiation).
	fset := token.NewFileSet()
	depFile, err := parser.ParseFile(fset, "dep.go", `package dep
type Op int
func (o Op) Apply(x int) int { return int(o) + x }
func Small(x int) int { return x + 1 }
func D3(x int) int { return x + 1 }
func D2(x int) int { return D3(x) + 1 }
func D1(x int) int { return D2(x) + 1 }
func D0(x int) int { return D1(x) + 1 }
func Big(x int) int {
	a := x + 1
	b := a * 2
	c := b + 3
	d := c * 4
	e := d + 5
	return a + b + c + d + e
}
func Stub(x int) int
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	userFile, err := parser.ParseFile(fset, "user.go", `package user
import "example.com/dep"
type Applier interface {
	Apply(int) int
}
type Other interface {
	Missing(int) int
}
func CallAll(x int, o Other) int {
	var a Applier = dep.Op(3)
	r := a.Apply(x) + dep.Small(x) + dep.D0(x) + dep.Big(x) + dep.Stub(x) + o.Missing(x)
	cl := func(y int) int { return dep.Small(y) }
	return r + cl(x)
}
func CallDevirtOnly(x int) int {
	var a Applier = dep.Op(3)
	return a.Apply(x)
}
func CallClosureOnly(x int) int {
	cl := func(y int) int { return dep.Small(y) }
	return cl(x)
}
func Gen[T ~int](x T) int { return dep.Small(int(x)) }
func UseGen(x int) int { return Gen[int](x) }
`, 0)
	if err != nil {
		t.Fatal(err)
	}

	newInfo := func() *types.Info {
		return &types.Info{
			Types:      make(map[ast.Expr]types.TypeAndValue),
			Instances:  make(map[*ast.Ident]types.Instance),
			Defs:       make(map[*ast.Ident]types.Object),
			Uses:       make(map[*ast.Ident]types.Object),
			Implicits:  make(map[ast.Node]types.Object),
			Selections: make(map[*ast.SelectorExpr]*types.Selection),
			Scopes:     make(map[ast.Node]*types.Scope),
		}
	}
	depInfo := newInfo()
	depTypes := types.NewPackage("example.com/dep", "dep")
	if err := types.NewChecker(&types.Config{}, fset, depTypes, depInfo).Files([]*ast.File{depFile}); err != nil {
		t.Fatal(err)
	}
	imp := importerMap{"example.com/dep": depTypes}
	userInfo := newInfo()
	userTypes := types.NewPackage("example.com/user", "user")
	if err := types.NewChecker(&types.Config{Importer: imp}, fset, userTypes, userInfo).Files([]*ast.File{userFile}); err != nil {
		t.Fatal(err)
	}

	prog := ssa.NewProgram(fset, ssa.SanityCheckFunctions|ssa.InstantiateGenerics)
	depSSA := prog.CreatePackage(depTypes, []*ast.File{depFile}, depInfo, true)
	userSSA := prog.CreatePackage(userTypes, []*ast.File{userFile}, userInfo, true)
	depSSA.Build()
	userSSA.Build()

	depPkg := &aPackage{
		Package: &packages.Package{
			ID:      "example.com/dep",
			PkgPath: "example.com/dep",
			Name:    "dep",
			Types:   depTypes,
			Module:  &packages.Module{Path: "example.com"},
		},
		SSA: depSSA,
	}
	userPkg := &aPackage{
		Package: &packages.Package{
			ID:      "example.com/user",
			PkgPath: "example.com/user",
			Name:    "user",
			Types:   userTypes,
			Module:  &packages.Module{Path: "example.com"},
		},
		SSA: userSSA,
	}

	smallFn := depSSA.Func("Small")
	bigFn := depSSA.Func("Big")
	origSmallBlocks := smallFn.Blocks
	origBigBlocks := bigFn.Blocks
	t.Cleanup(func() {
		smallFn.Blocks = origSmallBlocks
		bigFn.Blocks = origBigBlocks
		depPkg.AltPkg = nil
	})
	makeFC := func(depAlt bool, stripSmallBody bool, bigOverBudget bool) *frontendCache {
		if depAlt {
			depPkg.AltPkg = &packages.Cached{}
		} else {
			depPkg.AltPkg = nil
		}
		if stripSmallBody {
			smallFn.Blocks = nil
		} else {
			smallFn.Blocks = origSmallBlocks
		}
		if bigOverBudget {
			bigFn.Blocks = nil
		} else {
			bigFn.Blocks = origBigBlocks
		}

		fc := &frontendCache{
			ctx:    &context{progSSA: prog, buildConf: NewDefaultConf(ModeBuild)},
			types:  frontcache.NewTypes(map[*types.Package]string{depTypes: "example.com/dep", userTypes: "example.com/user"}, fset),
			built:  map[*ssa.Package]bool{userSSA: true, depSSA: true},
			owners: map[*ssa.Package]Package{depSSA: depPkg, userSSA: userPkg},
			pkgInlineIDs: map[string]map[string]bool{
				"example.com/dep": {"example.com/dep.Small": true, "example.com/dep.(Op).Apply": true},
			},
			records: map[string]*frontendExport{},
			functions: map[string]*ssa.Function{
				"CallAll": userSSA.Func("CallAll"),
				"UseGen":  userSSA.Func("UseGen"),
			},
			instances: map[*ssa.Function]bool{},
		}
		// Register the instantiated Gen[int] in f.instances to cover the instances loop.
		for _, b := range userSSA.Func("UseGen").Blocks {
			for _, ins := range b.Instrs {
				if call, ok := ins.(ssa.CallInstruction); ok {
					if sc := call.Common().StaticCallee(); sc != nil && sc.Origin() != nil {
						fc.instances[sc] = true
					}
				}
			}
		}
		if bigOverBudget {
			fc.records["example.com/dep"] = &frontendExport{
				Functions: []frontendFunction{
					{ID: fc.functionID(bigFn), Facts: cl.FrontendFacts{InlineCost: 99999}},
				},
			}
		}
		return fc
	}

	// Unbuilt package fails closed.
	fcUnbuilt := &frontendCache{built: map[*ssa.Package]bool{}}
	if _, ok := fcUnbuilt.collectPackageInlineCallees(userPkg); ok {
		t.Fatal("unbuilt package should return ok=false")
	}

	// Normal case: captures Small, Big, and devirtualized (Op).Apply, skips bodyless Stub.
	fc := makeFC(false, false, true)
	callees, ok := fc.collectPackageInlineCallees(userPkg)
	if !ok {
		t.Fatal("collectPackageInlineCallees failed unexpectedly")
	}
	joined := strings.Join(callees, ",")
	for _, want := range []string{"example.com/dep.(Op).Apply", "example.com/dep.Big", "example.com/dep.Small"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing callee %s in %v", want, callees)
		}
	}

	// Patched dependency reaching omitted inline body must fail closed across
	// static call, devirt call, closure call, and generic instance paths.
	fcAlt := makeFC(true, false, false)
	if _, ok := fcAlt.collectPackageInlineCallees(userPkg); ok {
		t.Fatal("patched dependency reaching omitted inline body should fail closed")
	}
	fcAltDevirt := makeFC(true, false, false)
	fcAltDevirt.functions = map[string]*ssa.Function{"CallDevirtOnly": userSSA.Func("CallDevirtOnly")}
	fcAltDevirt.instances = nil
	if _, ok := fcAltDevirt.collectPackageInlineCallees(userPkg); ok {
		t.Fatal("devirt call to patched dependency should fail closed")
	}
	fcAltClosure := makeFC(true, false, false)
	fcAltClosure.functions = map[string]*ssa.Function{"CallClosureOnly": userSSA.Func("CallClosureOnly")}
	fcAltClosure.instances = nil
	if _, ok := fcAltClosure.collectPackageInlineCallees(userPkg); ok {
		t.Fatal("closure call to patched dependency should fail closed")
	}
	fcAltInst := makeFC(true, false, false)
	fcAltInst.functions = nil
	if _, ok := fcAltInst.collectPackageInlineCallees(userPkg); ok {
		t.Fatal("generic instance call to patched dependency should fail closed")
	}

	// Unavailable target body (Blocks==nil, no cached cost, already-built pkg) fails closed.
	fcRebuild := makeFC(false, true, false)
	if _, ok := fcRebuild.collectPackageInlineCallees(userPkg); ok {
		t.Fatal("expected unavailable target body to fail closed")
	}

	// captureConsumerCallees: empty depInlineAll no-op, valid overlay + empty-callees + fail-closed paths.
	cacheDir := t.TempDir()
	oldCacheRoot := cacheRootFunc
	cacheRootFunc = func() string { return cacheDir }
	t.Cleanup(func() { cacheRootFunc = oldCacheRoot })

	fcCap := makeFC(false, false, true)
	fcCap.ctx.cacheManager = newCacheManager()
	fcCap.ctx.pkgByID = map[string]Package{"example.com/dep": depPkg, "example.com/user": userPkg}
	fcCap.captureConsumerCallees() // no-op when depInlineAll is empty
	fcCap.depInlineAll = map[string]map[string]bool{"example.com/user": {"example.com/dep.Small": true}}
	fcCap.baseKeys = map[string]string{"example.com/user": "user-base-1"}
	fcCap.keys = map[string]string{}
	fcCap.consumerKeys = map[string]string{}
	fcCap.calleeCertHit = map[string]bool{}
	fcCap.inlineBodies = map[string]string{"example.com/dep.Small": "h1"}
	fcCap.captureConsumerCallees()
	if !fcCap.calleeCertHit["example.com/user"] || fcCap.consumerKeys["example.com/user"] != "user-base-1" || fcCap.keys["example.com/user"] == "user-base-1" {
		t.Fatalf("captureConsumerCallees overlay state unexpected: hit=%v ck=%q k=%q", fcCap.calleeCertHit["example.com/user"], fcCap.consumerKeys["example.com/user"], fcCap.keys["example.com/user"])
	}
	// Fail-closed path inside captureConsumerCallees when dep is patched.
	fcCapFail := makeFC(true, false, false)
	fcCapFail.ctx.cacheManager = newCacheManager()
	fcCapFail.ctx.pkgByID = map[string]Package{"example.com/user": userPkg}
	fcCapFail.depInlineAll = map[string]map[string]bool{"example.com/user": {"example.com/dep.Small": true}}
	fcCapFail.baseKeys = map[string]string{"example.com/user": "user-base-2"}
	fcCapFail.keys = map[string]string{}
	fcCapFail.consumerKeys = map[string]string{}
	fcCapFail.calleeCertHit = map[string]bool{}
	fcCapFail.captureConsumerCallees()
	if fcCapFail.calleeCertHit["example.com/user"] {
		t.Fatal("captureConsumerCallees should not mark hit on fail-closed")
	}
}

type importerMap map[string]*types.Package

func (m importerMap) Import(path string) (*types.Package, error) {
	if pkg, ok := m[path]; ok {
		return pkg, nil
	}
	return nil, fmt.Errorf("unexpected import %q", path)
}

func TestConsumerContractFallbacks(t *testing.T) {
	dir := t.TempDir()
	cacheDir := t.TempDir()
	oldCacheRoot := cacheRootFunc
	cacheRootFunc = func() string { return cacheDir }
	t.Cleanup(func() { cacheRootFunc = oldCacheRoot })

	srcPath := filepath.Join(dir, "c.go")
	src := "package c\nfunc Bodyless(x int) int\nfunc WithComment(x int) int {\n\t// comment keeps full body\n\treturn x + 1\n}\n"
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, srcPath, src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	tpkg := types.NewPackage("example.com/c", "c")
	ssapkg, info, err := ssautil.BuildPackage(&types.Config{}, fset, tpkg, []*ast.File{file}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatal(err)
	}

	fc := &frontendCache{
		ctx: &context{
			mode:         ModeBuild,
			buildConf:    NewDefaultConf(ModeBuild),
			cacheManager: newCacheManager(),
		},
	}

	// Empty Syntax falls back to local.
	emptyPkg := &aPackage{
		Package: &packages.Package{
			ID:      "example.com/empty",
			PkgPath: "example.com/empty",
			Name:    "empty",
			Types:   tpkg,
			Module:  &packages.Module{Path: "example.com"},
		},
		SSA:             ssapkg,
		cachedPkgInputs: &packageSection{},
	}
	if got := fc.consumerContract(emptyPkg, "in-empty", "local-empty"); got.SurfaceLocal != "local-empty" {
		t.Fatalf("empty syntax fallback = %+v", got)
	}

	// Non-PkgNormal (e.g., PkgDeclOnly) falls back to local.
	declTypes := types.NewPackage("example.com/declonly", "declonly")
	declTypes.Scope().Insert(types.NewConst(token.NoPos, declTypes, "LLGoPackage", types.Typ[types.String], constant.MakeString("decl")))
	declPkg := &aPackage{
		Package: &packages.Package{
			ID:      "example.com/declonly",
			PkgPath: "example.com/declonly",
			Name:    "declonly",
			Types:   declTypes,
			Syntax:  []*ast.File{file},
			Module:  &packages.Module{Path: "example.com"},
		},
		SSA:             ssapkg,
		cachedPkgInputs: &packageSection{},
	}
	if got := fc.consumerContract(declPkg, "in-decl", "local-decl"); got.SurfaceLocal != "local-decl" {
		t.Fatalf("non-PkgNormal fallback = %+v", got)
	}

	// Nil TypesInfo skips function declarations cleanly.
	nilInfoPkg := &aPackage{
		Package: &packages.Package{
			ID:      "example.com/nilinfo",
			PkgPath: "example.com/nilinfo",
			Name:    "c",
			Types:   tpkg,
			Syntax:  []*ast.File{file},
			Module:  &packages.Module{Path: "example.com"},
		},
		SSA: ssapkg,
		cachedPkgInputs: &packageSection{
			GoFiles: []fileDigest{{Path: srcPath, ContentHash: digestBytes([]byte(src))}},
		},
	}
	if got := fc.consumerContract(nilInfoPkg, "in-nilinfo", "local-nilinfo"); got.SurfaceLocal != "local-nilinfo" {
		t.Fatalf("nil TypesInfo fallback = %+v", got)
	}

	// File digest mismatch falls back to local.
	mismatchPkg := &aPackage{
		Package: &packages.Package{
			ID:        "example.com/c",
			PkgPath:   "example.com/c",
			Name:      "c",
			Types:     tpkg,
			Syntax:    []*ast.File{file},
			TypesInfo: info,
			Module:    &packages.Module{Path: "example.com"},
		},
		SSA: ssapkg,
		cachedPkgInputs: &packageSection{
			GoFiles: []fileDigest{{Path: srcPath, ContentHash: "wrong-hash"}},
		},
	}
	if got := fc.consumerContract(mismatchPkg, "in-mismatch", "local-mismatch"); got.SurfaceLocal != "local-mismatch" {
		t.Fatalf("digest mismatch fallback = %+v", got)
	}

	// Comment inside scalar body skips body erasure (keeps local).
	sum := digestBytes([]byte(src))
	commentPkg := &aPackage{
		Package: &packages.Package{
			ID:        "example.com/c",
			PkgPath:   "example.com/c",
			Name:      "c",
			Types:     tpkg,
			Syntax:    []*ast.File{file},
			TypesInfo: info,
			Module:    &packages.Module{Path: "example.com"},
		},
		SSA: ssapkg,
		cachedPkgInputs: &packageSection{
			GoFiles: []fileDigest{{Path: srcPath, ContentHash: sum}},
		},
	}
	if got := fc.consumerContract(commentPkg, "in-comment", "local-comment"); got.SurfaceLocal == "" || len(got.InlineBodies) != 0 {
		t.Fatalf("comment body = %+v, want non-empty SurfaceLocal and empty InlineBodies", got)
	}

	// Missing source file on disk (not in Overlay) falls back cleanly.
	if err := os.Remove(srcPath); err != nil {
		t.Fatal(err)
	}
	if got := fc.consumerContract(commentPkg, "in-missing-disk", "local-missing-disk"); got.SurfaceLocal != "local-missing-disk" {
		t.Fatalf("missing source file fallback = %+v", got)
	}
}
