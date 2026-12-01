// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package cl

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	llpkgs "github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssautil"
	"github.com/xgo-dev/llgo/types"
	"github.com/xgo-dev/llvm"
)

func buildMultiFileSSAPackage(t *testing.T, pkgPath string, sources map[string]string) (*token.FileSet, *ssa.Package, []*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	// Deterministic parse order.
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		f, err := parser.ParseFile(fset, name, sources[name], parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	pkg := types.NewPackage(pkgPath, "p")
	mode := ssa.SanityCheckFunctions | ssa.InstantiateGenerics
	ssapkg, _, err := ssautil.BuildPackage(&types.Config{Importer: llpkgs.DefaultImporter()}, fset, pkg, files, mode)
	if err != nil {
		t.Fatalf("build ssa: %v", err)
	}
	return fset, ssapkg, files
}

func TestPlanCGUShardsFileClusterAndInitPinning(t *testing.T) {
	sources := map[string]string{
		"a.go": `package p
var state int
func init() { state += 1 }
func A1(x int) int { return (x+1)*2 + (x+3)*4 + (x+5)*6 }
func A2(x int) int { return A1(x) + A1(x+1) + A1(x+2) }
`,
		"b.go": `package p
func init() { state += 2 }
func B1(x int) int { return (x+2)*3 + (x+4)*5 + (x+6)*7 }
func B2(x int) int { return B1(x) + B1(x+1) + B1(x+2) }
`,
		"c.go": `package p
func C1(x int) int {
	f := func(y int) int {
		g := func(z int) int { return x + y + z }
		return g(1)
	}
	return f(2)
}
func C2(x int) int { return C1(x) + 5 }
`,
		"d.go": `package p
func D1(x int) int { return (x-1)*3 + (x-2)*5 + (x-3)*7 }
func D2(x int) int { return D1(x) + D1(x-1) + D1(x-2) }
`,
	}
	fset, ssapkg, _ := buildMultiFileSSAPackage(t, "example.com/clustered", sources)
	plan := PlanCGUShardsWithConfig(ssapkg, fset, CGUConfig{
		MaxShards:         4,
		MinFuncs:          4,
		MinInstrs:         10,
		MinFuncsPerShard:  1,
		MinInstrsPerShard: 1,
	})
	if plan == nil || plan.ShardCount < 2 {
		t.Fatalf("expected >= 2 shards, got %+v", plan)
	}

	// Synthetic init and all init#N functions must be pinned to shard 0.
	initFn := ssapkg.Func("init")
	if initFn == nil {
		t.Fatal("missing init function")
	}
	if s, ok := plan.OwnerOf(initFn); !ok || s != 0 {
		t.Fatalf("init owner = (%d, %v), want (0, true)", s, ok)
	}
	for _, blk := range initFn.Blocks {
		for _, instr := range blk.Instrs {
			call, ok := instr.(*ssa.Call)
			if !ok {
				continue
			}
			callee, ok := call.Call.Value.(*ssa.Function)
			if ok && strings.HasPrefix(callee.Name(), "init#") {
				if s, owned := plan.OwnerOf(callee); !owned || s != 0 {
					t.Fatalf("%s owner = (%d, %v), want (0, true)", callee.Name(), s, owned)
				}
			}
		}
	}

	// Functions from the same balanced file must stay in the same shard.
	for _, pair := range [][2]string{{"A1", "A2"}, {"B1", "B2"}, {"C1", "C2"}, {"D1", "D2"}} {
		s1, ok1 := plan.OwnerOf(ssapkg.Func(pair[0]))
		s2, ok2 := plan.OwnerOf(ssapkg.Func(pair[1]))
		if !ok1 || !ok2 || s1 != s2 {
			t.Fatalf("file cluster split %s (shard %d) vs %s (shard %d)", pair[0], s1, pair[1], s2)
		}
	}

	// Nested closures must map to their enclosing function's shard.
	c1 := ssapkg.Func("C1")
	c1Shard, _ := plan.OwnerOf(c1)
	if len(c1.AnonFuncs) == 0 {
		t.Fatal("expected closure inside C1")
	}
	for _, af := range c1.AnonFuncs {
		if s, ok := plan.OwnerOf(af); !ok || s != c1Shard {
			t.Fatalf("closure %s owner = (%d, %v), want (%d, true)", af.Name(), s, ok, c1Shard)
		}
		for _, inner := range af.AnonFuncs {
			if s, ok := plan.OwnerOf(inner); !ok || s != c1Shard {
				t.Fatalf("nested closure %s owner = (%d, %v), want (%d, true)", inner.Name(), s, ok, c1Shard)
			}
		}
	}
}

func TestPlanCGUShardsSplitsMegaSingleFile(t *testing.T) {
	var b strings.Builder
	b.WriteString("package p\n")
	for i := range 24 {
		fmt.Fprintf(&b, "func F%02d(x int) int { return (x + %d) * %d }\n", i, i+1, i+3)
	}
	fset, ssapkg, _ := buildMultiFileSSAPackage(t, "example.com/megafile", map[string]string{
		"generated.go": b.String(),
	})
	plan := PlanCGUShardsWithConfig(ssapkg, fset, CGUConfig{
		MaxShards:         4,
		MinFuncs:          8,
		MinInstrs:         20,
		MinFuncsPerShard:  2,
		MinInstrsPerShard: 1,
	})
	if plan == nil || plan.ShardCount != 4 {
		t.Fatalf("single mega-file should split into 4 shards, got %+v", plan)
	}
	seenShards := make(map[int]int)
	for i := range 24 {
		fn := ssapkg.Func(fmt.Sprintf("F%02d", i))
		s, ok := plan.OwnerOf(fn)
		if !ok {
			t.Fatalf("missing owner for F%02d", i)
		}
		seenShards[s]++
	}
	if len(seenShards) != 4 {
		t.Fatalf("expected functions spread across 4 shards, got %v", seenShards)
	}
}

func TestCGUShardLoweringAnchorAndZeroSizedGlobal(t *testing.T) {
	llvmgen.Initialize(llvmgen.InitAllTargets | llvmgen.InitAllTargetInfos | llvmgen.InitAllTargetMCs | llvmgen.InitAllAsmPrinters)
	sources := map[string]string{
		"a.go": `package p
type Empty struct{}
var ZeroGlobal Empty
var Shared int

func init() { Shared = 7 }
func UseA() *Empty { Shared++; return &ZeroGlobal }
`,
		"b.go": `package p
func UseB() *Empty { Shared += 2; return &ZeroGlobal }
`,
	}
	fset, ssapkg, files := buildMultiFileSSAPackage(t, "example.com/zeroshard", sources)
	plan := PlanCGUShardsWithConfig(ssapkg, fset, CGUConfig{
		MaxShards:         2,
		MinFuncs:          2,
		MinInstrs:         1,
		MinFuncsPerShard:  1,
		MinInstrsPerShard: 1,
	})
	if plan == nil || plan.ShardCount != 2 {
		t.Fatalf("expected 2 shards, got %+v", plan)
	}

	for shardIdx := range 2 {
		prog := llvmgen.NewProgram(nil)
		defer prog.Dispose()
		lpkg, _, err := NewPackageExWithEmbedMetaOptions(
			prog, nil, nil, nil, ssapkg, files, nil, false,
			Options{
				Debug: true,
				CGUShard: &CGUShard{
					Plan:  plan,
					Index: shardIdx,
				},
			},
		)
		if err != nil {
			t.Fatalf("shard %d lowering failed: %v", shardIdx, err)
		}
		mod := lpkg.Module()
		if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
			t.Fatalf("shard %d VerifyModule failed: %v\n%s", shardIdx, err, mod.String())
		}
		anchor := mod.NamedGlobal(plan.AnchorSym)
		if anchor.IsNil() {
			t.Fatalf("shard %d missing anchor %s", shardIdx, plan.AnchorSym)
		}
		if shardIdx == 0 && anchor.IsDeclaration() {
			t.Fatalf("shard 0 anchor %s must be defined", plan.AnchorSym)
		}
		if shardIdx == 1 && !anchor.IsDeclaration() {
			t.Fatalf("shard 1 anchor %s must be an external declaration", plan.AnchorSym)
		}
		if shardIdx == 1 {
			used := mod.NamedGlobal("llvm.used")
			if used.IsNil() {
				t.Fatalf("shard 1 missing llvm.used retaining anchor reference")
			}
			// ZeroGlobal must NOT be defined as an alias or initialized global in shard 1.
			if zg := mod.NamedGlobal("example.com/zeroshard.ZeroGlobal"); !zg.IsNil() && !zg.IsDeclaration() {
				t.Fatalf("shard 1 must not define ZeroGlobal:\n%s", mod.String())
			}
			if sg := mod.NamedGlobal("example.com/zeroshard.Shared"); !sg.IsNil() && !sg.IsDeclaration() {
				t.Fatalf("shard 1 must not define Shared:\n%s", mod.String())
			}
		}
	}
}
