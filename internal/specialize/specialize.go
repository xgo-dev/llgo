// Package specialize implements Stage 1.5 entry-point specialization and
// dependency graph pruning prior to full package compilation.
//
// When every use of a supported standard-library package ("fmt",
// "encoding/binary", or "encoding/json") in an entry package is statically
// provable and side-effect-free, calls are rewritten to zero-reflection
// pure-Go expressions or synthesized helpers, dead import specs are removed
// from virtual AST overlays, and packages.Graph.Prune eliminates unreachable
// transitive subgraphs (such as reflect, strconv, os, and io).
//
// Specialization is strictly conservative: shadowed package names, blank or
// dot imports, complex format verbs, custom marshalers, interface/pointer
// types, and any non-specializable reference retain exact Go semantics and
// prevent premature import pruning. Caller ASTs and graphs are never mutated.
package specialize

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"go/ast"
	"go/constant"
	"go/format"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

const (
	pkgPathFmt    = "fmt"
	pkgPathBinary = "encoding/binary"
	pkgPathJSON   = "encoding/json"
	pkgPathOS     = "os"
	pkgPathUnsafe = "unsafe"

	specHashDomain = "llgo-stage15-specialize-v1\x00"
)

// Options controls Stage 1.5 entry-point specialization.
type Options struct {
	Target       *target.Spec
	EnableFmt    bool
	EnableJSON   bool
	EnableBinary bool
	// DirectStdout opts in to rewriting discarded fmt.Print* calls to a
	// runtime.writeStdout linkname helper instead of os.Stdout.WriteString when
	// no non-fmt package in the graph imports "os". Defaults to false to
	// preserve os.Stdout reassignment and exact (n, err) return semantics.
	DirectStdout bool
	MaxRewrites  int // <= 0 means unlimited
}

// DefaultOptions returns Options with all supported Stage 1.5 passes enabled.
func DefaultOptions(spec *target.Spec) Options {
	return Options{
		Target:       spec,
		EnableFmt:    true,
		EnableJSON:   true,
		EnableBinary: true,
	}
}

// Stats summarizes specialization rewrites and pruned dependency packages.
type Stats struct {
	FmtCallsRewritten    int
	JSONCallsRewritten   int
	BinaryCallsRewritten int
	PackagesPruned       int
}

// TotalRewrites returns the total number of specialized call sites.
func (s Stats) TotalRewrites() int {
	return s.FmtCallsRewritten + s.JSONCallsRewritten + s.BinaryCallsRewritten
}

// Result holds the virtual rewritten ASTs, formatted source overlays, pruned
// import list, pruned package graph, rewrite statistics, and deterministic
// specialization hash for Stage 1.5 / L2 cache keying.
type Result struct {
	FileSet       *token.FileSet
	Files         []*ast.File
	Overlays      map[string][]byte
	PrunedImports []string
	PrunedGraph   *packages.Graph
	Stats         Stats
	SpecHash      [32]byte
}

// Changed reports whether any call site was specialized.
func (r *Result) Changed() bool {
	return r != nil && r.Stats.TotalRewrites() > 0
}

// AnalyzeAndRewrite analyzes files belonging to entryPkgPath and rewrites
// statically safe fmt, encoding/binary, and encoding/json calls on cloned ASTs.
// Caller ASTs, fset, and graph are never mutated.
func AnalyzeAndRewrite(
	fset *token.FileSet,
	graph *packages.Graph,
	entryPkgPath string,
	files []*ast.File,
	opts Options,
) (*Result, error) {
	for i, f := range files {
		if f == nil {
			return nil, fmt.Errorf("specialize: nil ast.File at index %d", i)
		}
	}

	// Fast no-op path: avoid formatting/reparsing when no enabled target package
	// is imported anywhere in files.
	if len(files) == 0 || !hasEnabledTargetImport(files, opts) {
		filePaths := collectFilePaths(fset, files)
		res := &Result{
			FileSet:     fset,
			Files:       slices.Clone(files),
			Overlays:    make(map[string][]byte),
			PrunedGraph: graph,
		}
		res.SpecHash = computeSpecHash(entryPkgPath, opts, res.Stats, nil, filePaths, res.Overlays, res.PrunedGraph)
		return res, nil
	}

	workFset, workFiles, filePaths, err := cloneFiles(fset, files)
	if err != nil {
		return nil, fmt.Errorf("specialize: clone ASTs: %w", err)
	}

	res := &Result{
		FileSet:     workFset,
		Files:       workFiles,
		Overlays:    make(map[string][]byte),
		PrunedGraph: graph,
	}

	ctx := newPkgContext(workFset, graph, workFiles, filePaths, opts)
	ctx.analyzePackage()

	// Pre-scan for package-wide blockers such as binary.Read/binary.Write.
	if opts.EnableBinary && !ctx.blockedPkgs[pkgPathBinary] && hasBlockedBinaryUsage(ctx) {
		ctx.blockedPkgs[pkgPathBinary] = true
	}

	// Perform scope-aware bottom-up rewrites across files importing enabled targets.
	for i, f := range workFiles {
		if !ctx.fileHasEligibleTarget(i) {
			continue
		}
		ctx.rewriteFile(i, f)
	}

	res.Stats = ctx.stats

	// If no call sites were rewritten, return untouched clones and original graph.
	if res.Stats.TotalRewrites() == 0 {
		overlays, err := formatFilesToOverlays(workFset, workFiles, filePaths)
		if err != nil {
			return nil, err
		}
		res.Overlays = overlays
		res.SpecHash = computeSpecHash(entryPkgPath, opts, res.Stats, nil, filePaths, overlays, res.PrunedGraph)
		return res, nil
	}

	// Remove dead import specs per file and determine package-wide pruned imports.
	rewrittenTargets := ctx.rewrittenTargets()
	prunedImports, remainingPkgImports := pruneFileImports(ctx, rewrittenTargets)
	res.PrunedImports = prunedImports

	// Synthesize helper file if any specialized call needed helpers.
	var helperPath string
	helperImportPaths := ctx.helpers.importPaths()
	if ctx.helpers.hasAny() {
		pkgName := ""
		if len(workFiles) > 0 && workFiles[0].Name != nil {
			pkgName = workFiles[0].Name.Name
		}
		helperDir := ""
		if root := findEntryRoot(graph, entryPkgPath); root != nil && root.Dir != "" {
			helperDir = root.Dir
		} else if len(filePaths) > 0 {
			d := filepath.Dir(filePaths[0])
			if d != "." {
				helperDir = d
			}
		}
		helperPath = chooseHelperPath(helperDir, filePaths, findEntryRoot(graph, entryPkgPath))
		helperFile, err := synthesizeHelperFile(workFset, pkgName, helperPath, ctx.helpers)
		if err != nil {
			return nil, fmt.Errorf("specialize: synthesize helper file: %w", err)
		}
		workFiles = append(workFiles, helperFile)
		filePaths = append(filePaths, helperPath)
		res.Files = workFiles
	}

	overlays, err := formatFilesToOverlays(workFset, workFiles, filePaths)
	if err != nil {
		return nil, err
	}
	res.Overlays = overlays

	// Wire rewritten overlays, helper imports, and dead-import removals through packages.Graph.Prune.
	if graph != nil {
		prunedGraph, prunedCount, err := pruneGraph(
			graph,
			entryPkgPath,
			remainingPkgImports,
			prunedImports,
			helperImportPaths,
			filePaths,
			overlays,
			helperPath,
		)
		if err != nil {
			return nil, err
		}
		res.PrunedGraph = prunedGraph
		res.Stats.PackagesPruned = prunedCount
	}

	res.SpecHash = computeSpecHash(entryPkgPath, opts, res.Stats, res.PrunedImports, filePaths, overlays, res.PrunedGraph)
	return res, nil
}

