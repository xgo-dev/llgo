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

package packages

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/version"
	"log"
	"maps"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/xgo-dev/llgo/types"
	"golang.org/x/tools/go/packages"
)

// A LoadMode controls the amount of detail to return when loading.
// The bits below can be combined to specify which fields should be
// filled in the result packages.
// The zero value is a special case, equivalent to combining
// the NeedName, NeedFiles, and NeedCompiledGoFiles bits.
// ID and Errors (if present) will always be filled.
// Load may return more information than requested.
type LoadMode = packages.LoadMode

const (
	NeedName  = packages.NeedName
	NeedFiles = packages.NeedFiles

	NeedSyntax     = packages.NeedSyntax
	NeedImports    = packages.NeedImports
	NeedDeps       = packages.NeedDeps
	NeedModule     = packages.NeedModule
	NeedExportFile = packages.NeedExportFile

	NeedEmbedFiles      = packages.NeedEmbedFiles
	NeedEmbedPatterns   = packages.NeedEmbedPatterns
	NeedCompiledGoFiles = packages.NeedCompiledGoFiles

	NeedTypes      = packages.NeedTypes
	NeedTypesSizes = packages.NeedTypesSizes
	NeedTypesInfo  = packages.NeedTypesInfo

	NeedForTest = packages.NeedForTest
)

const (
	DebugPackagesLoad = false
)

// A Config specifies details about how packages should be loaded.
// The zero value is a valid configuration.
// Calls to Load do not modify this struct.
type Config = packages.Config
type Error = packages.Error

type Cached struct {
	*Package
	Types     *types.Package
	TypesInfo *types.Info
	Syntax    []*ast.File
}

type aDeduper struct {
	parallelism  int
	cache        sync.Map
	checked      sync.Map
	setpath      func(path string, name string) string
	preload      func(pkg *Package)
	prepare      func([]*Package, *Config) error
	rewrite      func(*Package) (bool, error)
	llgoFiles    map[string][]string
	importTypes  func(*Package, *token.FileSet) bool
	exported     sync.Map
	skippedParse atomic.Int64
	typeCtx      *types.Context
}

type Deduper = *aDeduper

func NewDeduper() Deduper {
	return &aDeduper{typeCtx: types.NewContext()}
}

// SetParallelism bounds concurrent package parsing and type checking for a build.
// Zero uses GOMAXPROCS. Configure it before starting a load.
func (p Deduper) SetParallelism(n int) { p.parallelism = n }

// SetTypeContext installs a shared target-configured *types.Context so package
// type checking, layout calculation, and downstream lowering share one context.
func (p Deduper) SetTypeContext(ctx *types.Context) {
	if p != nil && ctx != nil {
		p.typeCtx = ctx
	}
}

// SetImportTypes installs a validated dependency type-export reader. When a
// dependency hits the cache before parsing, both parsing and type checking are
// skipped and pkg.Syntax remains empty.
func (p Deduper) SetImportTypes(fn func(*Package, *token.FileSet) bool) { p.importTypes = fn }
func (p Deduper) IsExported(id string) bool {
	if p == nil {
		return false
	}
	_, ok := p.exported.Load(id)
	return ok
}

// SkippedParseCount reports how many packages skipped source parsing via
// SetImportTypes.
func (p Deduper) SkippedParseCount() int {
	if p == nil {
		return 0
	}
	return int(p.skippedParse.Load())
}

func (p Deduper) SetPreload(fn func(pkg *Package)) {
	p.preload = fn
}

// SetPrepare installs a graph preprocessing hook before parsing/type checking.
// The hook may add generated files and their imports (for example, coverage).
func (p Deduper) SetPrepare(fn func([]*Package, *Config) error) {
	p.prepare = fn
}

// SetRewrite installs a typed source transformation. It runs after the initial
// check, before importing packages are checked. A changed package is checked
// again with fresh types and binding information; preload runs for that new
// package as well. The callback must add metadata for any injected imports.
func (p Deduper) SetRewrite(fn func(*Package) (bool, error)) {
	p.rewrite = fn
}

func (p Deduper) SetPkgPath(fn func(path, name string) string) {
	p.setpath = fn
}

func (p Deduper) SetLLGoFiles(files map[string][]string) {
	p.llgoFiles = files
}

func (p Deduper) Check(id string) *Cached {
	if v, ok := p.cache.Load(id); ok {
		return v.(*Cached)
	}
	return nil
}

