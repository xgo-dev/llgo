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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/xgo-dev/llgo/internal/buildtags"
	llclang "github.com/xgo-dev/llgo/internal/clang"
	"github.com/xgo-dev/llgo/internal/packages"
	llssa "github.com/xgo-dev/llgo/ssa"
	xenv "github.com/xgo-dev/llgo/xtool/env"
	"github.com/xgo-dev/llgo/xtool/safesplit"
)

type cgoDecl struct {
	tag      string
	cppflags []string
	cflags   []string
	cxxflags []string
	ldflags  []string
}

type cgoSrcFile struct {
	path  string
	isCXX bool
}

type cgoPreamble struct {
	sourceDir string
	line      int
	goFile    string
	src       string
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

func buildCgo(ctx *context, pkg *aPackage, files []*ast.File, externs []string, verbose bool) (llfiles, cgoLdflags []string, err error) {
	defer func() {
		if err != nil {
			removeFiles(llfiles)
			llfiles = nil
		}
	}()
	buildCtx := cgoBuildContext(ctx)

	srcFiles, preambles, cdecls, err := parseCgoWithCommandEnv(ctx.commands, &buildCtx, pkg, files)
	if err != nil {
		return
	}
	hasNative := len(srcFiles) > 0 || len(preambles) > 0 || len(cdecls) > 0
	var usesOriginalCgo bool
	if !cgoDisabled(ctx.commands) {
		usesOriginalCgo, err = packageUsesOriginalCgo(ctx, buildCgoSourcePackage(pkg, files))
		if err != nil {
			return nil, nil, err
		}
	}
	if !hasNative && !usesOriginalCgo {
		return nil, nil, nil
	}
	// LLGo native preambles attached to import "unsafe" and sibling C/C++/ObjC
	// files still compile under CGO_ENABLED=0, whereas CGO_* environment flags
	// only enter packages that actually use cgo (import "C") with cgo enabled.
	includeEnvFlags := !cgoDisabled(ctx.commands) && usesOriginalCgo
	cflags, cxxflags, ldflags, err := cgoCompilationFlags(ctx.commands, preambles, cdecls, includeEnvFlags)
	if err != nil {
		return
	}
	for _, src := range srcFiles {
		args := cflags
		if src.isCXX {
			args = cxxflags
		}
		linkFile, compileErr := clFile(ctx, slices.Clone(args), src.path, pkg.ExportFile, pkg.PkgPath, verbose)
		if compileErr != nil {
			return nil, nil, compileErr
		}
		llfiles = append(llfiles, linkFile)
	}
	cgoSymbols := collectCgoSymbols(externs)
	for _, preamble := range preambles {
		tmpName, cleanupPath, err := preamble.tempSource(pkg.PkgPath, ctx.buildConf.llvmProfile)
		if err != nil {
			return nil, nil, fmt.Errorf("create cgo source: %w", err)
		}
		defer os.RemoveAll(cleanupPath)
		// Metadata probes need the same conditional declarations as the object.
		// Apply the mode macro before user -D/-U flags, as Clang does for its
		// predefined macros. Profile files and counters belong to code generation.
		probeFlags := cflags
		if p := ctx.buildConf.llvmProfile; p != nil {
			probeFlags = slices.Concat([]string{"-D" + p.clangMacro() + "=1"}, cflags)
		}
		code := cgoHeader + "\n\n" + preamble.src
		externDecls, err := genExternDeclsByClang(ctx.compilerForSource(tmpName), pkg, code, probeFlags, cgoSymbols, verbose)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to generate extern decls: %v", err)
		}
		if err = os.WriteFile(tmpName, []byte(code+"\n\n"+externDecls), 0644); err != nil {
			return nil, nil, fmt.Errorf("failed to write temp file: %v", err)
		}
		args := llgoFileCompilerArgs(ctx, cflags, tmpName, cleanupPath)
		linkFile, compileErr := clFileWithArgs(ctx, args, tmpName, pkg.ExportFile, pkg.PkgPath, verbose)
		if compileErr != nil {
			return nil, nil, compileErr
		}
		llfiles = append(llfiles, linkFile)
	}
	// Flags were already split when parsing the directives/pkg-config output.
	// Re-splitting individual arguments corrupts standalone framework names.
	cgoLdflags = ldflags
	return
}