func hasEnabledTargetImport(files []*ast.File, opts Options) bool {
	if !opts.EnableFmt && !opts.EnableJSON && !opts.EnableBinary {
		return false
	}
	for _, f := range files {
		for _, ispec := range f.Imports {
			if ispec == nil || ispec.Path == nil {
				continue
			}
			p, err := strconv.Unquote(ispec.Path.Value)
			if err != nil {
				continue
			}
			if (p == pkgPathFmt && opts.EnableFmt) ||
				(p == pkgPathBinary && opts.EnableBinary) ||
				(p == pkgPathJSON && opts.EnableJSON) {
				return true
			}
		}
	}
	return false
}

func collectFilePaths(fset *token.FileSet, files []*ast.File) []string {
	paths := make([]string, len(files))
	for i, f := range files {
		if fset != nil && f != nil && f.Pos().IsValid() {
			if tf := fset.File(f.Pos()); tf != nil {
				paths[i] = tf.Name()
			}
		}
		if paths[i] == "" {
			paths[i] = fmt.Sprintf("file_%d.go", i)
		}
	}
	return paths
}

// cloneFiles isolates caller ASTs by formatting and reparsing into a fresh FileSet.
// This guarantees zero shared AST nodes, slices, or comments with caller inputs.
func cloneFiles(fset *token.FileSet, files []*ast.File) (*token.FileSet, []*ast.File, []string, error) {
	workFset := token.NewFileSet()
	if len(files) == 0 {
		return workFset, nil, nil, nil
	}
	srcFset := fset
	if srcFset == nil {
		srcFset = token.NewFileSet()
	}
	cloned := make([]*ast.File, len(files))
	paths := make([]string, len(files))
	var buf bytes.Buffer
	for i, f := range files {
		if f == nil {
			return nil, nil, nil, fmt.Errorf("nil ast.File at index %d", i)
		}
		fname := ""
		if fset != nil && f.Pos().IsValid() {
			if tf := fset.File(f.Pos()); tf != nil {
				fname = tf.Name()
			}
		}
		if fname == "" {
			fname = fmt.Sprintf("file_%d.go", i)
		}
		buf.Reset()
		if err := format.Node(&buf, srcFset, f); err != nil {
			return nil, nil, nil, fmt.Errorf("format %s: %w", fname, err)
		}
		parsed, err := parser.ParseFile(workFset, fname, buf.Bytes(), parser.ParseComments)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("reparse %s: %w", fname, err)
		}
		cloned[i] = parsed
		paths[i] = fname
	}
	return workFset, cloned, paths, nil
}

// primKind identifies provably predeclared primitive Go types.
type primKind uint8

const (
	primUnknown primKind = iota
	primString
	primBool
	primInt
	primInt8
	primInt16
	primInt32
	primInt64
	primUint
	primUint8
	primUint16
	primUint32
	primUint64
	primUintptr
	primUntypedString
	primUntypedBool
	primUntypedInt
)

func (k primKind) isString() bool {
	return k == primString || k == primUntypedString
}

func (k primKind) isBool() bool {
	return k == primBool || k == primUntypedBool
}

func (k primKind) isSignedInt() bool {
	switch k {
	case primInt, primInt8, primInt16, primInt32, primInt64, primUntypedInt:
		return true
	}
	return false
}

func (k primKind) isUnsignedInt() bool {
	switch k {
	case primUint, primUint8, primUint16, primUint32, primUint64, primUintptr:
		return true
	}
	return false
}

func (k primKind) isInt() bool {
	return k.isSignedInt() || k.isUnsignedInt()
}

func (k primKind) isFmtPrimitive() bool {
	return k.isString() || k.isBool() || k.isInt()
}

func (k primKind) defaultTyped() primKind {
	switch k {
	case primUntypedString:
		return primString
	case primUntypedBool:
		return primBool
	case primUntypedInt:
		return primInt
	default:
		return k
	}
}

var predeclaredPrims = map[string]primKind{
	"string":  primString,
	"bool":    primBool,
	"int":     primInt,
	"int8":    primInt8,
	"int16":   primInt16,
	"int32":   primInt32,
	"rune":    primInt32,
	"int64":   primInt64,
	"uint":    primUint,
	"uint8":   primUint8,
	"byte":    primUint8,
	"uint16":  primUint16,
	"uint32":  primUint32,
	"uint64":  primUint64,
	"uintptr": primUintptr,
}

func lookupPredeclaredPrim(name string) primKind {
	return predeclaredPrims[name]
}

// exprType represents a conservative statically proven type for an expression.
type exprType struct {
	prim       primKind
	structName string // Non-empty only for value of a package-local struct type
}

func unknownExprType() exprType { return exprType{} }

func primExprType(k primKind) exprType { return exprType{prim: k} }

func structExprType(name string) exprType { return exprType{structName: name} }

func (t exprType) isKnown() bool {
	return t.prim != primUnknown || t.structName != ""
}

type constInfo struct {
	typ exprType
	val constant.Value
}

type importBinding struct {
	localName string
	path      string
	spec      *ast.ImportSpec
}

type fileImportInfo struct {
	byLocal  map[string]string
	bindings []importBinding
	hasBlank map[string]bool
	hasDot   map[string]bool
	allPaths map[string]bool
}

type pkgContext struct {
	fset                *token.FileSet
	graph               *packages.Graph
	files               []*ast.File
	filePaths           []string
	opts                Options
	stats               Stats
	osAvailable         bool
	directStdoutAllowed bool
	pkgDecls            map[string]bool
	pkgVars             map[string]exprType
	pkgConsts           map[string]constInfo
	structTypes         map[string]*ast.StructType
	structDupes         map[string]bool
	structMethods       map[string]map[string]bool
	jsonSpecs           map[string]*JSONStructSpec
	jsonChecked         map[string]bool
	fileImports         []*fileImportInfo
	blockedPkgs         map[string]bool
	helpers             *helperSet
}

func newPkgContext(fset *token.FileSet, graph *packages.Graph, files []*ast.File, filePaths []string, opts Options) *pkgContext {
	return &pkgContext{
		fset:          fset,
		graph:         graph,
		files:         files,
		filePaths:     filePaths,
		opts:          opts,
		osAvailable:   graph == nil || findPkgNodeID(graph, pkgPathOS) != "",
		pkgDecls:      make(map[string]bool),
		pkgVars:       make(map[string]exprType),
		pkgConsts:     make(map[string]constInfo),
		structTypes:   make(map[string]*ast.StructType),
		structDupes:   make(map[string]bool),
		structMethods: make(map[string]map[string]bool),
		jsonSpecs:     make(map[string]*JSONStructSpec),
		jsonChecked:   make(map[string]bool),
		fileImports:   make([]*fileImportInfo, len(files)),
		blockedPkgs:   make(map[string]bool),
		helpers:       newHelperSet(),
	}
}

func (c *pkgContext) fileHasEligibleTarget(fileIdx int) bool {
	fi := c.fileImports[fileIdx]
	if fi == nil {
		return false
	}
	for _, b := range fi.bindings {
		if c.blockedPkgs[b.path] {
			continue
		}
		if (b.path == pkgPathFmt && c.opts.EnableFmt) ||
			(b.path == pkgPathBinary && c.opts.EnableBinary) ||
			(b.path == pkgPathJSON && c.opts.EnableJSON) {
			return true
		}
	}
	return false
}

func (c *pkgContext) canRewriteMore() bool {
	return c.opts.MaxRewrites <= 0 || c.stats.TotalRewrites() < c.opts.MaxRewrites
}