func (p Deduper) set(id string, cp *Cached) {
	if DebugPackagesLoad {
		log.Println("==> Import", id)
	}
	p.cache.Store(id, cp)
}

// An importFunc is an implementation of the single-method
// types.Importer interface based on a function value.
type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// LoadEx loads and returns the Go packages named by the given patterns.
//
// Config specifies loading options;
// nil behaves the same as an empty Config.
//
// If any of the patterns was invalid as defined by the
// underlying build system, Load returns an error.
// It may return an empty list of packages without an error,
// for instance for an empty expansion of a valid wildcard.
// Errors associated with a particular package are recorded in the
// corresponding Package's Errors list, and do not cause Load to
// return an error. Clients may need to handle such errors before
// proceeding with further analysis. The PrintErrors function is
// provided for convenient display of all errors.
func LoadEx(dedup Deduper, sizes func(sizes types.Sizes, compiler, arch string) types.Sizes, cfg *Config, patterns ...string) ([]*Package, error) {
	return LoadExWithGoVersion(dedup, sizes, cfg, "", patterns...)
}

// LoadExWithGoVersion is LoadEx with an optional go/types language version
// override. The version uses go/types syntax, such as "go1.22".
func LoadExWithGoVersion(dedup Deduper, sizes func(sizes types.Sizes, compiler, arch string) types.Sizes, cfg *Config, goVersion string, patterns ...string) ([]*Package, error) {
	return LoadExWithSourceOverlay(dedup, sizes, cfg, goVersion, nil, patterns...)
}

// MetadataConfig computes the go/packages metadata driver configuration that
// LoadExWithSourceOverlay uses when fetching package metadata via LoadMetadata.
func MetadataConfig(dedup Deduper, cfg *Config) Config {
	var driverCfg Config
	if cfg != nil {
		driverCfg = *cfg
	}
	origMode := driverCfg.Mode
	driverCfg.Mode = (origMode &^ (NeedTypes | NeedTypesSizes | NeedTypesInfo | NeedSyntax)) | NeedCompiledGoFiles | NeedImports | NeedName | NeedFiles
	if origMode&(NeedEmbedPatterns|NeedEmbedFiles|NeedTypes|NeedTypesInfo|NeedSyntax) != 0 {
		driverCfg.Mode |= NeedEmbedPatterns | NeedEmbedFiles
		// Avoid invoking host gc (`go list -export`) for ordinary LLGo builds.
		// Keep export-mode compilation only when the caller explicitly passes
		// non-empty -gcflags (e.g. -gcflags=all=-e for compiler syntax errors)
		// and no typed source rewrite owns compilation.
		if (dedup == nil || dedup.rewrite == nil) && hasExplicitGCFlags(driverCfg.BuildFlags) {
			driverCfg.Mode |= NeedExportFile
		}
	}
	if origMode&NeedTypesSizes != 0 {
		driverCfg.Mode |= NeedTypesSizes
	}
	if origMode&NeedModule != 0 || origMode&(NeedTypes|NeedTypesInfo) != 0 {
		driverCfg.Mode |= NeedModule
	}
	return driverCfg
}

// LoadExWithSourceOverlay supplies an additional source view to LLGo's parser
// without changing the metadata driver's overlay. This lets a Go -overlay
// JSON select deleted and added files while native source patches and virtual
// files reach the parser without generating a conflicting go/packages overlay.
func LoadExWithSourceOverlay(dedup Deduper, sizes func(sizes types.Sizes, compiler, arch string) types.Sizes, cfg *Config, goVersion string, sourceOverlay map[string][]byte, patterns ...string) ([]*Package, error) {
	driverCfg := MetadataConfig(dedup, cfg)

	// TODO(golang/go#68495): Restore packages.Load here and in coverage reloads
	// once per-load Go executable selection makes the adapter unnecessary.
	initial, err := LoadMetadata(&driverCfg, patterns...)
	if err != nil {
		return nil, err
	}
	return LoadExWithPreloadedMetadata(dedup, sizes, cfg, goVersion, sourceOverlay, initial)
}

// LoadExWithPreloadedMetadata finishes loading packages whose metadata was
// already fetched with LoadMetadata using MetadataConfig(dedup, cfg).
// Supplemental LLGoFiles/patch imports are resolved from preloaded packages
// first, falling back to LoadMetadata only when an import is absent.
func LoadExWithPreloadedMetadata(dedup Deduper, sizes func(sizes types.Sizes, compiler, arch string) types.Sizes, cfg *Config, goVersion string, sourceOverlay map[string][]byte, initial []*Package) ([]*Package, error) {
	return LoadExWithPreloadedMetadataAndExtra(dedup, sizes, cfg, goVersion, sourceOverlay, initial, nil)
}

