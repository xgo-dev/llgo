package dag

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"io"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

const runtimeUnitRevision = "llgo-purego-runtime-unit-v1"

// getOrBuildRuntimeUnit compiles the pure-Go runtime from internal/runtime/overlay
// directly through the real 7-stage compiler pipeline (parser -> types -> goir ->
// ipa -> opt -> coro -> lower -> backend.CompileCGU), cached across sessions and
// processes in DiskCache. Zero runtime.c and zero external C compiler calls.
func (d *Driver) getOrBuildRuntimeUnit(
	diskCache *DiskCache,
	spec *target.Spec,
	goTC *toolchain.GoToolchain,
	cfg build.Config,
	gcProf gc.Profile,
	coroMode coro.Mode,
	baseCodegenCfg [32]byte,
	backendOpts backend.Options,
) (ArtifactRef, error) {
	ovCfg := overlay.Config{
		Target:       spec,
		Freestanding: true,
	}
	if goTC != nil {
		ovCfg.GoVersion = goTC.Version
		ovCfg.GoMinor = goTC.Minor
	}
	ps, err := overlay.Resolve("runtime", ovCfg)
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("dag: resolve pure-Go runtime overlay: %w", err)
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
	ref, _, err := diskCache.GetOrBuildShared(key, func(_ string, out io.Writer) error {
		fset := token.NewFileSet()
		astFiles := make([]*ast.File, 0, len(ps.Sources))
		fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
		for _, sf := range ps.Sources {
			pf, perr := parser.ParseFile(fset, sf.Name, sf.Src, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
			if perr != nil {
				return fmt.Errorf("dag: parse runtime/%s: %w", sf.Name, perr)
			}
			if ds := pf.Diagnostics(); len(ds) != 0 {
				return fmt.Errorf("dag: directive errors in runtime/%s: %v", sf.Name, ds)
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
			return fmt.Errorf("dag: typecheck pure-Go runtime: %w", err)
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
			return fmt.Errorf("dag: goir.BuildPackage pure-Go runtime: %w", err)
		}

		facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "runtime"})
		work := goPkg.Derive()
		if err := opt.RunOn(work, facts, opt.Options{Target: spec}); err != nil {
			return fmt.Errorf("dag: stage 4 opt pure-Go runtime: %w", err)
		}
		if err := coro.LowerInto(work, facts, coro.Options{
			Mode:         coroMode,
			OptimizeSize: cfg.OptLevel == build.OptOz,
		}); err != nil {
			return fmt.Errorf("dag: stage 5 coro pure-Go runtime: %w", err)
		}
		if err := work.VerifyAndFreeze(); err != nil {
			return fmt.Errorf("dag: midend verify pure-Go runtime: %w", err)
		}

		cgu, err := lower.Run(work, facts, lower.Options{
			Target:    spec,
			GoVersion: ps.GoVersion,
			GCCaps:    gcProf.Caps(),
			DebugInfo: cfg.DebugInfo,
		})
		if err != nil {
			return fmt.Errorf("dag: stage 6 lower pure-Go runtime: %w", err)
		}

		rtOpts := backendOpts
		if rtOpts.OptLevel == backend.OptO0 {
			rtOpts.OptLevel = backend.OptO2
		}
		compiled, err := d.backend.CompileCGU(cgu, rtOpts)
		if err != nil {
			return fmt.Errorf("dag: stage 7 compile pure-Go runtime CGU: %w", err)
		}
		payload, err := selectBackendArtifact(compiled, rtOpts)
		if err != nil {
			return fmt.Errorf("dag: pure-Go runtime artifact: %w", err)
		}
		_, err = out.Write(payload)
		return err
	})
	return ref, err
}

func (d *Driver) effectiveOverlayMap(spec *target.Spec, goTC *toolchain.GoToolchain, user map[string][]byte) map[string][]byte {
	var base map[string][]byte
	if goTC != nil && goTC.GOROOT != "" && spec != nil {
		base = d.cachedRuntimeOverlay(spec, goTC)
	}
	if len(base) == 0 {
		return user
	}
	if len(user) == 0 {
		return base
	}
	out := make(map[string][]byte, len(base)+len(user))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range user {
		out[k] = v
	}
	return out
}

func (d *Driver) cachedRuntimeOverlay(spec *target.Spec, goTC *toolchain.GoToolchain) map[string][]byte {
	key := fmt.Sprintf("%s/%s/%d/%s/%d", spec.GOOS, spec.GOARCH, spec.PtrSize(), goTC.GOROOT, goTC.Minor)
	d.overlayMu.Lock()
	if m, ok := d.overlayMaps[key]; ok {
		d.overlayMu.Unlock()
		return m
	}
	d.overlayMu.Unlock()

	built, err := overlay.BuildOverlayMap(overlay.Config{
		Target:    spec,
		GOROOT:    goTC.GOROOT,
		GoVersion: goTC.Version,
		GoMinor:   goTC.Minor,
	})
	if err != nil {
		return nil
	}
	d.overlayMu.Lock()
	d.overlayMaps[key] = built
	d.overlayMu.Unlock()
	return built
}