func (c *pkgContext) rewrittenTargets() map[string]bool {
	out := make(map[string]bool, 3)
	if c.stats.FmtCallsRewritten > 0 {
		out[pkgPathFmt] = true
	}
	if c.stats.BinaryCallsRewritten > 0 {
		out[pkgPathBinary] = true
	}
	if c.stats.JSONCallsRewritten > 0 {
		out[pkgPathJSON] = true
	}
	return out
}

func (c *pkgContext) pkgBuiltinShadowed(names ...string) bool {
	for _, n := range names {
		if c.pkgDecls[n] {
			return true
		}
	}
	return false
}

func (c *pkgContext) analyzePackage() {
	// Pass 1: Collect imports, top-level declarations, struct definitions, methods, and linkname blockers.
	for i, f := range c.files {
		fi := collectFileImports(f)
		c.fileImports[i] = fi
		for p := range fi.hasBlank {
			if isTargetPkg(p) {
				c.blockedPkgs[p] = true
			}
		}
		for p := range fi.hasDot {
			if isTargetPkg(p) {
				c.blockedPkgs[p] = true
			}
		}
		scanLinknameBlockers(f, c.blockedPkgs)

		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					if d.Name != nil && d.Name.Name != "_" && d.Name.Name != "init" {
						c.pkgDecls[d.Name.Name] = true
					}
				} else if recvName := receiverBaseTypeName(d.Recv); recvName != "" && d.Name != nil {
					if c.structMethods[recvName] == nil {
						c.structMethods[recvName] = make(map[string]bool)
					}
					c.structMethods[recvName][d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name == nil || s.Name.Name == "_" {
							continue
						}
						c.pkgDecls[s.Name.Name] = true
						if st, ok := s.Type.(*ast.StructType); ok && !s.Assign.IsValid() &&
							(s.TypeParams == nil || len(s.TypeParams.List) == 0) {
							if _, exists := c.structTypes[s.Name.Name]; exists {
								c.structDupes[s.Name.Name] = true
							} else {
								c.structTypes[s.Name.Name] = st
							}
						} else {
							c.structDupes[s.Name.Name] = true
						}
					case *ast.ValueSpec:
						for _, name := range s.Names {
							if name != nil && name.Name != "_" {
								c.pkgDecls[name.Name] = true
							}
						}
					}
				}
			}
		}
	}

	// Pass 2: Evaluate DirectStdout eligibility (only when opted in and no non-fmt
	// package imports "os", ensuring os.Stdout cannot be reassigned).
	c.directStdoutAllowed = c.opts.DirectStdout && !c.hasNonFmtOSImport()

	// Pass 3: Evaluate package-level constants (supporting cross-file references and iota).
	c.collectPkgConsts()

	// Pass 3: Resolve package-level variable types.
	rootScope := newRootScope(c)
	for _, f := range c.files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if vs.Type != nil {
					et := c.resolveTypeExpr(vs.Type, rootScope)
					for _, name := range vs.Names {
						if name != nil && name.Name != "_" {
							c.pkgVars[name.Name] = et
						}
					}
					continue
				}
				if len(vs.Names) == len(vs.Values) {
					for i, name := range vs.Names {
						if name == nil || name.Name == "_" {
							continue
						}
						et := c.inferExprType(vs.Values[i], rootScope)
						et.prim = et.prim.defaultTyped()
						c.pkgVars[name.Name] = et
					}
				}
			}
		}
	}
}

// hasNonFmtOSImport reports whether any entry file or any non-fmt node in the
// package graph imports "os" (or is "os" itself as a graph root).
func (c *pkgContext) hasNonFmtOSImport() bool {
	for _, fi := range c.fileImports {
		if fi != nil && fi.allPaths[pkgPathOS] {
			return true
		}
	}
	if c.graph == nil {
		return false
	}
	isOSNode := func(n *packages.GraphNode) bool {
		return n != nil && (n.ID == pkgPathOS || n.PkgPath == pkgPathOS)
	}
	isFmtNode := func(n *packages.GraphNode) bool {
		return n != nil && (n.ID == pkgPathFmt || n.PkgPath == pkgPathFmt)
	}
	for _, r := range c.graph.Roots {
		if isOSNode(r) {
			return true
		}
	}
	for _, n := range c.graph.Nodes {
		if n == nil || isFmtNode(n) {
			continue
		}
		for _, depID := range n.Imports {
			if depID == pkgPathOS || isOSNode(c.graph.Nodes[depID]) {
				return true
			}
		}
	}
	return false
}

func isTargetPkg(path string) bool {
	return path == pkgPathFmt || path == pkgPathBinary || path == pkgPathJSON
}

func collectFileImports(f *ast.File) *fileImportInfo {
	fi := &fileImportInfo{
		byLocal:  make(map[string]string),
		hasBlank: make(map[string]bool),
		hasDot:   make(map[string]bool),
		allPaths: make(map[string]bool),
	}
	for _, ispec := range f.Imports {
		if ispec == nil || ispec.Path == nil {
			continue
		}
		path, err := strconv.Unquote(ispec.Path.Value)
		if err != nil || path == "" {
			continue
		}
		fi.allPaths[path] = true
		if ispec.Name != nil {
			switch ispec.Name.Name {
			case "_":
				fi.hasBlank[path] = true
			case ".":
				fi.hasDot[path] = true
			default:
				local := ispec.Name.Name
				fi.byLocal[local] = path
				fi.bindings = append(fi.bindings, importBinding{localName: local, path: path, spec: ispec})
			}
		} else {
			local := defaultImportName(path)
			fi.byLocal[local] = path
			fi.bindings = append(fi.bindings, importBinding{localName: local, path: path, spec: ispec})
		}
	}
	return fi
}

func defaultImportName(importPath string) string {
	if idx := strings.LastIndexByte(importPath, '/'); idx >= 0 {
		return importPath[idx+1:]
	}
	return importPath
}

func scanLinknameBlockers(f *ast.File, blocked map[string]bool) {
	for _, cg := range f.Comments {
		for _, cm := range cg.List {
			txt := cm.Text
			if !strings.HasPrefix(txt, "//go:linkname ") && !strings.HasPrefix(txt, "//llgo:link ") {
				continue
			}
			fields := strings.Fields(txt)
			if len(fields) < 3 {
				continue
			}
			targetSym := fields[len(fields)-1]
			for _, p := range []string{pkgPathFmt, pkgPathBinary, pkgPathJSON} {
				if strings.HasPrefix(targetSym, p+".") {
					blocked[p] = true
				}
			}
		}
	}
}

func receiverBaseTypeName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	expr := recv.List[0].Type
	for {
		switch t := expr.(type) {
		case *ast.ParenExpr:
			expr = t.X
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			expr = t.X
		case *ast.IndexListExpr:
			expr = t.X
		case *ast.Ident:
			return t.Name
		default:
			return ""
		}
	}
}

