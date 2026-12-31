package dag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/cgo"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

type cgoPkgMeta struct {
	pkgDir           string
	srcDigest        [32]byte
	cgoHash          [32]byte
	cppFlags         []string
	cFlags           []string
	cxxFlags         []string
	ldFlags          []string
	darwinFrameworks []string
	companionC       []byte
	exportHeader     []byte
}

func cgoCXXFlagsCacheKey(cgoHash [32]byte) [32]byte {
	return deriveDiskKey("llgo-cgo-cxxflags-v1", cgoHash)
}

func saveCachedCgoCXXFlags(dc *DiskCache, cgoHash [32]byte, flags []string) {
	if dc == nil || cgoHash == ([32]byte{}) || len(flags) == 0 {
		return
	}
	raw, err := json.Marshal(flags)
	if err != nil {
		return
	}
	_, _ = dc.PutBytes(cgoCXXFlagsCacheKey(cgoHash), raw)
}

func loadCachedCgoCXXFlags(dc *DiskCache, cgoHash [32]byte) []string {
	if dc == nil || cgoHash == ([32]byte{}) {
		return nil
	}
	ref, hit, err := dc.Get(cgoCXXFlagsCacheKey(cgoHash))
	if err != nil || !hit || ref.Path == "" {
		return nil
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil {
		return nil
	}
	var flags []string
	if err := json.Unmarshal(raw, &flags); err != nil {
		return nil
	}
	return flags
}

// runStage15CGo materializes CGo rewrites as ordinary compiler inputs.
// Packages with only linker directives require no rewriting and can run
// this step after the frontend has identified those directives.
func (d *Driver) runStage15CGo(
	ctx context.Context,
	cfg build.Config,
	goTC *toolchain.GoToolchain,
	diskCache *DiskCache,
	node *packages.GraphNode,
	srcDigest [32]byte,
	effectiveOverlay map[string][]byte,
	ovIdx *overlayIndex,
	req *compiler.CompileRequest,
	trace *traceRecorder,
	tid int,
) (*cgoPkgMeta, []diag.Diagnostic, time.Duration, error) {
	cgoStart := time.Now()
	var diags []diag.Diagnostic
	spec, pkgPath := req.Target, req.PkgPath
	fset := token.NewFileSet()
	parsedFiles := make([]*parser.ParsedFile, len(req.Files))
	rawSources := make(map[string][]byte, len(req.Files))
	for i, src := range req.Files {
		data := src.Contents()
		pf, err := parser.ParseFile(fset, src.Name, data, spec.GOOS, spec.GOARCH, req.Scope)
		diags = append(diags, pf.Diagnostics()...)
		if err != nil {
			return nil, diags, 0, fmt.Errorf("dag: parse %s: %w", src.Name, err)
		}
		parsedFiles[i] = pf
		rawSources[src.Name] = data
	}
	// Rewriting removes the preamble, so report directive errors here.
	// On success only the frontend reports non-fatal parse diagnostics.
	for _, item := range diags {
		if item.IsError() {
			return nil, diags, 0, fmt.Errorf("dag: parse %s: %s", pkgPath, item.Error())
		}
	}
	diags = nil
	cgoMode := cgo.Classify(parsedFiles)
	if cgoMode == cgo.ModeNone {
		return nil, nil, 0, nil
	}
	cacheDir := ""
	if diskCache != nil {
		cacheDir = diskCache.Dir()
	}
	nativeTC, err := d.resolveNativeToolchain(cfg, spec, cacheDir)
	if err != nil {
		return nil, diags, 0, fmt.Errorf("dag: resolve native toolchain for cgo %s: %w", pkgPath, err)
	}
	tcSet := &toolchain.Set{Go: goTC, Native: nativeTC}
	cgoRes, cgoErr := cgo.Process(ctx, parsedFiles, cgo.Options{
		PkgPath:     pkgPath,
		PkgName:     node.Name,
		PkgDir:      node.Dir,
		Target:      spec,
		Toolchain:   tcSet,
		Fset:        fset,
		Sources:     rawSources,
		HeaderProbe: &pkgDirHeaderProbe{inner: &cgo.ClangHeaderProbe{Native: nativeTC, Dir: node.Dir}, dir: node.Dir},
	})
	if cgoRes != nil {
		diags = append(diags, cgoRes.Diagnostics...)
	}
	if cgoErr != nil {
		return nil, diags, 0, fmt.Errorf("dag: stage 1.5 cgo %s: %w", pkgPath, cgoErr)
	}
	for _, dItem := range cgoRes.Diagnostics {
		if dItem.IsError() {
			return nil, diags, 0, fmt.Errorf("dag: stage 1.5 cgo %s: %s", pkgPath, dItem.Error())
		}
	}

	for _, rf := range cgoRes.RewrittenFiles {
		rawSources[rf.Filename] = rf.Content
	}
	for i := range req.Files {
		req.Files[i].Data = rawSources[req.Files[i].Name]
	}
	if gen := cgoRes.GeneratedGoFile; gen != nil && len(gen.Content) > 0 {
		genPath := gen.Filename
		if node.Dir != "" && !filepath.IsAbs(genPath) {
			genPath = filepath.Join(node.Dir, genPath)
		}
		req.Files = append(req.Files, compiler.SourceFile{Name: genPath, Data: gen.Content})
	}
	if len(cgoRes.RewrittenFiles) > 0 || cgoRes.GeneratedGoFile != nil {
		imp := d.getGorootSourceImporter(spec, goTC, effectiveOverlay, ovIdx.Digest())
		if err := imp.addCGoImports(req, parsedFiles, cgoRes); err != nil {
			return nil, diags, 0, fmt.Errorf("dag: generated CGo imports %s: %w", pkgPath, err)
		}
	}

	meta := &cgoPkgMeta{
		pkgDir:    node.Dir,
		srcDigest: srcDigest,
		cgoHash:   cgoRes.CgoHash,
	}
	if cgoRes.Flags != nil {
		meta.cppFlags = slices.Clone(cgoRes.Flags.CPPFLAGS)
		meta.cFlags = slices.Clone(cgoRes.Flags.CFLAGS)
		meta.cxxFlags = slices.Clone(cgoRes.Flags.CXXFLAGS)
		meta.ldFlags = slices.Clone(cgoRes.Flags.LDFLAGS)
		meta.darwinFrameworks = slices.Clone(cgoRes.Flags.DarwinFrameworks)
	}
	if len(meta.cxxFlags) > 0 && meta.cgoHash != ([32]byte{}) {
		dc := diskCache
		if dc == nil {
			dc = d.diskCache
		}
		saveCachedCgoCXXFlags(dc, meta.cgoHash, meta.cxxFlags)
	}
	if cgoRes.CompanionCSource != nil {
		meta.companionC = slices.Clone(cgoRes.CompanionCSource.Content)
	}
	if cgoRes.ExportHeader != nil {
		meta.exportHeader = slices.Clone(cgoRes.ExportHeader.Content)
	}

	cgoEnd := time.Now()
	dur := cgoEnd.Sub(cgoStart)
	if trace != nil {
		trace.recordSpan("cgo:"+pkgPath, "stage1_5", tid, cgoStart, cgoEnd, map[string]any{
			"pkg":  pkgPath,
			"mode": cgoMode.String(),
		})
	}
	return meta, diags, dur, nil
}

type pkgDirHeaderProbe struct {
	inner cgo.HeaderProbe
	dir   string
}

func (p *pkgDirHeaderProbe) Probe(ctx context.Context, req cgo.HeaderProbeRequest) (*cgo.HeaderProbeResult, error) {
	if p.dir != "" {
		req.CPPFLAGS = append([]string{"-I", p.dir}, req.CPPFLAGS...)
	}
	return p.inner.Probe(ctx, req)
}

func (p *pkgDirHeaderProbe) ProbeMacroTypes(ctx context.Context, req cgo.HeaderProbeRequest, macros []string) (map[string]cgo.CType, error) {
	mp, ok := p.inner.(cgo.MacroTypeProber)
	if !ok {
		return nil, nil
	}
	if p.dir != "" {
		req.CPPFLAGS = append([]string{"-I", p.dir}, req.CPPFLAGS...)
	}
	return mp.ProbeMacroTypes(ctx, req, macros)
}

// gorootSourceImporter resolves synthetic stdlib imports (such as "structs"
// emitted by Stage 1.5 CGo rewriting) strictly from GOROOT sources + runtime
// overlay via packages.LoadGraph and types.Config.Check, never host .a files.
// It is cached on *Driver per (target, GOROOT, overlay digest) and stores
// immutable L1 export data so N concurrent cgo packages share the GOROOT parse
// and typecheck work without sharing mutable go/types.Package state.
type gorootSourceImporter struct {
	mu        sync.Mutex
	spec      *target.Spec
	goTC      *toolchain.GoToolchain
	overlay   map[string][]byte
	exports   map[string][]byte
	deps      map[string][]string
	loadCount atomic.Int64
}

func (d *Driver) getGorootSourceImporter(
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	overlay map[string][]byte,
	overlayDigest [32]byte,
) *gorootSourceImporter {
	goroot := ""
	goMinor := 0
	if goTC != nil {
		goroot = filepath.Clean(goTC.GOROOT)
		goMinor = goTC.Minor
	}
	goos, goarch, triple, cpu, features := "", "", "", "", ""
	if spec != nil {
		goos = spec.GOOS
		goarch = spec.GOARCH
		triple = spec.Triple
		cpu = spec.CPU
		features = spec.Features
	}
	key := fmt.Sprintf("%s/%s/%s/%s/%s\x00%s\x00%d\x00%x",
		goos, goarch, triple, cpu, features, goroot, goMinor, overlayDigest)

	d.gorootImpMu.Lock()
	if imp, ok := d.gorootImps[key]; ok {
		d.gorootImpMu.Unlock()
		return imp
	}
	imp := &gorootSourceImporter{
		spec:    spec,
		goTC:    goTC,
		overlay: maps.Clone(overlay),
		exports: make(map[string][]byte),
		deps:    make(map[string][]string),
	}
	if d.gorootImps == nil {
		d.gorootImps = make(map[string]*gorootSourceImporter)
	}
	d.gorootImps[key] = imp
	d.gorootImpMu.Unlock()
	return imp
}

// addCGoImports scans both kinds of Stage 1.5 output. Skip pre-existing
// imports by their source spelling: vendoring can change the graph path.
func (g *gorootSourceImporter) addCGoImports(req *compiler.CompileRequest, files []*parser.ParsedFile, res *cgo.Result) error {
	original := make(map[string]bool)
	for _, pf := range files {
		for _, spec := range pf.AST.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			original[path] = true
		}
	}
	for _, rf := range res.RewrittenFiles {
		if err := g.addGeneratedImports(req, rf.Filename, rf.Content, original); err != nil {
			return err
		}
	}
	if gen := res.GeneratedGoFile; gen != nil && len(gen.Content) > 0 {
		return g.addGeneratedImports(req, gen.Filename, gen.Content, original)
	}
	return nil
}

