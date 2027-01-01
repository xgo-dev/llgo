package dag

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func (d *Driver) effectiveDiskCache(overrideDir string) (*DiskCache, error) {
	clean := strings.TrimSpace(overrideDir)
	if clean == "" || filepath.Clean(clean) == d.diskCache.Dir() {
		return d.diskCache, nil
	}
	return OpenDiskCache(clean, DiskCacheOptions{Verify: d.diskCache.Verify()})
}

func (d *Driver) resolveTarget(explicit *target.Spec) (*target.Spec, error) {
	if explicit != nil {
		return explicit, nil
	}
	d.tcMu.Lock()
	defer d.tcMu.Unlock()
	if d.defaultTgt != nil {
		return d.defaultTgt, nil
	}
	spec, err := target.Resolve("", "", "")
	if err != nil {
		return nil, err
	}
	d.defaultTgt = spec
	return spec, nil
}

func (d *Driver) resolveGoToolchain(cfg build.Config) (*toolchain.GoToolchain, error) {
	if cfg.Toolchain != nil && cfg.Toolchain.Go != nil {
		return cfg.Toolchain.Go, nil
	}
	d.tcMu.Lock()
	defer d.tcMu.Unlock()
	if d.goTC != nil {
		return d.goTC, nil
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		return nil, err
	}
	d.goTC = goTC
	return goTC, nil
}

type nativeTCFlight struct {
	done chan struct{}
	nt   *toolchain.NativeToolchain
	err  error
}

func (d *Driver) resolveNativeToolchain(cfg build.Config, spec *target.Spec, cacheDir string) (*toolchain.NativeToolchain, error) {
	var partialOverlay *toolchain.NativeToolchain
	if cfg.Toolchain != nil && cfg.Toolchain.Native != nil {
		if strings.TrimSpace(cfg.Toolchain.Native.Clang) != "" || strings.TrimSpace(cfg.Toolchain.Native.Linker) != "" {
			return cfg.Toolchain.Native, nil
		}
		partialOverlay = cfg.Toolchain.Native
	}
	mergeOverlay := func(base *toolchain.NativeToolchain) *toolchain.NativeToolchain {
		if partialOverlay == nil || base == nil {
			return base
		}
		cp := *base
		if partialOverlay.SDKPath != "" {
			cp.SDKPath = partialOverlay.SDKPath
		}
		if partialOverlay.EspClang != "" {
			cp.EspClang = partialOverlay.EspClang
		}
		if partialOverlay.ClangXX != "" {
			cp.ClangXX = partialOverlay.ClangXX
		}
		return &cp
	}
	cleanCacheDir := ""
	if cacheDir != "" {
		cleanCacheDir = filepath.Clean(cacheDir)
	}
	key := spec.GOOS + "/" + spec.GOARCH + "/" + spec.Triple + "\x00" + cleanCacheDir
	d.tcMu.Lock()
	if nt, ok := d.nativeByID[key]; ok {
		d.tcMu.Unlock()
		return mergeOverlay(nt), nil
	}
	if nt, ok := d.nativeByID["default"]; ok {
		d.tcMu.Unlock()
		return mergeOverlay(nt), nil
	}
	if fl, ok := d.nativeInFlight[key]; ok {
		d.tcMu.Unlock()
		<-fl.done
		return mergeOverlay(fl.nt), fl.err
	}
	fl := &nativeTCFlight{done: make(chan struct{})}
	if d.nativeInFlight == nil {
		d.nativeInFlight = make(map[string]*nativeTCFlight)
	}
	d.nativeInFlight[key] = fl
	d.tcMu.Unlock()

	var (
		nt        *toolchain.NativeToolchain
		err       error
		cacheable bool
	)
	defer func() {
		d.tcMu.Lock()
		if err == nil && cacheable {
			if d.nativeByID == nil {
				d.nativeByID = make(map[string]*toolchain.NativeToolchain)
			}
			d.nativeByID[key] = nt
		}
		delete(d.nativeInFlight, key)
		fl.nt = nt
		fl.err = err
		close(fl.done)
		d.tcMu.Unlock()
	}()

	clangAnchor := d.clangPath
	if clangAnchor == "" {
		if cl, ok := d.backend.(backend.ClangLocator); ok {
			clangAnchor = strings.TrimSpace(cl.ClangPath())
		}
	}
	nt, err = toolchain.ResolveNative(toolchain.NativeOptions{
		Target:   spec,
		Clang:    clangAnchor,
		CacheDir: cleanCacheDir,
	})
	if err != nil {
		// Allow an uncached clang/lld fallback for host native builds,
		// bare-metal embedded targets, and Wasm targets when ResolveNative
		// cannot complete full discovery (for example, when no clang anchor
		// is configured and llvm-config is absent, or when linker lookup
		// needs the clang-sibling/PATH fallback). Never cache degraded
		// fallbacks so subsequent builds retry full native toolchain resolution.
		isEmbedded := spec.IsBareMetal()
		isWasm := spec.IsWasm()
		if isEmbedded || isWasm || (spec.GOOS == runtime.GOOS && spec.GOARCH == runtime.GOARCH) {
			if clang, cerr := d.resolveClangPath(nil); cerr == nil {
				fallback := &toolchain.NativeToolchain{Clang: clang}
				if isWasm {
					if lld := findFallbackLinker(clang, "wasm-ld"); lld != "" {
						fallback.Linker = lld
					}
				} else if isEmbedded || spec.IsLinux() {
					if lld := findFallbackLinker(clang, "ld.lld"); lld != "" {
						fallback.Linker = lld
					}
				} else if spec.IsDarwin() {
					if out, xerr := exec.Command("xcrun", "--show-sdk-path").Output(); xerr == nil {
						fallback.SDKPath = strings.TrimSpace(string(out))
					}
					fallback.Linker = "/usr/bin/ld"
				} else if spec.IsWindows() {
					if lld := findWindowsFallbackLinker(clang); lld != "" {
						fallback.Linker = lld
					}
				}
				nt, err = fallback, nil
				return mergeOverlay(nt), nil
			}
		}
		return nil, err
	}

	cacheable = true
	return mergeOverlay(nt), nil
}

