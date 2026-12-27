package overlay_test

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedLLVMBackendInst != nil {
		_ = sharedLLVMBackendInst.Close()
	}
	os.Exit(code)
}

type onceEntry[V any] struct {
	once sync.Once
	val  V
	err  error
}

// onceCache deduplicates read-only test fixtures per exact config key.
// Distinct keys build concurrently in parallel; identical keys build once and
// share the resulting immutable artifact.
type onceCache[K comparable, V any] struct {
	mu      sync.Mutex
	entries map[K]*onceEntry[V]
}

func (c *onceCache[K, V]) get(key K, build func() (V, error)) (V, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[K]*onceEntry[V])
	}
	ent, ok := c.entries[key]
	if !ok {
		ent = &onceEntry[V]{}
		c.entries[key] = ent
	}
	c.mu.Unlock()
	ent.once.Do(func() { ent.val, ent.err = build() })
	return ent.val, ent.err
}

var (
	sharedLLVMBackendOnce  sync.Once
	sharedLLVMBackendInst  *llvm.Backend
	sharedLLVMBackendErr   error
	sharedGoToolchainCache onceCache[string, *toolchain.GoToolchain]
	sharedRuntimeASTCache  onceCache[runtimeASTKey, *rtASTIndex]
	sharedFrontendCache    onceCache[runtimeFrontendKey, *runtimeFrontendArtifact]
	sharedIPACache         onceCache[runtimeIPAKey, *ipa.ProgramFacts]
	sharedPipelineCache    onceCache[runtimePipelineKey, *runtimePipelineArtifact]
	sharedIRCache          onceCache[runtimeIRKey, *runtimeIRArtifact]
	sharedAsmCache         onceCache[runtimeAsmKey, *runtimeAsmArtifact]
)

func loadSharedLLVMBackend() (*llvm.Backend, error) {
	sharedLLVMBackendOnce.Do(func() {
		sharedLLVMBackendInst, sharedLLVMBackendErr = llvm.New(llvm.Config{})
	})
	return sharedLLVMBackendInst, sharedLLVMBackendErr
}

func getSharedLLVMBackend(t *testing.T) *llvm.Backend {
	t.Helper()
	be, err := loadSharedLLVMBackend()
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	return be
}

func loadSharedGoToolchain(goroot string) (*toolchain.GoToolchain, error) {
	return sharedGoToolchainCache.get(goroot, func() (*toolchain.GoToolchain, error) {
		return toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	})
}

type runtimeTargetKey struct {
	name, goos, goarch, triple                      string
	wordSize, ptrSize                               int64
	bareMetal, wasm                                 bool
	gc, scheduler, libc, crtMode, windowsCRT, rtLib string
	codeModel, targetABI, relocationModel           string
	wasmProfile, wasmProvider, cpu, features        string
	buildTags, cflags                               string
}

func makeRuntimeTargetKey(spec *target.Spec) runtimeTargetKey {
	tags := slices.Clone(spec.BuildTags)
	slices.Sort(tags)
	return runtimeTargetKey{
		name: spec.Name, goos: spec.GOOS, goarch: spec.GOARCH, triple: spec.EffectiveTriple(),
		wordSize: spec.WordSize(), ptrSize: spec.PtrSize(), bareMetal: spec.IsBareMetal(), wasm: spec.IsWasm(),
		gc: spec.GC, scheduler: spec.Scheduler, libc: spec.Libc, crtMode: spec.CRTMode,
		windowsCRT: spec.WindowsCRT, rtLib: spec.RTLib, codeModel: spec.CodeModel,
		targetABI: spec.TargetABI, relocationModel: spec.RelocationModel,
		wasmProfile: spec.WasmProfile, wasmProvider: spec.WasmProvider, cpu: spec.CPU, features: spec.Features,
		buildTags: strings.Join(tags, "\x00"), cflags: strings.Join(spec.CFlags, "\x00"),
	}
}

func isSharedFreestandingTarget(spec *target.Spec) bool {
	if spec == nil || spec.IsBareMetal() || spec.WasmProfile == "emscripten-memory64" || spec.Name == "emscripten-memory64" {
		return false
	}
	switch spec.GOOS + "/" + spec.GOARCH {
	case "darwin/arm64", "linux/amd64", "linux/arm64", "linux/386", "windows/amd64", "wasip1/wasm":
		return true
	}
	return spec.GOOS == runtime.GOOS && spec.GOARCH == runtime.GOARCH
}

