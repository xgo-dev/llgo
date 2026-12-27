package main

import (
	"errors"
	"flag"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/build"
)

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, " ") }
func (m *multiStringFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

type cliFlags struct {
	output       string
	optO0        bool
	optO1        bool
	optO2        bool
	optO3        bool
	optOs        bool
	optOz        bool
	gcflags      multiStringFlag
	ldflags      multiStringFlag
	pclntab      string
	pclntabLoad  string
	debugTrace   string
	cacheDir     string
	gcProfile    string
	coroMode     string
	scheduler    string
	tags         string
	buildMode    string
	lto          string
	trimpath     bool
	debugInfo    bool
	race         bool
	asan         bool
	cover        bool
	pgo          string
	llvmPGO      string
	jobs         int
	verbose      bool
	targetName   string
	triple       string
	cpu          string
	mcpu         string
	features     string
	mattr        string
	linkerScript string
	wasmProfile  string
}

func (f *cliFlags) optLevel() build.OptLevel {
	if gcFlagsDisableOpt([]string(f.gcflags)) {
		return build.OptO0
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
	default:
		return build.OptO0
	}
}

// gcFlagsDisableOpt parses Go-compatible -gcflags="[pattern=]arg list" entries
// and matches gc's -N and -l semantics:
//   - -N (non-zero count/value) disables optimization.
//   - -l is a counter where 0 means default (inlining enabled), 1 (-l or -l=1)
//     disables inlining, and >= 2 enables more aggressive inlining.
//
// Other gc-specific flags (e.g. -d=converthash=qy, -l=4) are ignored.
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
	if allowOutput {
		fs.StringVar(&f.output, "o", "", "output file path")
	}
	fs.BoolVar(&f.optO0, "O0", false, "optimization level O0")
	fs.BoolVar(&f.optO1, "O1", false, "optimization level O1")
	fs.BoolVar(&f.optO2, "O2", false, "optimization level O2")
	fs.BoolVar(&f.optO3, "O3", false, "optimization level O3")
	fs.BoolVar(&f.optOs, "Os", false, "optimization level Os")
	fs.BoolVar(&f.optOz, "Oz", false, "optimization level Oz")
	fs.Var(&f.gcflags, "gcflags", "Go compiler flags (honors -N and -l=1 to disable optimization; ignores other gc-specific flags)")
	fs.Var(&f.ldflags, "ldflags", "linker flags (e.g. -X pkg.Var=val)")
	fs.StringVar(&f.pclntab, "pclntab", "embedded", "PCLN metadata mode: embedded, external, or none")
	fs.StringVar(&f.pclntabLoad, "pclntab-load", "lazy", "PCLN loading policy: lazy (required, background, and none are not yet implemented)")
	fs.StringVar(&f.debugTrace, "debug-trace", "", "write Chrome/Perfetto JSON build trace to path")
	fs.StringVar(&f.cacheDir, "cache-dir", "", "on-disk artifact cache directory")
	fs.StringVar(&f.gcProfile, "gc", "", "GC profile (none|nogc|bump|leaking|tiny|compact|conservative|precise|linear|bdwgc|arena)")
	fs.StringVar(&f.coroMode, "coro", "", "coroutine mode (none|single|cooperative|stackless|tasks|cores|stackful|pthread)")
	fs.StringVar(&f.scheduler, "scheduler", "", "scheduler mode (none|single|cooperative|stackless|tasks|cores|stackful|pthread)")
	fs.StringVar(&f.tags, "tags", "", "comma- or space-separated build tags")
	fs.StringVar(&f.buildMode, "buildmode", "exe", "build mode (exe|c-archive|c-shared|plugin)")
	fs.StringVar(&f.lto, "lto", "", "LTO mode (off|thin|full)")
	fs.BoolVar(&f.trimpath, "trimpath", false, "remove all file system paths from the resulting executable")
	fs.BoolVar(&f.debugInfo, "g", false, "emit DWARF debug information")
	fs.BoolVar(&f.race, "race", false, "enable thread sanitizer instrumentation")
	fs.BoolVar(&f.asan, "asan", false, "enable address sanitizer instrumentation")
	fs.BoolVar(&f.cover, "cover", false, "enable coverage instrumentation (not yet supported)")
	fs.StringVar(&f.pgo, "pgo", "", "Go CPU pprof profile path (not yet supported)")
	fs.StringVar(&f.llvmPGO, "llvmpgo", "", "LLVM IR PGO mode or .profdata path")
	fs.IntVar(&f.jobs, "j", 0, "parallel build jobs")
	if includeVerbose {
		fs.BoolVar(&f.verbose, "v", false, "print structured stage timings and cache metrics")
	}
	fs.StringVar(&f.targetName, "target", "", "named target preset or target JSON path")
	fs.StringVar(&f.triple, "triple", "", "override LLVM target triple")
	fs.StringVar(&f.cpu, "cpu", "", "override target CPU")
	fs.StringVar(&f.mcpu, "mcpu", "", "override target CPU (alias for -cpu)")
	fs.StringVar(&f.features, "features", "", "override target CPU features")
	fs.StringVar(&f.mattr, "mattr", "", "override target CPU features (alias for -features)")
	fs.StringVar(&f.linkerScript, "T", "", "linker script path for embedded/bare-metal targets (forwarded to ld.lld)")
	fs.StringVar(&f.wasmProfile, "wasm-profile", "", "override Wasm profile (wasi|j32|j64)")
}