// collectPkgConsts resolves package-level constant specs with cycle detection.
func (c *pkgContext) collectPkgConsts() {
	type rawConst struct {
		typeExpr ast.Expr
		valExpr  ast.Expr
		iotaVal  int64
	}
	raw := make(map[string]rawConst)
	for _, f := range c.files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			var prevType ast.Expr
			var prevVals []ast.Expr
			for idx, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				curType := vs.Type
				curVals := vs.Values
				if len(curVals) == 0 {
					curType = prevType
					curVals = prevVals
				} else {
					prevType = curType
					prevVals = curVals
				}
				if len(vs.Names) != len(curVals) {
					continue
				}
				for j, name := range vs.Names {
					if name == nil || name.Name == "_" {
						continue
					}
					raw[name.Name] = rawConst{
						typeExpr: curType,
						valExpr:  curVals[j],
						iotaVal:  int64(idx),
					}
				}
			}
		}
	}

	visiting := make(map[string]bool)
	resolved := make(map[string]bool)
	rootSc := newRootScope(c)

	var resolve func(name string) (constInfo, bool)
	resolve = func(name string) (constInfo, bool) {
		if resolved[name] {
			ci, ok := c.pkgConsts[name]
			return ci, ok && ci.val != nil
		}
		if visiting[name] {
			return constInfo{}, false
		}
		rc, ok := raw[name]
		if !ok {
			return constInfo{}, false
		}
		visiting[name] = true
		defer func() {
			delete(visiting, name)
			resolved[name] = true
		}()

		ci, ok := c.evalConstExpr(rc.valExpr, rootSc, rc.iotaVal, resolve)
		if !ok {
			return constInfo{}, false
		}
		if rc.typeExpr != nil {
			et := c.resolveTypeExpr(rc.typeExpr, rootSc)
			if !et.prim.isFmtPrimitive() {
				// Named constant type (e.g. `const x MyInt = 1`): do not treat as primitive.
				return constInfo{}, false
			}
			if !constMatchesPrim(ci.val, et.prim) {
				return constInfo{}, false
			}
			ci.typ = et
		}
		c.pkgConsts[name] = ci
		return ci, true
	}

	// Deterministic resolution order.
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		resolve(name)
	}
}

func constMatchesPrim(val constant.Value, pk primKind) bool {
	if val == nil {
		return false
	}
	switch {
	case pk.isString():
		return val.Kind() == constant.String
	case pk.isBool():
		return val.Kind() == constant.Bool
	case pk.isSignedInt():
		if val.Kind() != constant.Int {
			return false
		}
		_, ok := constant.Int64Val(val)
		return ok
	case pk.isUnsignedInt():
		if val.Kind() != constant.Int {
			return false
		}
		_, ok := constant.Uint64Val(val)
		return ok
	default:
		return false
	}
}

// scope tracks lexical shadowing, local variables, and local constants.
type scope struct {
	parent   *scope
	fileImp  *fileImportInfo
	pkgDecls map[string]bool
	vars     map[string]exprType
	consts   map[string]constInfo
	shadowed map[string]bool
}

func newRootScope(c *pkgContext) *scope {
	return &scope{
		pkgDecls: c.pkgDecls,
	}
}

func newFileScope(c *pkgContext, fi *fileImportInfo) *scope {
	return &scope{
		parent:   newRootScope(c),
		fileImp:  fi,
		pkgDecls: c.pkgDecls,
	}
}

func (s *scope) push() *scope {
	return &scope{
		parent:   s,
		fileImp:  s.fileImp,
		pkgDecls: s.pkgDecls,
	}
}

func (s *scope) defineVar(name string, et exprType) {
	if name == "" || name == "_" {
		return
	}
	if s.vars == nil {
		s.vars = make(map[string]exprType)
	}
	if s.shadowed == nil {
		s.shadowed = make(map[string]bool)
	}
	s.vars[name] = et
	s.shadowed[name] = true
	if s.consts != nil {
		delete(s.consts, name)
	}
}

func (s *scope) defineConst(name string, ci constInfo) {
	if name == "" || name == "_" {
		return
	}
	if s.consts == nil {
		s.consts = make(map[string]constInfo)
	}
	if s.shadowed == nil {
		s.shadowed = make(map[string]bool)
	}
	s.consts[name] = ci
	s.shadowed[name] = true
	if s.vars != nil {
		delete(s.vars, name)
	}
}

func (s *scope) defineShadow(name string) {
	if name == "" || name == "_" {
		return
	}
	if s.shadowed == nil {
		s.shadowed = make(map[string]bool)
	}
	s.shadowed[name] = true
	if s.vars != nil {
		delete(s.vars, name)
	}
	if s.consts != nil {
		delete(s.consts, name)
	}
}

func (s *scope) isDeclaredInCurrentBlock(name string) bool {
	return s.shadowed != nil && s.shadowed[name]
}

// isShadowed reports whether name is bound in any local or package scope.
func (s *scope) isShadowed(name string) bool {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.shadowed != nil && cur.shadowed[name] {
			return true
		}
	}
	return s.pkgDecls != nil && s.pkgDecls[name]
}

// resolveImportPath returns the imported package path if ident refers to an
// unshadowed file-scope import.
func (s *scope) resolveImportPath(ident string) (string, bool) {
	if s.fileImp == nil || s.isShadowed(ident) {
		return "", false
	}
	p, ok := s.fileImp.byLocal[ident]
	return p, ok
}

// lookupVar returns the statically known type of a local or package variable.
func (s *scope) lookupVar(c *pkgContext, name string) (exprType, bool) {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.shadowed != nil && cur.shadowed[name] {
			if cur.vars != nil {
				if et, ok := cur.vars[name]; ok {
					return et, true
				}
			}
			// Shadowed by a const, type, or unknown local binding.
			return unknownExprType(), true
		}
	}
	if et, ok := c.pkgVars[name]; ok {
		return et, true
	}
	return unknownExprType(), false
}

// lookupConst returns the statically known constant value of a local or package const.
func (s *scope) lookupConst(c *pkgContext, name string) (constInfo, bool) {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.shadowed != nil && cur.shadowed[name] {
			if cur.consts != nil {
				if ci, ok := cur.consts[name]; ok && ci.val != nil {
					return ci, true
				}
			}
			return constInfo{}, false
		}
	}
	if ci, ok := c.pkgConsts[name]; ok && ci.val != nil {
		return ci, true
	}
	return constInfo{}, false
}

func (c *pkgContext) resolveTypeExpr(expr ast.Expr, sc *scope) exprType {
	id, ok := expr.(*ast.Ident)
	if !ok || id == nil {
		return unknownExprType()
	}
	if pk := lookupPredeclaredPrim(id.Name); pk != primUnknown {
		if sc.isShadowed(id.Name) {
			return unknownExprType()
		}
		return primExprType(pk)
	}
	// Check if id names an unshadowed package-local struct type.
	if !c.structDupes[id.Name] {
		if _, ok := c.structTypes[id.Name]; ok {
			// Verify no inner local declaration shadows the package-level struct name.
			for cur := sc; cur != nil; cur = cur.parent {
				if cur.shadowed != nil && cur.shadowed[id.Name] {
					return unknownExprType()
				}
			}
			return structExprType(id.Name)
		}
	}
	return unknownExprType()
}