// addGeneratedImports supplies the transitive exports of synthetic imports
// (e.g. structs.HostLayout) introduced after the source graph was resolved.
// Keep the original graph exports authoritative for shared dependencies.
func (g *gorootSourceImporter) addGeneratedImports(req *compiler.CompileRequest, name string, data []byte, original map[string]bool) error {
	file, err := goparser.ParseFile(token.NewFileSet(), name, data, goparser.ImportsOnly)
	if err != nil {
		return err
	}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return err
		}
		if path == "unsafe" || original[path] || req.HasDepExport(path) {
			continue
		}
		exports, deps, err := g.ensureExports(path)
		if err != nil {
			return err
		}
		if req.DepExports == nil {
			req.DepExports = make(map[string][]byte, len(deps))
		}
		for _, dep := range deps {
			if !req.HasDepExport(dep) {
				req.DepExports[dep] = exports[dep]
			}
		}
	}
	return nil
}

func (g *gorootSourceImporter) ensureExports(path string) (map[string][]byte, []string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.exports[path]; ok {
		return maps.Clone(g.exports), g.collectTopoOrderLocked(path), nil
	}
	if g.goTC == nil || g.goTC.GOROOT == "" {
		return nil, nil, fmt.Errorf("dag: cannot resolve synthetic import %q without GOROOT", path)
	}
	pkgCfg := packages.Config{
		Target:      g.spec,
		GoToolchain: g.goTC,
		Overlay:     g.overlay,
	}
	graph, err := pkgCfg.LoadGraph(path)
	if err != nil {
		return nil, nil, fmt.Errorf("dag: load GOROOT package %q: %w", path, err)
	}
	g.loadCount.Add(1)
	if g.exports == nil {
		g.exports = make(map[string][]byte, len(graph.Nodes))
	}
	if g.deps == nil {
		g.deps = make(map[string][]string, len(graph.Nodes))
	}
	foundTarget := false
	for _, n := range graph.TopologicalOrder() {
		if n.PkgPath == "unsafe" {
			continue
		}
		if n.PkgPath == path {
			foundTarget = true
		}
		if _, ok := g.exports[n.PkgPath]; ok {
			continue
		}
		var depPaths []string
		for _, depID := range n.Imports {
			if dn := graph.Node(depID); dn != nil && dn.PkgPath != "" && dn.PkgPath != "unsafe" && dn.PkgPath != n.PkgPath {
				depPaths = appendUniqueStrings(depPaths, dn.PkgPath)
			}
		}
		fset := token.NewFileSet()
		astFiles := make([]*ast.File, 0, len(n.GoFiles))
		dirs := make([]*directive.FileDirectives, 0, len(n.GoFiles))
		for _, gf := range n.GoFiles {
			src, rerr := readSourceBytes(gf, n, g.overlay)
			if rerr != nil {
				return nil, nil, rerr
			}
			pf, perr := parser.ParseFile(fset, gf, src, g.spec.GOOS, g.spec.GOARCH, n.Scope())
			if perr != nil {
				return nil, nil, perr
			}
			astFiles = append(astFiles, pf.AST)
			dirs = append(dirs, pf.Directives)
		}
		tcfg := &types.Config{
			Target:    g.spec,
			GoVersion: n.GoVersion,
			Scope:     n.Scope(),
			Importer:  types.ImporterFromExportData(g.exports, nil),
		}
		tpkg, cerr := tcfg.Check(fset, n.PkgPath, astFiles, dirs, nil)
		if cerr != nil {
			return nil, nil, cerr
		}
		g.exports[n.PkgPath] = tpkg.ExportData()
		g.deps[n.PkgPath] = depPaths
	}
	if !foundTarget {
		if _, ok := g.exports[path]; !ok {
			return nil, nil, fmt.Errorf("dag: GOROOT package %q not found", path)
		}
	}
	return maps.Clone(g.exports), g.collectTopoOrderLocked(path), nil
}

