/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package build

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/cl"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/packages"
	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

func TestPackageBuildTask(t *testing.T) {
	pkg := &aPackage{Package: &packages.Package{
		PkgPath: "example.com/p",
		GoFiles: []string{"p.go"},
		Types:   types.NewPackage("example.com/p", "p"),
	}, NeedRt: true, NeedPyInit: true}
	task := newPackageBuildTask(pkg)
	if task.isDeclOnly() || task.isLinkOnly() || !task.hasSource() || task.isRuntime() || !task.needsRuntimeSignals() {
		t.Fatalf("unexpected normal package task: %+v", task)
	}
	needRuntime, needPyInit := packageRuntimeNeeds([]*packageBuildTask{task})
	if !needRuntime || !needPyInit {
		t.Fatalf("package runtime needs = %v, %v; want true, true", needRuntime, needPyInit)
	}
}

func TestCreateSSAPkgKeepsTestPackageIdentities(t *testing.T) {
	const path = "example.com/helper"
	const testID = path + " [" + path + ".test]"
	for _, order := range [][]string{{path, testID}, {testID, path}} {
		t.Run(order[0], func(t *testing.T) {
			prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
			ctx := &context{}
			loaded := make(map[string]*packages.Package)
			ssaPackages := make(map[string]*ssa.Package)
			for _, id := range order {
				pkg := &packages.Package{ID: id, PkgPath: path, Types: types.NewPackage(path, "helper"), TypesInfo: &types.Info{}}
				pkg.Types.MarkComplete()
				loaded[id] = pkg
				got, created := createSSAPkg(ctx, prog, pkg, false)
				if !created || got.Pkg != pkg.Types || prog.Package(pkg.Types) != got {
					t.Fatalf("%s did not register its own SSA package", id)
				}
				ssaPackages[id] = got
			}
			if ssaPackages[path] == ssaPackages[testID] {
				t.Fatal("ordinary and test-augmented packages share an SSA package")
			}
			for _, id := range order {
				pkg := loaded[id]
				got, created := createSSAPkg(ctx, prog, pkg, false)
				if created || got != prog.Package(pkg.Types) {
					t.Fatalf("%s did not reuse its own SSA package", id)
				}
			}
		})
	}
}

func TestPackageBuildTaskSpecialKinds(t *testing.T) {
	decl := newPackageBuildTask(&aPackage{Package: &packages.Package{
		PkgPath: "unsafe",
		Types:   types.Unsafe,
	}})
	if !decl.isDeclOnly() || decl.needsRuntimeSignals() {
		t.Fatalf("unexpected declaration-only task: %+v", decl)
	}
	runtime := newPackageBuildTask(&aPackage{Package: &packages.Package{
		PkgPath: env.LLGoRuntimePkg,
		Types:   types.NewPackage(env.LLGoRuntimePkg, "runtime"),
	}})
	if !runtime.isRuntime() {
		t.Fatalf("runtime package was not marked runtime: %+v", runtime)
	}
}

func TestPackageBackendCostOrdersUncachedSSA(t *testing.T) {
	tasks := []*packageBuildTask{
		{pkg: &aPackage{}, ssaInstructions: 10},
		{pkg: &aPackage{}, ssaInstructions: 100},
		{pkg: &aPackage{CacheHit: true}, ssaInstructions: 1000},
		{pkg: &aPackage{}, ssaInstructions: 2000, skip: true},
	}
	indexes := []int{0, 1, 2, 3}
	sortPackageIndexesByEstimatedCost(tasks, indexes)
	if !slices.Equal(indexes, []int{1, 0, 2, 3}) {
		t.Fatalf("estimated backend order = %v, want [1 0 2 3]", indexes)
	}
}

func TestConfigParallelism(t *testing.T) {
	if got := (&Config{BuildParallelism: 3}).parallelism(); got != 3 {
		t.Fatalf("parallelism = %d, want 3", got)
	}
	if got := (&Config{}).parallelism(); got < 1 {
		t.Fatalf("default parallelism = %d, want positive value", got)
	}
}