// LoadExWithPreloadedMetadataAndExtra behaves like LoadExWithPreloadedMetadata
// while also making extra preloaded packages available to supplemental
// LLGoFiles/patch import resolution without spawning LoadMetadata.
func LoadExWithPreloadedMetadataAndExtra(dedup Deduper, sizes func(sizes types.Sizes, compiler, arch string) types.Sizes, cfg *Config, goVersion string, sourceOverlay map[string][]byte, initial, extra []*Package) ([]*Package, error) {
	available := make(map[string]*Package)
	indexAvailable := func(roots []*Package) {
		Visit(roots, func(p *Package) bool {
			if p != nil && p.ID == p.PkgPath && len(p.Errors) == 0 {
				available[p.ID] = p
			}
			return true
		}, nil)
	}
	indexAvailable(initial)
	indexAvailable(extra)
	load := func(c *Config, paths ...string) ([]*Package, error) {
		var found []*Package
		for _, path := range paths {
			if p := available[path]; p != nil {
				found = append(found, p)
			}
		}
		if len(found) == len(paths) {
			return found, nil
		}
		return LoadMetadata(c, paths...)
	}
	return finishMetadataLoad(dedup, sizes, cfg, goVersion, sourceOverlay, initial, load)
}

func finishMetadataLoad(dedup Deduper, sizes func(types.Sizes, string, string) types.Sizes, cfg *Config, goVersion string, sourceOverlay map[string][]byte, initial []*Package, load func(*Config, ...string) ([]*Package, error)) ([]*Package, error) {
	var origMode LoadMode
	if cfg != nil {
		origMode = cfg.Mode
	}
	driverCfg := MetadataConfig(dedup, cfg)
	if dedup != nil && len(dedup.llgoFiles) != 0 {
		if err := loadLLGoFileImports(initial, &driverCfg, dedup.llgoFiles, sourceOverlay, load); err != nil {
			return nil, err
		}
	}

	if dedup != nil && dedup.prepare != nil {
		if err := dedup.prepare(initial, &driverCfg); err != nil {
			return nil, err
		}
	}

	fset := driverCfg.Fset
	if fset == nil {
		fset = token.NewFileSet()
	}

	if origMode&(NeedTypes|NeedTypesInfo|NeedTypesSizes|NeedSyntax) != 0 {
		typeCtx := types.NewContext()
		if dedup != nil {
			if dedup.typeCtx == nil {
				dedup.typeCtx = types.NewContext()
			}
			typeCtx = dedup.typeCtx
		}
		tc := &typecheckContext{
			dedup:         dedup,
			sizesFn:       sizes,
			cfg:           &driverCfg,
			fset:          fset,
			goVersion:     goVersion,
			origMode:      origMode,
			sourceOverlay: sourceOverlay,
			typeCtx:       typeCtx,
		}

		// Perform bottom-up typechecking in parallel topological dependency order.
		tc.typecheckDAG(initial)
	}

	return initial, nil
}

