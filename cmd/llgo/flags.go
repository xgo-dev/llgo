package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/internal/wasmworkers"
	"github.com/xgo-dev/llgo/target"
)

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, " ") }
func (m *multiStringFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

type cliFlags struct {
	dir                 string
	output              string
	forceRebuild        bool
	optO0               bool
	optO1               bool
	optO2               bool
	optO3               bool
	optOs               bool
	optOz               bool
	optSelected         bool
	optVal              build.OptLevel
	gcflags             multiStringFlag
	ldflags             multiStringFlag
	pclntab             string
	pclntabLoad         string
	debugTrace          string
	cacheDir            string
	gcProfile           string
	coroMode            string
	scheduler           string
	tags                string
	buildMode           string
	lto                 string
	modMode             string
	modFile             string
	modCacheRW          bool
	overlayFile         string
	trimpath            bool
	debugInfo           bool
	race                bool
	asan                bool
	msan                bool
	cover               bool
	coverMode           string
	coverPkg            string
	pgo                 string
	llvmPGO             string
	pthreadStackSize    byteSizeFlag
	jobs                int
	verbose             bool
	targetName          string
	triple              string
	cpu                 string
	mcpu                string
	features            string
	mattr               string
	linkerScript        string
	wasmProfile         string
	sizeReport          bool
	sizeFormat          string
	sizeLevel           string
	debugArtifact       string
	outBin              bool
	outHex              bool
	outImg              bool
	outUF2              bool
	outZip              bool
	emulator            bool
	port                string
	baudRate            int
	wasmStrip           string
	wasmFS              string
	forceEspClang       bool
	resolvedWasmStrip   wasmworkers.StripMode
	resolvedWasmFS      wasmworkers.FSMode
	resolvedWasmWorkers wasmworkers.Config
}

func (f *cliFlags) optLevel() build.OptLevel {
	return f.resolveOptLevel(nil, strings.TrimSpace(f.pgo), f.dir, "")
}

func (f *cliFlags) hasExplicitOpt() bool {
	return f.optSelected || f.optO3 || f.optO2 || f.optO1 || f.optOs || f.optOz || f.optO0
}

func (f *cliFlags) resolveOptLevel(spec *target.Spec, pgoProfile, dir, mainDir string) build.OptLevel {
	if f.optSelected {
		return f.optVal
	}
	switch {
	case f.optO3:
		return build.OptO3
	case f.optO2:
		return build.OptO2
	case f.optO1:
		return build.OptO1
	case f.optOs:
		return build.OptOs
	case f.optOz:
		return build.OptOz
	case f.optO0:
		return build.OptO0
	}
	if spec != nil && (spec.IsBareMetal() || spec.IsWasm()) {
		return build.OptOz
	}
	lto := strings.ToLower(strings.TrimSpace(f.lto))
	pgoOn := false
	if p := strings.TrimSpace(pgoProfile); p != "" && !strings.EqualFold(p, "off") {
		if strings.EqualFold(p, "auto") {
			_, pgoOn, _ = pgo.ResolvePath(p, dir, mainDir)
		} else {
			pgoOn = true
		}
	}
	llvmPGO := strings.TrimSpace(f.llvmPGO)
	llvmPGOOn := llvmPGO != "" && !strings.EqualFold(llvmPGO, "off")
	if lto == "thin" || lto == "full" || pgoOn || llvmPGOOn {
		return build.OptO2
	}
	return build.OptOs
}

func (f *cliFlags) applyPatternPGOOpt(cfg *build.Config, dir string, patterns []string) {
	if cfg == nil || f.hasExplicitOpt() || !strings.EqualFold(strings.TrimSpace(cfg.PGOProfile), "auto") {
		return
	}
	cfg.OptLevel = f.resolveOptLevel(cfg.Target, cfg.PGOProfile, dir, inferMainPkgDir(dir, patterns))
}

func inferMainPkgDir(workDir string, patterns []string) string {
	if len(patterns) == 0 {
		return workDir
	}
	p := strings.TrimSpace(patterns[0])
	if p == "" || strings.Contains(p, "...") {
		return workDir
	}
	if strings.HasSuffix(p, ".go") {
		p = filepath.Dir(p)
	}
	if !filepath.IsAbs(p) && strings.TrimSpace(workDir) != "" {
		p = filepath.Join(workDir, p)
	}
	if st, err := os.Stat(p); err == nil && st.IsDir() {
		return p
	}
	return workDir
}

func (f *cliFlags) bindOptFlag(fs *flag.FlagSet, field *bool, name string, level build.OptLevel, usage string) {
	fs.BoolFunc(name, usage, func(v string) error {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return err
		}
		*field = b
		if b {
			f.optSelected = true
			f.optVal = level
		} else if f.optSelected && f.optVal == level {
			f.optSelected = false
			f.optVal = build.OptO0
		}
		return nil
	})
}

