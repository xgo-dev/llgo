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
	"go/format"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

const (
	pkgPathFmt     = "fmt"
	pkgPathBinary  = "encoding/binary"
	pkgPathJSON    = "encoding/json"
	pkgPathOS      = "os"
	pkgPathStrconv = "strconv"
	pkgPathUnsafe  = "unsafe"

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

	workFset, workFiles, filePaths, workSources, err := cloneFiles(fset, files)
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
		if ctx.editErr != nil {
			return nil, ctx.editErr
		}
	}

	res.Stats = ctx.stats

	// If no call sites were rewritten, return untouched clones and original graph.
	if res.Stats.TotalRewrites() == 0 {
		overlays := make(map[string][]byte, len(workSources))
		for i, p := range filePaths {
			overlays[p] = slices.Clone(workSources[i])
		}
		res.Overlays = overlays
		res.SpecHash = computeSpecHash(entryPkgPath, opts, res.Stats, nil, filePaths, overlays, res.PrunedGraph)
		return res, nil
	}

	// Remove dead import specs per file and determine package-wide pruned imports.
	rewrittenTargets := ctx.rewrittenTargets()
	prunedImports, remainingPkgImports := pruneFileImports(ctx, rewrittenTargets)
	if ctx.editErr != nil {
		return nil, ctx.editErr
	}
	res.PrunedImports = prunedImports

	// Synthesize helper file if any specialized call needed helpers.
	var helperPath string
	var helperSrc []byte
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
		var err error
		_, helperSrc, err = synthesizeHelperFile(workFset, pkgName, helperPath, ctx.helpers)
		if err != nil {
			return nil, fmt.Errorf("specialize: synthesize helper file: %w", err)
		}
		filePaths = append(filePaths, helperPath)
	}

	outFset, outFiles, overlays, err := buildPatchedOverlays(workSources, ctx.fileEdits, filePaths, helperPath, helperSrc)
	if err != nil {
		return nil, err
	}
	res.FileSet = outFset
	res.Files = outFiles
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
func cloneFiles(fset *token.FileSet, files []*ast.File) (*token.FileSet, []*ast.File, []string, [][]byte, error) {
	workFset := token.NewFileSet()
	if len(files) == 0 {
		return workFset, nil, nil, nil, nil
	}
	srcFset := fset
	if srcFset == nil {
		srcFset = token.NewFileSet()
	}
	cloned := make([]*ast.File, len(files))
	paths := make([]string, len(files))
	sources := make([][]byte, len(files))
	var buf bytes.Buffer
	for i, f := range files {
		if f == nil {
			return nil, nil, nil, nil, fmt.Errorf("nil ast.File at index %d", i)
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
			return nil, nil, nil, nil, fmt.Errorf("format %s: %w", fname, err)
		}
		formatted, err := format.Source(buf.Bytes())
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("gofmt %s: %w", fname, err)
		}
		parsed, err := parser.ParseFile(workFset, fname, formatted, parser.ParseComments)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("reparse %s: %w", fname, err)
		}
		cloned[i] = parsed
		paths[i] = fname
		sources[i] = formatted
	}
	return workFset, cloned, paths, sources, nil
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
	strconvAvailable    bool
	directStdoutAllowed bool
	pkgDecls            map[string]bool
	pkgVars             map[string]exprType
	pkgFuncs            map[string][]exprType
	pkgFuncDupes        map[string]bool
	pkgConsts           map[string]constInfo
	structTypes         map[string]*ast.StructType
	structDupes         map[string]bool
	structMethods       map[string]map[string]bool
	jsonSpecs           map[string]*JSONStructSpec
	jsonChecked         map[string]bool
	fileImports         []*fileImportInfo
	fileEdits           [][]sourceEdit
	curFileIdx          int
	editErr             error
	blockedPkgs         map[string]bool
	helpers             *helperSet
}

func newPkgContext(fset *token.FileSet, graph *packages.Graph, files []*ast.File, filePaths []string, opts Options) *pkgContext {
	return &pkgContext{
		fset:             fset,
		graph:            graph,
		files:            files,
		filePaths:        filePaths,
		opts:             opts,
		osAvailable:      graph == nil || findPkgNodeID(graph, pkgPathOS) != "",
		strconvAvailable: graph == nil || findPkgNodeID(graph, pkgPathStrconv) != "",
		pkgDecls:         make(map[string]bool),
		pkgVars:          make(map[string]exprType),
		pkgFuncs:         make(map[string][]exprType),
		pkgFuncDupes:     make(map[string]bool),
		pkgConsts:        make(map[string]constInfo),
		structTypes:      make(map[string]*ast.StructType),
		structDupes:      make(map[string]bool),
		structMethods:    make(map[string]map[string]bool),
		jsonSpecs:        make(map[string]*JSONStructSpec),
		jsonChecked:      make(map[string]bool),
		fileImports:      make([]*fileImportInfo, len(files)),
		fileEdits:        make([][]sourceEdit, len(files)),
		blockedPkgs:      make(map[string]bool),
		helpers:          newHelperSet(),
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
	pkgFuncDecls := make(map[string]*ast.FuncType)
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
						if d.Type != nil && (d.Type.TypeParams == nil || len(d.Type.TypeParams.List) == 0) {
							if _, exists := pkgFuncDecls[d.Name.Name]; exists {
								c.pkgFuncDupes[d.Name.Name] = true
							} else {
								pkgFuncDecls[d.Name.Name] = d.Type
							}
						} else {
							c.pkgFuncDupes[d.Name.Name] = true
						}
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

	// Pass 4: Resolve package-level function return types and variable types.
	c.resolvePkgFuncsAndVars(pkgFuncDecls)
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