// typecheckDAG runs tc.typecheckPackage in bottom-up dependency order using a
// bounded worker pool. Every dependency finishes before any package importing
// it starts, preserving exact go/types import contracts while overlapping file
// parsing, exportdata decoding, and type checking across CPU cores.
func (tc *typecheckContext) typecheckDAG(initial []*Package) {
	var order []*Package
	Visit(initial, nil, func(pkg *Package) {
		order = append(order, pkg)
	})
	workers := runtime.GOMAXPROCS(0)
	if tc.dedup != nil && tc.dedup.parallelism > 0 {
		workers = tc.dedup.parallelism
	}
	if len(order) <= 1 || workers <= 1 {
		for _, pkg := range order {
			tc.typecheckPackage(pkg)
		}
		return
	}
	if workers > len(order) {
		workers = len(order)
	}

	remaining := make(map[*Package]int, len(order))
	dependents := make(map[*Package][]*Package, len(order))
	for _, pkg := range order {
		if len(pkg.Imports) == 0 {
			continue
		}
		seenDep := make(map[*Package]bool, len(pkg.Imports))
		for _, dep := range pkg.Imports {
			if dep == nil || dep == pkg || seenDep[dep] {
				continue
			}
			seenDep[dep] = true
			remaining[pkg]++
			dependents[dep] = append(dependents[dep], pkg)
		}
	}

	jobs := make(chan *Package, len(order))
	done := make(chan *Package, len(order))
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for pkg := range jobs {
				tc.typecheckPackage(pkg)
				done <- pkg
			}
		}()
	}

	inFlight := 0
	for _, pkg := range order {
		if remaining[pkg] == 0 {
			jobs <- pkg
			inFlight++
		}
	}
	processed := make(map[*Package]bool, len(order))
	for inFlight > 0 {
		pkg := <-done
		inFlight--
		processed[pkg] = true
		for _, parent := range dependents[pkg] {
			remaining[parent]--
			if remaining[parent] == 0 {
				jobs <- parent
				inFlight++
			}
		}
	}
	close(jobs)
	wg.Wait()

	// Invalid user code with an import cycle leaves nodes with remaining > 0.
	// Process them serially in deterministic post-order to surface errors safely.
	if len(processed) < len(order) {
		for _, pkg := range order {
			if !processed[pkg] {
				tc.typecheckPackage(pkg)
			}
		}
	}
}

func hasExplicitGCFlags(flags []string) bool {
	for i := 0; i < len(flags); i++ {
		arg := flags[i]
		if v, ok := strings.CutPrefix(arg, "-gcflags="); ok {
			if strings.TrimSpace(v) != "" {
				return true
			}
			continue
		}
		if v, ok := strings.CutPrefix(arg, "--gcflags="); ok {
			if strings.TrimSpace(v) != "" {
				return true
			}
			continue
		}
		if (arg == "-gcflags" || arg == "--gcflags") && i+1 < len(flags) {
			i++
			if strings.TrimSpace(flags[i]) != "" {
				return true
			}
		}
	}
	return false
}

// The metadata driver sees the original files, while LLGo also typechecks
// selected source patches. Add their imports before the post-order visit so
// new dependencies are loaded and initialized like ordinary Go imports.
func loadLLGoFileImports(initial []*Package, cfg *Config, files map[string][]string, overlay map[string][]byte, load func(*Config, ...string) ([]*Package, error)) error {
	dependencyConfig := *cfg
	dependencyConfig.Tests = false // imports refer to ordinary packages, not test roots
	byID := make(map[string]*Package)
	byPath := make(map[string]*Package)
	var pending []*Package
	index := func(p *Package) {
		byID[p.ID] = p
		if p.ID == p.PkgPath {
			byPath[p.PkgPath] = p
		}
		if len(files[p.PkgPath]) > 0 {
			pending = append(pending, p)
		}
	}
	Visit(initial, nil, index)
	var intern func(*Package) *Package
	intern = func(p *Package) *Package {
		if old := byID[p.ID]; old != nil {
			return old
		}
		index(p)
		for path, dep := range p.Imports {
			p.Imports[path] = intern(dep)
		}
		return p
	}

	parsed := make(map[string][]string)
	for len(pending) > 0 {
		missing := make(map[string][]*Package)
		for _, p := range pending {
			for _, filename := range files[p.PkgPath] {
				paths, ok := parsed[filename]
				if !ok {
					var err error
					paths, err = patchImportPaths(filename, overlay)
					if err != nil {
						return err
					}
					parsed[filename] = paths
				}
				for _, path := range paths {
					if p.Imports[path] != nil {
						continue
					}
					if p.Imports == nil {
						p.Imports = make(map[string]*Package)
					}
					if dep := byPath[path]; dep != nil {
						p.Imports[path] = dep
					} else {
						missing[path] = append(missing[path], p)
					}
				}
			}
		}
		pending = nil
		if len(missing) == 0 {
			break
		}
		paths := slices.Sorted(maps.Keys(missing))
		loaded, err := load(&dependencyConfig, paths...)
		if err != nil && (len(paths) == 1 || cfg.Context != nil && cfg.Context.Err() != nil) {
			return fmt.Errorf("load source patch imports %v: %w", paths, err)
		}
		if len(paths) == 1 && err == nil && len(loaded) != 1 {
			return fmt.Errorf("source patch import %s resolved to %d packages", paths[0], len(loaded))
		}
		roots := make(map[string]*Package)
		for _, root := range loaded {
			if _, seen := roots[root.PkgPath]; seen {
				roots[root.PkgPath] = nil
			} else {
				roots[root.PkgPath] = intern(root)
			}
		}
		for _, path := range paths {
			dep := roots[path]
			// An external driver may give a root a different canonical path.
			// A single-pattern request preserves its mapping without depending
			// on the ordering of multi-pattern results.
			if dep == nil {
				one := loaded
				if len(paths) > 1 {
					one, err = load(&dependencyConfig, path)
					if err != nil {
						return fmt.Errorf("load source patch import %s: %w", path, err)
					}
				}
				if len(one) != 1 {
					return fmt.Errorf("source patch import %s resolved to %d packages", path, len(one))
				}
				dep = intern(one[0])
			}
			byPath[path] = dep
			for _, p := range missing[path] {
				p.Imports[path] = dep
			}
		}
	}
	return nil
}