func isSharedFullRuntimeTarget(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	return spec.GOOS+"/"+spec.GOARCH == "darwin/arm64" ||
		spec.GOOS+"/"+spec.GOARCH == "windows/amd64" ||
		(spec.GOOS == runtime.GOOS && spec.GOARCH == runtime.GOARCH)
}

type runtimeASTKey struct {
	target                  runtimeTargetKey
	freestanding, sanitizer bool
	goMinor                 int
	goVersion, goroot       string
	gcProfile, scheduler    string
}

func getSharedRuntimeAST(t *testing.T, cfg overlay.Config) *rtASTIndex {
	t.Helper()
	if cfg.Target == nil {
		t.Fatal("parseRuntimeOverlayAST: nil Target")
	}
	if !isSharedFreestandingTarget(cfg.Target) {
		idx, err := buildRuntimeOverlayAST(cfg)
		if err != nil {
			t.Fatalf("%v", err)
		}
		return idx
	}
	key := runtimeASTKey{
		target: makeRuntimeTargetKey(cfg.Target), freestanding: cfg.Freestanding,
		goMinor: cfg.GoMinor, goVersion: cfg.GoVersion, goroot: cfg.GOROOT,
		gcProfile: cfg.GCProfile, scheduler: cfg.Scheduler, sanitizer: cfg.Sanitizer,
	}
	idx, err := sharedRuntimeASTCache.get(key, func() (*rtASTIndex, error) {
		return buildRuntimeOverlayAST(cfg)
	})
	if err != nil {
		t.Fatalf("%v", err)
	}
	return idx
}

func buildRuntimeOverlayAST(cfg overlay.Config) (*rtASTIndex, error) {
	ps, err := overlay.Resolve("runtime", cfg)
	if err != nil {
		return nil, fmt.Errorf("overlay.Resolve(%s/%s fs=%v): %w", cfg.Target.GOOS, cfg.Target.GOARCH, cfg.Freestanding, err)
	}
	idx := &rtASTIndex{
		byName: make(map[string]*rtASTFunc), byLIR: make(map[string]*rtASTFunc),
		sources: make(map[string]string, len(ps.Sources)),
	}
	fset := token.NewFileSet()
	for _, sf := range ps.Sources {
		idx.sources[sf.Name] = string(sf.Src)
		f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			return nil, fmt.Errorf("parse %s: %w", sf.Name, perr)
		}
		fd := directive.ParseFile(fset, f, cfg.Target.GOOS, cfg.Target.GOARCH, directive.ScopeRuntime)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			return nil, fmt.Errorf("directive errors in %s: %v", sf.Name, ds)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Name.Name == "_" {
				continue
			}
			info := &rtASTFunc{name: fn.Name.Name, file: sf.Name, decl: fn}
			if fn.Recv != nil && len(fn.Recv.List) > 0 {
				info.name = recvTypeName(fn.Recv.List[0].Type) + "." + fn.Name.Name
				info.lirSym = formatMethodLIRSym(fn.Recv.List[0].Type, fn.Name.Name)
			} else {
				info.lirSym = "runtime." + fn.Name.Name
			}
			for _, d := range fd.ForNode(fn) {
				switch d.Kind {
				case directive.KindGoNoSplit:
					info.noSplit = true
				case directive.KindGoNoInline:
					info.noInline = true
				case directive.KindGoLinkname:
					if d.LinkTarget != "" && d.LinkOrigin == directive.LinkOriginGo {
						info.lirSym = d.LinkTarget
					}
				}
			}
			idx.all = append(idx.all, info)
			if fn.Body != nil {
				idx.byName[info.name] = info
				idx.byLIR[info.lirSym] = info
			}
		}
	}
	return idx, nil
}

type runtimeFrontendKey struct {
	target                  runtimeTargetKey
	freestanding, sanitizer bool
	goMinor                 int
	goroot                  string
	gcProfile, scheduler    string
}

type runtimeFrontendArtifact struct {
	goPkg        *goir.Package
	rawSummary   *goir.RawSummary
	allSummaries []*goir.RawSummary
	checkedDeps  map[string]*gotypes.Package
	overlayMap   map[string][]byte
	goTC         *toolchain.GoToolchain
	goVersion    string
	skipReason   string
}

