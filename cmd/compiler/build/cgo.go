/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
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
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/xgo-dev/llgo/cmd/compiler/buildtags"
	llclang "github.com/xgo-dev/llgo/cmd/compiler/clang"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/cmd/compiler/quoted"
	xenv "github.com/xgo-dev/llgo/cmd/xtool/env"
	"github.com/xgo-dev/llgo/cmd/xtool/safesplit"
	"github.com/xgo-dev/llgo/types"
)

type cgoDecl struct {
	tag      string
	cflags   []string
	cppflags []string
	cxxflags []string
	ldflags  []string
}

type cgoSrcFile struct {
	path  string
	isCXX bool
}

type cgoPreamble struct {
	goFile string
	src    string
}

const (
	cgoHeader = `
#include <stdlib.h>
static void* _Cmalloc(size_t size) {
	return malloc(size);
}
`
)

var cgoExternRE = regexp.MustCompile(`^(_cgo_[^_]+_(C2func|Cfunc|Cmacro)_)(.*)$`)

type cgoPlan struct {
	files, declared []llgoFileInput
	preambles       []cgoPreamble
	cflags, ldflags []string
}

func (pkg *aPackage) planCgo(ctx *context, source *packages.Package) (*cgoPlan, error) {
	pkg.cgoMu.Lock()
	defer pkg.cgoMu.Unlock()
	if plan := pkg.cgoPlans[source]; plan != nil {
		return plan, nil
	}
	srcFiles, preambles, cdecls, err := parseCgoWithCommandEnv(ctx.commands, ctx.cgoBuildContext(), &aPackage{Package: source}, source.Syntax)
	if err != nil {
		return nil, err
	}
	plan, err := ctx.nativeCgoInputs(srcFiles, preambles, cdecls)
	if err != nil {
		return nil, err
	}
	declared, err := llgoPkgFileInputs(ctx, source)
	if err != nil {
		if source != pkg.Package {
			return nil, fmt.Errorf("list alternate LLGoFiles: %w", err)
		}
		return nil, fmt.Errorf("list LLGoFiles: %w", err)
	}
	plan.declared = slices.Clone(declared)
	// A source explicitly listed in LLGoFiles and selected by cgo is one
	// translation unit. Preserve both sets of flags, with explicit flags last.
	if len(declared) > 0 {
		plan.files = slices.DeleteFunc(plan.files, func(file llgoFileInput) bool {
			i := slices.IndexFunc(plan.declared, func(explicit llgoFileInput) bool { return explicit.path == file.path })
			if i < 0 {
				return false
			}
			plan.declared[i].compilerArgs = slices.Concat(file.compilerArgs, plan.declared[i].compilerArgs)
			return true
		})
	}
	if pkg.cgoPlans == nil {
		pkg.cgoPlans = make(map[*packages.Package]*cgoPlan)
	}
	pkg.cgoPlans[source] = plan
	return plan, nil
}

func (ctx *context) cgoBuildContext() *build.Context {
	buildCtx := build.Default
	if ctx.buildConf.Goos != "" {
		buildCtx.GOOS = ctx.buildConf.Goos
	}
	if ctx.buildConf.Goarch != "" {
		buildCtx.GOARCH = ctx.buildConf.Goarch
	}
	if ctx.conf != nil {
		buildCtx.BuildTags = parseSourcePatchBuildTags(ctx.conf.BuildFlags)
	}
	if ctx.buildConf.toolTags != nil {
		buildCtx.ToolTags = ctx.buildConf.toolTags
	}
	if mode := ctx.commands.lookup("CGO_ENABLED"); mode != "" {
		buildCtx.CgoEnabled = mode == "1"
		if cgoBindingsTag(mode, buildCtx.ToolTags) {
			buildCtx.BuildTags = append(buildCtx.BuildTags, "cgobindings")
		}
	}

	return &buildCtx
}

