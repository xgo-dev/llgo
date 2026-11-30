// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/ssa"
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
import "example.com/multibuild/leaf"
//go:noinline
func Keep(x int) int { return leaf.Token(x).Other() }`,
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