type runtimePipelineConfig struct {
	freestanding, sanitizer   bool
	goMinor                   int
	gcProfile, scheduler      string
	openWorld, includeDepSums bool
	loopPreempt               bool
	optLevel                  backend.OptLevel
	gcCapsProfile             gc.Profile
}

func freestandingClosedO2Config() runtimePipelineConfig {
	return runtimePipelineConfig{freestanding: true, goMinor: 27, optLevel: backend.OptO2, gcCapsProfile: gc.ProfilePrecise}
}

func freestandingOpenWorldConfig(optLevel backend.OptLevel) runtimePipelineConfig {
	return runtimePipelineConfig{freestanding: true, goMinor: 27, openWorld: true, optLevel: optLevel, gcCapsProfile: gc.ProfilePrecise}
}

func fullOpenWorldConfig(optLevel backend.OptLevel) runtimePipelineConfig {
	return runtimePipelineConfig{openWorld: true, includeDepSums: true, optLevel: optLevel, gcCapsProfile: gc.ProfilePrecise}
}

func fullClosedO2Config() runtimePipelineConfig {
	return runtimePipelineConfig{optLevel: backend.OptO2, gcCapsProfile: gc.ProfilePrecise}
}

func newFullTypesInfo() *gotypes.Info {
	return &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
}

func parseSourcesWithDirectives(spec *target.Spec, scope directive.PackageScope, names []string, readSrc func(int) ([]byte, error)) (*token.FileSet, []*ast.File, []*directive.FileDirectives, error) {
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(names))
	fileDirs := make([]*directive.FileDirectives, 0, len(names))
	for i, name := range names {
		src, err := readSrc(i)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read %s: %w", name, err)
		}
		af, perr := parser.ParseFile(fset, name, src, parser.ParseComments)
		if perr != nil {
			return nil, nil, nil, fmt.Errorf("parse %s: %w", name, perr)
		}
		fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, scope)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			return nil, nil, nil, fmt.Errorf("directive errors in %s: %v", name, ds)
		}
		astFiles = append(astFiles, af)
		fileDirs = append(fileDirs, fd)
	}
	return fset, astFiles, fileDirs, nil
}

func frontendKeyForConfig(spec *target.Spec, cfg runtimePipelineConfig) (runtimeFrontendKey, string, error) {
	if cfg.freestanding {
		minor := cfg.goMinor
		if minor == 0 {
			minor = 27
		}
		return runtimeFrontendKey{
			target: makeRuntimeTargetKey(spec), freestanding: true, goMinor: minor,
			gcProfile: cfg.gcProfile, scheduler: cfg.scheduler, sanitizer: cfg.sanitizer,
		}, "", nil
	}
	goroot := runtime.GOROOT()
	if goroot == "" {
		return runtimeFrontendKey{}, "runtime.GOROOT() is empty", nil
	}
	goTC, err := loadSharedGoToolchain(goroot)
	if err != nil {
		return runtimeFrontendKey{}, "", fmt.Errorf("ResolveGo: %w", err)
	}
	minor := cfg.goMinor
	if minor == 0 {
		minor = goTC.Minor
	}
	return runtimeFrontendKey{
		target: makeRuntimeTargetKey(spec), goMinor: minor, goroot: goroot,
		gcProfile: cfg.gcProfile, scheduler: cfg.scheduler, sanitizer: cfg.sanitizer,
	}, "", nil
}

func loadRuntimeFrontend(spec *target.Spec, cfg runtimePipelineConfig) (runtimeFrontendKey, *runtimeFrontendArtifact, error) {
	key, skipReason, err := frontendKeyForConfig(spec, cfg)
	if err != nil {
		return runtimeFrontendKey{}, nil, err
	}
	if skipReason != "" {
		return key, &runtimeFrontendArtifact{skipReason: skipReason}, nil
	}
	build := func() (*runtimeFrontendArtifact, error) {
		if key.freestanding {
			return buildFreestandingRuntimeFrontend(spec, key)
		}
		return buildFullRuntimeFrontend(spec, key)
	}
	cacheable := (key.freestanding && isSharedFreestandingTarget(spec)) ||
		(!key.freestanding && isSharedFullRuntimeTarget(spec))
	if !cacheable {
		art, berr := build()
		return key, art, berr
	}
	art, err := sharedFrontendCache.get(key, build)
	return key, art, err
}