// gcFlagsDisableOpt parses Go-compatible -gcflags="[pattern=]arg list" entries
// and matches gc's -N and -l semantics:
//   - -N (non-zero count/value) disables optimization.
//   - -l is a counter where 0 means default (inlining enabled), 1 (-l or -l=1)
//     disables inlining, and >= 2 enables more aggressive inlining.
//
// Other gc-specific flags (e.g. -l=4) are ignored here; -d=converthash is
// parsed separately via build.ParseGCFlagsConverthash.
func gcFlagsDisableOpt(entries []string) bool {
	nCount := 0
	lCount := 0
	for _, entry := range entries {
		payload := strings.TrimSpace(entry)
		if payload == "" {
			continue
		}
		if eq := strings.IndexByte(payload, '='); eq > 0 && !strings.HasPrefix(payload, "-") {
			// Strip optional package pattern prefix such as "all=" or "./...=".
			prefix := payload[:eq]
			if !strings.ContainsAny(prefix, " \t") {
				payload = strings.TrimSpace(payload[eq+1:])
			}
		}
		tokens, err := build.SplitFlagString(payload)
		if err != nil {
			continue
		}
		for _, tok := range tokens {
			if !strings.HasPrefix(tok, "-") || tok == "-" {
				continue
			}
			name, val, hasEq := strings.Cut(strings.TrimLeft(tok, "-"), "=")
			switch name {
			case "N":
				nCount = applyGCCountFlag(nCount, val, hasEq)
			case "l":
				lCount = applyGCCountFlag(lCount, val, hasEq)
			}
		}
	}
	return nCount != 0 || lCount == 1
}

func applyGCCountFlag(cur int, val string, hasEq bool) int {
	if !hasEq {
		return cur + 1
	}
	if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil {
		return n
	}
	if b, err := strconv.ParseBool(strings.TrimSpace(val)); err == nil {
		if b {
			return cur + 1
		}
		return 0
	}
	return cur
}

func (f *cliFlags) parseBuildMode() (build.BuildMode, error) {
	switch strings.ToLower(strings.TrimSpace(f.buildMode)) {
	case "", "exe", "default":
		return build.ModeExe, nil
	case "c-archive":
		return build.ModeCArchive, nil
	case "c-shared":
		return build.ModeCShared, nil
	case "plugin":
		return build.ModePlugin, nil
	default:
		return build.ModeExe, fmt.Errorf("unsupported -buildmode %q", f.buildMode)
	}
}

func (f *cliFlags) bind(fs *flag.FlagSet) {
	f.bindWithOutput(fs, true)
}

func (f *cliFlags) bindWithOutput(fs *flag.FlagSet, allowOutput bool) {
	f.bindFlags(fs, allowOutput, true)
}

