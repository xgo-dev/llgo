package dag

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"io"
	"maps"
	"os"
	"slices"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

const runtimeUnitRevision = "llgo-purego-runtime-unit-v7"

type cachedOverlay struct {
	files  map[string][]byte
	digest [32]byte
}

func cguDefinesExternalFunc(cgu *lir.CGU, sym string) bool {
	if cgu == nil {
		return false
	}
	for _, fn := range cgu.Funcs {
		if fn != nil && fn.Spec.Sym == sym && fn.NumBlocks() > 0 && fn.Spec.Linkage == lir.LinkExternal {
			return true
		}
	}
	return false
}

func loadRuntimeInitMeta(dc *DiskCache, metaKey [32]byte) (bool, bool) {
	if dc == nil {
		return false, false
	}
	ref, hit, err := dc.Get(metaKey)
	if err != nil || !hit {
		return false, false
	}
	raw, err := os.ReadFile(ref.Path)
	if err != nil || len(raw) != 1 {
		return false, false
	}
	return raw[0] != 0, true
}

func (d *Driver) buildRuntimeUnitCGU(
	ps *overlay.PackageSet,
	spec *target.Spec,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode coro.Mode,
) (*lir.CGU, error) {
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(ps.Sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		pf, perr := parser.ParseFile(fset, sf.Name, sf.Src, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
		if perr != nil {
			return nil, fmt.Errorf("dag: parse runtime/%s: %w", sf.Name, perr)
		}
		if ds := pf.Diagnostics(); len(ds) != 0 {
			return nil, fmt.Errorf("dag: directive errors in runtime/%s: %v", sf.Name, ds)
		}
		astFiles = append(astFiles, pf.AST)
		fileDirs = append(fileDirs, pf.Directives)
	}

	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tcfg := &types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: ps.GoVersion,
		Importer:  types.ImporterFromExportData(nil, nil),
	}
	tpkg, err := tcfg.Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		return nil, fmt.Errorf("dag: typecheck pure-Go runtime: %w", err)
	}

	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         fileDirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeRuntime,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		return nil, fmt.Errorf("dag: goir.BuildPackage pure-Go runtime: %w", err)
	}

	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{
		EntryID:        "runtime",
		KeepAllSafeStd: []string{"runtime"},
	})
	work := goPkg.Derive()
	if err := opt.RunOn(work, facts, opt.Options{Target: spec}); err != nil {
		return nil, fmt.Errorf("dag: stage 4 opt pure-Go runtime: %w", err)
	}
	if err := coro.LowerInto(work, facts, coro.Options{
		Mode:         coroMode,
		OptimizeSize: cfg.OptLevel == build.OptOz,
	}); err != nil {
		return nil, fmt.Errorf("dag: stage 5 coro pure-Go runtime: %w", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("dag: midend verify pure-Go runtime: %w", err)
	}

	cgu, err := lower.Run(work, facts, lower.Options{
		Target:    spec,
		GoVersion: ps.GoVersion,
		GCCaps:    gcProf.Caps(),
		DebugInfo: cfg.DebugInfo,
	})
	if err != nil {
		return nil, fmt.Errorf("dag: stage 6 lower pure-Go runtime: %w", err)
	}
	return cgu, nil
}

// getOrBuildRuntimeUnit compiles the pure-Go runtime from internal/runtime/overlay
// directly through the real 7-stage compiler pipeline (parser -> types -> goir ->
// ipa -> opt -> coro -> lower -> backend.CompileCGU), cached across sessions and
// processes in DiskCache. It also reports whether the compiled runtime unit
// defines an external `runtime.init` function so entry main invokes it.
func (d *Driver) getOrBuildRuntimeUnit(
	diskCache *DiskCache,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
) (ArtifactRef, bool, error) {
	ovCfg := overlay.Config{
		Target:       spec,
		Freestanding: true,
		GCProfile:    gcProfileOverlayTag(gcProf),
		Scheduler:    coroMode.String(),
	}
	if goTC != nil {
		ovCfg.GoVersion = goTC.Version
		ovCfg.GoMinor = goTC.Minor
	}
	ps, err := overlay.Resolve("runtime", ovCfg)
	if err != nil {
		return ArtifactRef{}, false, fmt.Errorf("dag: resolve pure-Go runtime overlay: %w", err)
	}

	h := sha256.New()
	writeLenStr(h, runtimeUnitRevision)
	writeLenStr(h, d.backend.ID())
	fp := d.backend.Fingerprint()
	h.Write(fp[:])
	h.Write(baseCodegenCfg[:])
	h.Write(ps.Hash[:])
	var key [32]byte
	h.Sum(key[:0])

	if diskCache == nil {
		diskCache = d.diskCache
	}
	metaKey := deriveDiskKey("llgo-rt-meta-v1", key)
	var hasInit bool

	ref, hit, err := diskCache.GetOrBuildShared(key, func(_ string, out io.Writer) error {
		cgu, cerr := d.buildRuntimeUnitCGU(ps, spec, cfg, gcProf, coroMode)
		if cerr != nil {
			return cerr
		}
		hasInit = cguDefinesExternalFunc(cgu, "runtime.init")

		rtOpts := backendOpts
		if rtOpts.OptLevel == backend.OptO0 {
			rtOpts.OptLevel = backend.OptO2
		}
		compiled, cerr := d.backend.CompileCGU(cgu, rtOpts)
		if cerr != nil {
			return fmt.Errorf("dag: stage 7 compile pure-Go runtime CGU: %w", cerr)
		}
		payload, perr := selectBackendArtifact(compiled, rtOpts)
		if perr != nil {
			return fmt.Errorf("dag: pure-Go runtime artifact: %w", perr)
		}
		if _, werr := out.Write(payload); werr != nil {
			return werr
		}
		_, _ = diskCache.PutBytes(metaKey, []byte{boolByte(hasInit)})
		return nil
	})
	if err != nil {
		return ArtifactRef{}, false, err
	}
	if hit {
		if v, ok := loadRuntimeInitMeta(diskCache, metaKey); ok {
			hasInit = v
		} else {
			cgu, cerr := d.buildRuntimeUnitCGU(ps, spec, cfg, gcProf, coroMode)
			if cerr != nil {
				return ArtifactRef{}, false, cerr
			}
			hasInit = cguDefinesExternalFunc(cgu, "runtime.init")
			_, _ = diskCache.PutBytes(metaKey, []byte{boolByte(hasInit)})
		}
	}
	return ref, hasInit, nil
}