func getSharedRuntimeFrontend(t *testing.T, spec *target.Spec, cfg runtimePipelineConfig) *runtimeFrontendArtifact {
	t.Helper()
	_, art, err := loadRuntimeFrontend(spec, cfg)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if art.skipReason != "" {
		t.Skip(art.skipReason)
	}
	return art
}

func buildFreestandingRuntimeFrontend(spec *target.Spec, key runtimeFrontendKey) (*runtimeFrontendArtifact, error) {
	goVer := fmt.Sprintf("go1.%d", key.goMinor)
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target: spec, GoMinor: key.goMinor, Freestanding: true,
		GCProfile: key.gcProfile, Scheduler: key.scheduler, Sanitizer: key.sanitizer,
	})
	if err != nil {
		return nil, fmt.Errorf("Resolve(runtime): %w", err)
	}
	names := make([]string, len(ps.Sources))
	for i, sf := range ps.Sources {
		names[i] = sf.Name
	}
	fset, astFiles, fileDirs, err := parseSourcesWithDirectives(spec, directive.ScopeRuntime, names, func(i int) ([]byte, error) {
		return ps.Sources[i].Src, nil
	})
	if err != nil {
		return nil, err
	}
	info := newFullTypesInfo()
	tpkg, err := (&types.Config{Target: spec, Scope: directive.ScopeRuntime, GoVersion: goVer}).Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		return nil, fmt.Errorf("types.Check(runtime): %w", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs: fileDirs, GOOS: spec.GOOS, GOARCH: spec.GOARCH,
		Scope: directive.ScopeRuntime, GoWordSize: spec.WordSize(), PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		return nil, fmt.Errorf("goir.BuildPackage(runtime): %w", err)
	}
	if err := goPkg.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("goir.VerifyAndFreeze(runtime): %w", err)
	}
	rtSum := goPkg.Summary()
	return &runtimeFrontendArtifact{
		goPkg: goPkg, rawSummary: rtSum, allSummaries: []*goir.RawSummary{rtSum}, goVersion: goVer,
	}, nil
}

func buildFullRuntimeFrontend(spec *target.Spec, key runtimeFrontendKey) (*runtimeFrontendArtifact, error) {
	goTC, err := loadSharedGoToolchain(key.goroot)
	if err != nil {
		return nil, fmt.Errorf("ResolveGo: %w", err)
	}
	goVer := fmt.Sprintf("go1.%d", key.goMinor)
	ov, err := overlay.BuildOverlayMap(overlay.Config{
		Target: spec, GOROOT: key.goroot, GoMinor: key.goMinor, Freestanding: false,
		GCProfile: key.gcProfile, Scheduler: key.scheduler, Sanitizer: key.sanitizer,
	})
	if err != nil {
		return nil, fmt.Errorf("BuildOverlayMap: %w", err)
	}
	g, err := (&packages.Config{Target: spec, GoToolchain: goTC, Overlay: ov}).LoadGraph("runtime")
	if err != nil {
		return nil, fmt.Errorf("LoadGraph(runtime): %w", err)
	}
	imp := make(mapImporter, len(g.Nodes))
	var (
		rawSums []*goir.RawSummary
		rtGoPkg *goir.Package
		rtSum   *goir.RawSummary
	)
	for _, node := range g.TopologicalOrder() {
		scope := directive.ScopeStdPatch
		if node.PkgPath == "runtime" {
			scope = directive.ScopeRuntime
		}
		fset, astFiles, fileDirs, perr := parseSourcesWithDirectives(spec, scope, node.GoFiles, func(i int) ([]byte, error) {
			gf := node.GoFiles[i]
			if src, ok := ov[gf]; ok {
				return src, nil
			}
			return os.ReadFile(gf)
		})
		if perr != nil {
			return nil, perr
		}
		info := newFullTypesInfo()
		tpkg, terr := (&types.Config{Target: spec, Scope: scope, GoVersion: goVer, Importer: imp}).Check(fset, node.PkgPath, astFiles, fileDirs, info)
		if terr != nil {
			return nil, fmt.Errorf("types.Check(%s): %w", node.PkgPath, terr)
		}
		imp[node.PkgPath] = tpkg.GoPackage()
		gp, berr := goir.BuildPackage(goir.BuildConfig{
			Dirs: fileDirs, GOOS: spec.GOOS, GOARCH: spec.GOARCH,
			Scope: scope, GoWordSize: spec.WordSize(), PhysAddrSize: spec.PtrSize(),
		}, tpkg, fset, astFiles, info)
		if berr != nil {
			return nil, fmt.Errorf("goir.BuildPackage(%s): %w", node.PkgPath, berr)
		}
		if ferr := gp.VerifyAndFreeze(); ferr != nil {
			return nil, fmt.Errorf("goir.VerifyAndFreeze(%s): %w", node.PkgPath, ferr)
		}
		s := gp.Summary()
		rawSums = append(rawSums, s)
		if node.PkgPath == "runtime" {
			rtGoPkg, rtSum = gp, s
		}
	}
	if rtGoPkg == nil {
		return nil, fmt.Errorf("LoadGraph(runtime) did not produce runtime package")
	}
	return &runtimeFrontendArtifact{
		goPkg: rtGoPkg, rawSummary: rtSum, allSummaries: rawSums,
		checkedDeps: imp, overlayMap: ov, goTC: goTC, goVersion: goVer,
	}, nil
}

