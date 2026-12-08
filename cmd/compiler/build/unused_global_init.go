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
	"fmt"
	"github.com/xgo-dev/llgo/types"
	"go/ast"
	"go/constant"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/clang"
	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	llplan9asm "github.com/xgo-dev/llgo/cmd/compiler/plan9asm"
	"github.com/xgo-dev/llgo/cmd/compiler/quoted"
	"github.com/xgo-dev/llgo/cmd/xtool/safesplit"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/ssa"
	gllvm "github.com/xgo-dev/llvm"
)

func configureUnusedGlobalInits(ctx *context, asmRoots *linkPruningInputs) {
	if ctx.frontend != nil && ctx.frontend.program != nil {
		if err := ctx.frontend.restoreInitializers(); err == nil {
			return
		}
		// An invalid positional plan must be recomputed from complete source SSA.
		ctx.frontend.program = nil
		ctx.frontend.buildAll()
	}
	ctx.wasmClosedProgram = false
	ctx.embeddedClosedProgram = false
	ctx.frontendOptions.UnusedGlobalInits = nil
	embedded := asmRoots != nil && embeddedSizePruningConfig(ctx.buildConf, ctx.crossCompile, ctx.frontendOptions)
	wasm := ctx.buildConf.Goarch == "wasm"
	if ctx.buildConf.BuildMode != BuildModeExe || ctx.mode == ModeGen || !wasm && !embedded {
		return
	}
	if ctx.buildConf.OptLevel == optlevel.O0 {
		return
	}
	exported := make(map[string]bool)
	if pkg := opaqueGlobalInitPackage(ctx, exported, asmRoots); pkg != "" {
		if ctx.buildConf.Verbose || ctx.buildConf.PrintCommands {
			fmt.Fprintf(os.Stderr, "llgo: retain global initializers: native inputs in %s\n", pkg)
		}
		return
	}
	// Both pruning passes require this proof, even when no initializer plan
	// is produced. Its representation is independent of the initializer plan.
	if embedded && asmRoots.opaqueAsmPkg != "" {
		return
	}
	ctx.wasmClosedProgram = wasm
	ctx.embeddedClosedProgram = embedded
	if embedded {
		slices.Sort(asmRoots.roots)
		ctx.sizePruningRoots = slices.Compact(asmRoots.roots)
	}
	configureValueFormats(ctx, asmRoots)
	addLinknameRoots(ctx.prog, exported)
	ctx.frontendOptions.UnusedGlobalInits = cl.FindUnusedGlobalInits(ctx.progSSA, globalInitVisibility(ctx, exported))
	if ctx.buildConf.Verbose || ctx.buildConf.PrintCommands {
		var count int
		for _, pkg := range ctx.progSSA.AllPackages() {
			count += len(ctx.frontendOptions.UnusedGlobalInits.Names(pkg))
		}
		fmt.Fprintf(os.Stderr, "llgo: prune %d unused global initializers\n", count)
	}
}

func addLinknameRoots(prog llvmgen.Program, roots map[string]bool) {
	for name, target := range prog.Linknames() {
		roots[name], roots[target] = true, true
	}
}

func globalInitVisibility(ctx *context, exported map[string]bool) func(*ssa.Global) bool {
	// exported already contains native symbol roots and two-name link aliases.
	// A one-name go:linkname has no alias entry in Program.
	inspect := func(pkg *types.Package, files []*ast.File) {
		for _, file := range files {
			for _, group := range file.Comments {
				for _, item := range directive.ParseGroup(group) {
					if item.Name == "go:linkname" {
						if local, _ := directive.ParseLinknameArgs(item.Args); local != "" {
							exported[llvmgen.FullName(pkg, local)] = true
						}
					}
				}
			}
		}
	}
	for _, pkg := range ctx.pkgByID {
		inspect(pkg.Types, pkg.Syntax)
		if pkg.AltPkg != nil {
			inspect(pkg.AltPkg.Types, pkg.AltPkg.Syntax)
		}
		for name := range pkg.rewriteVars {
			exported[llvmgen.FullName(pkg.Types, name)] = true
		}
	}

	return func(global *ssa.Global) bool {
		name := llvmgen.FullName(global.Pkg.Pkg, global.Name())
		if exported[name] || global.Pkg.Pkg.Name() == "C" {
			return true
		}
		if _, alias := ctx.prog.Linkname(name); alias || ctx.prog.HasLinknameTarget(name) {
			return true
		}
		if _, locality, ok, err := ctx.prog.ResolveLocalityFor(global.Pkg.Pkg, name); err != nil || ok && locality.Locality != llvmgen.LocalityNone {
			return true
		}
		return false
	}
}

func (ctx *context) userLinkerFlags() ([]string, error) {
	external, err := quoted.Split(ctx.buildConf.LinkOptions.ExternalLinkerFlags)
	if err != nil {
		return nil, err
	}
	return slices.Concat(clang.LinkEnvironmentFlags(),
		safesplit.SplitPkgConfigFlags(ctx.commands.lookup("CCFLAGS")),
		safesplit.SplitPkgConfigFlags(ctx.commands.lookup("LDFLAGS")),
		ctx.crossCompile.CCArgs, ctx.crossCompile.CXXArgs, ctx.crossCompile.LinkerArgs, external), nil
}