// tempSource preserves the ordinary generated filename when profiling is off.
// In PGO mode, LLVM removes the private temp root from static function names.
func (p cgoPreamble) tempSource(pkgPath string, profile *llvmProfile) (name, cleanupPath string, err error) {
	if profile == nil {
		f, err := os.CreateTemp("", "-cgo-*.c")
		if err != nil {
			return "", "", err
		}
		if err := f.Close(); err != nil {
			os.Remove(f.Name())
			return "", "", err
		}
		return f.Name(), f.Name(), nil
	}
	dir, err := os.MkdirTemp("", "llgo-cgo-")
	if err != nil {
		return "", "", err
	}
	if !filepath.IsLocal(pkgPath) {
		pkgPath = fmt.Sprintf("pkg-%x", sha256.Sum256([]byte(pkgPath)))
	}
	name = filepath.Join(dir, pkgPath, "cgo", fmt.Sprintf("%s.%d.c", filepath.Base(p.goFile), p.line))
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	return name, dir, nil
}

func collectCgoFlagGroups(decls []cgoDecl) (cppflags, cflags, cxxflags, ldflags []string) {
	for _, decl := range decls {
		cppflags = append(cppflags, decl.cppflags...)
		cflags = append(cflags, decl.cflags...)
		cxxflags = append(cxxflags, decl.cxxflags...)
		ldflags = append(ldflags, decl.ldflags...)
	}
	return
}