func patchImportPaths(filename string, overlay map[string][]byte) ([]string, error) {
	src, ok := overlay[filename]
	if !ok {
		var err error
		src, err = os.ReadFile(filename)
		if err != nil {
			return nil, err
		}
	}
	file, err := parser.ParseFile(token.NewFileSet(), filename, src, parser.ImportsOnly)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, err
		}
		if path != "C" { // cgo pseudo-package
			paths = append(paths, path)
		}
	}
	return paths, nil
}

type typecheckContext struct {
	dedup         Deduper
	sizesFn       func(sizes types.Sizes, compiler, arch string) types.Sizes
	cfg           *Config
	fset          *token.FileSet
	goVersion     string
	origMode      LoadMode
	sourceOverlay map[string][]byte
	typeCtx       *types.Context
}

func (tc *typecheckContext) targetGoVersion(pkg *Package) string {
	if tc.goVersion != "" {
		return tc.goVersion
	}
	if pkg.Module != nil && pkg.Module.GoVersion != "" {
		return "go" + pkg.Module.GoVersion
	}
	return ""
}

func (tc *typecheckContext) parseFile(filename string, fset *token.FileSet) (*ast.File, error) {
	fullPath := filename
	if !filepath.IsAbs(fullPath) && tc.cfg.Dir != "" {
		fullPath = filepath.Join(tc.cfg.Dir, fullPath)
	}
	var src []byte
	hasSrc := false
	if tc.cfg.Overlay != nil {
		if data, ok := tc.cfg.Overlay[fullPath]; ok {
			src, hasSrc = data, true
		} else if data, ok := tc.cfg.Overlay[filename]; ok {
			src, hasSrc = data, true
		}
	}
	if !hasSrc && tc.sourceOverlay != nil {
		if data, ok := tc.sourceOverlay[fullPath]; ok {
			src, hasSrc = data, true
		} else if data, ok := tc.sourceOverlay[filename]; ok {
			src, hasSrc = data, true
		}
	}
	if !hasSrc {
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, err
		}
		src = data
	}
	if tc.cfg.ParseFile != nil {
		return tc.cfg.ParseFile(fset, fullPath, src)
	}
	return parser.ParseFile(fset, fullPath, src, parser.AllErrors|parser.ParseComments)
}

func (tc *typecheckContext) targetCompilerAndArch() (compiler, arch string) {
	compiler = "gc"
	if tc.cfg != nil {
		for _, env := range tc.cfg.Env {
			if strings.HasPrefix(env, "GOARCH=") {
				arch = env[len("GOARCH="):]
			}
		}
	}
	if arch == "" {
		arch = os.Getenv("GOARCH")
	}
	if arch == "" {
		arch = runtime.GOARCH
	}
	return compiler, arch
}

// computedSizes determines the appropriate types.Sizes for the target package.
// When cross-compiling for WebAssembly (wasm), types.SizesFor("gc", "wasm") may
// return nil on certain Go toolchain configurations; we explicitly fall back to
// 32-bit word size and 4-byte alignment (&types.StdSizes{WordSize: 4, MaxAlign: 4})
// matching the wasm32 ABI.
func (tc *typecheckContext) computedSizes(pkg *Package) types.Sizes {
	compiler, arch := tc.targetCompilerAndArch()
	s := pkg.TypesSizes
	if s == nil {
		s = types.SizesFor(compiler, arch)
		if s == nil {
			if arch == "wasm" {
				s = &types.StdSizes{WordSize: 4, MaxAlign: 4}
			} else {
				s = types.SizesFor("gc", "amd64")
			}
		}
	}
	if tc.sizesFn != nil {
		s = tc.sizesFn(s, compiler, arch)
	}
	return s
}