func (c *pkgContext) evalConstExpr(
	expr ast.Expr,
	sc *scope,
	iotaVal int64,
	pkgConstLookup func(string) (constInfo, bool),
) (constInfo, bool) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return c.evalConstExpr(e.X, sc, iotaVal, pkgConstLookup)
	case *ast.BasicLit:
		switch e.Kind {
		case token.STRING:
			s, err := strconv.Unquote(e.Value)
			if err != nil {
				return constInfo{}, false
			}
			return constInfo{typ: primExprType(primUntypedString), val: constant.MakeString(s)}, true
		case token.INT:
			v := constant.MakeFromLiteral(e.Value, token.INT, 0)
			if v.Kind() != constant.Int {
				return constInfo{}, false
			}
			return constInfo{typ: primExprType(primUntypedInt), val: v}, true
		case token.CHAR:
			v := constant.MakeFromLiteral(e.Value, token.CHAR, 0)
			if v.Kind() != constant.Int {
				return constInfo{}, false
			}
			return constInfo{typ: primExprType(primInt32), val: v}, true
		default:
			return constInfo{}, false
		}
	case *ast.Ident:
		if e.Name == "true" && !sc.isShadowed("true") {
			return constInfo{typ: primExprType(primUntypedBool), val: constant.MakeBool(true)}, true
		}
		if e.Name == "false" && !sc.isShadowed("false") {
			return constInfo{typ: primExprType(primUntypedBool), val: constant.MakeBool(false)}, true
		}
		if e.Name == "iota" && iotaVal >= 0 && !sc.isShadowed("iota") {
			return constInfo{typ: primExprType(primUntypedInt), val: constant.MakeInt64(iotaVal)}, true
		}
		if ci, ok := sc.lookupConst(c, e.Name); ok {
			return ci, true
		}
		if pkgConstLookup != nil && !sc.isLocalShadowed(e.Name) {
			if ci, ok := pkgConstLookup(e.Name); ok {
				return ci, true
			}
		}
		return constInfo{}, false
	case *ast.UnaryExpr:
		sub, ok := c.evalConstExpr(e.X, sc, iotaVal, pkgConstLookup)
		if !ok {
			return constInfo{}, false
		}
		switch e.Op {
		case token.ADD, token.SUB:
			if sub.val.Kind() != constant.Int {
				return constInfo{}, false
			}
			res := constant.UnaryOp(e.Op, sub.val, 0)
			if res.Kind() != constant.Int {
				return constInfo{}, false
			}
			if sub.typ.prim != primUntypedInt && !constMatchesPrim(res, sub.typ.prim) {
				return constInfo{}, false
			}
			return constInfo{typ: sub.typ, val: res}, true
		case token.NOT:
			if sub.val.Kind() != constant.Bool {
				return constInfo{}, false
			}
			return constInfo{typ: sub.typ, val: constant.UnaryOp(token.NOT, sub.val, 0)}, true
		default:
			return constInfo{}, false
		}
	case *ast.BinaryExpr:
		lhs, okL := c.evalConstExpr(e.X, sc, iotaVal, pkgConstLookup)
		rhs, okR := c.evalConstExpr(e.Y, sc, iotaVal, pkgConstLookup)
		if !okL || !okR {
			return constInfo{}, false
		}
		if e.Op == token.ADD && lhs.val.Kind() == constant.String && rhs.val.Kind() == constant.String {
			res := constant.BinaryOp(lhs.val, token.ADD, rhs.val)
			typ := primExprType(primUntypedString)
			if lhs.typ.prim == primString || rhs.typ.prim == primString {
				typ = primExprType(primString)
			}
			return constInfo{typ: typ, val: res}, true
		}
		if lhs.val.Kind() == constant.Int && rhs.val.Kind() == constant.Int {
			switch e.Op {
			case token.ADD, token.SUB, token.MUL:
				res := constant.BinaryOp(lhs.val, e.Op, rhs.val)
				typ, ok := combineIntConstTypes(lhs.typ.prim, rhs.typ.prim)
				if !ok {
					return constInfo{}, false
				}
				if typ != primUntypedInt && !constMatchesPrim(res, typ) {
					return constInfo{}, false
				}
				return constInfo{typ: primExprType(typ), val: res}, true
			case token.QUO, token.REM:
				if constant.Sign(rhs.val) == 0 {
					return constInfo{}, false
				}
				if e.Op == token.QUO {
					// Go integer division truncates toward zero.
					l64, ok1 := constant.Int64Val(lhs.val)
					r64, ok2 := constant.Int64Val(rhs.val)
					if !ok1 || !ok2 || (l64 == -1<<63 && r64 == -1) {
						return constInfo{}, false
					}
					typ, ok := combineIntConstTypes(lhs.typ.prim, rhs.typ.prim)
					if !ok {
						return constInfo{}, false
					}
					return constInfo{typ: primExprType(typ), val: constant.MakeInt64(l64 / r64)}, true
				}
				res := constant.BinaryOp(lhs.val, token.REM, rhs.val)
				typ, ok := combineIntConstTypes(lhs.typ.prim, rhs.typ.prim)
				if !ok {
					return constInfo{}, false
				}
				return constInfo{typ: primExprType(typ), val: res}, true
			case token.SHL, token.SHR:
				shift, ok := constant.Uint64Val(rhs.val)
				if !ok || shift > 63 {
					return constInfo{}, false
				}
				res := constant.Shift(lhs.val, e.Op, uint(shift))
				if lhs.typ.prim != primUntypedInt && !constMatchesPrim(res, lhs.typ.prim) {
					return constInfo{}, false
				}
				return constInfo{typ: lhs.typ, val: res}, true
			}
		}
		return constInfo{}, false
	case *ast.CallExpr:
		// Recognize constant predeclared primitive conversions such as uint64(42) or string("a").
		if len(e.Args) == 1 && !e.Ellipsis.IsValid() {
			if id, ok := e.Fun.(*ast.Ident); ok {
				pk := lookupPredeclaredPrim(id.Name)
				if pk != primUnknown && !sc.isShadowed(id.Name) {
					arg, ok := c.evalConstExpr(e.Args[0], sc, iotaVal, pkgConstLookup)
					if ok && constMatchesPrim(arg.val, pk) {
						return constInfo{typ: primExprType(pk), val: arg.val}, true
					}
				}
			}
		}
		return constInfo{}, false
	default:
		return constInfo{}, false
	}
}

func (s *scope) isLocalShadowed(name string) bool {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.shadowed != nil && cur.shadowed[name] {
			return true
		}
	}
	return false
}

func combineIntConstTypes(a, b primKind) (primKind, bool) {
	if a == primUntypedInt {
		return b, b.isInt()
	}
	if b == primUntypedInt {
		return a, a.isInt()
	}
	if a == b && a.isInt() {
		return a, true
	}
	return primUnknown, false
}

// inferExprType conservatively proves the Go type of expr if it is a
// predeclared primitive or package-local struct value.
func (c *pkgContext) inferExprType(expr ast.Expr, sc *scope) exprType {
	if ci, ok := c.evalConstExpr(expr, sc, -1, nil); ok {
		return ci.typ
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return c.inferExprType(e.X, sc)
	case *ast.Ident:
		if et, ok := sc.lookupVar(c, e.Name); ok {
			return et
		}
		return unknownExprType()
	case *ast.CompositeLit:
		if e.Type != nil {
			et := c.resolveTypeExpr(e.Type, sc)
			if et.structName != "" {
				return et
			}
		}
		return unknownExprType()
	case *ast.SelectorExpr:
		// Allow accessing a primitive field on a provably local struct value.
		base := c.inferExprType(e.X, sc)
		if base.structName != "" && !c.structDupes[base.structName] {
			if st := c.structTypes[base.structName]; st != nil && st.Fields != nil {
				for _, fld := range st.Fields.List {
					for _, n := range fld.Names {
						if n != nil && n.Name == e.Sel.Name {
							return c.resolveTypeExpr(fld.Type, newRootScope(c))
						}
					}
				}
			}
		}
		return unknownExprType()
	case *ast.UnaryExpr:
		switch e.Op {
		case token.NOT:
			if c.inferExprType(e.X, sc).prim.isBool() {
				return primExprType(primBool)
			}
		case token.ADD, token.SUB, token.XOR:
			sub := c.inferExprType(e.X, sc)
			if sub.prim.isInt() {
				return primExprType(sub.prim.defaultTyped())
			}
		}
		return unknownExprType()
	case *ast.BinaryExpr:
		switch e.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			return primExprType(primBool)
		case token.LAND, token.LOR:
			if c.inferExprType(e.X, sc).prim.isBool() && c.inferExprType(e.Y, sc).prim.isBool() {
				return primExprType(primBool)
			}
		case token.ADD:
			lt := c.inferExprType(e.X, sc)
			rt := c.inferExprType(e.Y, sc)
			if lt.prim.isString() && rt.prim.isString() {
				return primExprType(primString)
			}
			if typ, ok := combineIntConstTypes(lt.prim, rt.prim); ok {
				return primExprType(typ.defaultTyped())
			}
		case token.SUB, token.MUL, token.QUO, token.REM, token.AND, token.OR, token.XOR, token.AND_NOT:
			lt := c.inferExprType(e.X, sc)
			rt := c.inferExprType(e.Y, sc)
			if typ, ok := combineIntConstTypes(lt.prim, rt.prim); ok {
				return primExprType(typ.defaultTyped())
			}
		case token.SHL, token.SHR:
			lt := c.inferExprType(e.X, sc)
			if lt.prim.isInt() {
				return primExprType(lt.prim.defaultTyped())
			}
		}
		return unknownExprType()
	case *ast.IndexExpr:
		if c.inferExprType(e.X, sc).prim.isString() {
			return primExprType(primUint8)
		}
		return unknownExprType()
	case *ast.SliceExpr:
		if c.inferExprType(e.X, sc).prim.isString() {
			return primExprType(primString)
		}
		return unknownExprType()
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && !e.Ellipsis.IsValid() {
			if (id.Name == "len" || id.Name == "cap") && len(e.Args) == 1 && !sc.isShadowed(id.Name) {
				return primExprType(primInt)
			}
			if pk := lookupPredeclaredPrim(id.Name); pk != primUnknown && len(e.Args) == 1 && !sc.isShadowed(id.Name) {
				return primExprType(pk)
			}
			// Recognize previously synthesized binary/fmt helpers for nested calls.
			if rt, ok := c.helpers.returnType(id.Name); ok {
				return rt
			}
		}
		return unknownExprType()
	default:
		return unknownExprType()
	}
}