func (ctx *context) nativeCgoInputs(srcFiles []cgoSrcFile, preambles []cgoPreamble, cdecls []cgoDecl) (*cgoPlan, error) {
	if len(srcFiles)+len(preambles) > 0 {
		envFlags := func(name string) ([]string, error) {
			args, err := quoted.Split(commandEnvLookup(ctx.commands, name))
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			return args, nil
		}
		cpp, err := envFlags("CGO_CPPFLAGS")
		if err != nil {
			return nil, err
		}
		c, err := envFlags("CGO_CFLAGS")
		if err != nil {
			return nil, err
		}
		xx, err := envFlags("CGO_CXXFLAGS")
		if err != nil {
			return nil, err
		}
		cdecls = append([]cgoDecl{{cppflags: cpp, cflags: c, cxxflags: xx}}, cdecls...)
	}
	cflags, cxxflags, ldflags := collectCgoFlags(cdecls)
	var localIncludes []string
	incDirs := make(map[string]none)
	for _, preamble := range preambles {
		dir, _ := filepath.Split(preamble.goFile)
		if _, ok := incDirs[dir]; !ok {
			incDirs[dir] = none{}
			localIncludes = append(localIncludes, "-I"+dir)
		}
	}
	cflags = slices.Concat(localIncludes, cflags)
	cxxflags = slices.Concat(localIncludes, cxxflags)
	plan := &cgoPlan{preambles: preambles, cflags: cflags, ldflags: ldflags}
	for _, src := range srcFiles {
		args := cflags
		if src.isCXX {
			args = cxxflags
		}
		plan.files = append(plan.files, llgoFileInput{path: src.path, compilerArgs: args})
	}
	return plan, nil
}

// Clang must preprocess the same C preamble for certification as for emission.
// A stable name lets unchanged transitive headers hit the normal depfile cache.
func (ctx *context) cgoSourceInput(code string, flags []string) (llgoFileInput, func(), error) {
	data := []byte(code)
	cleanup := func() {}
	var path string
	if cacheEnabled() {
		sum := digestBytes(data)
		path = filepath.Join(ctx.ensureCacheManager().root, "cgo-inputs", sum, "preamble-"+sum[:12]+".c")
		if _, err := os.Stat(path); err != nil {
			if err := writeFileImmutableBytes(path, data); err != nil {
				return llgoFileInput{}, cleanup, err
			}
		}
	} else {
		dir, err := os.MkdirTemp("", "llgo-cgo-input-")
		if err != nil {
			return llgoFileInput{}, cleanup, err
		}
		cleanup = func() { os.RemoveAll(dir) }
		path = filepath.Join(dir, "preamble.c")
		if err := os.WriteFile(path, data, 0600); err != nil {
			cleanup()
			return llgoFileInput{}, func() {}, err
		}
	}
	return llgoFileInput{path: path, compilerArgs: flags}, cleanup, nil
}

func buildCgo(ctx *context, pkg *aPackage, source *packages.Package, externs []string, verbose bool) (llfiles, cgoLdflags []string, err error) {
	var objects []string
	defer func() {
		if err != nil {
			removeFiles(objects)
		}
	}()
	plan, err := pkg.planCgo(ctx, source)
	if err != nil {
		return nil, nil, err
	}
	for _, src := range plan.files {
		obj, err := clFile(ctx, src.compilerArgs, src.path, pkg.ExportFile, pkg.PkgPath, verbose)
		if err != nil {
			return nil, nil, err
		}
		objects = append(objects, obj)
	}
	symbols := collectCgoSymbols(externs)
	for _, pre := range plan.preambles {
		obj, err := compileCgoPreamble(ctx, pkg, pre, plan.cflags, symbols, verbose)
		if err != nil {
			return nil, nil, err
		}
		objects = append(objects, obj)
	}
	return objects, plan.ldflags, nil
}

func compileCgoPreamble(ctx *context, pkg *aPackage, pre cgoPreamble, flags []string, symbols map[string]string, verbose bool) (string, error) {
	code := cgoHeader + "\n\n" + pre.src
	input, cleanup, err := ctx.cgoSourceInput(code, flags)
	if err != nil {
		return "", err
	}
	defer cleanup()
	externs, err := genExternDeclsByClang(ctx.compiler(), pkg, input.path, flags, symbols, verbose)
	if err != nil {
		return "", fmt.Errorf("failed to generate extern decls: %w", err)
	}
	if externs != "" {
		input, cleanup, err = ctx.cgoSourceInput(code+"\n\n"+externs, flags)
		if err != nil {
			return "", err
		}
		defer cleanup()
	}
	return clFile(ctx, flags, input.path, pkg.ExportFile, pkg.PkgPath, verbose)
}

func collectCgoFlags(decls []cgoDecl) (cflags, cxxflags, ldflags []string) {
	for _, decl := range decls {
		cflags = append(cflags, decl.cppflags...)
		cxxflags = append(cxxflags, decl.cppflags...)
	}
	for _, decl := range decls {
		cflags = append(cflags, decl.cflags...)
		cxxflags = append(cxxflags, decl.cxxflags...)
		ldflags = append(ldflags, decl.ldflags...)
	}
	return
}