func findWindowsFallbackLinker(clangPath string) string {
	return findWindowsFallbackLinkerWith(clangPath, func(p string) bool {
		info, err := os.Stat(p)
		return err == nil && !info.IsDir()
	}, exec.LookPath)
}

func findFallbackLinker(clangPath string, names ...string) string {
	return findFallbackLinkerWith(clangPath, names, func(p string) bool {
		info, err := os.Stat(p)
		return err == nil && !info.IsDir()
	}, exec.LookPath)
}

func findWindowsFallbackLinkerWith(clangPath string, isFile func(string) bool, lookPath func(string) (string, error)) string {
	return findFallbackLinkerWith(clangPath, []string{"lld-link.exe", "lld-link"}, isFile, lookPath)
}

func findFallbackLinkerWith(clangPath string, names []string, isFile func(string) bool, lookPath func(string) (string, error)) string {
	if clangPath != "" {
		dir := dirWithAnySep(clangPath)
		if dir != "" {
			sep := string(filepath.Separator)
			if strings.Contains(clangPath, `\`) && !strings.Contains(clangPath, "/") {
				sep = `\`
			} else if strings.Contains(clangPath, "/") && !strings.Contains(clangPath, `\`) {
				sep = "/"
			}
			for _, name := range names {
				cand := strings.TrimRight(dir, `/\`) + sep + name
				if isFile(cand) {
					return cand
				}
			}
		}
	}
	if lookPath != nil {
		for _, name := range names {
			if p, err := lookPath(name); err == nil && p != "" {
				return p
			}
		}
	}
	return ""
}

func dirWithAnySep(p string) string {
	idx := strings.LastIndexAny(p, `/\`)
	if idx <= 0 {
		return ""
	}
	return p[:idx]
}

func (d *Driver) resolveClangPath(native *toolchain.NativeToolchain) (string, error) {
	return resolveClangFromConfig(d.clangPath, native)
}

func resolveOutputPath(cfg build.Config, spec *target.Spec, entry *packages.GraphNode) (string, error) {
	var p string
	if cfg.OutputPath != "" {
		if filepath.IsAbs(cfg.OutputPath) || cfg.Dir == "" {
			p = cfg.OutputPath
		} else {
			p = filepath.Join(cfg.Dir, cfg.OutputPath)
		}
	} else {
		name := "a.out"
		if entry != nil {
			if base := filepath.Base(entry.Dir); base != "" && base != "." && base != string(filepath.Separator) {
				name = base
			}
		}
		if spec != nil && spec.IsWindows() && !strings.HasSuffix(strings.ToLower(name), ".exe") {
			name += ".exe"
		}
		if cfg.Dir != "" {
			p = filepath.Join(cfg.Dir, name)
		} else {
			p = name
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("dag: resolve output path %q: %w", p, err)
	}
	return abs, nil
}

func toBackendOptLevel(l build.OptLevel) backend.OptLevel {
	switch l {
	case build.OptO0:
		return backend.OptO0
	case build.OptO1:
		return backend.OptO1
	case build.OptO2:
		return backend.OptO2
	case build.OptO3:
		return backend.OptO3
	case build.OptOs:
		return backend.OptOs
	case build.OptOz:
		return backend.OptOz
	default:
		return backend.OptO0
	}
}

func toLinkerBuildMode(m build.BuildMode) linker.BuildMode {
	switch m {
	case build.ModeCArchive:
		return linker.BuildModeCArchive
	case build.ModeCShared:
		return linker.BuildModeCShared
	case build.ModePlugin:
		return linker.BuildModePlugin
	default:
		return linker.BuildModeExe
	}
}

func toLinkerLTOMode(lto string) linker.LTOMode {
	switch strings.ToLower(strings.TrimSpace(lto)) {
	case "thin":
		return linker.LTOThin
	case "full":
		return linker.LTOFull
	default:
		return linker.LTOOff
	}
}

func toLinkerCRTMode(m build.CRTMode) (linker.CRTMode, error) {
	switch m {
	case build.CRTAuto:
		return linker.CRTAuto, nil
	case build.CRTSystem:
		return linker.CRTSystem, nil
	case build.CRTNone:
		return linker.CRTNone, nil
	case build.CRTHostOwned:
		return linker.CRTHostOwned, nil
	default:
		return linker.CRTAuto, fmt.Errorf("dag: unsupported CRT mode %s", m)
	}
}

func toLinkerWindowsCRT(s string) (linker.WindowsCRT, error) {
	norm, err := build.ParseWindowsCRT(s)
	if err != nil {
		return linker.WindowsCRTAuto, fmt.Errorf("dag: %w", err)
	}
	return linker.ParseWindowsCRT(norm)
}

// detectCInterop reports whether the build uses CGo, sibling C/C++/ObjC sources
// requiring host CRT/stdlib, or external C libraries/frameworks/archives/bypass
// linker flags requiring libc/CRT. Freestanding sibling .c board-initialization
// files (without CGo or external C libraries) and board linker scripts are
// allowed under CRTNone ONLY on bare-metal/embedded targets.
func detectCInterop(prepared *preparedBuild, cgoFrameworks, cgoLibs, extraLinkFlags []string) bool {
	if len(cgoFrameworks) > 0 || len(cgoLibs) > 0 {
		return true
	}
	if prepared == nil {
		return linker.HasExternalCLibFlags(extraLinkFlags) || linker.HasLinkerScriptFlags(extraLinkFlags)
	}
	isEmbedded := prepared.spec != nil && prepared.spec.IsBareMetal()
	for _, pkgPath := range prepared.reachableOrder {
		if l2 := prepared.l2ByPkg[pkgPath]; l2 != nil && l2.cgoMeta != nil {
			return true
		}
		if node := prepared.nodeByPkg[pkgPath]; node != nil {
			for _, nf := range node.NativeFiles {
				switch strings.ToLower(filepath.Ext(nf)) {
				case ".cc", ".cpp", ".cxx", ".m", ".mm":
					return true
				case ".c":
					if !isEmbedded {
						return true
					}
				}
			}
		}
	}
	if prepared.spec != nil {
		if linker.HasExternalCLibFlags(prepared.spec.LDFlags) {
			return true
		}
		if !isEmbedded && linker.HasLinkerScriptFlags(prepared.spec.LDFlags) {
			return true
		}
	}
	if linker.HasExternalCLibFlags(extraLinkFlags) {
		return true
	}
	return !isEmbedded && linker.HasLinkerScriptFlags(extraLinkFlags)
}

func resolveRuntimeCapability(spec *target.Spec, explicitGC, explicitSched string) (rtcontract.RuntimeCapability, error) {
	rtCap, err := rtcontract.ResolveRuntimeCapability(spec, explicitGC, explicitSched)
	if err != nil {
		return rtcontract.RuntimeCapability{}, fmt.Errorf("dag: %w", err)
	}
	return rtCap, nil
}

func coroModeFromCapability(rtCap rtcontract.RuntimeCapability) compiler.CoroMode {
	if rtCap.NeedsCoroSplit {
		return compiler.CoroStackless
	}
	return compiler.CoroNone
}

func parseGCProfile(explicit string, spec *target.Spec) (gc.Profile, string, error) {
	prof, name, err := rtcontract.ResolveGCProfile(spec, explicit)
	if err != nil {
		return gc.ProfilePrecise, "", fmt.Errorf("dag: %w", err)
	}
	return prof, name, nil
}

func toBackendPCLNMode(m build.PCLNMode) backend.PCLNMode {
	switch m {
	case build.PCLNExternal:
		return backend.PCLNExternal
	case build.PCLNNone:
		return backend.PCLNNone
	default:
		return backend.PCLNEmbedded
	}
}

func effectiveBuildDebugInfo(spec *target.Spec, cfg build.Config, ldSpec build.LDFlagsSpec, isIR bool) bool {
	return effectiveBuildDebugInfoWithArtifact(spec, cfg, ldSpec, isIR)
}

// makeLowerOptions configures lowering for one package. On native OS targets,
// LineTablesOnly metadata is emitted even when user DWARF is omitted unless
// pclnMode == build.PCLNNone, so codegen can harvest exact post-optimization
// PC-to-line and inline-frame mappings and strip DWARF before writing objects.
// When -trimpath is enabled, GoIR trims recorded source paths before they reach
// .llgo_pcln and DWARF metadata.
func makeLowerOptions(
	spec *target.Spec,
	goVersion string,
	gcProf gc.Profile,
	debugInfo bool,
	pclnMode build.PCLNMode,
	ltoBitcode bool,
	overrides map[string]string,
) compiler.LowerOptions {
	// Embedded PCLN is guaranteed present at runtime only on native non-LTO
	// builds: LTO emits bitcode without per-object .llgo_pcln extraction, and
	// external .pclntab sidecars may be absent or unloaded at runtime.
	emitPCLN := spec != nil && !spec.IsBareMetal() && !spec.IsEmbedded() && !spec.IsWasm() &&
		pclnMode == build.PCLNEmbedded && !ltoBitcode
	needLineTables := !debugInfo && spec != nil && !spec.IsBareMetal() &&
		((!spec.IsWasm() && pclnMode != build.PCLNNone) || (spec.IsWasm() && pclnMode == build.PCLNExternal))
	return compiler.LowerOptions{
		Target:          spec,
		GoVersion:       goVersion,
		GCCaps:          gcProf.Caps(),
		DebugInfo:       debugInfo || needLineTables,
		LineTablesOnly:  needLineTables,
		EmitPCLN:        emitPCLN,
		StringOverrides: overrides,
	}
}

func parseCoroMode(explicit string, spec *target.Spec) (compiler.CoroMode, error) {
	mode, err := compiler.ParseCoroMode(explicit, spec)
	if err != nil {
		return mode, fmt.Errorf("dag: %w", err)
	}
	return mode, nil
}

func parseLTOMode(lto string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(lto)) {
	case "", "off":
		return false, nil
	case "thin", "full":
		return true, nil
	default:
		return false, fmt.Errorf("dag: unsupported LTO mode %q (expected off|thin|full)", lto)
	}
}

func effectiveRelocationModel(spec *target.Spec, mode build.BuildMode) string {
	if spec == nil {
		return ""
	}
	if rm := strings.TrimSpace(spec.RelocationModel); rm != "" {
		return rm
	}
	if (mode == build.ModeCArchive || mode == build.ModeCShared || mode == build.ModePlugin) &&
		!spec.IsWasm() && !spec.IsBareMetal() &&
		(spec.IsLinux() || spec.Caps().Has(target.CapELF)) {
		return "pic"
	}
	return ""
}

// makeBackendOptions builds backend codegen options. External PCLN extraction
// requires EmitObject (non-LTO); invalid LTO + external PCLN combinations are
// rejected upfront by build.ValidatePCLNConfig.
func makeBackendOptions(spec *target.Spec, cfg build.Config, ltoEnabled, emitIR, emitArtifact bool) backend.Options {
	targetSpec := spec
	if spec != nil {
		if rm := effectiveRelocationModel(spec, cfg.Mode); rm != "" && rm != strings.TrimSpace(spec.RelocationModel) {
			cp := *spec
			cp.RelocationModel = rm
			targetSpec = &cp
		}
	}
	ldSpec, _ := build.ParseLDFlags(cfg.LDFlags)
	effDbg := effectiveBuildDebugInfo(spec, cfg, ldSpec, emitIR)
	return backend.Options{
		Target:      targetSpec,
		OptLevel:    toBackendOptLevel(cfg.OptLevel),
		EmitIR:      emitIR,
		EmitObject:  emitArtifact && !ltoEnabled,
		EmitBitcode: emitArtifact && ltoEnabled,
		LTOThin:     ltoEnabled && strings.EqualFold(strings.TrimSpace(cfg.LTO), "thin"),
		DebugInfo:   effDbg,
		PCLNMode:    toBackendPCLNMode(cfg.PCLNMode),
		Race:        cfg.Race,
		ASan:        cfg.ASan,
		MSan:        cfg.MSan,
		LLVMPGO:     cfg.LLVMPGO,
	}
}

func appendUniqueStrings(dst []string, items ...string) []string {
	for _, it := range items {
		if it != "" && !slices.Contains(dst, it) {
			dst = append(dst, it)
		}
	}
	return dst
}

func computeTransitiveDeps(
	topo []*packages.GraphNode,
	pkgPathByID map[string]string,
	nodeByPkg map[string]*packages.GraphNode,
) map[string][]string {
	out := make(map[string][]string, len(topo))
	for _, n := range topo {
		p := pkgPathByID[n.ID]
		seen := make(map[string]struct{})
		var visit func(cur *packages.GraphNode)
		visit = func(cur *packages.GraphNode) {
			for _, depID := range cur.Imports {
				dp, ok := pkgPathByID[depID]
				if !ok || dp == p {
					continue
				}
				if _, dup := seen[dp]; dup {
					continue
				}
				seen[dp] = struct{}{}
				if dn := nodeByPkg[dp]; dn != nil {
					visit(dn)
				}
			}
		}
		visit(n)
		list := make([]string, 0, len(seen))
		for dp := range seen {
			list = append(list, dp)
		}
		slices.Sort(list)
		out[p] = list
	}
	return out
}

func effectiveBuildTagsForConfig(tags []string, gcProfile string, spec *target.Spec) []string {
	effGC := strings.TrimSpace(gcProfile)
	if effGC == "" && spec != nil {
		effGC = strings.TrimSpace(spec.GC)
	}
	if !strings.EqualFold(effGC, "bdwgc") || slices.Contains(tags, "llgo_bdwgc") ||
		(spec != nil && slices.Contains(spec.BuildTags, "llgo_bdwgc")) {
		return tags
	}
	out := make([]string, len(tags)+1)
	copy(out, tags)
	out[len(tags)] = "llgo_bdwgc"
	return out
}

func hasSpecializableImport(graph *packages.Graph, entry *packages.GraphNode) bool {
	if entry == nil {
		return false
	}
	for _, depID := range entry.Imports {
		p := depID
		if graph != nil {
			if dn := graph.Node(depID); dn != nil && dn.PkgPath != "" {
				p = dn.PkgPath
			}
		}
		switch p {
		case "fmt", "encoding/binary", "encoding/json":
			return true
		}
	}
	return false
}

type testRunHost struct {
	d *Driver
}

func (h *testRunHost) ValidateConfig(cfg build.Config) error {
	return validateBuildConfig(cfg)
}

func (h *testRunHost) ResolveTarget(explicit *target.Spec) (*target.Spec, error) {
	return h.d.resolveTarget(explicit)
}

func (h *testRunHost) ResolveGoToolchain(cfg build.Config) (*toolchain.GoToolchain, error) {
	return h.d.resolveGoToolchain(cfg)
}

func (h *testRunHost) EffectiveOverlayMap(spec *target.Spec, goTC *toolchain.GoToolchain, cfg build.Config) (map[string][]byte, error) {
	userOverlay, err := effectiveUserOverlay(cfg)
	if err != nil {
		return nil, err
	}
	ov, _, err := h.d.effectiveOverlayMapWithRuntime(spec, goTC, cfg.GCProfile, cfg.CoroMode, cfg.SanitizerEnabled(), cfg.BuildTags, userOverlay)
	return ov, err
}

func (h *testRunHost) BuildWithGraph(ctx context.Context, cfg build.Config, preloaded *packages.Graph) (*build.Result, error) {
	res, _, err := h.d.buildWithGraph(withTestBuildMode(ctx), cfg, preloaded)
	return res, err
}

func (h *testRunHost) CacheDir(cfg build.Config) string {
	if c := strings.TrimSpace(cfg.CacheDir); c != "" {
		return filepath.Clean(c)
	}
	if h.d != nil && h.d.diskCache != nil {
		return h.d.diskCache.Dir()
	}
	return ""
}

type nativeTCProbeResult struct {
	tc  *toolchain.NativeToolchain
	err error
}

type nativeTCProbe struct {
	spec *target.Spec
	ch   chan nativeTCProbeResult
}

// startNativeToolchainProbe begins resolving the native linker/SDK toolchain
// concurrently with Stage 0-6 frontend and codegen so cold-cache probes do not
// sit on the serial link critical path.
func (d *Driver) startNativeToolchainProbe(cfg build.Config, cacheDir string) *nativeTCProbe {
	earlySpec, _ := d.resolveTarget(cfg.Target)
	if earlySpec == nil {
		return nil
	}
	p := &nativeTCProbe{
		spec: earlySpec,
		ch:   make(chan nativeTCProbeResult, 1),
	}
	go func() {
		tc, err := d.resolveNativeToolchain(cfg, earlySpec, cacheDir)
		p.ch <- nativeTCProbeResult{tc: tc, err: err}
	}()
	return p
}

func (p *nativeTCProbe) resolve(d *Driver, cfg build.Config, spec *target.Spec, cacheDir string) (*toolchain.NativeToolchain, error) {
	if p != nil && p.spec.GOOS == spec.GOOS && p.spec.GOARCH == spec.GOARCH && p.spec.Triple == spec.Triple {
		res := <-p.ch
		return res.tc, res.err
	}
	return d.resolveNativeToolchain(cfg, spec, cacheDir)
}