func (tc *typecheckContext) typecheckPackage(pkg *Package) {
	fset := pkg.Fset
	if fset == nil {
		fset = tc.fset
		pkg.Fset = fset
	}

	if pkg.PkgPath == "unsafe" {
		pkg.Types = types.Unsafe
		pkg.Fset = fset
		pkg.Syntax = []*ast.File{}
		pkg.TypesInfo = new(types.Info)
		pkg.TypesSizes = tc.computedSizes(pkg)
		return
	}

	if tc.dedup != nil {
		if cp := tc.dedup.Check(pkg.ID); cp != nil {
			pkg.Types = cp.Types
			pkg.Fset = fset
			pkg.TypesInfo = cp.TypesInfo
			pkg.Syntax = cp.Syntax
			pkg.TypesSizes = tc.computedSizes(pkg)
			return
		}
		defer func() {
			if !pkg.IllTyped && pkg.Types != nil && pkg.Types.Complete() {
				// The ordinary package and its test-augmented variant share
				// PkgPath but not types.Package identity. Match the lookup key
				// above so a later load cannot import the wrong variant.
				tc.dedup.set(pkg.ID, &Cached{
					Package:   pkg,
					Types:     pkg.Types,
					TypesInfo: pkg.TypesInfo,
					Syntax:    pkg.Syntax,
				})
			}
		}()
		if tc.dedup.setpath != nil {
			pkg.PkgPath = tc.dedup.setpath(pkg.PkgPath, pkg.Name)
		}
		// Source patches are selected by import path, but each package variant
		// needs the files. A test-augmented package has a distinct file list.
		if _, ok := tc.dedup.checked.Load(pkg.ID); !ok {
			tc.dedup.checked.Store(pkg.ID, struct{}{})
			if files, ok := tc.dedup.llgoFiles[pkg.PkgPath]; ok {
				for _, f := range files {
					if !slices.Contains(pkg.CompiledGoFiles, f) {
						pkg.CompiledGoFiles = append(pkg.CompiledGoFiles, f)
					}
				}
			}
		}
	}

	pkg.Fset = fset
	pkg.TypesSizes = tc.computedSizes(pkg)

	hasCompilerSyntaxError := false
	for _, err := range pkg.Errors {
		if strings.Contains(err.Msg, "syntax error") {
			hasCompilerSyntaxError = true
			break
		}
		if err.Kind != packages.ListError || !strings.HasPrefix(err.Msg, "# ") {
			continue
		}
		if _, diagnostics, ok := strings.Cut(err.Msg, "\n"); ok && strings.Contains(diagnostics, ": syntax error: ") {
			hasCompilerSyntaxError = true
			break
		}
	}

	appendError := func(err error) {
		var errs []packages.Error
		switch err := err.(type) {
		case packages.Error:
			errs = append(errs, err)
		case *os.PathError:
			errs = append(errs, packages.Error{
				Pos:  err.Path + ":1",
				Msg:  err.Err.Error(),
				Kind: packages.ParseError,
			})
		case scanner.ErrorList:
			if hasCompilerSyntaxError {
				return
			}
			for _, e := range err {
				errs = append(errs, packages.Error{
					Pos:  e.Pos.String(),
					Msg:  e.Msg,
					Kind: packages.ParseError,
				})
			}
		case types.Error:
			if hasCompilerSyntaxError {
				return
			}
			pkg.TypeErrors = append(pkg.TypeErrors, err)
			errs = append(errs, packages.Error{
				Pos:  err.Fset.Position(err.Pos).String(),
				Msg:  err.Msg,
				Kind: packages.TypeError,
			})
		default:
			errs = append(errs, packages.Error{
				Pos:  "-",
				Msg:  err.Error(),
				Kind: packages.UnknownError,
			})
		}
		pkg.Errors = append(pkg.Errors, errs...)
	}

	attemptedImport := false
	if len(pkg.Errors) == 0 && len(pkg.Syntax) == 0 &&
		tc.origMode&(NeedTypes|NeedTypesInfo) != 0 &&
		tc.dedup != nil && tc.dedup.importTypes != nil {
		attemptedImport = true
		if tc.dedup.importTypes(pkg, fset) {
			tc.dedup.exported.Store(pkg.ID, true)
			tc.dedup.skippedParse.Add(1)
			if tc.dedup.preload != nil {
				tc.dedup.preload(pkg)
			}
			return
		}
	}

	if len(pkg.Syntax) == 0 && len(pkg.CompiledGoFiles) > 0 {
		for _, file := range pkg.CompiledGoFiles {
			f, err := tc.parseFile(file, fset)
			if err != nil {
				appendError(err)
			} else {
				pkg.Syntax = append(pkg.Syntax, f)
			}
		}
	}

	pkgGoVersion := tc.targetGoVersion(pkg)
	normalizeEmbedDriverDiagnostics(pkg.Errors, fset, pkg.Syntax, pkgGoVersion)

	if tc.origMode&NeedTypes == 0 && tc.origMode&NeedTypesInfo == 0 {
		return
	}

	if !attemptedImport && tc.dedup != nil && tc.dedup.importTypes != nil && tc.dedup.importTypes(pkg, fset) {
		tc.dedup.exported.Store(pkg.ID, true)
		if tc.dedup.preload != nil {
			tc.dedup.preload(pkg)
		}
		return
	}
	pkg.Types = types.NewPackage(pkg.PkgPath, pkg.Name)

	pkg.TypesInfo = newTypesInfo()

	importer := importerFunc(func(path string) (*types.Package, error) {
		if path == "unsafe" {
			return types.Unsafe, nil
		}
		if pathpkg.IsAbs(path) {
			return nil, fmt.Errorf("import path cannot be absolute path")
		}

		ipkg := pkg.Imports[path]
		if ipkg == nil {
			return nil, fmt.Errorf("no metadata for %s", path)
		}

		if ipkg.Types != nil && ipkg.Types.Complete() {
			return ipkg.Types, nil
		}
		return nil, fmt.Errorf("package %q without types was imported from %q", path, pkg.ID)
	})

	if tc.dedup != nil && tc.dedup.preload != nil {
		tc.dedup.preload(pkg)
	}

	typeConf := &types.Config{
		Context:   tc.typeCtx,
		Importer:  importer,
		Sizes:     pkg.TypesSizes,
		Error:     appendError,
		GoVersion: pkgGoVersion,
	}

	typErr := types.NewChecker(typeConf, fset, pkg.Types, pkg.TypesInfo).Files(pkg.Syntax)
	if typErr == nil && len(pkg.Errors) == 0 && tc.dedup != nil && tc.dedup.rewrite != nil {
		changed, err := tc.dedup.rewrite(pkg)
		if err != nil {
			appendError(err)
		} else if changed {
			pkg.Types = types.NewPackage(pkg.PkgPath, pkg.Name)
			pkg.TypesInfo = newTypesInfo()
			if tc.dedup.preload != nil {
				tc.dedup.preload(pkg)
			}
			typErr = types.NewChecker(typeConf, fset, pkg.Types, pkg.TypesInfo).Files(pkg.Syntax)
		}
	}
	if typErr != nil && len(pkg.Errors) == 0 && len(pkg.Syntax) > 0 {
		if msg := typErr.Error(); strings.HasPrefix(msg, "package requires newer Go version") {
			appendError(types.Error{
				Fset: fset,
				Pos:  pkg.Syntax[0].Package,
				Msg:  msg,
			})
		}
	}

	if typErr != nil && len(pkg.Errors) == 0 {
		appendError(typErr)
	}

	illTyped := len(pkg.Errors) > 0
	if !illTyped {
		for _, imp := range pkg.Imports {
			if imp.IllTyped {
				illTyped = true
				break
			}
		}
	}
	pkg.IllTyped = illTyped
}