func collectCgoSymbols(externs []string) map[string]string {
	cgoSymbols := make(map[string]string, len(externs))
	mallocFix := false
	for _, symbolName := range externs {
		lastPart := symbolName
		lastDot := strings.LastIndex(symbolName, ".")
		if lastDot != -1 {
			lastPart = symbolName[lastDot+1:]
		}
		if strings.HasPrefix(lastPart, "__cgo_") {
			// Func pointer vars are looked up in the Go package by their
			// qualified names, but emitted C globals must use bare _cgo_* names.
			cgoSymbols[symbolName] = lastPart
		} else if m := cgoExternRE.FindStringSubmatch(lastPart); len(m) > 0 {
			prefix := m[1] // _cgo_hash_(Cfunc|Cmacro)_
			name := m[3]   // remaining part
			cgoSymbols[lastPart] = name
			// fix missing _cgo_9113e32b6599_Cfunc__Cmalloc
			if !mallocFix && m[2] == "Cfunc" {
				mallocName := prefix + "_Cmalloc"
				cgoSymbols[mallocName] = "_Cmalloc"
				mallocFix = true
			}
		}
	}
	return cgoSymbols
}

// clangASTNode represents a node in clang's AST
type clangASTNode struct {
	Kind  string         `json:"kind"`
	Name  string         `json:"name,omitempty"`
	Inner []clangASTNode `json:"inner,omitempty"`
}

func genExternDeclsByClang(compiler *llclang.Cmd, pkg *aPackage, sourcePath string, cflags []string, cgoSymbols map[string]string, verbose bool) (string, error) {
	symbolNames := make(map[string]bool)
	macroNames := make(map[string]bool)
	compiler.Verbose = compiler.Verbose || verbose
	needsName := func(known map[string]bool) bool {
		for _, name := range cgoSymbols {
			if !strings.HasPrefix(name, "__cgo_") && !known[name] {
				return true
			}
		}
		return false
	}
	if needsName(nil) {
		if err := getFuncNames(compiler, sourcePath, cflags, symbolNames); err != nil {
			return "", fmt.Errorf("failed to get func names: %w", err)
		}
		if needsName(symbolNames) {
			if err := getMacroNames(compiler, sourcePath, cflags, macroNames); err != nil {
				return "", fmt.Errorf("failed to get macro names: %w", err)
			}
		}
	}

	b := strings.Builder{}
	var toRemove []string
	for _, cgoName := range slices.Sorted(maps.Keys(cgoSymbols)) {
		symbolName := cgoSymbols[cgoName]
		if strings.HasPrefix(symbolName, "__cgo_") {
			// These globals are generated address placeholders, not C storage.
			// Delete them after replacement so DWARF cannot retain a relocation
			// to their undefined symbols. Alternate cgo files may revisit them.
			toRemove = append(toRemove, cgoName)
			if pkg.LPkg.VarOf(cgoName) == nil {
				continue
			}
			gofuncName := strings.Replace(cgoName, ".__cgo_", ".", 1)
			cfuncName := symbolName[len("__cgo_"):]
			gofn := pkg.LPkg.FuncOf(gofuncName)
			// C takes the address of the public export, whose final-link wrapper
			// registers foreign threads. A same-named Go implementation (or a
			// private Go function shadowing a renamed export) must not bypass it.
			for _, exportName := range pkg.LPkg.ExportFuncs() {
				if exportName == cfuncName {
					gofn = pkg.LPkg.FuncOf(cfuncName)
					break
				}
			}
			if gofn != nil {
				pkg.LPkg.ReplaceVarWith(cgoName, gofn.Expr)
			} else {
				cfn := pkg.LPkg.NewFunc(cfuncName, types.NewSignatureType(nil, nil, nil, nil, nil, false), llvmgen.CDecl)
				pkg.LPkg.ReplaceVarWith(cgoName, cfn.Expr)
			}
		} else {
			usePtr := ""
			if symbolNames[symbolName] {
				usePtr = "*"
			} else if !macroNames[symbolName] {
				continue
			}
			/* template:
			__typeof__(fputs)* _cgo_1574167f3838_Cfunc_fputs;

			__attribute__((constructor))
			static void _init__cgo_1574167f3838_Cfunc_fputs() {
				_cgo_1574167f3838_Cfunc_fputs = fputs;
			}*/
			b.WriteString(fmt.Sprintf(`
__typeof__(%s)%s %s;

__attribute__((constructor))
static void _init_%s() {
	%s = %s;
}
`,
				symbolName, usePtr, cgoName,
				cgoName,
				cgoName, symbolName))
			toRemove = append(toRemove, cgoName)
		}
	}
	for _, funcName := range toRemove {
		delete(cgoSymbols, funcName)
	}
	return b.String(), nil
}