// rewriteFile performs a scope-aware, bottom-up rewrite pass over a cloned AST file.
func (c *pkgContext) rewriteFile(fileIdx int, f *ast.File) {
	sc := newFileScope(c, c.fileImports[fileIdx])
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			c.rewriteFuncDecl(d, sc)
		case *ast.GenDecl:
			c.rewriteGenDecl(d, sc, true)
		}
	}
}

func (c *pkgContext) rewriteFuncDecl(fn *ast.FuncDecl, sc *scope) {
	if fn.Body == nil {
		return
	}
	fsc := sc.push()
	bindTypeParamNames(fn.Recv, fsc)
	if fn.Type != nil && fn.Type.TypeParams != nil {
		for _, field := range fn.Type.TypeParams.List {
			for _, name := range field.Names {
				if name != nil && name.Name != "_" {
					fsc.defineShadow(name.Name)
				}
			}
		}
	}
	// Resolve receiver, parameter, and result types in the outer/type-param scope
	// before binding their local names so signatures like func(fmt int, s fmt.Stringer)
	// resolve consistently with Go scoping rules.
	var bindings []struct {
		name string
		et   exprType
	}
	collectFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			et := c.resolveTypeExpr(field.Type, fsc)
			for _, name := range field.Names {
				if name != nil && name.Name != "_" {
					bindings = append(bindings, struct {
						name string
						et   exprType
					}{name: name.Name, et: et})
				}
			}
		}
	}
	collectFields(fn.Recv)
	if fn.Type != nil {
		collectFields(fn.Type.Params)
		collectFields(fn.Type.Results)
	}
	for _, b := range bindings {
		fsc.defineVar(b.name, b.et)
	}
	c.rewriteBlockStmts(fn.Body, fsc)
}

func bindTypeParamNames(recv *ast.FieldList, sc *scope) {
	if recv == nil || len(recv.List) == 0 {
		return
	}
	expr := recv.List[0].Type
	for {
		switch t := expr.(type) {
		case *ast.ParenExpr:
			expr = t.X
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			if id, ok := t.Index.(*ast.Ident); ok && id.Name != "_" {
				sc.defineShadow(id.Name)
			}
			return
		case *ast.IndexListExpr:
			for _, idx := range t.Indices {
				if id, ok := idx.(*ast.Ident); ok && id.Name != "_" {
					sc.defineShadow(id.Name)
				}
			}
			return
		default:
			return
		}
	}
}

func (c *pkgContext) bindFieldList(fl *ast.FieldList, sc *scope) {
	if fl == nil {
		return
	}
	var bindings []struct {
		name string
		et   exprType
	}
	for _, field := range fl.List {
		et := c.resolveTypeExpr(field.Type, sc)
		for _, name := range field.Names {
			if name != nil && name.Name != "_" {
				bindings = append(bindings, struct {
					name string
					et   exprType
				}{name: name.Name, et: et})
			}
		}
	}
	for _, b := range bindings {
		sc.defineVar(b.name, b.et)
	}
}

func (c *pkgContext) rewriteGenDecl(gd *ast.GenDecl, sc *scope, topLevel bool) {
	switch gd.Tok {
	case token.VAR:
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, val := range vs.Values {
				vs.Values[i] = c.rewriteExpr(val, sc, callCtxExpr, false)
			}
			if !topLevel {
				if vs.Type != nil {
					et := c.resolveTypeExpr(vs.Type, sc)
					for _, name := range vs.Names {
						sc.defineVar(name.Name, et)
					}
				} else if len(vs.Names) == len(vs.Values) {
					for i, name := range vs.Names {
						et := c.inferExprType(vs.Values[i], sc)
						et.prim = et.prim.defaultTyped()
						sc.defineVar(name.Name, et)
					}
				} else {
					for _, name := range vs.Names {
						sc.defineVar(name.Name, unknownExprType())
					}
				}
			}
		}
	case token.CONST:
		if topLevel {
			return
		}
		var prevType ast.Expr
		var prevVals []ast.Expr
		for idx, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			curType := vs.Type
			curVals := vs.Values
			if len(curVals) == 0 {
				curType = prevType
				curVals = prevVals
			} else {
				prevType = curType
				prevVals = curVals
			}
			for j, name := range vs.Names {
				if name == nil || name.Name == "_" {
					continue
				}
				if j < len(curVals) {
					if ci, ok := c.evalConstExpr(curVals[j], sc, int64(idx), nil); ok {
						if curType != nil {
							et := c.resolveTypeExpr(curType, sc)
							if et.prim.isFmtPrimitive() && constMatchesPrim(ci.val, et.prim) {
								ci.typ = et
								sc.defineConst(name.Name, ci)
								continue
							}
						} else {
							sc.defineConst(name.Name, ci)
							continue
						}
					}
				}
				sc.defineShadow(name.Name)
			}
		}
	case token.TYPE:
		if !topLevel {
			for _, spec := range gd.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil {
					sc.defineShadow(ts.Name.Name)
				}
			}
		}
	}
}

func (c *pkgContext) rewriteBlockStmts(block *ast.BlockStmt, sc *scope) {
	if block == nil {
		return
	}
	for _, stmt := range block.List {
		c.rewriteStmt(stmt, sc)
	}
}