func (g *gorootSourceImporter) collectTopoOrderLocked(root string) []string {
	var order []string
	seen := make(map[string]bool)
	var visit func(p string)
	visit = func(p string) {
		if seen[p] {
			return
		}
		seen[p] = true
		for _, dep := range g.deps[p] {
			visit(dep)
		}
		order = append(order, p)
	}
	visit(root)
	return order
}

func (g *gorootSourceImporter) Import(path string) (*gotypes.Package, error) {
	return g.newSessionImporter().Import(path)
}

func (g *gorootSourceImporter) newSessionImporter() gotypes.Importer {
	return &gorootSessionImporter{
		shared: g,
		loaded: make(map[string]*gotypes.Package),
	}
}

type loadedPkgMapImporter map[string]*gotypes.Package

func (m loadedPkgMapImporter) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("dag: synthetic import %q not loaded", path)
}

type gorootSessionImporter struct {
	shared *gorootSourceImporter
	loaded map[string]*gotypes.Package
}

func (s *gorootSessionImporter) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	if p, ok := s.loaded[path]; ok {
		return p, nil
	}
	exports, order, err := s.shared.ensureExports(path)
	if err != nil {
		return nil, err
	}
	missing := make(map[string][]byte, len(exports))
	for k, v := range exports {
		if _, ok := s.loaded[k]; !ok {
			missing[k] = v
		}
	}
	imp := types.ImporterFromExportData(missing, loadedPkgMapImporter(s.loaded))
	for _, pkgPath := range order {
		if _, ok := s.loaded[pkgPath]; ok {
			continue
		}
		p, ierr := imp.Import(pkgPath)
		if ierr != nil {
			return nil, ierr
		}
		s.loaded[pkgPath] = p
	}
	p, ok := s.loaded[path]
	if !ok {
		return nil, fmt.Errorf("dag: GOROOT package %q not found", path)
	}
	return p, nil
}