type runtimeIPAKey struct {
	frontend                  runtimeFrontendKey
	openWorld, includeDepSums bool
	loopPreempt               bool
}

func loadRuntimeIPA(spec *target.Spec, feKey runtimeFrontendKey, fe *runtimeFrontendArtifact, cfg runtimePipelineConfig) (runtimeIPAKey, *ipa.ProgramFacts, error) {
	ipaKey := runtimeIPAKey{
		frontend: feKey, openWorld: cfg.openWorld,
		includeDepSums: cfg.includeDepSums, loopPreempt: cfg.loopPreempt,
	}
	analyze := func() (*ipa.ProgramFacts, error) {
		sums := []*goir.RawSummary{fe.goPkg.Summary()}
		if cfg.includeDepSums {
			sums = slices.Clone(fe.allSummaries)
		}
		return ipa.Analyze(sums, ipa.PlanOptions{
			EntryID: "runtime", PluginHostOpenWorld: cfg.openWorld, EnableLoopPreempt: cfg.loopPreempt,
		}), nil
	}
	if (cfg.freestanding && !isSharedFreestandingTarget(spec)) || (!cfg.freestanding && !isSharedFullRuntimeTarget(spec)) {
		facts, err := analyze()
		return ipaKey, facts, err
	}
	facts, err := sharedIPACache.get(ipaKey, analyze)
	return ipaKey, facts, err
}

func runtimeOptPassesForLevel(optLevel backend.OptLevel) []opt.Pass {
	if optLevel != backend.OptO0 {
		return nil
	}
	return []opt.Pass{{
		Name: "escape", Required: true,
		Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts opt.Options) error {
			return escape.Run(work, facts, escape.Options{
				Cache: opts.Cache, Debug: opts.DebugOpt, DiagWriter: opts.DiagWriter, SpecFacts: opts.SpecFacts,
			})
		},
	}}
}

type runtimePipelineKey struct {
	ipa           runtimeIPAKey
	optLevel      backend.OptLevel
	gcCapsProfile gc.Profile
}

type runtimePipelineArtifact struct {
	rawSummary *goir.RawSummary
	facts      *ipa.ProgramFacts
	coroPkg    *goir.Package
	cgu        *lir.CGU
	skipReason string
}

func shouldCacheRuntimePipeline(spec *target.Spec, cfg runtimePipelineConfig) bool {
	if cfg.optLevel == backend.OptO0 {
		return false
	}
	if cfg.freestanding {
		if !isSharedFreestandingTarget(spec) {
			return false
		}
		if cfg.openWorld {
			return (spec.GOOS == runtime.GOOS && spec.GOARCH == runtime.GOARCH) ||
				(spec.GOOS == "linux" && spec.GOARCH == "arm64")
		}
		return true
	}
	return cfg.openWorld && cfg.includeDepSums && isSharedFullRuntimeTarget(spec)
}