func getMacroNames(compiler *llclang.Cmd, file string, cflags []string, macroNames map[string]bool) error {
	args := append([]string{"-x", "c", "-dM", "-E"}, cflags...)
	args = append(args, file)
	var output bytes.Buffer
	compiler.Stdout = &output
	compiler.Stderr = nil
	if err := compiler.Compile(args...); err != nil {
		return err
	}
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.HasPrefix(line, "#define ") {
			define := strings.TrimPrefix(line, "#define ")
			parts := strings.SplitN(define, " ", 2)
			if len(parts) > 1 {
				macroNames[parts[0]] = true
			}
		}
	}
	return nil
}

func getFuncNames(compiler *llclang.Cmd, file string, cflags []string, symbolNames map[string]bool) error {
	args := append([]string{"-x", "c", "-Xclang", "-ast-dump=json", "-fsyntax-only"}, cflags...)
	args = append(args, file)
	var output bytes.Buffer
	compiler.Stdout = &output
	compiler.Stderr = os.Stderr
	if err := compiler.Compile(args...); err != nil {
		dump := "dump failed"
		if tmpFile, err := os.CreateTemp("", "llgo-clang-ast-dump*.log"); err == nil {
			dump = "dump saved to " + tmpFile.Name()
			tmpFile.Write(output.Bytes())
			tmpFile.Close()
		}
		return fmt.Errorf("failed to run clang: %v, %s", err, dump)
	}
	var astRoot clangASTNode
	if err := json.Unmarshal(output.Bytes(), &astRoot); err != nil {
		dump := "dump failed"
		if tmpFile, err := os.CreateTemp("", "llgo-clang-ast-dump*.log"); err == nil {
			dump = "dump saved to " + tmpFile.Name()
			tmpFile.Write(output.Bytes())
			tmpFile.Close()
		}
		return fmt.Errorf("failed to unmarshal AST: %v, %s", err, dump)
	}

	extractFuncNames(&astRoot, symbolNames)
	return nil
}

func execCommandVerbose(commands commandEnv, verbose bool, name string, arg ...string) *exec.Cmd {
	if verbose {
		fmt.Fprintf(os.Stderr, "%s %s\n", name, strings.Join(arg, " "))
	}
	cmd := exec.Command(name, arg...)
	return commands.configure(cmd)
}

func extractFuncNames(node *clangASTNode, funcNames map[string]bool) {
	for _, inner := range node.Inner {
		if inner.Kind == "FunctionDecl" && inner.Name != "" {
			funcNames[inner.Name] = true
		}
	}
}

func parseCgo_(buildCtx *build.Context, pkg *aPackage, files []*ast.File) (srcFiles []cgoSrcFile, preambles []cgoPreamble, cdecls []cgoDecl, err error) {
	return parseCgoWithCommandEnv(commandEnv{}, buildCtx, pkg, files)
}