func computeOverlayDigest(overlay map[string][]byte) [32]byte {
	if len(overlay) == 0 {
		return [32]byte{}
	}
	h := sha256.New()
	writeLenStr(h, "llgo-overlay-v1")
	keys := slices.Sorted(maps.Keys(overlay))
	writeU64(h, uint64(len(keys)))
	for _, k := range keys {
		writeLenStr(h, k)
		v := overlay[k]
		if v == nil {
			h.Write([]byte{0})
			continue
		}
		h.Write([]byte{1})
		sum := sha256.Sum256(v)
		h.Write(sum[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func gcProfileOverlayTag(p gc.Profile) string {
	switch p {
	case gc.ProfileNoGC:
		return "nogc"
	case gc.ProfileTiny:
		return "tiny"
	case gc.ProfileLinear:
		return "linear"
	case gc.ProfileBDWGC:
		return "bdwgc"
	case gc.ProfileArena:
		return "arena"
	default:
		return "precise"
	}
}

func (d *Driver) effectiveOverlayMap(spec *target.Spec, goTC *toolchain.GoToolchain, user map[string][]byte) (map[string][]byte, [32]byte, error) {
	return d.effectiveOverlayMapWithRuntime(spec, goTC, "", "", user)
}

func (d *Driver) effectiveOverlayMapWithRuntime(spec *target.Spec, goTC *toolchain.GoToolchain, gcProf, sched string, user map[string][]byte) (map[string][]byte, [32]byte, error) {
	var base cachedOverlay
	if goTC != nil && goTC.GOROOT != "" && spec != nil {
		var err error
		base, err = d.cachedRuntimeOverlay(spec, goTC, gcProf, sched)
		if err != nil {
			return nil, [32]byte{}, fmt.Errorf("dag: build runtime overlay map: %w", err)
		}
	}
	if len(base.files) == 0 {
		return user, computeOverlayDigest(user), nil
	}
	if len(user) == 0 {
		return base.files, base.digest, nil
	}
	out := make(map[string][]byte, len(base.files)+len(user))
	for k, v := range base.files {
		out[k] = v
	}
	for k, v := range user {
		out[k] = v
	}
	return out, computeOverlayDigest(out), nil
}

func (d *Driver) cachedRuntimeOverlay(spec *target.Spec, goTC *toolchain.GoToolchain, gcProf, sched string) (cachedOverlay, error) {
	effGC := gcProf
	if effGC == "" {
		effGC = spec.GC
	}
	effSched := sched
	if effSched == "" {
		effSched = spec.Scheduler
	}
	if spec.IsBareMetal() {
		if effGC == "" {
			effGC = "nogc"
		}
		if effSched == "" {
			effSched = "none"
		}
	}
	key := fmt.Sprintf("%s/%s/%s/%d/%s/%d/%s/%s", spec.GOOS, spec.GOARCH, spec.Triple, spec.PtrSize(), goTC.GOROOT, goTC.Minor, effGC, effSched)
	d.overlayMu.Lock()
	if m, ok := d.overlayMaps[key]; ok {
		d.overlayMu.Unlock()
		return m, nil
	}
	d.overlayMu.Unlock()

	built, err := overlay.BuildOverlayMap(overlay.Config{
		Target:    spec,
		GOROOT:    goTC.GOROOT,
		GoVersion: goTC.Version,
		GoMinor:   goTC.Minor,
		GCProfile: effGC,
		Scheduler: effSched,
	})
	if err != nil {
		return cachedOverlay{}, err
	}
	entry := cachedOverlay{
		files:  built,
		digest: computeOverlayDigest(built),
	}
	d.overlayMu.Lock()
	d.overlayMaps[key] = entry
	d.overlayMu.Unlock()
	return entry, nil
}