func (f *cliFlags) bindFlags(fs *flag.FlagSet, allowOutput, includeVerbose bool) {
	fs.StringVar(&f.dir, "C", "", "change to dir before running the command (must be first flag)")
	if allowOutput {
		fs.StringVar(&f.output, "o", "", "output file path")
	}
	fs.BoolVar(&f.forceRebuild, "a", false, "force rebuilding of packages that are already up-to-date")
	f.bindOptFlag(fs, &f.optO0, "O0", build.OptO0, "optimization level O0")
	f.bindOptFlag(fs, &f.optO1, "O1", build.OptO1, "optimization level O1")
	f.bindOptFlag(fs, &f.optO2, "O2", build.OptO2, "optimization level O2")
	f.bindOptFlag(fs, &f.optO3, "O3", build.OptO3, "optimization level O3")
	f.bindOptFlag(fs, &f.optOs, "Os", build.OptOs, "optimization level Os")
	f.bindOptFlag(fs, &f.optOz, "Oz", build.OptOz, "optimization level Oz")
	fs.Var(&f.gcflags, "gcflags", "Go compiler flags (honors -N, -l=1, and -lang=go1.XX; ignores other gc-specific flags)")
	fs.Var(&f.ldflags, "ldflags", "linker flags (e.g. -X pkg.Var=val, -s, -w, -extld, -extldflags, -compressdwarf)")
	fs.StringVar(&f.pclntab, "pclntab", "embedded", "PCLN metadata mode: embedded, external, or none")
	fs.StringVar(&f.pclntabLoad, "pclntab-load", "lazy", "PCLN loading policy: lazy, required, background, or none (non-lazy requires -pclntab=external)")
	fs.StringVar(&f.debugTrace, "debug-trace", "", "write Chrome/Perfetto JSON build trace to path")
	fs.StringVar(&f.cacheDir, "cache-dir", "", "on-disk artifact cache directory")
	fs.StringVar(&f.gcProfile, "gc", "", "GC profile (none|nogc|bump|leaking|tiny|compact|conservative|precise|linear; bdwgc and arena are not yet implemented)")
	fs.StringVar(&f.coroMode, "coro", "", "coroutine mode (none|single|cooperative|stackless|tasks|cores; stackful and pthread are not yet implemented)")
	fs.StringVar(&f.scheduler, "scheduler", "", "scheduler mode (none|single|cooperative|stackless|tasks|cores; stackful and pthread are not yet implemented)")
	fs.StringVar(&f.tags, "tags", "", "comma- or space-separated build tags")
	fs.StringVar(&f.buildMode, "buildmode", "exe", "build mode (exe|c-archive|c-shared|plugin)")
	fs.StringVar(&f.lto, "lto", "", "LTO mode (off|thin|full)")
	fs.StringVar(&f.modMode, "mod", "", "module download mode to use (readonly|vendor|mod)")
	fs.StringVar(&f.modFile, "modfile", "", "read an alternate go.mod file")
	fs.BoolVar(&f.modCacheRW, "modcacherw", false, "leave newly-created directories in the module cache read-write")
	fs.StringVar(&f.overlayFile, "overlay", "", "read a JSON config file that provides an overlay for build operations")
	fs.BoolVar(&f.trimpath, "trimpath", false, "remove all file system paths from the resulting executable")
	fs.BoolVar(&f.debugInfo, "g", false, "emit DWARF debug information")
	fs.BoolVar(&f.race, "race", false, "enable thread sanitizer instrumentation")
	fs.BoolVar(&f.asan, "asan", false, "enable address sanitizer instrumentation")
	fs.BoolVar(&f.cover, "cover", false, "enable coverage analysis")
	fs.StringVar(&f.coverMode, "covermode", "", "set mode for coverage analysis: set, count, atomic (default set, or atomic with -race)")
	fs.StringVar(&f.coverPkg, "coverpkg", "", "comma-separated list of package patterns to apply coverage analysis to")
	fs.StringVar(&f.pgo, "pgo", "", "enable profile-guided optimization: off, auto, or path to CPU pprof file")
	fs.StringVar(&f.llvmPGO, "llvmpgo", "", "LLVM IR PGO mode or .profdata path")
	fs.IntVar(&f.jobs, "j", 0, "parallel build jobs")
	fs.IntVar(&f.jobs, "p", 0, "parallel build jobs (alias for -j)")
	if includeVerbose {
		fs.BoolVar(&f.verbose, "v", false, "print structured build timings and cache metrics")
	}
	fs.StringVar(&f.targetName, "target", "", "named target preset or target JSON path")
	fs.StringVar(&f.triple, "triple", "", "override LLVM target triple")
	fs.StringVar(&f.cpu, "cpu", "", "override target CPU")
	fs.StringVar(&f.mcpu, "mcpu", "", "override target CPU (alias for -cpu)")
	fs.StringVar(&f.features, "features", "", "override target CPU features")
	fs.StringVar(&f.mattr, "mattr", "", "override target CPU features (alias for -features)")
	fs.StringVar(&f.linkerScript, "T", "", "linker script path for embedded/bare-metal targets (forwarded to ld.lld)")
	fs.StringVar(&f.wasmProfile, "wasm-profile", "", "override Wasm profile (wasi|j32|j64)")
	f.bindToolingFlags(fs, allowOutput)
}