func parseCgoWithCommandEnv(commands commandEnv, buildCtx *build.Context, pkg *aPackage, files []*ast.File) (srcFiles []cgoSrcFile, preambles []cgoPreamble, cdecls []cgoDecl, err error) {
	dirs := make(map[string]none)
	if pkg.GoFiles == nil && pkg.Fset != nil {
		for _, file := range files {
			pos := pkg.Fset.Position(file.Name.NamePos)
			dirs[filepath.Dir(pos.Filename)] = none{}
		}
	}
	addFile := func(dir, match string, isCXX bool) error {
		fi, statErr := os.Stat(match)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				return nil
			}
			return statErr
		}
		if fi.IsDir() {
			return nil
		}
		name := filepath.Base(match)
		switch {
		case strings.HasSuffix(name, "_test.c"),
			strings.HasSuffix(name, "_test.m"),
			strings.HasSuffix(name, "_test.cc"),
			strings.HasSuffix(name, "_test.cpp"),
			strings.HasSuffix(name, "_test.cxx"):
			return nil
		}
		if buildCtx != nil {
			matchFile, err := buildCtx.MatchFile(dir, name)
			if err != nil {
				return fmt.Errorf("match cgo file %s: %w", match, err)
			}
			if !matchFile {
				return nil
			}
		}
		srcFiles = append(srcFiles, cgoSrcFile{path: match, isCXX: isCXX})
		return nil
	}
	// go/packages already applied build constraints to these inputs.
	for _, path := range pkg.OtherFiles {
		ext := filepath.Ext(path)
		base := strings.TrimSuffix(filepath.Base(path), ext)
		if strings.HasSuffix(base, "_test") {
			continue
		}
		switch ext {
		case ".c", ".m":
			srcFiles = append(srcFiles, cgoSrcFile{path: path})
		case ".C", ".cc", ".cpp", ".cxx", ".mm":
			srcFiles = append(srcFiles, cgoSrcFile{path: path, isCXX: true})
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		for _, pattern := range []struct {
			glob  string
			isCXX bool
		}{
			{glob: "*.c"},
			{glob: "*.m"},
			{glob: "*.cc", isCXX: true},
			{glob: "*.cpp", isCXX: true},
			{glob: "*.cxx", isCXX: true},
		} {
			matches, err := filepath.Glob(filepath.Join(dir, pattern.glob))
			if err != nil {
				continue
			}
			for _, match := range matches {
				if err := addFile(dir, match, pattern.isCXX); err != nil {
					return nil, nil, nil, err
				}
			}
		}
	}

	for _, file := range files {
		// Ordinary source may document its unsafe import. Only cmd/cgo output
		// contains translated C imports. Synthetic AST callers have no file list.
		if pkg.GoFiles != nil && !ast.IsGenerated(file) {
			continue
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.IMPORT {
				break
			}
			for _, item := range gen.Specs {
				spec := item.(*ast.ImportSpec)
				if spec.Path.Value != `"unsafe"` {
					continue
				}
				doc := spec.Doc
				if doc == nil && len(gen.Specs) == 1 {
					doc = gen.Doc
				}
				if doc == nil {
					continue
				}
				pre, opts, err := parseCgoPreambleWithCommandEnv(commands, buildCtx, pkg.Fset.Position(doc.Pos()), doc.Text())
				if err != nil {
					return nil, nil, nil, err
				}
				preambles = append(preambles, pre)
				cdecls = append(cdecls, opts...)
			}
		}
	}
	return
}

func parseCgoPreamble(pos token.Position, text string) (preamble cgoPreamble, decls []cgoDecl, err error) {
	return parseCgoPreambleWithCommandEnv(commandEnv{}, nil, pos, text)
}