func (f *cliFlags) validate() error {
	if f.cover {
		return errors.New("-cover coverage instrumentation is not yet supported")
	}
	if pgo := strings.TrimSpace(f.pgo); pgo != "" && !strings.EqualFold(pgo, "off") {
		return fmt.Errorf("-pgo=%q is not yet supported (omit -pgo or pass -pgo=off)", f.pgo)
	}
	if lto := strings.ToLower(strings.TrimSpace(f.lto)); lto != "" && lto != "off" && lto != "thin" && lto != "full" {
		return fmt.Errorf("unsupported -lto %q (expected off|thin|full)", f.lto)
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
	for _, entry := range f.gcflags {
		if _, err := build.SplitFlagString(entry); err != nil {
			return fmt.Errorf("invalid -gcflags %q: %w", entry, err)
		}
	}
	return nil
}

func (f *cliFlags) toBuildConfig(dir string) (build.Config, error) {
	return f.toBuildConfigFor(dir, false)
}

func (f *cliFlags) toBuildConfigFor(dir string, isIR bool) (build.Config, error) {
	if err := f.validate(); err != nil {
		return build.Config{}, err
	}
	mode, err := f.parseBuildMode()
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
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		return build.Config{}, fmt.Errorf("read LLGOENV: %w", err)
	}
	goos := pickEnvValue("GOOS", fileEnv, "")
	goarch := pickEnvValue("GOARCH", fileEnv, "")
	llgoRoot := resolveEffectiveLLGORoot(fileEnv)
	explicitTarget := strings.TrimSpace(f.targetName)
	targetName := explicitTarget
	if targetName == "" {
		targetName = pickEnvValue("LLGO_TARGET", fileEnv, "")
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
		spec.LinkerScript = s
	}
	if s := strings.TrimSpace(f.wasmProfile); s != "" {
		spec.WasmProfile = s
	}
	gcProfile := strings.TrimSpace(f.gcProfile)
	if gcProfile == "" && explicitTarget == "" {
		gcProfile = pickEnvValue("LLGO_GC", fileEnv, "")
	}
	if gcProfile != "" {
		spec.GC = gcProfile
	}
	coroMode := strings.TrimSpace(f.coroMode)
	if coroMode == "" {
		coroMode = strings.TrimSpace(f.scheduler)
	}
	if coroMode == "" && explicitTarget == "" {
		coroMode = pickEnvValue("LLGO_SCHEDULER", fileEnv, "")
	}
	if coroMode != "" {
		spec.Scheduler = coroMode
	}
	crtMode := build.CRTAuto
	if explicitTarget == "" {
		if rawCRT := pickEnvValue("LLGO_CRT", fileEnv, ""); rawCRT != "" {
			crtMode, err = build.ParseCRTMode(rawCRT)
			if err != nil {
				return build.Config{}, fmt.Errorf("invalid LLGO_CRT %q: %w", rawCRT, err)
			}
		}
	}
	spec.Finalize()
	if f.asan && f.race {
		return build.Config{}, errors.New("-asan and -race cannot be enabled together")
	}
	if err := build.ValidatePCLNConfig(spec, mode, pclnMode, pclnLoad, f.lto, isIR); err != nil {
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
	if cacheDir == "" {
		cacheDir = pickEnvValue("LLGO_CACHE", fileEnv, "")
	}
	return build.Config{
		Dir:        dir,
		OutputPath: f.output,
		Target:     spec,
		Mode:       mode,
		CRTMode:    crtMode,
		OptLevel:   f.optLevel(),
		LTO:        f.lto,
		CoroMode:   coroMode,
		GCProfile:  gcProfile,
		BuildTags:  tags,
		LDFlags:    slices.Clone([]string(f.ldflags)),
		PCLNMode:   pclnMode,
		PCLNLoad:   pclnLoad,
		CacheDir:   cacheDir,
		TrimPath:   f.trimpath,
		DebugInfo:  f.debugInfo,
		Race:       f.race,
		ASan:       f.asan,
		LLVMPGO:    f.llvmPGO,
		DebugTrace: f.debugTrace,
		Jobs:       f.jobs,
	}, nil
}