func collectCgoFlags(decls []cgoDecl) (cflags, cxxflags, ldflags []string) {
	cppflags, cflags, cxxflags, ldflags := collectCgoFlagGroups(decls)
	return slices.Concat(cppflags, cflags), cxxflags, ldflags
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

func genExternDeclsByClang(compiler *llclang.Cmd, pkg *aPackage, src string, cflags []string, cgoSymbols map[string]string, verbose bool) (string, error) {
	tmpSrc, err := os.CreateTemp("", "cgo-src-*.c")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpSrc.Name())
	if err := os.WriteFile(tmpSrc.Name(), []byte(src), 0644); err != nil {
		return "", fmt.Errorf("failed to write temp file: %v", err)
	}
	symbolNames := make(map[string]bool)
	compiler.Verbose = compiler.Verbose || verbose
	if err := getFuncNames(compiler, tmpSrc.Name(), cflags, symbolNames); err != nil {
		return "", fmt.Errorf("failed to get func names: %v", err)
	}
	macroNames := make(map[string]bool)
	if err := getMacroNames(compiler, tmpSrc.Name(), cflags, macroNames); err != nil {
		return "", fmt.Errorf("failed to get macro names: %v", err)
	}

	b := strings.Builder{}
	var toRemove []string
	for cgoName, symbolName := range cgoSymbols {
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
				cfn := pkg.LPkg.NewFunc(cfuncName, types.NewSignatureType(nil, nil, nil, nil, nil, false), llssa.CDecl)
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
	for _, file := range files {
		pos := pkg.Fset.Position(file.Name.NamePos)
		dir, _ := filepath.Split(pos.Filename)
		dirs[dir] = none{}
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
	for dir := range dirs {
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

	// Rewritten cgo files can live in the Go build cache. Use the source
	// package directory for header lookup and ${SRCDIR}.
	sourcePkg := buildCgoSourcePackage(pkg, files)
	preambles, cdecls, err = parseCgoFilePreambles(commands, buildCtx, pkg.Fset, files, "unsafe", sourcePkg.Dir)
	return
}

func cgoBuildContext(ctx *context) build.Context {
	buildCtx := build.Default
	if ctx.buildConf != nil {
		if ctx.buildConf.Goos != "" {
			buildCtx.GOOS = ctx.buildConf.Goos
		}
		if ctx.buildConf.Goarch != "" {
			buildCtx.GOARCH = ctx.buildConf.Goarch
		}
		if ctx.buildConf.toolTags != nil {
			buildCtx.ToolTags = slices.Clone(ctx.buildConf.toolTags)
		}
	}
	if ctx.conf != nil {
		buildCtx.BuildTags = parseSourcePatchBuildTags(ctx.conf.BuildFlags)
	}
	return buildCtx
}

func cgoDisabled(commands commandEnv) bool {
	return commands.lookup("CGO_ENABLED") == "0"
}

func buildCgoSourcePackage(pkg *aPackage, files []*ast.File) *packages.Package {
	if pkg == nil {
		return nil
	}
	if pkg.AltPkg != nil && len(files) > 0 && len(pkg.AltPkg.Syntax) > 0 && files[0] == pkg.AltPkg.Syntax[0] {
		return pkg.AltPkg.Package
	}
	return pkg.Package
}

func packageUsesOriginalCgo(ctx *context, pkg *packages.Package) (bool, error) {
	if pkg == nil || len(pkg.GoFiles) == 0 {
		return false, nil
	}
	_, files, err := selectedOriginalCgoFiles(ctx, pkg)
	if err != nil {
		return false, err
	}
	return len(files) > 0, nil
}

func (c *context) packageUsesOriginalCgo(pkg *aPackage) (bool, error) {
	if pkg == nil {
		return false, nil
	}
	candidates := []*packages.Package{pkg.Package}
	if pkg.AltPkg != nil {
		candidates = append(candidates, pkg.AltPkg.Package)
	}
	for _, p := range candidates {
		usesOriginal, err := packageUsesOriginalCgo(c, p)
		if err != nil {
			return false, err
		}
		if usesOriginal {
			return true, nil
		}
	}
	return false, nil
}

func cgoCompilationFlags(commands commandEnv, preambles []cgoPreamble, decls []cgoDecl, includeEnvFlags bool) (cflags, cxxflags, ldflags []string, err error) {
	var envCPPFLAGS, envCFLAGS, envCXXFLAGS, envLDFLAGS []string
	if includeEnvFlags {
		envCPPFLAGS, err = splitCgoEnvFlags(commands, "CGO_CPPFLAGS")
		if err != nil {
			return nil, nil, nil, err
		}
		envCFLAGS, err = splitCgoEnvFlags(commands, "CGO_CFLAGS")
		if err != nil {
			return nil, nil, nil, err
		}
		envCXXFLAGS, err = splitCgoEnvFlags(commands, "CGO_CXXFLAGS")
		if err != nil {
			return nil, nil, nil, err
		}
		envLDFLAGS, err = splitCgoEnvFlags(commands, "CGO_LDFLAGS")
		if err != nil {
			return nil, nil, nil, err
		}
	}
	declCPPFlags, declCFlags, declCXXFlags, declLDFlags := collectCgoFlagGroups(decls)
	// Preserve cmd/go's exact group separation and precedence:
	//   cgoCPPFLAGS = [CGO_CPPFLAGS, #cgo CPPFLAGS / pkg-config --cflags]
	//   cgoCFLAGS   = [CGO_CFLAGS,   #cgo CFLAGS]
	//   cgoCXXFLAGS = [CGO_CXXFLAGS, #cgo CXXFLAGS]
	//   cgoLDFLAGS  = [CGO_LDFLAGS,  #cgo LDFLAGS / pkg-config --libs]
	// C / Objective-C / preambles / cgo assembly receive [cgoCPPFLAGS, cgoCFLAGS];
	// C++ receives [cgoCPPFLAGS, cgoCXXFLAGS].
	// cmd/go searches the package directory before explicit include paths.
	var incFlags []string
	incDirs := make(map[string]none)
	for _, preamble := range preambles {
		dir := preamble.sourceDir
		if _, ok := incDirs[dir]; !ok {
			incDirs[dir] = none{}
			incFlags = append(incFlags, "-I"+dir)
		}
	}
	cppflags := slices.Concat(incFlags, envCPPFLAGS, declCPPFlags)
	cflags = slices.Concat(cppflags, envCFLAGS, declCFlags)
	cxxflags = slices.Concat(cppflags, envCXXFLAGS, declCXXFlags)
	ldflags = slices.Concat(envLDFLAGS, declLDFlags)
	return cflags, cxxflags, ldflags, nil
}

// splitCgoEnvFlags matches cmd/go's quoted.Split for CGO_CPPFLAGS/CGO_CFLAGS/
// CGO_CXXFLAGS/CGO_LDFLAGS: whitespace-separated fields with single or double
// quoted segments and no backslash unescaping.
func splitCgoEnvFlags(commands commandEnv, key string) ([]string, error) {
	s := commands.lookup(key)
	if s == "" {
		return nil, nil
	}
	isSpace := func(c byte) bool {
		return c == ' ' || c == '\t' || c == '\n' || c == '\r'
	}
	var fields []string
	for len(s) > 0 {
		for len(s) > 0 && isSpace(s[0]) {
			s = s[1:]
		}
		if len(s) == 0 {
			break
		}
		if s[0] == '"' || s[0] == '\'' {
			quote := s[0]
			s = s[1:]
			i := 0
			for i < len(s) && s[i] != quote {
				i++
			}
			if i >= len(s) {
				return nil, fmt.Errorf("parse %s: unterminated %c string", key, quote)
			}
			fields = append(fields, s[:i])
			s = s[i+1:]
			continue
		}
		i := 0
		for i < len(s) && !isSpace(s[i]) {
			i++
		}
		fields = append(fields, s[:i])
		s = s[i:]
	}
	return fields, nil
}

func parseCgoFilePreambles(commands commandEnv, buildCtx *build.Context, fset *token.FileSet, files []*ast.File, importPath, packageDir string) (preambles []cgoPreamble, decls []cgoDecl, err error) {
	for _, file := range files {
		for _, node := range file.Decls {
			decl, ok := node.(*ast.GenDecl)
			if !ok || decl.Tok != token.IMPORT {
				continue
			}
			for _, item := range decl.Specs {
				spec := item.(*ast.ImportSpec)
				if spec.Path.Value != strconv.Quote(importPath) {
					continue
				}
				doc := spec.Doc
				if importPath == "unsafe" {
					// Keep the rewritten-source path's declaration-only rule.
					// An unsafe spec comment cannot establish C ownership:
					// ordinary grouped imports may have Go documentation or
					// imports commented out by source patches attached here.
					if len(decl.Specs) != 1 {
						continue
					}
					doc = decl.Doc
				} else if doc == nil && len(decl.Specs) == 1 {
					doc = decl.Doc
				}
				if doc == nil {
					continue
				}
				physical := fset.PositionFor(doc.Pos(), false)
				sourceDir := packageDir
				if sourceDir == "" {
					sourceDir = filepath.Dir(physical.Filename)
				}
				preamble, flags, err := parseCgoPreambleWithCommandEnv(commands, buildCtx, fset.Position(doc.Pos()), sourceDir, doc.Text())
				if err != nil {
					return nil, nil, err
				}
				preamble.goFile, preamble.line = cgoPreambleSource(fset, file, physical)
				preambles = append(preambles, preamble)
				decls = append(decls, flags...)
			}
		}
	}
	return
}

// Use physical locations for static function profiles even when several
// preambles share a logical //line location. The C #line stays logical.
func cgoPreambleSource(fset *token.FileSet, file *ast.File, physical token.Position) (string, int) {
	// cmd/cgo prefixes the original source with a generated header and a
	// //line directive. Undo just that prefix so cache filenames and user
	// line directives cannot change the profile identity.
	if len(file.Comments) >= 2 && file.Comments[0].List[0].Text == "// Code generated by cmd/cgo; DO NOT EDIT." {
		directive := file.Comments[1].List[0]
		if directive.Pos() < file.Package && strings.HasPrefix(directive.Text, "//line ") {
			start := directive.End() + 1
			return fset.Position(start).Filename, physical.Line - fset.PositionFor(start, false).Line + 1
		}
	}
	return physical.Filename, physical.Line
}

func parseCgoPreamble(pos token.Position, text string) (preamble cgoPreamble, decls []cgoDecl, err error) {
	return parseCgoPreambleWithCommandEnv(commandEnv{}, nil, pos, filepath.Dir(pos.Filename), text)
}

func parseCgoPreambleWithCommandEnv(commands commandEnv, buildCtx *build.Context, pos token.Position, sourceDir, text string) (preamble cgoPreamble, decls []cgoDecl, err error) {
	if !filepath.IsAbs(sourceDir) {
		sourceDir, err = filepath.Abs(filepath.Join(commands.dir, sourceDir))
		if err != nil {
			return
		}
	}
	flagSourceDir := filepath.ToSlash(sourceDir)
	b := strings.Builder{}
	fline := pos.Line
	fname := pos.Filename
	b.WriteString(fmt.Sprintf("#line %d %q\n", fline, fname))

	for _, line := range strings.Split(text, "\n") {
		fline++
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#cgo ") {
			var cgoDecls []cgoDecl
			cgoDecls, err = parseCgoDeclWithCommandEnv(commands, buildCtx, flagSourceDir, line)
			if err != nil {
				return
			}
			decls = append(decls, cgoDecls...)
			b.WriteString(fmt.Sprintf("#line %d %q\n", fline, fname))
		} else {
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	preamble = cgoPreamble{
		sourceDir: sourceDir,
		src:       b.String(),
	}
	return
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
	return parseCgoDeclWithCommandEnv(commandEnv{}, nil, "", line)
}

func parseCgoDeclWithCommandEnv(commands commandEnv, buildCtx *build.Context, sourceDir, line string) (cgoDecls []cgoDecl, err error) {
	idx := strings.Index(line, ":")
	if idx == -1 {
		err = fmt.Errorf("invalid cgo format: %v", line)
		return
	}

	decl := strings.TrimSpace(line[:idx])
	arg := strings.TrimSpace(line[idx+1:])

	// Split on first space to remove #cgo
	parts := strings.SplitN(decl, " ", 2)
	if len(parts) < 2 {
		err = fmt.Errorf("invalid cgo directive: %v", line)
		return
	}

	// Process remaining part
	remaining := strings.TrimSpace(parts[1])
	var tag, flag string

	// Split on last space to get flag
	if lastSpace := strings.LastIndex(remaining, " "); lastSpace != -1 {
		tag = strings.TrimSpace(remaining[:lastSpace])
		flag = strings.TrimSpace(remaining[lastSpace+1:])
	} else {
		flag = remaining
	}
	// Resolve only directives that apply to the requested target. In
	// particular, do not start pkg-config for an inactive directive.
	if tag != "" && buildCtx != nil && !buildtags.Match(buildCtx, tag) {
		return nil, nil
	}

	parsed := cgoDecl{tag: tag}
	var dst *[]string
	switch flag {
	case "CPPFLAGS":
		dst = &parsed.cppflags
	case "CFLAGS":
		dst = &parsed.cflags
	case "CXXFLAGS":
		dst = &parsed.cxxflags
	case "LDFLAGS":
		dst = &parsed.ldflags
	case "pkg-config":
		if sourceDir != "" {
			arg = strings.ReplaceAll(arg, "${SRCDIR}", sourceDir)
		}
		pkgConfig := xenv.PkgConfigCommand(commands.dir, commands.environ)
		libsCmd := exec.Command(pkgConfig, "--libs", arg)
		commands.configure(libsCmd)
		ldflags, e := libsCmd.Output()
		if e != nil {
			err = fmt.Errorf("pkg-config: %v", e)
			return
		}
		flagsCmd := exec.Command(pkgConfig, "--cflags", arg)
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
		return
	default:
		return nil, fmt.Errorf("unsupported cgo flag type: %s", flag)
	}
	flags, err := splitCgoDirectiveArgs(arg)
	if err != nil {
		return nil, fmt.Errorf("parse #cgo %s: %w", flag, err)
	}
	if sourceDir != "" {
		// Match go/build: -I and -L in a directive are relative to
		// its source package. Expand after splitting to preserve spaces.
		nextPath := false
		for i, arg := range flags {
			arg = strings.ReplaceAll(arg, "${SRCDIR}", sourceDir)
			flags[i] = arg
			switch {
			case nextPath:
				if !filepath.IsAbs(arg) {
					flags[i] = filepath.ToSlash(filepath.Join(sourceDir, arg))
				}
				nextPath = false
			case arg == "-I" || arg == "-L":
				nextPath = true
			case strings.HasPrefix(arg, "-I") || strings.HasPrefix(arg, "-L"):
				if !filepath.IsAbs(arg[2:]) {
					flags[i] = arg[:2] + filepath.ToSlash(filepath.Join(sourceDir, arg[2:]))
				}
			}
		}
	}

	*dst = flags
	return []cgoDecl{parsed}, nil
}

// splitCgoDirectiveArgs follows go/build's quoting rules for #cgo directives.
// Quoted segments and backslash escapes can appear anywhere in an argument.
func splitCgoDirectiveArgs(s string) ([]string, error) {
	var args []string
	var field strings.Builder
	var quote rune
	escaped, started := false, false
	for _, ch := range s {
		switch {
		case escaped:
			field.WriteRune(ch)
			escaped = false
		case ch == '\\':
			escaped, started = true, true
		case quote != 0:
			if ch == quote {
				quote = 0
			} else {
				field.WriteRune(ch)
			}
		case ch == '"' || ch == '\'':
			quote, started = ch, true
		case unicode.IsSpace(ch):
			if started {
				args = append(args, field.String())
				field.Reset()
				started = false
			}
		default:
			field.WriteRune(ch)
			started = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unclosed quote")
	}
	if escaped {
		return nil, fmt.Errorf("unfinished escape")
	}
	if started {
		args = append(args, field.String())
	}
	return args, nil
}