func (d *Driver) getOrBuildCgoPreambleObject(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	pkgPath string,
	cm *cgoPkgMeta,
	trimPath bool,
	disableShrinkWrap bool,
	forceNoLTO bool,
) (ArtifactRef, error) {
	clangPath, err := d.resolveClangPath(native)
	if err != nil {
		return ArtifactRef{}, err
	}

	key := mixNativeShrinkWrapAndNoLTO(computeCgoPreambleCacheKey(clangPath, spec, native, pkgPath, cm, trimPath), disableShrinkWrap, forceNoLTO)

	if diskCache == nil {
		diskCache = d.diskCache
	}
	ref, _, err := diskCache.GetOrBuildShared(key, func(workDir string, out io.Writer) error {
		extra := make([]string, 0, len(cm.cppFlags)+len(cm.cFlags)+10)
		extra = append(extra, "-I", workDir)
		if cm.pkgDir != "" {
			extra = append(extra, "-I", cm.pkgDir)
		}
		extra = append(extra, d.clangFilePrefixMapFlags(trimPath, pkgPath, workDir, cm.pkgDir)...)
		if len(cm.exportHeader) > 0 {
			if err := os.WriteFile(filepath.Join(workDir, "_cgo_export.h"), cm.exportHeader, 0o644); err != nil {
				return fmt.Errorf("dag: write _cgo_export.h: %w", err)
			}
		}
		extra = append(extra, cm.cppFlags...)
		extra = append(extra, cm.cFlags...)
		extra = append(extra, nativeDisableShrinkWrapFlags("cgo_preamble.c", disableShrinkWrap, forceNoLTO)...)
		return compileCgoSourceToObject(ctx, clangPath, spec, native, cm.companionC, extra, workDir, out)
	})
	return ref, err
}