func (c *pkgContext) rewriteStmt(stmt ast.Stmt, sc *scope) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		c.rewriteBlockStmts(s, sc.push())
	case *ast.DeclStmt:
		if gd, ok := s.Decl.(*ast.GenDecl); ok {
			c.rewriteGenDecl(gd, sc, false)
		}
	case *ast.ExprStmt:
		s.X = c.rewriteExpr(s.X, sc, callCtxExprStmt, false)
	case *ast.AssignStmt:
		for i, rhs := range s.Rhs {
			s.Rhs[i] = c.rewriteExpr(rhs, sc, callCtxExpr, false)
		}
		if s.Tok == token.DEFINE {
			if len(s.Lhs) == len(s.Rhs) {
				for i, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						if !sc.isDeclaredInCurrentBlock(id.Name) {
							et := c.inferExprType(s.Rhs[i], sc)
							et.prim = et.prim.defaultTyped()
							sc.defineVar(id.Name, et)
						}
					}
				}
			} else if len(s.Rhs) == 1 {
				rets := c.inferMultiReturnTypes(s.Rhs[0])
				for i, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						if !sc.isDeclaredInCurrentBlock(id.Name) {
							et := unknownExprType()
							if i < len(rets) {
								et = rets[i]
								et.prim = et.prim.defaultTyped()
							}
							sc.defineVar(id.Name, et)
						}
					}
				}
			} else {
				for _, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						if !sc.isDeclaredInCurrentBlock(id.Name) {
							sc.defineVar(id.Name, unknownExprType())
						}
					}
				}
			}
		} else {
			for i, lhs := range s.Lhs {
				s.Lhs[i] = c.rewriteExpr(lhs, sc, callCtxExpr, false)
			}
		}
	case *ast.ReturnStmt:
		for i, r := range s.Results {
			s.Results[i] = c.rewriteExpr(r, sc, callCtxExpr, false)
		}
	case *ast.GoStmt:
		if s.Call != nil {
			if repl := c.rewriteExpr(s.Call, sc, callCtxGoDefer, false); repl != nil {
				if call, ok := repl.(*ast.CallExpr); ok {
					s.Call = call
				}
			}
		}
	case *ast.DeferStmt:
		if s.Call != nil {
			if repl := c.rewriteExpr(s.Call, sc, callCtxGoDefer, false); repl != nil {
				if call, ok := repl.(*ast.CallExpr); ok {
					s.Call = call
				}
			}
		}
	case *ast.SendStmt:
		s.Chan = c.rewriteExpr(s.Chan, sc, callCtxExpr, false)
		s.Value = c.rewriteExpr(s.Value, sc, callCtxExpr, false)
	case *ast.IncDecStmt:
		s.X = c.rewriteExpr(s.X, sc, callCtxExpr, false)
	case *ast.LabeledStmt:
		c.rewriteStmt(s.Stmt, sc)
	case *ast.IfStmt:
		isc := sc.push()
		c.rewriteStmt(s.Init, isc)
		s.Cond = c.rewriteExpr(s.Cond, isc, callCtxExpr, false)
		c.rewriteBlockStmts(s.Body, isc.push())
		if s.Else != nil {
			c.rewriteStmt(s.Else, isc)
		}
	case *ast.ForStmt:
		fsc := sc.push()
		c.rewriteStmt(s.Init, fsc)
		s.Cond = c.rewriteExpr(s.Cond, fsc, callCtxExpr, false)
		c.rewriteStmt(s.Post, fsc)
		c.rewriteBlockStmts(s.Body, fsc.push())
	case *ast.RangeStmt:
		rsc := sc.push()
		s.X = c.rewriteExpr(s.X, rsc, callCtxExpr, false)
		if s.Tok == token.DEFINE {
			if id, ok := s.Key.(*ast.Ident); ok && id.Name != "_" {
				rsc.defineVar(id.Name, unknownExprType())
			}
			if id, ok := s.Value.(*ast.Ident); ok && id.Name != "_" {
				rsc.defineVar(id.Name, unknownExprType())
			}
		} else {
			s.Key = c.rewriteExpr(s.Key, rsc, callCtxExpr, false)
			s.Value = c.rewriteExpr(s.Value, rsc, callCtxExpr, false)
		}
		c.rewriteBlockStmts(s.Body, rsc.push())
	case *ast.SwitchStmt:
		ssc := sc.push()
		c.rewriteStmt(s.Init, ssc)
		s.Tag = c.rewriteExpr(s.Tag, ssc, callCtxExpr, false)
		if s.Body != nil {
			for _, clause := range s.Body.List {
				cc, ok := clause.(*ast.CaseClause)
				if !ok {
					continue
				}
				for i, e := range cc.List {
					cc.List[i] = c.rewriteExpr(e, ssc, callCtxExpr, false)
				}
				csc := ssc.push()
				for _, st := range cc.Body {
					c.rewriteStmt(st, csc)
				}
			}
		}
	case *ast.TypeSwitchStmt:
		tsc := sc.push()
		c.rewriteStmt(s.Init, tsc)
		switch a := s.Assign.(type) {
		case *ast.AssignStmt:
			for i, rhs := range a.Rhs {
				a.Rhs[i] = c.rewriteExpr(rhs, tsc, callCtxExpr, false)
			}
			if a.Tok == token.DEFINE {
				for _, lhs := range a.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" {
						tsc.defineVar(id.Name, unknownExprType())
					}
				}
			}
		case *ast.ExprStmt:
			a.X = c.rewriteExpr(a.X, tsc, callCtxExpr, false)
		}
		if s.Body != nil {
			for _, clause := range s.Body.List {
				cc, ok := clause.(*ast.CaseClause)
				if !ok {
					continue
				}
				csc := tsc.push()
				for _, st := range cc.Body {
					c.rewriteStmt(st, csc)
				}
			}
		}
	case *ast.SelectStmt:
		if s.Body != nil {
			for _, clause := range s.Body.List {
				cc, ok := clause.(*ast.CommClause)
				if !ok {
					continue
				}
				csc := sc.push()
				c.rewriteStmt(cc.Comm, csc)
				for _, st := range cc.Body {
					c.rewriteStmt(st, csc)
				}
			}
		}
	}
}

type callSiteContext uint8

const (
	callCtxExpr callSiteContext = iota
	callCtxExprStmt
	callCtxGoDefer
)

// rewriteExpr rewrites child expressions bottom-up and then attempts to
// specialize CallExprs. When needsParen is true, a BinaryExpr replacement is
// parenthesized to preserve operator precedence.
func (c *pkgContext) rewriteExpr(expr ast.Expr, sc *scope, callCtx callSiteContext, needsParen bool) ast.Expr {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, false)
		return e
	case *ast.UnaryExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		return e
	case *ast.BinaryExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		e.Y = c.rewriteExpr(e.Y, sc, callCtxExpr, true)
		return e
	case *ast.StarExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		return e
	case *ast.SelectorExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		return e
	case *ast.IndexExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		e.Index = c.rewriteExpr(e.Index, sc, callCtxExpr, false)
		return e
	case *ast.IndexListExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		for i, idx := range e.Indices {
			e.Indices[i] = c.rewriteExpr(idx, sc, callCtxExpr, false)
		}
		return e
	case *ast.SliceExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		e.Low = c.rewriteExpr(e.Low, sc, callCtxExpr, false)
		e.High = c.rewriteExpr(e.High, sc, callCtxExpr, false)
		e.Max = c.rewriteExpr(e.Max, sc, callCtxExpr, false)
		return e
	case *ast.TypeAssertExpr:
		e.X = c.rewriteExpr(e.X, sc, callCtxExpr, true)
		return e
	case *ast.KeyValueExpr:
		e.Key = c.rewriteExpr(e.Key, sc, callCtxExpr, false)
		e.Value = c.rewriteExpr(e.Value, sc, callCtxExpr, false)
		return e
	case *ast.CompositeLit:
		for i, elt := range e.Elts {
			e.Elts[i] = c.rewriteExpr(elt, sc, callCtxExpr, false)
		}
		return e
	case *ast.FuncLit:
		fsc := sc.push()
		if e.Type != nil {
			c.bindFieldList(e.Type.Params, fsc)
			c.bindFieldList(e.Type.Results, fsc)
		}
		c.rewriteBlockStmts(e.Body, fsc)
		return e
	case *ast.CallExpr:
		// First rewrite arguments bottom-up (supporting nested specialized calls).
		for i, arg := range e.Args {
			e.Args[i] = c.rewriteExpr(arg, sc, callCtxExpr, false)
		}
		// Try specializing this call before recursing into e.Fun.
		if c.canRewriteMore() {
			if repl, ok := c.tryRewriteCall(e, sc, callCtx); ok {
				if needsParen {
					if _, isBin := repl.(*ast.BinaryExpr); isBin {
						return &ast.ParenExpr{X: repl}
					}
				}
				return repl
			}
		}
		e.Fun = c.rewriteExpr(e.Fun, sc, callCtxExpr, true)
		return e
	default:
		return expr
	}
}