func newTypesInfo() *types.Info {
	return &types.Info{
		Types:        make(map[ast.Expr]types.TypeAndValue),
		Defs:         make(map[*ast.Ident]types.Object),
		Uses:         make(map[*ast.Ident]types.Object),
		Implicits:    make(map[ast.Node]types.Object),
		Instances:    make(map[*ast.Ident]types.Instance),
		Scopes:       make(map[ast.Node]*types.Scope),
		Selections:   make(map[*ast.SelectorExpr]*types.Selection),
		FileVersions: make(map[*ast.File]string),
	}
}

const embedPatternDriverDiagnostic = "pattern //: invalid pattern syntax"

func normalizeEmbedDriverDiagnostics(errs []packages.Error, fset *token.FileSet, files []*ast.File, goVersion string) {
	for i := range errs {
		if errs[i].Msg != embedPatternDriverDiagnostic {
			continue
		}
		for _, file := range files {
			context := embedDirectiveContextAt(fset, file, errs[i].Pos)
			switch {
			case context == embedDirectiveLocalVar:
				errs[i].Msg = "go:embed cannot apply to var inside func"
			case context == embedDirectivePackageVar && version.IsValid(goVersion) && version.Compare(goVersion, "go1.16") < 0:
				errs[i].Msg = fmt.Sprintf("go:embed requires go1.16 or later (-lang was set to %s; check go.mod)", goVersion)
			}
			if errs[i].Msg != embedPatternDriverDiagnostic {
				break
			}
		}
	}
}