func (f *cliFlags) validate() error {
	if strings.TrimSpace(f.dir) != "" {
		return errors.New("-C flag must be first")
	}
	if f.jobs < 0 {
		return fmt.Errorf("parallel build jobs must be >= 0 (got %d)", f.jobs)
	}
	coverEnabled := f.cover || strings.TrimSpace(f.coverMode) != "" || strings.TrimSpace(f.coverPkg) != ""
	if coverEnabled {
		if _, err := build.ResolveCoverMode(f.coverMode, f.race); err != nil {
			return err
		}
	}
	if lto := strings.ToLower(strings.TrimSpace(f.lto)); lto != "" && lto != "off" && lto != "thin" && lto != "full" {
		return fmt.Errorf("unsupported -lto %q (expected off|thin|full)", f.lto)
	}
	if err := build.ValidateModMode(f.modMode); err != nil {
		return err
	}
	if _, err := build.ParseLDFlags([]string(f.ldflags)); err != nil {
		return err
	}
	if _, err := build.ParsePCLNMode(f.pclntab); err != nil {
		return err
	}
	if _, err := build.ParsePCLNLoadPolicy(f.pclntabLoad); err != nil {
		return err
	}
	if err := build.ValidateGCFlags([]string(f.gcflags)); err != nil {
		return err
	}
	return f.validateToolingFlags()
}

func (f *cliFlags) toBuildConfig(dir string) (build.Config, error) {
	return f.toBuildConfigFor(dir, false)
}

func (f *cliFlags) toBuildConfigFor(dir string, isIR bool) (build.Config, error) {
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		return build.Config{}, fmt.Errorf("read LLGOENV: %w", err)
	}
	return f.toBuildConfigWithEnv(dir, isIR, fileEnv)
}

