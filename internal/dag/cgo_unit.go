package dag

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/cgo"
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
	ldFlags          []string
	darwinFrameworks []string
	companionC       []byte
	exportHeader     []byte
}

func (d *Driver) runStage15CGo(
	ctx context.Context,
	cfg build.Config,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	diskCache *DiskCache,
	node *packages.GraphNode,
	pkgPath string,
	srcDigest [32]byte,
	fset *token.FileSet,
	parsedFiles []*parser.ParsedFile,
	rawSources map[string][]byte,
	trace *traceRecorder,
	tid int,
) (*token.FileSet, []*parser.ParsedFile, *cgoPkgMeta, []diag.Diagnostic, time.Duration, error) {
	cgoMode := cgo.Classify(parsedFiles)
	if cgoMode == cgo.ModeNone {
		return fset, parsedFiles, nil, nil, 0, nil
	}

	var diags []diag.Diagnostic
	cgoStart := time.Now()
	cacheDir := ""
	if diskCache != nil {
		cacheDir = diskCache.Dir()
	}
	nativeTC, err := d.resolveNativeToolchain(cfg, spec, cacheDir)
	if err != nil {
		return fset, parsedFiles, nil, diags, 0, fmt.Errorf("dag: resolve native toolchain for cgo %s: %w", pkgPath, err)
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
		return fset, parsedFiles, nil, diags, 0, fmt.Errorf("dag: stage 1.5 cgo %s: %w", pkgPath, cgoErr)
	}
	for _, dItem := range cgoRes.Diagnostics {
		if dItem.IsError() {
			return fset, parsedFiles, nil, diags, 0, fmt.Errorf("dag: stage 1.5 cgo %s: %s", pkgPath, dItem.Error())
		}
	}

	for _, rf := range cgoRes.RewrittenFiles {
		rawSources[rf.Filename] = rf.Content
	}
	newFset := token.NewFileSet()
	rewrittenParsed := make([]*parser.ParsedFile, 0, len(node.GoFiles)+1)
	for _, gf := range node.GoFiles {
		pf, parseErr := parser.ParseFile(newFset, gf, rawSources[gf], spec.GOOS, spec.GOARCH, node.Scope())
		if pf != nil {
			diags = append(diags, pf.Diagnostics()...)
		}
		if parseErr != nil {
			return newFset, nil, nil, diags, 0, fmt.Errorf("dag: reparse cgo %s: %w", gf, parseErr)
		}
		rewrittenParsed = append(rewrittenParsed, pf)
	}
	if cgoRes.GeneratedGoFile != nil && len(cgoRes.GeneratedGoFile.Content) > 0 {
		genPath := cgoRes.GeneratedGoFile.Filename
		if node.Dir != "" && !filepath.IsAbs(genPath) {
			genPath = filepath.Join(node.Dir, genPath)
		}
		pf, parseErr := parser.ParseFile(newFset, genPath, cgoRes.GeneratedGoFile.Content, spec.GOOS, spec.GOARCH, node.Scope())
		if pf != nil {
			diags = append(diags, pf.Diagnostics()...)
		}
		if parseErr != nil {
			return newFset, nil, nil, diags, 0, fmt.Errorf("dag: parse generated cgo file %s: %w", genPath, parseErr)
		}
		rewrittenParsed = append(rewrittenParsed, pf)
	}

	meta := &cgoPkgMeta{
		pkgDir:    node.Dir,
		srcDigest: srcDigest,
		cgoHash:   cgoRes.CgoHash,
	}
	if cgoRes.Flags != nil {
		meta.cppFlags = slices.Clone(cgoRes.Flags.CPPFLAGS)
		meta.cFlags = slices.Clone(cgoRes.Flags.CFLAGS)
		meta.ldFlags = slices.Clone(cgoRes.Flags.LDFLAGS)
		meta.darwinFrameworks = slices.Clone(cgoRes.Flags.DarwinFrameworks)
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
	return newFset, rewrittenParsed, meta, diags, dur, nil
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

// gorootSourceImporter resolves synthetic stdlib imports (such as "structs"
// emitted by Stage 1.5 CGo rewriting) strictly from GOROOT sources + runtime
// overlay via packages.LoadGraph and types.Config.Check, never host .a files.
type gorootSourceImporter struct {
	mu      sync.Mutex
	spec    *target.Spec
	goTC    *toolchain.GoToolchain
	overlay map[string][]byte
	loaded  map[string]*gotypes.Package
}

func (g *gorootSourceImporter) Import(path string) (*gotypes.Package, error) {
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if p, ok := g.loaded[path]; ok {
		return p, nil
	}
	if g.goTC == nil || g.goTC.GOROOT == "" {
		return nil, fmt.Errorf("dag: cannot resolve synthetic import %q without GOROOT", path)
	}
	pkgCfg := packages.Config{
		Target:      g.spec,
		GoToolchain: g.goTC,
		Overlay:     g.overlay,
	}
	graph, err := pkgCfg.LoadGraph(path)
	if err != nil {
		return nil, fmt.Errorf("dag: load GOROOT package %q: %w", path, err)
	}
	exports := make(map[string][]byte, len(graph.Nodes))
	var targetPkg *gotypes.Package
	for _, n := range graph.TopologicalOrder() {
		if n.PkgPath == "unsafe" {
			continue
		}
		fset := token.NewFileSet()
		astFiles := make([]*ast.File, 0, len(n.GoFiles))
		dirs := make([]*directive.FileDirectives, 0, len(n.GoFiles))
		for _, gf := range n.GoFiles {
			src, rerr := readSourceBytes(gf, n, g.overlay)
			if rerr != nil {
				return nil, rerr
			}
			pf, perr := parser.ParseFile(fset, gf, src, g.spec.GOOS, g.spec.GOARCH, n.Scope())
			if perr != nil {
				return nil, perr
			}
			astFiles = append(astFiles, pf.AST)
			dirs = append(dirs, pf.Directives)
		}
		tcfg := &types.Config{
			Target:    g.spec,
			GoVersion: n.GoVersion,
			Scope:     n.Scope(),
			Importer:  types.ImporterFromExportData(exports, nil),
		}
		tpkg, cerr := tcfg.Check(fset, n.PkgPath, astFiles, dirs, nil)
		if cerr != nil {
			return nil, cerr
		}
		exports[n.PkgPath] = tpkg.ExportData()
		g.loaded[n.PkgPath] = tpkg.GoPackage()
		if n.PkgPath == path {
			targetPkg = tpkg.GoPackage()
		}
	}
	if targetPkg == nil {
		return nil, fmt.Errorf("dag: GOROOT package %q not found", path)
	}
	return targetPkg, nil
}

func (d *Driver) getOrBuildCgoPreambleObject(
	ctx context.Context,
	diskCache *DiskCache,
	spec *target.Spec,
	native *toolchain.NativeToolchain,
	cm *cgoPkgMeta,
) (ArtifactRef, error) {
	clangPath, err := d.resolveClangPath(native)
	if err != nil {
		return ArtifactRef{}, err
	}

	h := sha256.New()
	writeLenStr(h, "llgo-cgo-preamble-v2")
	writeLenStr(h, clangPath)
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

	if diskCache == nil {
		diskCache = d.diskCache
	}
	ref, _, err := diskCache.GetOrBuildShared(key, func(workDir string, out io.Writer) error {
		extra := make([]string, 0, len(cm.cppFlags)+len(cm.cFlags)+4)
		extra = append(extra, "-I", workDir)
		if cm.pkgDir != "" {
			extra = append(extra, "-I", cm.pkgDir)
		}
		if len(cm.exportHeader) > 0 {
			if err := os.WriteFile(filepath.Join(workDir, "_cgo_export.h"), cm.exportHeader, 0o644); err != nil {
				return fmt.Errorf("dag: write _cgo_export.h: %w", err)
			}
		}
		extra = append(extra, cm.cppFlags...)
		extra = append(extra, cm.cFlags...)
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
	args := []string{"-O2", "-c", "-o", objPath}
	if spec != nil && spec.Triple != "" {
		args = append(args, "--target="+spec.Triple)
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
	return "", errors.New("dag: clang executable not found on PATH")
}