func TestPreparePackageModuleReturnsEmbedError(t *testing.T) {
	fset := token.NewFileSet()
	filename := filepath.Join(t.TempDir(), "p.go")
	file, err := parser.ParseFile(fset, filename, `package p

//go:embed missing.txt
var content string
`, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	pkg := &aPackage{Package: &packages.Package{
		ID:      "example.com/p",
		PkgPath: "example.com/p",
		Syntax:  []*ast.File{file},
	}}
	ctx := &context{
		conf:      &packages.Config{Fset: fset},
		buildConf: &Config{PrintPackages: true},
	}
	readStderr := captureStderr(t)
	externs, err := preparePackageModule(ctx, pkg, true)
	if err == nil || !strings.Contains(err.Error(), "only allowed in Go files that import") {
		t.Fatalf("preparePackageModule embed error = %v", err)
	}
	if externs != nil {
		t.Fatalf("preparePackageModule externs = %v, want nil", externs)
	}
	if got := readStderr(); got != "" {
		t.Fatalf("stderr before package completion = %q, want empty", got)
	}
}

func TestPrePackageBuildErrorsAndCacheHit(t *testing.T) {
	t.Run("fingerprint error", func(t *testing.T) {
		pkg := &aPackage{Package: &packages.Package{
			ID:      "example.com/missing-source",
			PkgPath: "example.com/missing-source",
			GoFiles: []string{filepath.Join(t.TempDir(), "missing.go")},
			Types:   types.NewPackage("example.com/missing-source", "missing"),
		}}
		ctx := &context{
			buildConf:   &Config{},
			llvmVersion: "test",
		}
		task := newPackageBuildTask(pkg)
		err := prePackageBuild(ctx, task, false)
		if err == nil || !strings.Contains(err.Error(), "digest go files") {
			t.Fatalf("pre fingerprint error = %v", err)
		}
		if task.skip {
			t.Fatal("pre skipped package after fingerprint error")
		}
	})

	t.Run("cache hit", func(t *testing.T) {
		t.Setenv(llgoBuildCache, "off")
		pkg := &aPackage{
			Package: &packages.Package{
				ID:      "example.com/cache-hit",
				PkgPath: "example.com/cache-hit",
				GoFiles: []string{"cached.go"},
				Types:   types.NewPackage("example.com/cache-hit", "cached"),
			},
			Manifest:    "already fingerprinted",
			Fingerprint: "cache-hit",
			CacheHit:    true,
		}
		ctx := &context{buildConf: &Config{}}
		task := newPackageBuildTask(pkg)
		err := prePackageBuild(ctx, task, true)
		if err != nil {
			t.Fatal(err)
		}
		if task.skip || !pkg.CacheHit {
			t.Fatalf("pre cache hit = skip %v, cache hit %v", task.skip, pkg.CacheHit)
		}
	})
}

func TestPrePackageBuildSkipsDeclarationOnlyPackage(t *testing.T) {
	pkg := &aPackage{Package: &packages.Package{
		ID:         "unsafe",
		PkgPath:    "unsafe",
		Types:      types.Unsafe,
		ExportFile: "stale.a",
	}}
	ctx := &context{}

	task := newPackageBuildTask(pkg)
	err := prePackageBuild(ctx, task, false)
	if err != nil {
		t.Fatal(err)
	}
	if !task.skip {
		t.Fatal("declaration-only package was not skipped")
	}
	if pkg.ExportFile != "" {
		t.Fatalf("ExportFile = %q, want empty", pkg.ExportFile)
	}
}

func TestPrePackageBuildSkipsExternalLinkOnlyPackage(t *testing.T) {
	pkg := &aPackage{Package: &packages.Package{
		ID:         "example.com/linkonly",
		PkgPath:    "example.com/linkonly",
		Name:       "linkonly",
		Types:      types.NewPackage("example.com/linkonly", "linkonly"),
		ExportFile: "stale.a",
	}}
	ctx := &context{buildConf: &Config{}}
	task := &packageBuildTask{pkg: pkg, kind: cl.PkgLinkExtern, kindParam: "-lexample"}
	err := prePackageBuild(ctx, task, false)
	if err != nil {
		t.Fatal(err)
	}
	if !task.skip || pkg.ExportFile != "" {
		t.Fatalf("external link-only pre = skip %v, export %q", task.skip, pkg.ExportFile)
	}
	if len(pkg.LinkArgs) != 1 || pkg.LinkArgs[0] != "-lexample" {
		t.Fatalf("external link args = %q, want [-lexample]", pkg.LinkArgs)
	}
}

func TestFinalizePackageBuildPreservesCachedRuntimeNeeds(t *testing.T) {
	pkg := &aPackage{Package: &packages.Package{
		ID:      "example.com/cached",
		PkgPath: "example.com/cached",
		Types:   types.NewPackage("example.com/cached", "cached"),
	}, CacheHit: true, NeedPyInit: true}

	if err := finalizePackageBuild(&context{buildConf: &Config{}}, newPackageBuildTask(pkg), false); err != nil {
		t.Fatal(err)
	}
	if !pkg.NeedPyInit {
		t.Fatal("cached package lost Python initialization requirement")
	}
}

func TestBuildSSAPkgsEmptyAndNilEntries(t *testing.T) {
	ctx := &context{buildConf: &Config{}}
	buildSSAPkgs(ctx, nil)
	buildSSAPkgs(ctx, []ssaBuildEntry{{}, {fixOrder: true}})

	prog := ssa.NewProgram(token.NewFileSet(), ssa.SanityCheckFunctions)
	pkg := prog.CreatePackage(types.NewPackage("example.com/ssa", "ssa"), nil, nil, true)
	buildSSAPkgs(ctx, []ssaBuildEntry{{pkg: pkg}, {pkg: pkg}})
}

func TestSyntaxNodeCount(t *testing.T) {
	fset := token.NewFileSet()
	small, err := parser.ParseFile(fset, "small.go", "package p\nvar x int\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	large, err := parser.ParseFile(fset, "large.go", "package p\nfunc f() { x := 1; x++; _ = x }\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, wantMin := syntaxNodeCount([]*ast.File{large}), syntaxNodeCount([]*ast.File{small}); got <= wantMin {
		t.Fatalf("large syntax nodes = %d, want more than %d", got, wantMin)
	}
}

func TestRecordPackageSSAInstructions(t *testing.T) {
	fset := token.NewFileSet()
	check := func(path, source string) (*types.Package, *ast.File, *types.Info) {
		file, err := parser.ParseFile(fset, path+".go", source, 0)
		if err != nil {
			t.Fatal(err)
		}
		info := &types.Info{
			Types:      make(map[ast.Expr]types.TypeAndValue),
			Defs:       make(map[*ast.Ident]types.Object),
			Uses:       make(map[*ast.Ident]types.Object),
			Implicits:  make(map[ast.Node]types.Object),
			Scopes:     make(map[ast.Node]*types.Scope),
			Selections: make(map[*ast.SelectorExpr]*types.Selection),
		}
		checked, err := (&types.Config{}).Check(path, fset, []*ast.File{file}, info)
		if err != nil {
			t.Fatal(err)
		}
		return checked, file, info
	}
	checked, file, info := check("example.com/p", "package p\nfunc F(x int) int { return x + 1 }\n")
	altTypes, altFile, altInfo := check("example.com/alt", "package alt\nfunc F(x int) int { return (x + 1) * 2 }\n")
	prog := ssa.NewProgram(fset, ssa.InstantiateGenerics)
	ssaPkg := prog.CreatePackage(checked, []*ast.File{file}, info, true)
	prog.CreatePackage(altTypes, []*ast.File{altFile}, altInfo, true)
	prog.Build()
	pkg := &aPackage{
		Package: &packages.Package{ID: checked.Path()},
		SSA:     ssaPkg,
		AltPkg:  &packages.Cached{Types: altTypes},
	}
	ctx := &context{progSSA: prog, pkgs: map[*packages.Package]Package{pkg.Package: pkg}}
	recordPackageSSAInstructions(ctx)
	if pkg.ssaInstructions == 0 {
		t.Fatal("recorded zero SSA instructions for a non-empty function")
	}
	ctx.frontend = &frontendCache{}
	ctx.buildConf = &Config{Goarch: "amd64", OptLevel: optlevel.Os, optLevelDefaulted: true}
	pkg.ssaInstructions = exclusiveIsolatedPackageSSACost
	pkg.frontendOpaque = &frontendExport{}
	if err := recordPackageSSAInstructions(ctx); err != nil || pkg.ssaInstructions != exclusiveIsolatedPackageSSACost {
		t.Fatalf("lost certified archive SSA cost: %d, %v", pkg.ssaInstructions, err)
	}
	pkg.frontendOpaque = nil
	pkg.CacheHit, pkg.ArchiveFile, pkg.Manifest, pkg.Fingerprint = true, "old.a", "old manifest", "old key"
	if err := recordPackageSSAInstructions(ctx); err != nil {
		t.Fatal(err)
	}
	if pkg.ssaInstructions == 0 || pkg.ssaInstructions >= exclusiveIsolatedPackageSSACost || pkg.CacheHit || pkg.ArchiveFile != "" || pkg.Fingerprint != "" || pkg.Manifest != "" {
		t.Fatal("source materialization did not invalidate the provisional outlier archive")
	}
	recordPackageSSAInstructions(nil)
	recordPackageSSAInstructions(&context{})
}
func TestCanUseIsolatedBackend(t *testing.T) {
	ctx := &context{
		mode:      ModeBuild,
		buildConf: &Config{BuildMode: BuildModeExe},
	}
	if !ctx.canUseIsolatedBackend() {
		t.Fatal("normal executable build should use isolated backends")
	}
	ctx.mode = ModeGen
	if ctx.canUseIsolatedBackend() {
		t.Fatal("generation mode should remain on the coordinator")
	}
	ctx.mode = ModeTest
	if !ctx.canUseIsolatedBackend() {
		t.Fatal("test mode should use isolated executable backends")
	}
	ctx.buildConf.BuildMode = BuildModeCShared
	if ctx.canUseIsolatedBackend() {
		t.Fatal("c-shared mode should remain on the coordinator")
	}
	ctx.buildConf.BuildMode = BuildModeExe
	ctx.buildConf.ModuleHook = func(*aPackage) {}
	if ctx.canUseIsolatedBackend() {
		t.Fatal("module hooks should remain on the coordinator")
	}
}

func TestPreparePackageBuildsKeepsPatchesIsolatedAndSerial(t *testing.T) {
	t.Setenv(llgoBuildCache, "off")
	patched := &aPackage{Package: &packages.Package{
		ID:      "example.com/patched",
		PkgPath: "example.com/patched",
	}}
	normal := &aPackage{Package: &packages.Package{
		ID:      "example.com/normal",
		PkgPath: "example.com/normal",
	}}
	ctx := &context{
		mode:        ModeBuild,
		buildConf:   &Config{BuildMode: BuildModeExe},
		patches:     cl.Patches{patched.PkgPath: {}},
		sfilesCache: make(map[string][]string),
	}
	patchedTask := &packageBuildTask{pkg: patched}
	normalTask := &packageBuildTask{pkg: normal}
	if err := preparePackageBuilds(ctx, []*packageBuildTask{patchedTask, normalTask}, false); err != nil {
		t.Fatal(err)
	}
	if !patchedTask.isolated || patchedTask.parallel {
		t.Fatalf("patched execution = isolated %v, parallel %v; want true, false", patchedTask.isolated, patchedTask.parallel)
	}
	if !normalTask.isolated || !normalTask.parallel {
		t.Fatalf("normal execution = isolated %v, parallel %v; want true, true", normalTask.isolated, normalTask.parallel)
	}
}

func TestBuildPackageGroupReturnsPreparationError(t *testing.T) {
	t.Setenv(llgoBuildCache, "off")
	pkg := &aPackage{Package: &packages.Package{
		ID:      "example.com/missing-source",
		PkgPath: "example.com/missing-source",
		GoFiles: []string{filepath.Join(t.TempDir(), "missing.go")},
		Types:   types.NewPackage("example.com/missing-source", "missing"),
	}}
	ctx := &context{buildConf: &Config{}, llvmVersion: "test"}
	err := buildPackageGroup(ctx, []*packageBuildTask{newPackageBuildTask(pkg)}, false)
	if err == nil || !strings.Contains(err.Error(), "digest go files") {
		t.Fatalf("build package group preparation error = %v", err)
	}
}

func TestPreparePackageBuildsReturnsCoordinatorReadError(t *testing.T) {
	t.Setenv(llgoBuildCache, "off")
	pkg := &aPackage{
		Package: &packages.Package{
			ID:      "example.com/unprepared-asm",
			PkgPath: "example.com/unprepared-asm",
			Types:   types.NewPackage("example.com/unprepared-asm", "unprepared"),
		},
		Manifest:    "prepared manifest",
		Fingerprint: "prepared fingerprint",
	}
	ctx := &context{
		mode:         ModeBuild,
		buildConf:    &Config{BuildMode: BuildModeExe},
		sfilesFrozen: true,
	}
	err := preparePackageBuilds(ctx, []*packageBuildTask{{pkg: pkg}}, false)
	if err == nil || !strings.Contains(err.Error(), "were not prepared") {
		t.Fatalf("prepare package coordinator read error = %v", err)
	}
}

func invalidEmbedPackage(t *testing.T) (*token.FileSet, *aPackage) {
	t.Helper()
	fset := token.NewFileSet()
	filename := filepath.Join(t.TempDir(), "p.go")
	file, err := parser.ParseFile(fset, filename, `package p

//go:embed missing.txt
var content string
`, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	return fset, &aPackage{
		Package: &packages.Package{
			ID:      "example.com/invalid-embed",
			PkgPath: "example.com/invalid-embed",
			GoFiles: []string{filename},
			Syntax:  []*ast.File{file},
			Types:   types.NewPackage("example.com/invalid-embed", "p"),
		},
		Manifest:    "prepared manifest",
		Fingerprint: "prepared fingerprint",
	}
}

func TestBuildPackageGroupReturnsCoordinatorBuildError(t *testing.T) {
	t.Setenv(llgoBuildCache, "off")
	fset, pkg := invalidEmbedPackage(t)
	ctx := &context{
		conf:      &packages.Config{Fset: fset},
		mode:      ModeGen,
		buildConf: &Config{},
	}
	err := buildPackageGroup(ctx, []*packageBuildTask{newPackageBuildTask(pkg)}, false)
	if err == nil || !strings.Contains(err.Error(), "only allowed in Go files that import") {
		t.Fatalf("coordinator build error = %v", err)
	}
}

func TestBuildPackageGroupReturnsParallelBuildError(t *testing.T) {
	t.Setenv(llgoBuildCache, "off")
	fset, pkg := invalidEmbedPackage(t)
	coordinator := llssa.NewProgram(&llssa.Target{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH})
	defer coordinator.Dispose()
	ctx := &context{
		conf: &packages.Config{Fset: fset},
		prog: coordinator,
		mode: ModeBuild,
		buildConf: &Config{
			BuildMode: BuildModeExe,
			Goos:      runtime.GOOS,
			Goarch:    runtime.GOARCH,
		},
	}
	err := buildPackageGroup(ctx, []*packageBuildTask{newPackageBuildTask(pkg)}, false)
	if err == nil || !strings.Contains(err.Error(), "only allowed in Go files that import") {
		t.Fatalf("parallel build error = %v", err)
	}
}

func TestBuildAllPkgsReturnsPackageGroupErrors(t *testing.T) {
	t.Setenv(llgoBuildCache, "off")
	newContext := func(fset *token.FileSet) *context {
		return &context{
			conf:      &packages.Config{Fset: fset},
			mode:      ModeGen,
			buildConf: &Config{},
		}
	}

	t.Run("ordinary package", func(t *testing.T) {
		fset, pkg := invalidEmbedPackage(t)
		_, err := buildAllPkgs(newContext(fset), []*aPackage{pkg}, false)
		if err == nil || !strings.Contains(err.Error(), "only allowed in Go files that import") {
			t.Fatalf("ordinary package group error = %v", err)
		}
	})

	t.Run("runtime package", func(t *testing.T) {
		fset, pkg := invalidEmbedPackage(t)
		pkg.ID = env.LLGoRuntimePkg
		pkg.PkgPath = env.LLGoRuntimePkg
		pkg.Types = types.NewPackage(env.LLGoRuntimePkg, "runtime")
		_, err := buildAllPkgs(newContext(fset), []*aPackage{pkg}, false)
		if err == nil || !strings.Contains(err.Error(), "only allowed in Go files that import") {
			t.Fatalf("runtime package group error = %v", err)
		}
	})
}

func TestExecuteIsolatedPackageReleasesProgramWithoutModule(t *testing.T) {
	coordinator := llssa.NewProgram(&llssa.Target{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH})
	defer coordinator.Dispose()
	ctx := &context{
		prog: coordinator,
		buildConf: &Config{
			Goos:   runtime.GOOS,
			Goarch: runtime.GOARCH,
		},
	}

	t.Run("frontend error", func(t *testing.T) {
		fset, pkg := invalidEmbedPackage(t)
		ctx.conf = &packages.Config{Fset: fset}
		task := newPackageBuildTask(pkg)
		err := ctx.executeIsolatedPackage(task, false)
		if err == nil || !strings.Contains(err.Error(), "only allowed in Go files that import") {
			t.Fatalf("isolated frontend error = %v", err)
		}
		if pkg.LPkg != nil {
			t.Fatal("isolated frontend error retained LPkg")
		}
	})

	t.Run("skipped package", func(t *testing.T) {
		pkg := &aPackage{Package: &packages.Package{ID: "unsafe", PkgPath: "unsafe", Types: types.Unsafe}}
		if err := ctx.executeIsolatedPackage(newPackageBuildTask(pkg), false); err != nil {
			t.Fatal(err)
		}
		if pkg.LPkg != nil {
			t.Fatal("skipped isolated package retained LPkg")
		}
	})
}

func TestSnapshotBackendPackageAndConsumers(t *testing.T) {
	coordinator := llssa.NewProgram(nil)
	defer coordinator.Dispose()
	isolated := llssa.NewProgram(nil)
	disposed := false
	defer func() {
		if !disposed {
			isolated.Dispose()
		}
	}()

	lpkg := isolated.NewPackage("p", "example.com/p")
	lpkg.NeedAbiInit = 3
	lpkg.SetExport("example.com/p.Export", "Export")
	lpkg.NewFunc("example.com/p.Export", llssa.NoArgsNoRet, llssa.GoDecl)
	lpkg.RecordReflectMethodByIndex("example.com/p.useIndex", 7)
	lpkg.RecordReflectMethodByName("example.com/p.useName", "Method")
	pkg := &aPackage{
		Package: &packages.Package{ID: "example.com/p", PkgPath: "example.com/p", Name: "main"},
		LPkg:    lpkg,
	}
	ctx := &context{prog: coordinator, buildConf: &Config{PCLNMode: PCLNNone}}
	ctx.snapshotBackendPackage(pkg)
	snapshot := pkg.linkSnapshot
	if snapshot == nil || snapshot.needAbiInit != 3 {
		t.Fatalf("link snapshot = %+v", snapshot)
	}
	if _, ok := snapshot.methodByIndex[7]; !ok {
		t.Fatalf("snapshot method indexes = %v", snapshot.methodByIndex)
	}
	if _, ok := snapshot.methodByName["Method"]; !ok {
		t.Fatalf("snapshot method names = %v", snapshot.methodByName)
	}

	snapshot.abiSymbols = map[string]none{"example.com/p.global": {}}
	snapshot.abiTypes = []llssa.AbiTypeInfo{{Name: "example.com/p.Type", Raw: types.Typ[types.Int]}}
	if !snapshot.hasLocalExports {
		t.Fatal("snapshot lost the package C export")
	}
	if infos := ctx.backendAbiTypes([]Package{pkg}); len(infos) != 1 || infos[0].Name != "example.com/p.Type" {
		t.Fatalf("snapshot ABI types = %#v", infos)
	}
	if globals := linkedModuleGlobals([]Package{nil, pkg}); len(globals) != 1 {
		t.Fatalf("snapshot globals = %v", globals)
	}
	if !mainPackageHasExports([]*aPackage{pkg}) {
		t.Fatal("snapshot C export was not detected")
	}

	ctx.disposeBackendPackage(pkg)
	disposed = true
	if !mainPackageHasExports([]*aPackage{pkg}) {
		t.Fatal("disposed package lost its C export snapshot")
	}
	if pkg.LPkg != nil {
		t.Fatal("disposed package retained LPkg")
	}
	exportCtx := &context{buildConf: &Config{BuildMode: BuildModeExe, Goos: "linux"}}
	cExports, err := linkedCExports(exportCtx, []Package{pkg})
	if err != nil || len(cExports) != 1 || cExports[0].goName != "example.com/p.Export" {
		t.Fatalf("disposed package lost its callable C export: %+v %v", cExports, err)
	}
	pkg.ExportFile = "p.a"
	pkg.ArchiveFile = "p.a"
	dependency := &aPackage{
		Package: &packages.Package{
			ID:         "example.com/dependency",
			PkgPath:    "example.com/dependency",
			Name:       "dependency",
			ExportFile: "dependency.a",
		},
		LPkg: coordinator.NewPackage("dependency", "example.com/dependency"),
	}
	dependency.LPkg.NeedAbiInit = 4
	dependency.LPkg.RecordReflectMethodByIndex("example.com/dependency.useIndex", 8)
	dependency.LPkg.RecordReflectMethodByName("example.com/dependency.useName", "OtherMethod")
	pkg.Imports = map[string]*packages.Package{dependency.PkgPath: dependency.Package}
	ctx.pkgs = map[*packages.Package]Package{pkg.Package: pkg, dependency.Package: dependency}
	ctx.pkgByID = map[string]Package{pkg.ID: pkg, dependency.ID: dependency}
	preparation, err := planMainLink(ctx, pkg.Package, []*aPackage{dependency, pkg})
	if err != nil {
		t.Fatal(err)
	}
	if preparation.gen.abiInit != 7 {
		t.Fatalf("planned ABI init = %d, want 7", preparation.gen.abiInit)
	}
	for _, index := range []int{7, 8} {
		if _, ok := preparation.gen.methodByIndex[index]; !ok {
			t.Fatalf("planned method indexes = %v", preparation.gen.methodByIndex)
		}
	}
	for _, name := range []string{"Method", "OtherMethod"} {
		if _, ok := preparation.gen.methodByName[name]; !ok {
			t.Fatalf("planned method names = %v", preparation.gen.methodByName)
		}
	}
	ctx.snapshotBackendPackage(nil)
	ctx.snapshotBackendPackage(&aPackage{})
	ctx.disposeBackendPackage(nil)
	ctx.disposeBackendPackage(&aPackage{})
	coordinatorPkg := &aPackage{LPkg: coordinator.NewPackage("coordinator", "example.com/coordinator")}
	ctx.disposeBackendPackage(coordinatorPkg)
	if coordinatorPkg.LPkg == nil {
		t.Fatal("package owned by coordinator was disposed")
	}
}

func TestPkgSFilesRejectsUnpreparedBackendRead(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "asm.s"), []byte("TEXT ·f(SB),$0-0\n\tRET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := &context{
		sfilesCache:  make(map[string][]string),
		sfilesFrozen: true,
	}
	_, err := pkgSFiles(ctx, &packages.Package{
		ID:      "example.com/asm",
		PkgPath: "example.com/asm",
		Dir:     dir,
	})
	if err == nil {
		t.Fatal("expected frozen SFiles cache to reject an unprepared package")
	}
}

func TestRunBoundedPackageJobs(t *testing.T) {
	started := make(chan int, 4)
	release := make(chan struct{})
	done := make(chan error, 1)
	var active atomic.Int32
	var maximum atomic.Int32
	go func() {
		done <- runBoundedPackageJobs(2, []int{0, 1, 2, 3}, func(index int) error {
			current := active.Add(1)
			for {
				old := maximum.Load()
				if current <= old || maximum.CompareAndSwap(old, current) {
					break
				}
			}
			started <- index
			<-release
			active.Add(-1)
			return nil
		})
	}()

	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("two package workers did not start concurrently")
		}
	}
	if got := maximum.Load(); got != 2 {
		close(release)
		t.Fatalf("maximum concurrent jobs = %d, want 2", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := maximum.Load(); got != 2 {
		t.Fatalf("maximum concurrent jobs = %d after completion, want 2", got)
	}
}

func TestRunBoundedPackageJobsReturnsFirstOrderedError(t *testing.T) {
	first := errors.New("first")
	second := errors.New("second")
	err := runBoundedPackageJobs(3, []int{3, 1, 2}, func(index int) error {
		switch index {
		case 3:
			return first
		case 1:
			return second
		default:
			return nil
		}
	})
	if !errors.Is(err, first) {
		t.Fatalf("error = %v, want first submitted error", err)
	}
}

func TestRunBoundedPackageJobsConvertsPanicToError(t *testing.T) {
	boom := errors.New("boom")
	err := runBoundedPackageJobs(2, []int{0, 1}, func(index int) error {
		if index == 0 {
			panic(boom)
		}
		return nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want recovered panic %v", err, boom)
	}
	err = runPackageJob(7, func(int) error { panic("boom") })
	if err == nil || !strings.Contains(err.Error(), "package job 7 panicked: boom") {
		t.Fatalf("non-error panic = %v", err)
	}
}

func TestBuildPackageGroupEmpty(t *testing.T) {
	ctx := &context{buildConf: &Config{}}
	if err := buildPackageGroup(ctx, nil, false); err != nil {
		t.Fatalf("empty package group = %v", err)
	}
	if isolated, err := preparePackageGroup(nil, nil, false); err != nil || isolated != nil {
		t.Fatalf("empty package preparation = %v, %v", isolated, err)
	}
}

func TestNewBackendTaskUsesPackageLocalState(t *testing.T) {
	coordinator := &context{
		conf:              &packages.Config{},
		mode:              ModeBuild,
		buildConf:         &Config{BuildMode: BuildModeExe},
		commands:          commandEnv{dir: t.TempDir()},
		frontendOptions:   cl.Options{Debug: true},
		wasmClosedProgram: true,
		sfilesCache:       map[string][]string{"example.com/p": {"asm.s"}},
		llgoFilesCache:    make(map[*packages.Package][]llgoFileInput),
		plan9asmReady:     true,
		plan9asmMode:      plan9asmEnvSelected,
		plan9asmPkgs:      map[string]bool{"example.com/p": true},
		goVersion:         "go1.21.13",
	}

	task := coordinator.newBackendTask(backendSession{})
	if task == coordinator {
		t.Fatal("backend task aliases coordinator")
	}
	if task.buildConf != coordinator.buildConf || task.conf != coordinator.conf {
		t.Fatal("backend task did not retain immutable build inputs")
	}
	if !task.sfilesFrozen || !task.llgoFilesFrozen || !task.plan9asmReady || task.plan9asmMode != plan9asmEnvSelected {
		t.Fatalf("backend task state = %+v", task)
	}
	probe := &packages.Package{ID: "example.com/probe"}
	task.llgoFilesCache[probe] = nil
	if _, ok := coordinator.llgoFilesCache[probe]; !ok {
		t.Fatal("backend task did not retain the prepared LLGoFiles cache")
	}
	delete(task.llgoFilesCache, probe)
	if !task.frontendOptions.Debug || task.commands.dir != coordinator.commands.dir {
		t.Fatal("backend task lost invocation settings")
	}
	if task.plan9asmPkgs["example.com/p"] != coordinator.plan9asmPkgs["example.com/p"] {
		t.Fatal("backend task lost prepared Plan9 package policy")
	}
	if !task.wasmClosedProgram {
		t.Fatal("backend task lost the closed-program visibility proof")
	}
	coordinator.wasmClosedProgram = false
	next := coordinator.newBackendTask(backendSession{})
	if next.wasmClosedProgram || !task.wasmClosedProgram {
		t.Fatal("backend tasks did not snapshot their coordinator's visibility proof")
	}
	if task.goVersion != coordinator.goVersion {
		t.Fatal("backend task lost source GOROOT GOVERSION")
	}
}

func TestPackageSchedulingHandlesNonBackendPackages(t *testing.T) {
	task := &packageBuildTask{pkg: &aPackage{}}
	ctx := &context{mode: ModeGen, buildConf: &Config{BuildMode: BuildModeExe}}
	serial, err := ctx.packageRequiresCoordinator(task)
	if err != nil || !serial {
		t.Fatalf("generation package coordinator = %v, %v; want true, nil", serial, err)
	}

	usesPlan9, err := (&context{}).packageUsesPlan9Asm(task.pkg)
	if err != nil || usesPlan9 {
		t.Fatalf("nil package Plan9 asm = %v, %v; want false, nil", usesPlan9, err)
	}
}

func TestBuildPackagePropagatesArchiveFailure(t *testing.T) {
	conf := NewDefaultConf(ModeBuild)
	conf.OutFile = filepath.Join(t.TempDir(), "app")
	missing := filepath.Join(t.TempDir(), "missing-member.o")
	var failedPkg Package
	conf.ModuleHook = func(pkg Package) {
		if pkg.Name == "main" {
			failedPkg = pkg
			pkg.ObjFiles = append(pkg.ObjFiles, missing)
		}
	}
	_, err := Do([]string{"../../benchmark/binary_size/cprintf"}, conf)
	if err == nil || !strings.Contains(err.Error(), "create archive for") || !strings.Contains(err.Error(), "missing-member.o") {
		t.Fatalf("Do error = %v, want missing archive member", err)
	}
	if failedPkg == nil {
		t.Fatal("main package was not compiled")
	}
	if failedPkg.ArchiveFile != "" || len(failedPkg.ObjBuffers) != 0 {
		t.Fatal("failed archive was published or retained object buffers")
	}
	if _, err := os.Stat(conf.OutFile); !os.IsNotExist(err) {
		t.Fatalf("failed package produced an executable: %v", err)
	}
}

func TestPreparePackageBuildsSerializesHeavyIsolatedPackages(t *testing.T) {
	t.Setenv(llgoBuildCache, "off")
	ctx := &context{
		mode:          ModeBuild,
		buildConf:     &Config{BuildMode: BuildModeExe},
		patches:       cl.Patches{},
		sfilesCache:   map[string][]string{},
		plan9asmReady: true,
	}
	makeTask := func(path string, cost int64, cacheHit bool) *packageBuildTask {
		pkg := &aPackage{
			Package: &packages.Package{
				ID:      path,
				PkgPath: path,
				Types:   types.NewPackage(path, "p"),
			},
			CacheHit:        cacheHit,
			ssaInstructions: cost,
		}
		ctx.sfilesCache[pkg.Package.ID] = nil
		return newPackageBuildTask(pkg)
	}

	normal := makeTask("example.com/normal", exclusiveIsolatedPackageSSACost-1, false)
	heavyUncached := makeTask("example.com/heavy", exclusiveIsolatedPackageSSACost, false)
	heavyCached := makeTask("example.com/heavy-cached", exclusiveIsolatedPackageSSACost*3, true)
	if err := preparePackageBuilds(ctx, []*packageBuildTask{normal, heavyUncached, heavyCached}, false); err != nil {
		t.Fatal(err)
	}
	if !normal.isolated || !normal.parallel {
		t.Fatalf("normal task = (isolated=%v, parallel=%v), want (true, true)", normal.isolated, normal.parallel)
	}
	if !heavyUncached.isolated || heavyUncached.parallel {
		t.Fatalf("heavy uncached task = (isolated=%v, parallel=%v), want (true, false)", heavyUncached.isolated, heavyUncached.parallel)
	}
	if !heavyCached.isolated || !heavyCached.parallel {
		t.Fatalf("heavy cached task = (isolated=%v, parallel=%v), want (true, true)", heavyCached.isolated, heavyCached.parallel)
	}

	// Explicit optimization flags must never be silently overridden, even on
	// outlier monolithic packages.
	ctx.buildConf.Goarch = "amd64"
	for _, explicit := range []optlevel.Level{optlevel.O1, optlevel.O2, optlevel.O3, optlevel.Os, optlevel.Oz} {
		ctx.buildConf.OptLevel = explicit
		ctx.buildConf.optLevelDefaulted = false
		if got := ctx.isolatedPackageOptLevel(heavyUncached); got != explicit {
			t.Fatalf("explicit %v heavy uncached opt level = %v, want %v", explicit, got, explicit)
		}
	}

	// Only when the optimization level was defaulted (no explicit -O flag) do
	// non-LTO native outlier uncached packages drop to O0 to bound peak RAM.
	ctx.buildConf.OptLevel = optlevel.Os
	ctx.buildConf.optLevelDefaulted = true
	if got := ctx.isolatedPackageOptLevel(normal); got != optlevel.Os {
		t.Fatalf("normal opt level = %v, want Os", got)
	}
	if got := ctx.isolatedPackageOptLevel(heavyUncached); got != optlevel.O0 {
		t.Fatalf("defaulted heavy uncached opt level = %v, want O0", got)
	}
	if got := ctx.isolatedPackageOptLevel(heavyCached); got != optlevel.Os {
		t.Fatalf("defaulted heavy cached opt level = %v, want Os", got)
	}
	ctx.buildConf.Goarch = "wasm"
	if got := ctx.isolatedPackageOptLevel(heavyUncached); got != optlevel.Os {
		t.Fatalf("wasm heavy opt level = %v, want Os", got)
	}
}

func TestIsolatedPackageExclusiveOptLevelGuards(t *testing.T) {
	// A missing configuration inherits the backend level.
	nilCtx := &context{}
	if got := nilCtx.isolatedPackageOptLevel(nil); got != optlevel.Unset {
		t.Fatalf("isolatedPackageOptLevel(nil buildConf) = %v, want Unset", got)
	}

	target := &llssa.Target{
		GOOS:     runtime.GOOS,
		GOARCH:   runtime.GOARCH,
		OptLevel: optlevel.Os,
	}
	prog := llssa.NewProgram(target)
	defer prog.Dispose()
	ctx := &context{
		prog: prog,
		mode: ModeBuild,
		buildConf: &Config{
			Goos:              runtime.GOOS,
			Goarch:            runtime.GOARCH,
			BuildMode:         BuildModeExe,
			OptLevel:          optlevel.Os,
			optLevelDefaulted: true,
		},
		patches:       cl.Patches{},
		sfilesCache:   map[string][]string{"example.com/heavy": nil},
		plan9asmReady: true,
	}
	session := ctx.newBackendSessionWithOptLevel(optlevel.O0)
	if session.prog == nil {
		t.Fatal("newBackendSessionWithOptLevel(O0) returned nil prog")
	}
	session.prog.Dispose()

	// An overridden session still reports the original frontend error.
	fset, badPkg := invalidEmbedPackage(t)
	badPkg.ssaInstructions = exclusiveIsolatedPackageSSACost
	ctx.conf = &packages.Config{Fset: fset}
	badTask := newPackageBuildTask(badPkg)
	badTask.isolated = true
	if got := ctx.isolatedPackageOptLevel(badTask); got != optlevel.O0 {
		t.Fatalf("isolatedPackageOptLevel(defaulted heavy) = %v, want O0", got)
	}
	readStderr := captureStderr(t)
	if err := ctx.executeIsolatedPackage(badTask, true); err == nil {
		t.Fatal("expected frontend error from invalidEmbedPackage")
	}
	if output := readStderr(); !strings.Contains(output, "LLVM "+badPkg.PkgPath+": using -O0 for 500000 SSA instructions (default -Os)") {
		t.Fatalf("missing package optimization diagnostic: %s", output)
	}
	// Explicit optimization flags, LTO, and wasm keep the configured OptLevel.
	for _, tc := range []struct {
		name string
		conf Config
	}{
		{name: "explicit-O2", conf: Config{Goos: runtime.GOOS, Goarch: runtime.GOARCH, OptLevel: optlevel.O2, optLevelDefaulted: false}},
		{name: "lto-enabled", conf: Config{Goos: runtime.GOOS, Goarch: runtime.GOARCH, OptLevel: optlevel.Os, optLevelDefaulted: true, LTO: lto.Thin}},
		{name: "wasm-target", conf: Config{Goos: "wasip1", Goarch: "wasm", OptLevel: optlevel.Os, optLevelDefaulted: true}},
	} {
		probeCtx := &context{buildConf: &tc.conf}
		if got := probeCtx.isolatedPackageOptLevel(badTask); got != tc.conf.OptLevel {
			t.Fatalf("isolatedPackageOptLevel(%s) = %v, want %v", tc.name, got, tc.conf.OptLevel)
		}
	}

	unsafePkg := &aPackage{
		Package: &packages.Package{
			ID:      "unsafe",
			PkgPath: "unsafe",
			Types:   types.Unsafe,
		},
		ssaInstructions: exclusiveIsolatedPackageSSACost,
	}
	ctx.sfilesCache["unsafe"] = nil
	heavyTask := newPackageBuildTask(unsafePkg)
	if _, err := preparePackageGroup(ctx, []*packageBuildTask{heavyTask}, false); err != nil {
		t.Fatalf("preparePackageGroup(exclusive heavy unsafe) error = %v", err)
	}
	tracer, err := startBuildTrace(filepath.Join(t.TempDir(), "trace.json"), "", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer tracer.close()
	ctx.buildTrace = tracer
	// Record an uncached exclusive build in the trace.
	heavyTask.skip = false
	if err := tracePackageBuild(ctx, heavyTask, false, true, false); err != nil {
		t.Fatalf("tracePackageBuild(exclusive) error = %v", err)
	}
	// Coordinator preparation propagates the failing exclusive build.
	badTask2 := newPackageBuildTask(badPkg)
	ctx.sfilesCache[badPkg.Package.ID] = nil
	if _, err := preparePackageGroup(ctx, []*packageBuildTask{badTask2}, false); err == nil {
		t.Fatal("expected preparePackageGroup to propagate the exclusive package error")
	}
	// Patched work has a distinct coordinator trace class.
	ctx.patches["unsafe"] = cl.Patch{}
	if err := tracePackageBuild(ctx, heavyTask, false, true, false); err != nil {
		t.Fatalf("tracePackageBuild(patched) error = %v", err)
	}
	var classes []string
	for _, event := range tracer.events {
		if event.Name == "backend+publish unsafe" {
			classes = append(classes, event.Args["class"].(string))
		}
	}
	if !slices.Equal(classes, []string{"exclusive", "patched"}) {
		t.Fatalf("trace classes for unsafe = %v", classes)
	}
}

func TestLargePackageOptimizationCacheIdentity(t *testing.T) {
	ctx := &context{
		conf: &packages.Config{}, mode: ModeBuild, llvmVersion: "test",
		buildConf:     &Config{Goos: "linux", Goarch: "amd64", BuildMode: BuildModeExe, OptLevel: optlevel.Os},
		plan9asmReady: true, sfilesCache: map[string][]string{"p": nil},
	}
	key := func(defaulted bool, cost int64) string {
		t.Helper()
		ctx.buildConf.optLevelDefaulted = defaulted
		pkg := &aPackage{Package: &packages.Package{ID: "p", PkgPath: "p"}, ssaInstructions: cost}
		if err := ctx.collectFingerprint(pkg); err != nil {
			t.Fatal(err)
		}
		return pkg.Fingerprint
	}
	for _, tc := range []struct {
		name, arch string
		cost       int64
		same       bool
	}{
		{"below-threshold", "amd64", exclusiveIsolatedPackageSSACost - 1, true},
		{"at-threshold", "amd64", exclusiveIsolatedPackageSSACost, false},
		{"wasm", "wasm", exclusiveIsolatedPackageSSACost, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx.buildConf.Goarch = tc.arch
			if same := key(true, tc.cost) == key(false, tc.cost); same != tc.same {
				t.Fatalf("default and explicit Os share archive = %v, want %v", same, tc.same)
			}
		})
	}
}

func TestMultiRootExclusivePackageReleasesBackend(t *testing.T) {
	coordinator := llssa.NewProgram(nil)
	defer coordinator.Dispose()
	ctx := &context{prog: coordinator, mode: ModeTest, buildConf: &Config{BuildMode: BuildModeExe},
		initial: make([]*packages.Package, 2), pkgs: make(map[*packages.Package]Package)}
	backend := llssa.NewProgram(nil)
	pkg := addBackendProgramPackage(ctx, backend, "example.com/heavy")
	pkg.ssaInstructions = exclusiveIsolatedPackageSSACost
	task := &packageBuildTask{pkg: pkg, isolated: true, parallel: false, nativeTestDAG: true, ssaInstructions: pkg.ssaInstructions}
	defer ctx.disposeBackendPackage(pkg)
	ctx.releaseCompletedIsolatedPackage(task)
	if pkg.LPkg != nil || pkg.linkSnapshot == nil {
		t.Fatal("expected the multi-root link snapshot to outlive its isolated LLVM Program")
	}
}