func (c *pkgContext) tryRewriteCall(call *ast.CallExpr, sc *scope, callCtx callSiteContext) (ast.Expr, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return nil, false
	}

	// Direct package call: pkg.Func(...)
	if pkgIdent, ok := sel.X.(*ast.Ident); ok {
		pkgPath, ok := sc.resolveImportPath(pkgIdent.Name)
		if !ok || c.blockedPkgs[pkgPath] {
			return nil, false
		}
		switch pkgPath {
		case pkgPathFmt:
			if c.opts.EnableFmt {
				if repl, ok := c.tryRewriteFmtCall(call, sc, sel.Sel.Name, callCtx); ok {
					c.stats.FmtCallsRewritten++
					return repl, true
				}
			}
		case pkgPathJSON:
			if c.opts.EnableJSON {
				if repl, ok := c.tryRewriteJSONCall(call, sc, sel.Sel.Name); ok {
					c.stats.JSONCallsRewritten++
					return repl, true
				}
			}
		}
		return nil, false
	}

	// Chained package selector call: binary.LittleEndian.Uint32(...)
	if outerSel, ok := sel.X.(*ast.SelectorExpr); ok && outerSel.Sel != nil {
		if pkgIdent, ok := outerSel.X.(*ast.Ident); ok {
			pkgPath, ok := sc.resolveImportPath(pkgIdent.Name)
			if !ok || c.blockedPkgs[pkgPath] {
				return nil, false
			}
			if pkgPath == pkgPathBinary && c.opts.EnableBinary {
				if repl, ok := c.tryRewriteBinaryCall(call, sc, outerSel.Sel.Name, sel.Sel.Name); ok {
					c.stats.BinaryCallsRewritten++
					return repl, true
				}
			}
		}
	}

	return nil, false
}

// helperEntry holds one synthesized Go helper function.
type helperEntry struct {
	name     string
	src      string
	retTypes []exprType
}

// helperImport holds one import required by the synthesized helper file.
type helperImport struct {
	alias string
	path  string
}

// helperSet stores synthesized helpers and imports in deterministic sorted order.
type helperSet struct {
	entries map[string]helperEntry
	imports map[string]helperImport
}

func newHelperSet() *helperSet {
	return &helperSet{
		entries: make(map[string]helperEntry),
		imports: make(map[string]helperImport),
	}
}

func (h *helperSet) add(name, src string, retTypes ...exprType) {
	if _, exists := h.entries[name]; !exists {
		h.entries[name] = helperEntry{name: name, src: src, retTypes: slices.Clone(retTypes)}
	}
}

func (h *helperSet) addImport(alias, path string) {
	key := path + "\x00" + alias
	if _, exists := h.imports[key]; !exists {
		h.imports[key] = helperImport{alias: alias, path: path}
	}
}

func (h *helperSet) sortedImports() []helperImport {
	keys := make([]string, 0, len(h.imports))
	for k := range h.imports {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]helperImport, len(keys))
	for i, k := range keys {
		out[i] = h.imports[k]
	}
	return out
}

func (h *helperSet) importPaths() []string {
	seen := make(map[string]bool, len(h.imports))
	out := make([]string, 0, len(h.imports))
	for _, imp := range h.imports {
		if !seen[imp.path] {
			seen[imp.path] = true
			out = append(out, imp.path)
		}
	}
	slices.Sort(out)
	return out
}

func (h *helperSet) hasAny() bool {
	return len(h.entries) > 0
}

func (h *helperSet) returnType(name string) (exprType, bool) {
	e, ok := h.entries[name]
	if !ok || len(e.retTypes) != 1 || !e.retTypes[0].isKnown() {
		return unknownExprType(), false
	}
	return e.retTypes[0], true
}

func (h *helperSet) returnTypes(name string) []exprType {
	e, ok := h.entries[name]
	if !ok {
		return nil
	}
	return e.retTypes
}

func (c *pkgContext) inferMultiReturnTypes(expr ast.Expr) []exprType {
	call, ok := expr.(*ast.CallExpr)
	if !ok || call.Ellipsis.IsValid() {
		return nil
	}
	id, ok := call.Fun.(*ast.Ident)
	if !ok {
		return nil
	}
	return c.helpers.returnTypes(id.Name)
}

func (h *helperSet) sortedEntries() []helperEntry {
	keys := make([]string, 0, len(h.entries))
	for k := range h.entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]helperEntry, len(keys))
	for i, k := range keys {
		out[i] = h.entries[k]
	}
	return out
}

func computeSpecHash(
	entryPkgPath string,
	opts Options,
	stats Stats,
	prunedImports []string,
	filePaths []string,
	overlays map[string][]byte,
	prunedGraph *packages.Graph,
) [32]byte {
	h := sha256.New()
	var nbuf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(nbuf[:], v)
		h.Write(nbuf[:])
	}
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		h.Write([]byte(s))
	}
	writeBool := func(b bool) {
		if b {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}

	h.Write([]byte(specHashDomain))
	writeStr(entryPkgPath)
	writeBool(opts.EnableFmt)
	writeBool(opts.EnableJSON)
	writeBool(opts.EnableBinary)
	writeBool(opts.DirectStdout)
	writeU64(uint64(opts.MaxRewrites))
	if opts.Target != nil {
		writeBool(true)
		writeStr(opts.Target.Name)
		writeStr(opts.Target.GOOS)
		writeStr(opts.Target.GOARCH)
		writeStr(opts.Target.Triple)
		writeStr(opts.Target.GC)
		writeStr(opts.Target.Scheduler)
		writeU64(uint64(opts.Target.PtrSize()))
		writeU64(uint64(opts.Target.WordSize()))
	} else {
		writeBool(false)
	}

	writeU64(uint64(stats.FmtCallsRewritten))
	writeU64(uint64(stats.JSONCallsRewritten))
	writeU64(uint64(stats.BinaryCallsRewritten))
	writeU64(uint64(stats.PackagesPruned))

	sortedPruned := slices.Clone(prunedImports)
	slices.Sort(sortedPruned)
	writeU64(uint64(len(sortedPruned)))
	for _, imp := range sortedPruned {
		writeStr(imp)
	}

	sortedPaths := slices.Clone(filePaths)
	slices.Sort(sortedPaths)
	writeU64(uint64(len(sortedPaths)))
	for _, p := range sortedPaths {
		writeStr(p)
		data := overlays[p]
		writeU64(uint64(len(data)))
		h.Write(data)
	}

	if prunedGraph != nil {
		writeBool(true)
		nodeIDs := make([]string, 0, len(prunedGraph.Nodes))
		for id := range prunedGraph.Nodes {
			nodeIDs = append(nodeIDs, id)
		}
		slices.Sort(nodeIDs)
		writeU64(uint64(len(nodeIDs)))
		for _, id := range nodeIDs {
			writeStr(id)
			if n := prunedGraph.Nodes[id]; n != nil {
				imps := slices.Clone(n.Imports)
				slices.Sort(imps)
				writeU64(uint64(len(imps)))
				for _, imp := range imps {
					writeStr(imp)
				}
			}
		}
	} else {
		writeBool(false)
	}

	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}