func (f *cliFlags) toBuildConfigWithEnv(dir string, isIR bool, fileEnv map[string]string) (build.Config, error) {
	if err := f.validate(); err != nil {
		return build.Config{}, err
	}
	mode, err := f.parseBuildMode()
	if err != nil {
		return build.Config{}, err
	}
	ldSpec, err := build.ParseLDFlags([]string(f.ldflags))
	if err != nil {
		return build.Config{}, err
	}
	goVersion, err := build.ParseGCFlagsLang([]string(f.gcflags))
	if err != nil {
		return build.Config{}, err
	}
	pclnMode, err := build.ParsePCLNMode(f.pclntab)
	if err != nil {
		return build.Config{}, err
	}
	pclnLoad, err := build.ParsePCLNLoadPolicy(f.pclntabLoad)
	if err != nil {
		return build.Config{}, err
	}
	debugArt, err := build.ParseDebugArtifactMode(f.debugArtifact)
	if err != nil {
		return build.Config{}, err
	}
	goos := pickEnvValue("GOOS", fileEnv, "")
	goarch := pickEnvValue("GOARCH", fileEnv, "")
	llgoRoot := resolveEffectiveLLGORootInDir(fileEnv, dir)
	targetName := strings.TrimSpace(f.targetName)
	if targetName == "" {
		targetName = pickEnvValue("LLGO_TARGET", fileEnv, "")
	}
	if targetName != "" && (strings.HasSuffix(targetName, ".json") || strings.ContainsAny(targetName, `/\`)) {
		targetName = resolvePathFromDir(dir, targetName)
	}
	spec, err := resolveTargetSpecForEnv(goos, goarch, targetName, llgoRoot)
	if err != nil {
		return build.Config{}, err
	}
	if s := strings.TrimSpace(f.triple); s != "" {
		spec.Triple = s
	}
	if s := strings.TrimSpace(f.mcpu); s != "" {
		spec.CPU = s
	}
	if s := strings.TrimSpace(f.cpu); s != "" {
		spec.CPU = s
	}
	if s := strings.TrimSpace(f.mattr); s != "" {
		spec.Features = s
	}
	if s := strings.TrimSpace(f.features); s != "" {
		spec.Features = s
	}
	if s := strings.TrimSpace(f.linkerScript); s != "" {
		spec.LinkerScript = resolvePathFromDir(dir, s)
	}
	if s := strings.TrimSpace(f.wasmProfile); s != "" {
		spec.WasmProfile = s
	}
	gcProfile := strings.TrimSpace(f.gcProfile)
	if gcProfile == "" {
		gcProfile = pickEnvValue("LLGO_GC", fileEnv, "")
	}
	if gcProfile != "" {
		spec.GC = gcProfile
	}
	coroMode := strings.TrimSpace(f.coroMode)
	if coroMode == "" {
		coroMode = strings.TrimSpace(f.scheduler)
	}
	if coroMode == "" {
		coroMode = pickEnvValue("LLGO_SCHEDULER", fileEnv, "")
	}
	if coroMode != "" {
		spec.Scheduler = coroMode
	}
	crtMode := build.CRTAuto
	if rawCRT := pickEnvValue("LLGO_CRT", fileEnv, ""); rawCRT != "" {
		crtMode, err = build.ParseCRTMode(rawCRT)
		if err != nil {
			return build.Config{}, fmt.Errorf("invalid LLGO_CRT %q: %w", rawCRT, err)
		}
	}
	spec.Finalize()
	if f.asan && f.race {
		return build.Config{}, errors.New("-asan and -race cannot be enabled together")
	}
	if f.msan && (f.asan || f.race) {
		return build.Config{}, errors.New("-msan cannot be enabled together with -asan or -race")
	}
	if err := build.ValidatePCLNConfig(spec, mode, pclnMode, pclnLoad, f.lto, isIR); err != nil {
		return build.Config{}, err
	}
	if err := build.ValidateDebugArtifactConfig(spec, mode, debugArt, ldSpec, isIR); err != nil {
		return build.Config{}, err
	}

	var tags []string
	if strings.TrimSpace(f.tags) != "" {
		for _, tok := range strings.FieldsFunc(f.tags, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
			if tok != "" {
				tags = append(tags, tok)
			}
		}
	}
	cacheDir := strings.TrimSpace(f.cacheDir)
	if cacheDir != "" {
		cacheDir = resolvePathFromDir(dir, cacheDir)
	} else {
		cacheDir = pickEnvValue("LLGO_CACHE", fileEnv, "")
	}
	debugTrace := strings.TrimSpace(f.debugTrace)
	if debugTrace != "" {
		debugTrace = resolvePathFromDir(dir, debugTrace)
	}
	modFile := strings.TrimSpace(f.modFile)
	if modFile != "" {
		modFile = resolvePathFromDir(dir, modFile)
	}
	overlayFile := strings.TrimSpace(f.overlayFile)
	if overlayFile != "" {
		overlayFile = resolvePathFromDir(dir, overlayFile)
	}
	coverEnabled := f.cover || strings.TrimSpace(f.coverMode) != "" || strings.TrimSpace(f.coverPkg) != ""
	var coverMode string
	if coverEnabled {
		coverMode, err = build.ResolveCoverMode(f.coverMode, f.race)
		if err != nil {
			return build.Config{}, err
		}
	}
	pgoProfile := strings.TrimSpace(f.pgo)
	if pgoProfile != "" && !strings.EqualFold(pgoProfile, "off") && !strings.EqualFold(pgoProfile, "auto") {
		pgoProfile = resolvePathFromDir(dir, pgoProfile)
	}
	cfg := build.Config{
		Dir:              dir,
		OutputPath:       f.output,
		Target:           spec,
		Mode:             mode,
		CRTMode:          crtMode,
		OptLevel:         f.resolveOptLevel(spec, pgoProfile, dir, ""),
		LTO:              f.lto,
		CoroMode:         coroMode,
		GCProfile:        gcProfile,
		BuildTags:        tags,
		GCFlags:          slices.Clone([]string(f.gcflags)),
		LDFlags:          slices.Clone([]string(f.ldflags)),
		PCLNMode:         pclnMode,
		PCLNLoad:         pclnLoad,
		CacheDir:         cacheDir,
		ForceRebuild:     f.forceRebuild,
		ModMode:          strings.TrimSpace(f.modMode),
		ModFile:          modFile,
		ModCacheRW:       f.modCacheRW,
		OverlayFile:      overlayFile,
		GoVersion:        goVersion,
		CompressDWARF:    ldSpec.CompressDWARF,
		CompressDWARFSet: ldSpec.CompressDWARFSet,
		DebugArtifact:    debugArt,
		TrimPath:         f.trimpath,
		DebugInfo:        f.debugInfo,
		Race:             f.race,
		ASan:             f.asan,
		MSan:             f.msan,
		Cover:            coverEnabled,
		CoverMode:        coverMode,
		CoverPkg:         build.ParseCoverPkg(f.coverPkg),
		PGOProfile:       pgoProfile,
		PthreadStackSize: f.pthreadStackSize.value,
		ForceEspClang:    f.forceEspClang,
		LLVMPGO:          f.llvmPGO,
		DebugTrace:       debugTrace,
		Jobs:             f.jobs,
	}
	if err := f.applyWasmTooling(spec, &cfg, ldSpec, fileEnv, llgoRoot, isIR); err != nil {
		return build.Config{}, err
	}
	return cfg, nil
}