func runRuntimePipelineFromFrontend(spec *target.Spec, fe *runtimeFrontendArtifact, facts *ipa.ProgramFacts, cfg runtimePipelineConfig, retainCoro bool) (*runtimePipelineArtifact, error) {
	optPkg, oerr := opt.Run(fe.goPkg, facts, opt.Options{Target: spec, Passes: runtimeOptPassesForLevel(cfg.optLevel)})
	if oerr != nil {
		return nil, fmt.Errorf("opt.Run(runtime): %w", oerr)
	}
	coroPkg, cerr := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if cerr != nil {
		return nil, fmt.Errorf("coro.Lower(runtime): %w", cerr)
	}
	if ferr := coroPkg.VerifyAndFreeze(); ferr != nil {
		return nil, fmt.Errorf("coro.VerifyAndFreeze(runtime): %w", ferr)
	}
	cgu, lerr := lower.Run(coroPkg, facts, lower.Options{Target: spec, GCCaps: cfg.gcCapsProfile.Caps()})
	if lerr != nil {
		return nil, fmt.Errorf("lower.Run(runtime): %w", lerr)
	}
	if ferr := cgu.VerifyAndFreeze(); ferr != nil {
		return nil, fmt.Errorf("lir.VerifyAndFreeze(runtime): %w", ferr)
	}
	art := &runtimePipelineArtifact{rawSummary: fe.rawSummary, facts: facts, cgu: cgu}
	if retainCoro {
		art.coroPkg = coroPkg
	}
	return art, nil
}

func loadRuntimePipeline(spec *target.Spec, cfg runtimePipelineConfig, forcePrivate bool) (runtimePipelineKey, *runtimePipelineArtifact, error) {
	feKey, fe, err := loadRuntimeFrontend(spec, cfg)
	if err != nil {
		return runtimePipelineKey{}, nil, err
	}
	if fe.skipReason != "" {
		return runtimePipelineKey{}, &runtimePipelineArtifact{skipReason: fe.skipReason}, nil
	}
	ipaKey, facts, err := loadRuntimeIPA(spec, feKey, fe, cfg)
	if err != nil {
		return runtimePipelineKey{}, nil, err
	}
	pipeKey := runtimePipelineKey{ipa: ipaKey, optLevel: cfg.optLevel, gcCapsProfile: cfg.gcCapsProfile}
	retainCoro := !forcePrivate && cfg.freestanding && cfg.openWorld && cfg.optLevel == backend.OptO2 &&
		spec.GOOS == runtime.GOOS && spec.GOARCH == runtime.GOARCH
	if forcePrivate || !shouldCacheRuntimePipeline(spec, cfg) {
		art, berr := runRuntimePipelineFromFrontend(spec, fe, facts, cfg, retainCoro)
		return pipeKey, art, berr
	}
	art, err := sharedPipelineCache.get(pipeKey, func() (*runtimePipelineArtifact, error) {
		return runRuntimePipelineFromFrontend(spec, fe, facts, cfg, retainCoro)
	})
	return pipeKey, art, err
}

func getRuntimePipeline(t *testing.T, spec *target.Spec, cfg runtimePipelineConfig, forcePrivate bool) *runtimePipelineArtifact {
	t.Helper()
	_, art, err := loadRuntimePipeline(spec, cfg, forcePrivate)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if art.skipReason != "" {
		t.Skip(art.skipReason)
	}
	return art
}

func getSharedRuntimePipeline(t *testing.T, spec *target.Spec, cfg runtimePipelineConfig) *runtimePipelineArtifact {
	t.Helper()
	return getRuntimePipeline(t, spec, cfg, false)
}

func getPrivateRuntimePipeline(t *testing.T, spec *target.Spec, cfg runtimePipelineConfig) *runtimePipelineArtifact {
	t.Helper()
	return getRuntimePipeline(t, spec, cfg, true)
}

type runtimeIRKey struct {
	pipeline runtimePipelineKey
	optLevel backend.OptLevel
}

type runtimeIRArtifact struct {
	pipe *runtimePipelineArtifact
	ir   string
}