type embedDirectiveContext uint8

const (
	embedDirectiveUnknown embedDirectiveContext = iota
	embedDirectivePackageVar
	embedDirectiveLocalVar
)

func embedDirectiveContextAt(fset *token.FileSet, file *ast.File, errorPos string) embedDirectiveContext {
	if fset == nil || file == nil {
		return embedDirectiveUnknown
	}
	for _, group := range file.Comments {
		for _, comment := range group.List {
			if !isEmbedDirectiveComment(comment) || !sameDiagnosticLine(errorPos, fset.Position(comment.Pos())) {
				continue
			}
			if localVarHasDocComment(file, comment) {
				return embedDirectiveLocalVar
			}
			for _, decl := range file.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if ok && gen.Tok == token.VAR && genDeclHasDocComment(gen, comment) {
					return embedDirectivePackageVar
				}
			}
		}
	}
	return embedDirectiveUnknown
}

func isEmbedDirectiveComment(comment *ast.Comment) bool {
	if comment == nil || !strings.HasPrefix(comment.Text, "//") {
		return false
	}
	text := strings.TrimSpace(strings.TrimPrefix(comment.Text, "//"))
	if text == "go:embed" {
		return true
	}
	if !strings.HasPrefix(text, "go:embed") || len(text) == len("go:embed") {
		return false
	}
	next := text[len("go:embed")]
	return next == ' ' || next == '\t'
}

func sameDiagnosticLine(errorPos string, commentPos token.Position) bool {
	if errorPos == "" || commentPos.Filename == "" || commentPos.Line == 0 {
		return false
	}
	errorFile, errorLine, ok := diagnosticFileLine(errorPos)
	if !ok || errorLine != commentPos.Line {
		return false
	}
	errorFile = filepath.Clean(errorFile)
	commentFile := filepath.Clean(commentPos.Filename)
	if errorFile == commentFile {
		return true
	}
	return !filepath.IsAbs(errorFile) &&
		(commentFile == errorFile || strings.HasSuffix(commentFile, string(filepath.Separator)+errorFile))
}

func diagnosticFileLine(pos string) (file string, line int, ok bool) {
	lastColon := strings.LastIndexByte(pos, ':')
	if lastColon < 0 {
		return "", 0, false
	}
	last, err := strconv.Atoi(pos[lastColon+1:])
	if err != nil {
		return "", 0, false
	}
	prefix := pos[:lastColon]
	if lineColon := strings.LastIndexByte(prefix, ':'); lineColon >= 0 {
		if parsedLine, err := strconv.Atoi(prefix[lineColon+1:]); err == nil {
			return prefix[:lineColon], parsedLine, true
		}
	}
	return prefix, last, true
}

func localVarHasDocComment(file *ast.File, comment *ast.Comment) bool {
	found := false
	ast.Inspect(file, func(node ast.Node) bool {
		if found {
			return false
		}
		stmt, ok := node.(*ast.DeclStmt)
		if !ok {
			return true
		}
		gen, ok := stmt.Decl.(*ast.GenDecl)
		if ok && gen.Tok == token.VAR && genDeclHasDocComment(gen, comment) {
			found = true
		}
		return false
	})
	return found
}

func genDeclHasDocComment(gen *ast.GenDecl, comment *ast.Comment) bool {
	if commentGroupContains(gen.Doc, comment) {
		return true
	}
	for _, spec := range gen.Specs {
		if value, ok := spec.(*ast.ValueSpec); ok && commentGroupContains(value.Doc, comment) {
			return true
		}
	}
	return false
}

func commentGroupContains(group *ast.CommentGroup, comment *ast.Comment) bool {
	if group == nil {
		return false
	}
	for _, candidate := range group.List {
		if candidate == comment {
			return true
		}
	}
	return false
}