func compileCgoSourceToObject(
	ctx context.Context,
	clangPath string,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	cSource []byte,
	extraFlags []string,
	workDir string,
	out io.Writer,
) error {
	srcPath := filepath.Join(workDir, "cgo_preamble.c")
	objPath := filepath.Join(workDir, "cgo_preamble.o")
	if err := os.WriteFile(srcPath, cSource, 0o644); err != nil {
		return fmt.Errorf("dag: write cgo C preamble: %w", err)
	}
	args := buildCgoPreambleClangArgs(spec, native, srcPath, objPath, extraFlags)

	cmd := exec.CommandContext(ctx, clangPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("dag: compile cgo preamble (%s) failed: %w\n%s", clangPath, err, msg)
		}
		return fmt.Errorf("dag: compile cgo preamble (%s) failed: %w", clangPath, err)
	}
	f, err := os.Open(objPath)
	if err != nil {
		return fmt.Errorf("dag: open compiled cgo object: %w", err)
	}
	defer f.Close()
	if _, err := io.Copy(out, f); err != nil {
		return fmt.Errorf("dag: stream compiled cgo object: %w", err)
	}
	return nil
}

func splitCgoLDFlags(flags []string) (frameworks, libDirs, libs, extra []string) {
	for i := 0; i < len(flags); i++ {
		tok := flags[i]
		switch {
		case tok == "-framework" && i+1 < len(flags):
			i++
			frameworks = append(frameworks, flags[i])
		case tok == "-L" && i+1 < len(flags):
			i++
			libDirs = append(libDirs, flags[i])
		case strings.HasPrefix(tok, "-L") && len(tok) > 2:
			libDirs = append(libDirs, tok[2:])
		case tok == "-l" && i+1 < len(flags):
			i++
			libs = append(libs, flags[i])
		case strings.HasPrefix(tok, "-l") && len(tok) > 2:
			libs = append(libs, tok[2:])
		default:
			extra = append(extra, tok)
		}
	}
	return frameworks, libDirs, libs, extra
}