func loadRuntimeIR(spec *target.Spec, cfg runtimePipelineConfig, emitOpt backend.OptLevel) (runtimeIRKey, *runtimeIRArtifact, error) {
	pipeKey, pipe, err := loadRuntimePipeline(spec, cfg, false)
	if err != nil {
		return runtimeIRKey{}, nil, err
	}
	if pipe.skipReason != "" {
		return runtimeIRKey{}, &runtimeIRArtifact{pipe: pipe}, nil
	}
	irKey := runtimeIRKey{pipeline: pipeKey, optLevel: emitOpt}
	emit := func() (*runtimeIRArtifact, error) {
		be, berr := loadSharedLLVMBackend()
		if berr != nil {
			return nil, fmt.Errorf("llvm.New: %w", berr)
		}
		out, cerr := be.CompileCGU(pipe.cgu, backend.Options{Target: spec, OptLevel: emitOpt, EmitIR: true})
		if cerr != nil {
			return nil, fmt.Errorf("llvm.CompileCGU(%s/%s): %w", spec.GOOS, spec.GOARCH, cerr)
		}
		return &runtimeIRArtifact{pipe: pipe, ir: out.IR}, nil
	}
	cacheIR := cfg.freestanding && !cfg.openWorld && emitOpt == backend.OptO2 &&
		(spec.GOOS+"/"+spec.GOARCH == "darwin/arm64" || spec.GOOS+"/"+spec.GOARCH == "linux/amd64" || spec.GOOS+"/"+spec.GOARCH == "windows/amd64")
	if !cacheIR {
		art, berr := emit()
		return irKey, art, berr
	}
	art, err := sharedIRCache.get(irKey, emit)
	return irKey, art, err
}

func getSharedRuntimeIR(t *testing.T, spec *target.Spec, cfg runtimePipelineConfig, emitOpt backend.OptLevel) *runtimeIRArtifact {
	t.Helper()
	_, art, err := loadRuntimeIR(spec, cfg, emitOpt)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if art.pipe.skipReason != "" {
		t.Skip(art.pipe.skipReason)
	}
	return art
}

type runtimeAsmKey struct {
	irKey runtimeIRKey
	arch  asmArch
}

type runtimeAsmArtifact struct {
	cgu        *lir.CGU
	ir, asm    string
	index      *asmIndex
	skipReason string
}

// getSharedRuntimeAsmFixture returns the frozen freestanding -O2 runtime CGU,
// emitted LLVM IR, and (when LLVM >= 21 clang supports the target) the clang
// -O2 -S assembly and pre-built *asmIndex. Callers run LIR/IR checks first and
// honor art.skipReason before running assembly checks.
func getSharedRuntimeAsmFixture(t *testing.T, spec *target.Spec, arch asmArch) *runtimeAsmArtifact {
	t.Helper()
	irKey, irArt, err := loadRuntimeIR(spec, freestandingClosedO2Config(), backend.OptO2)
	if err != nil {
		t.Fatalf("%v", err)
	}
	art, err := sharedAsmCache.get(runtimeAsmKey{irKey: irKey, arch: arch}, func() (*runtimeAsmArtifact, error) {
		be, berr := loadSharedLLVMBackend()
		if berr != nil {
			return nil, fmt.Errorf("llvm.New: %w", berr)
		}
		triple := spec.EffectiveTriple()
		if !be.SupportsIR21Clang() {
			return &runtimeAsmArtifact{
				cgu: irArt.pipe.cgu, ir: irArt.ir,
				skipReason: fmt.Sprintf("skipping -O2 asm audit for %s (clang=%q ver=%q major=%d; requires non-Apple LLVM >= 21)",
					triple, be.ClangPath(), be.ClangVersion(), be.ClangMajorVersion()),
			}, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		asm, asmErr, cerr := be.CompileIRToAsm(ctx, irArt.ir, backend.Options{Target: spec, OptLevel: backend.OptO2})
		if cerr != nil {
			if strings.Contains(asmErr, "unable to create target") || strings.Contains(asmErr, "unknown target") {
				return &runtimeAsmArtifact{
					cgu: irArt.pipe.cgu, ir: irArt.ir,
					skipReason: fmt.Sprintf("clang lacks cross-target %s: %s", triple, strings.TrimSpace(asmErr)),
				}, nil
			}
			return nil, fmt.Errorf("clang -O2 -S (%s) failed: %w\n%s", triple, cerr, asmErr)
		}
		return &runtimeAsmArtifact{cgu: irArt.pipe.cgu, ir: irArt.ir, asm: asm, index: newAsmIndex(asm, arch)}, nil
	})
	if err != nil {
		t.Fatalf("%v", err)
	}
	return art
}