func parseCgoPreambleWithCommandEnv(commands commandEnv, buildCtx *build.Context, pos token.Position, text string) (preamble cgoPreamble, decls []cgoDecl, err error) {
	b := strings.Builder{}
	fline := pos.Line
	fname := pos.Filename
	b.WriteString(fmt.Sprintf("#line %d %q\n", fline, fname))

	for _, line := range strings.Split(text, "\n") {
		fline++
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#cgo ") || strings.HasPrefix(line, "#cgo\t") {
			var cgoDecls []cgoDecl
			cgoDecls, err = parseCgoDeclWithCommandEnv(commands, buildCtx, line)
			if err != nil {
				return
			}
			for _, decl := range cgoDecls {
				for _, args := range [][]string{decl.cflags, decl.cppflags, decl.cxxflags, decl.ldflags} {
					resolveCgoFlagPaths(args, filepath.Dir(fname))
				}
			}
			decls = append(decls, cgoDecls...)
			b.WriteString(fmt.Sprintf("#line %d %q\n", fline, fname))
		} else {
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	preamble = cgoPreamble{
		goFile: pos.Filename,
		src:    b.String(),
	}
	return
}

// cmd/go resolves package -I and -L paths before invoking a compiler in
// another directory. Apply the same rule to preamble probes and lowering.
func resolveCgoFlagPaths(args []string, dir string) {
	pending := false
	for i, arg := range args {
		arg = strings.ReplaceAll(arg, "${SRCDIR}", filepath.ToSlash(dir))
		if pending {
			if !filepath.IsAbs(arg) {
				arg = filepath.Join(dir, arg)
			}
			pending = false
		} else if strings.HasPrefix(arg, "-I") || strings.HasPrefix(arg, "-L") {
			pending = len(arg) == 2
			if !pending && !filepath.IsAbs(arg[2:]) {
				arg = arg[:2] + filepath.Join(dir, arg[2:])
			}
		}
		args[i] = arg
	}
}

// Parse cgo directive like:
// #cgo pkg-config: python3
// #cgo windows CFLAGS: -IC:/Python312/include
// #cgo windows LDFLAGS: -LC:/Python312/libs -lpython312
// #cgo linux CPPFLAGS: -I/usr/lib/llvm-22/include -D_GNU_SOURCE
// #cgo CFLAGS: -I/usr/include/python3.12
// #cgo CXXFLAGS: -I/usr/include/c++/v1
// #cgo LDFLAGS: -L/usr/lib/python3.12/config-3.12-x86_64-linux-gnu -lpython3.12
func parseCgoDecl(line string) (cgoDecls []cgoDecl, err error) {
	return parseCgoDeclWithCommandEnv(commandEnv{}, nil, line)
}

func parseCgoDeclWithCommandEnv(commands commandEnv, buildCtx *build.Context, line string) (cgoDecls []cgoDecl, err error) {
	idx := strings.Index(line, ":")
	if idx == -1 {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "#cgo" && (fields[1] == "nocallback" || fields[1] == "noescape") {
			return nil, nil
		}
		err = fmt.Errorf("invalid cgo format: %v", line)
		return
	}

	head := strings.Fields(line[:idx])
	if len(head) < 2 || head[0] != "#cgo" {
		return nil, fmt.Errorf("invalid cgo directive: %v", line)
	}
	tag, flag := strings.Join(head[1:len(head)-1], " "), head[len(head)-1]
	// Resolve only directives that apply to the requested target. In
	// particular, do not start pkg-config for an inactive directive.
	if tag != "" && buildCtx != nil && !buildtags.Match(buildCtx, tag) {
		return nil, nil
	}

	args, err := splitCgoDirectiveFlags(line[idx+1:])
	if err != nil {
		return nil, err
	}

	switch flag {
	case "pkg-config":
		pkgConfig := xenv.PkgConfigCommand(commands.dir, commands.environ)
		libsCmd := exec.Command(pkgConfig, append([]string{"--libs"}, args...)...)
		commands.configure(libsCmd)
		ldflags, e := libsCmd.Output()
		if e != nil {
			err = fmt.Errorf("pkg-config: %v", e)
			return
		}
		flagsCmd := exec.Command(pkgConfig, append([]string{"--cflags"}, args...)...)
		commands.configure(flagsCmd)
		cflags, e := flagsCmd.Output()
		if e != nil {
			err = fmt.Errorf("pkg-config: %v", e)
			return
		}
		cgoDecls = append(cgoDecls, cgoDecl{
			tag:      tag,
			cppflags: safesplit.SplitPkgConfigFlags(string(cflags)),
			ldflags:  safesplit.SplitPkgConfigFlags(string(ldflags)),
		})
	case "CPPFLAGS":
		cgoDecls = append(cgoDecls, cgoDecl{tag: tag, cppflags: args})
	case "CFLAGS":
		cgoDecls = append(cgoDecls, cgoDecl{
			tag:    tag,
			cflags: args,
		})
	case "CXXFLAGS":
		cgoDecls = append(cgoDecls, cgoDecl{
			tag:      tag,
			cxxflags: args,
		})
	case "LDFLAGS":
		cgoDecls = append(cgoDecls, cgoDecl{
			tag:     tag,
			ldflags: args,
		})
	default:
		err = fmt.Errorf("unsupported cgo flag type: %s", flag)
	}
	return
}

// #cgo directive words may contain both quoted and unquoted fragments. The Go
// command also treats a backslash as quoting the following rune.
func splitCgoDirectiveFlags(text string) ([]string, error) {
	var args []string
	var word strings.Builder
	var quote rune
	escaped, started := false, false
	for _, r := range text {
		switch {
		case escaped:
			word.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
		case unicode.IsSpace(r):
			if started {
				args = append(args, word.String())
				word.Reset()
				started = false
			}
			continue
		default:
			word.WriteRune(r)
		}
		started = true
	}
	if quote != 0 || escaped {
		return nil, fmt.Errorf("invalid quoting in #cgo flags %q", text)
	}
	if started {
		args = append(args, word.String())
	}
	return args, nil
}