func resolveClangFromConfig(configured string, native *toolchain.NativeToolchain) (string, error) {
	if configured != "" {
		if p, err := exec.LookPath(configured); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("dag: configured clang %q not found", configured)
	}
	if native != nil && native.Clang != "" {
		return native.Clang, nil
	}
	if env := strings.TrimSpace(os.Getenv("LLGO_CLANG")); env != "" {
		if p, err := exec.LookPath(env); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath("clang"); err == nil {
		return p, nil
	}
	if runtime.GOOS == "windows" {
		for _, cand := range toolchain.WellKnownWindowsLLVMPaths("clang", os.Getenv) {
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand, nil
			}
		}
	}
	return "", errors.New("dag: clang executable not found on PATH")
}

func computeCgoPreambleCacheKey(
	clangPath string,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	pkgPath string,
	cm *cgoPkgMeta,
	trimPath bool,
) [32]byte {
	h := sha256.New()
	writeLenStr(h, "llgo-cgo-preamble-v5")
	writeLenStr(h, clangPath)
	h.Write([]byte{boolByte(trimPath)})
	if trimPath {
		writeLenStr(h, pkgPath)
	}
	if native != nil {
		fp := native.Fingerprint()
		h.Write(fp[:])
	}
	if spec != nil {
		writeLenStr(h, spec.Triple)
		writeLenStr(h, spec.GOOS)
		writeLenStr(h, spec.GOARCH)
		writeLenStr(h, spec.CPU)
		writeLenStr(h, spec.Features)
		for _, f := range spec.CFlags {
			writeLenStr(h, f)
		}
	}
	writeLenStr(h, cm.pkgDir)
	h.Write(cm.srcDigest[:])
	h.Write(cm.cgoHash[:])
	for _, f := range cm.cppFlags {
		writeLenStr(h, f)
	}
	for _, f := range cm.cFlags {
		writeLenStr(h, f)
	}
	cSum := sha256.Sum256(cm.companionC)
	h.Write(cSum[:])
	hSum := sha256.Sum256(cm.exportHeader)
	h.Write(hSum[:])
	var key [32]byte
	h.Sum(key[:0])
	return key
}

func buildCgoPreambleClangArgs(
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	srcPath string,
	objPath string,
	extraFlags []string,
) []string {
	args := []string{"-O2", "-c", "-o", objPath}
	if spec != nil && spec.Triple != "" {
		args = append(args, "--target="+spec.Triple)
	}
	if mmcu := avrMMCUFlag(spec); mmcu != "" {
		args = append(args, mmcu)
	}
	if spec != nil && spec.IsBareMetal() {
		args = append(args, "-ffreestanding")
		if abi := strings.TrimSpace(spec.TargetABI); abi != "" {
			args = append(args, "-mabi="+abi)
		}
	}
	if spec != nil && len(spec.CFlags) > 0 {
		args = append(args, spec.CFlags...)
	}
	if native != nil && native.SDKPath != "" {
		if spec != nil && spec.IsDarwin() {
			args = append(args, "-isysroot", native.SDKPath)
		} else {
			args = append(args, "--sysroot="+native.SDKPath)
		}
	}
	args = append(args, extraFlags...)
	args = append(args, srcPath)
	return args
}