// Native objects can reference Go globals without a Go SSA operand. Runtime
// providers use declared linknames; user-supplied objects require a future
// linker-summary join, so retain all initializers in their presence.
func opaqueGlobalInitPackage(ctx *context, exported map[string]bool, asmRoots *linkPruningInputs) string {
	// Arbitrary linker arguments can add objects or force exported symbols.
	// Permit output-only diagnostics and backend caches used by LTO/size jobs.
	flags, err := ctx.userLinkerFlags()
	if err != nil || ctx.buildConf.LinkOptions.ExternalLinker != "" {
		return "external linker"
	}
	for _, flag := range flags {
		// Clang splits -Wl on every comma; a diagnostic option can be
		// followed by an export, forced root or native object.
		if strings.Count(flag, ",") != 1 || flag != "-Wl,--save-temps" && flag != "-Wl,--print-map" &&
			!strings.HasPrefix(flag, "-Wl,--lto-obj-path=") && !strings.HasPrefix(flag, "-Wl,--thinlto-cache-dir=") &&
			!strings.HasPrefix(flag, "-Wl,-Map=") {
			return "linker flags"
		}
	}
	root := env.LLGoROOT()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	trusted := func(pkg *packages.Package) bool {
		dirPath := pkg.Dir
		if real, err := filepath.EvalSymlinks(dirPath); err == nil {
			dirPath = real
		}
		for _, dir := range []string{"runtime", "lib"} {
			rel, err := filepath.Rel(filepath.Join(root, dir), dirPath)
			if err == nil && rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	for _, entry := range ctx.pkgByID {
		pkg := entry.Package
		if asmRoots != nil && entry.AltPkg != nil && entry.AltPkg.Package != nil {
			asmRoots.checkAlternateAsm(ctx, entry.AltPkg.Package)
		}
		if trusted(pkg) {
			if asmRoots != nil {
				asmRoots.checkAlternateAsm(ctx, pkg)
			}
			continue
		}
		for _, path := range pkg.OtherFiles {
			// Headers are consumed by the selected assembly/native inputs;
			// they are not independently linked objects.
			if ext := filepath.Ext(path); ext != ".s" && ext != ".S" && ext != ".h" {
				return pkg.PkgPath
			}
		}
		if !collectAsmGlobalInitReferences(ctx, pkg, exported, asmRoots) {
			return pkg.PkgPath
		}
		if hasNativePackageDecls(pkg.Types) {
			return pkg.PkgPath
		}
		for _, file := range pkg.Syntax {
			for _, imp := range file.Imports {
				if imp.Path.Value == `"C"` || imp.Path.Value == "`C`" {
					return pkg.PkgPath
				}
			}
		}
		flags, imports := collectGoCgoPragmas(pkg.Syntax)
		if (len(flags) != 0 || len(imports) != 0) && !allowsNativeFormatImports(ctx, asmRoots, pkg, flags, imports) {
			return pkg.PkgPath
		}
	}
	return ""
}

// Translated assembly exposes its global references in LLVM IR, including
// cross-package references. Unsupported or opaque inputs retain all Go inits.
func collectAsmGlobalInitReferences(ctx *context, pkg *packages.Package, exported map[string]bool, asmRoots *linkPruningInputs) bool {
	files, err := compiledPkgSFiles(ctx, pkg)
	if err != nil {
		return false
	}
	for _, path := range files {
		mod, err := translatePruningAssembly(ctx, pkg, path)
		if err != nil {
			return false
		}
		if mod.IsNil() {
			continue
		}
		for global := mod.FirstGlobal(); !global.IsNil(); global = gllvm.NextGlobal(global) {
			exported[global.Name()] = true
		}
		if asmRoots != nil {
			asmRoots.collectAsmReferences(pkg, path, ctx.buildConf, mod)
		}
		mod.Dispose()
	}
	return true
}

// hasNativePackageDecls reports whether pkg declares non-empty LLGoFiles or
// an LLGoPackage link directive ("link" / "link:...").
func hasNativePackageDecls(pkg *types.Package) bool {
	if pkg == nil {
		return false
	}
	scope := pkg.Scope()
	if c, ok := scope.Lookup("LLGoFiles").(*types.Const); ok && c.Val().Kind() == constant.String && constant.StringVal(c.Val()) != "" {
		return true
	}
	if c, ok := scope.Lookup("LLGoPackage").(*types.Const); ok && c.Val().Kind() == constant.String {
		if strings.HasPrefix(constant.StringVal(c.Val()), "link") {
			return true
		}
	}
	return false
}

// translatePruningAssembly returns an empty module for placeholder files
// skipped by the Plan 9 assembly compiler.
func translatePruningAssembly(ctx *context, pkg *packages.Package, path string) (gllvm.Module, error) {
	conf := ctx.buildConf
	src, err := llplan9asm.ReadFileWithOverlay(conf.Overlay, path)
	if err != nil {
		return gllvm.Module{}, err
	}
	tr, err := llplan9asm.TranslateSourceModuleForPkgWithOptions(pkg, path, src, conf.Goos, conf.Goarch, plan9asmTranslateOptions(conf, ctx.crossCompile.BuildTags))
	if err != nil {
		if strings.Contains(err.Error(), "no TEXT directive found") {
			return gllvm.Module{}, nil
		}
		return gllvm.Module{}, err
	}
	return tr.Module, nil
}

// canPruneWasmTypeMetadata shares the closed-program boundary with initializer
// pruning while retaining the metadata pass's executable/target restrictions.
func canPruneWasmTypeMetadata(ctx *context) bool {
	return ctx.buildConf.Goarch == "wasm" && ctx.buildConf.BuildMode == BuildModeExe && ctx.wasmClosedProgram
}
