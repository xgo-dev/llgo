package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/wasmpack"
	"github.com/xgo-dev/llgo/internal/wasmworkers"
)

type wasmpackPathMapsFlag []wasmpack.PathMapping

func (m *wasmpackPathMapsFlag) String() string {
	parts := make([]string, 0, len(*m))
	for _, item := range *m {
		parts = append(parts, item.From+"="+item.To)
	}
	return strings.Join(parts, ",")
}

func (m *wasmpackPathMapsFlag) Set(raw string) error {
	pm, err := wasmpack.ParsePathMapping(raw)
	if err != nil {
		return err
	}
	*m = append(*m, pm)
	return nil
}

type wasmpackCLIFlags struct {
	dir            string
	out            string
	outAlias       string
	name           string
	strip          string
	debugExternal  bool
	debugFile      string
	sourcemap      bool
	sourcemapURL   string
	sourceMaps     wasmpackPathMapsFlag
	embedSources   bool
	pclntabSidecar bool
	pclntabLoad    string
	browserGlue    bool
	browserFS      bool
	workers        int
	manifest       bool
	jsonOutput     bool

	// Build-passthrough flags used when packaging a Go package directly.
	targetName   string
	wasmProfile  string
	wasmFS       string
	optO0        bool
	optO1        bool
	optO2        bool
	optO3        bool
	optOs        bool
	optOz        bool
	optSelected  bool
	optVal       build.OptLevel
	tags         string
	trimpath     bool
	forceRebuild bool
	cacheDir     string
	ldflags      multiStringFlag
	gcProfile    string
	scheduler    string
	verbose      bool
}

func (f *wasmpackCLIFlags) bindOptFlag(fs *flag.FlagSet, field *bool, name string, level build.OptLevel, usage string) {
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
			f.optVal = build.OptO0
		}
		return nil
	})
}

func (f *wasmpackCLIFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.dir, "C", "", "change to dir before running the command (must be first flag)")
	fs.StringVar(&f.out, "o", "", "output directory for packaged WebAssembly bundle")
	fs.StringVar(&f.outAlias, "out", "", "alias for -o")
	fs.StringVar(&f.name, "name", "", "output .wasm filename inside output directory (default: input basename)")
	fs.StringVar(&f.strip, "strip", "none", "WebAssembly metadata stripping mode: none, debug, or all")
	fs.BoolVar(&f.debugExternal, "debug-external", false, "split DWARF sections into an external .debug.wasm sidecar with build_id")
	fs.StringVar(&f.debugFile, "debug-file", "", "external DWARF sidecar filename (default: <stem>.debug.wasm, implies -debug-external)")
	fs.BoolVar(&f.sourcemap, "sourcemap", false, "generate WebAssembly Source Map v3 (.wasm.map) from DWARF and inject sourceMappingURL")
	fs.StringVar(&f.sourcemapURL, "sourcemap-url", "", "custom sourceMappingURL value (implies -sourcemap)")
	fs.Var(&f.sourceMaps, "source-map", "rewrite DWARF source prefix in generated source maps: FROM=TO (repeatable)")
	fs.BoolVar(&f.embedSources, "embed-sources", false, "embed readable local source files into generated .wasm.map sourcesContent")
	fs.BoolVar(&f.pclntabSidecar, "pclntab-sidecar", false, "emit external .wasm.pclntab (LLGOPCLN) sidecar and JS loader")
	fs.StringVar(&f.pclntabLoad, "pclntab-load", "lazy", "external .pclntab JS loading policy: lazy, required, background, or none")
	fs.BoolVar(&f.browserGlue, "browser-glue", false, "emit browser index.html, wasm_loader.mjs, and companion JS/wasm_fs.js glue")
	fs.BoolVar(&f.browserFS, "browser-fs", false, "include browser filesystem shims (wasm_fs.js, browser_fs*.js)")
	fs.IntVar(&f.workers, "workers", 0, "Web Worker pool count (1..16; >1 includes worker_pre.js and marks COOP/COEP required)")
	fs.BoolVar(&f.manifest, "manifest", true, "emit wasmpack.json bundle manifest in the output directory")
	fs.BoolVar(&f.jsonOutput, "json", false, "print packaged bundle summary as JSON")

	fs.StringVar(&f.targetName, "target", "", "WebAssembly target preset or JSON path when building a Go package (default: wasi)")
	fs.StringVar(&f.wasmProfile, "wasm-profile", "", "override Wasm profile when building a Go package (wasi|j32|j64)")
	fs.StringVar(&f.wasmFS, "wasm-fs", "", "Emscripten virtual filesystem mode when building a Go package (full|auto|none)")
	f.bindOptFlag(fs, &f.optO0, "O0", build.OptO0, "optimization level O0 when building a Go package")
	f.bindOptFlag(fs, &f.optO1, "O1", build.OptO1, "optimization level O1 when building a Go package")
	f.bindOptFlag(fs, &f.optO2, "O2", build.OptO2, "optimization level O2 when building a Go package")
	f.bindOptFlag(fs, &f.optO3, "O3", build.OptO3, "optimization level O3 when building a Go package")
	f.bindOptFlag(fs, &f.optOs, "Os", build.OptOs, "optimization level Os when building a Go package")
	f.bindOptFlag(fs, &f.optOz, "Oz", build.OptOz, "optimization level Oz when building a Go package")
	fs.StringVar(&f.tags, "tags", "", "comma- or space-separated build tags when building a Go package")
	fs.BoolVar(&f.trimpath, "trimpath", false, "remove file system paths when building a Go package")
	fs.BoolVar(&f.forceRebuild, "a", false, "force rebuilding packages when building a Go package")
	fs.StringVar(&f.cacheDir, "cache-dir", "", "on-disk artifact cache directory when building a Go package")
	fs.Var(&f.ldflags, "ldflags", "linker flags when building a Go package")
	fs.StringVar(&f.gcProfile, "gc", "", "GC profile when building a Go package")
	fs.StringVar(&f.scheduler, "scheduler", "", "scheduler mode when building a Go package")
	fs.BoolVar(&f.verbose, "v", false, "print build metrics when building a Go package")
}

func (f *wasmpackCLIFlags) resolvedOutDir(wd string) (string, error) {
	o1 := strings.TrimSpace(f.out)
	o2 := strings.TrimSpace(f.outAlias)
	if o1 != "" && o2 != "" && o1 != o2 {
		return "", fmt.Errorf("conflicting -o %q and -out %q", o1, o2)
	}
	chosen := o1
	if chosen == "" {
		chosen = o2
	}
	if chosen == "" {
		return "", nil
	}
	return resolvePathFromDir(wd, chosen), nil
}

func wasmpackCommand() cliCommand {
	return cliCommand{
		name:    "wasmpack",
		usage:   "llgo wasmpack [flags] [<input.wasm> | <package>]",
		summary: "package a WebAssembly module or Go package with debug/source-map/PCLN sidecars and glue",
		long:    "Package an existing WebAssembly module (or build and package a Go package for WebAssembly) into a deployable directory with optional DWARF externalization, Source Map v3 generation, external .pclntab sidecars, metadata stripping, and browser/worker glue.",
		run: func(workDir string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
			return runWasmpack(workDir, args, stdout, stderr)
		},
		bindFlags: func(fs *flag.FlagSet) {
			var fl wasmpackCLIFlags
			fl.bind(fs)
		},
	}
}

func isWasmArtifactArg(wd, arg string) bool {
	ext := strings.ToLower(filepath.Ext(arg))
	if ext == ".wasm" {
		return true
	}
	if ext == ".js" || ext == ".mjs" || ext == ".html" {
		resolved := resolvePathFromDir(wd, arg)
		if st, err := os.Stat(resolved); err == nil && !st.IsDir() {
			return true
		}
	}
	return false
}

func runWasmpack(preWorkDir string, args []string, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo wasmpack: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo wasmpack: read LLGOENV: %v\n", err)
		return 1
	}

	fs := flag.NewFlagSet("wasmpack", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl wasmpackCLIFlags
	fl.bind(fs)
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(fl.dir) != "" {
		fmt.Fprintln(stderr, "llgo wasmpack: -C flag must be first")
		return 2
	}
	if _, err := wasmworkers.ParseStripMode(strings.ToLower(strings.TrimSpace(fl.strip))); err != nil {
		fmt.Fprintf(stderr, "llgo wasmpack: %v\n", err)
		return 2
	}
	pclnLoad, err := wasmpack.ValidatePclntabLoadMode(fl.pclntabLoad)
	if err != nil {
		fmt.Fprintf(stderr, "llgo wasmpack: %v\n", err)
		return 2
	}
	if fl.workers < 0 || fl.workers > wasmworkers.MaxCount {
		fmt.Fprintf(stderr, "llgo wasmpack: -workers must be between 0 and %d (got %d)\n", wasmworkers.MaxCount, fl.workers)
		return 2
	}
	outDir, err := fl.resolvedOutDir(wd)
	if err != nil {
		fmt.Fprintf(stderr, "llgo wasmpack: %v\n", err)
		return 2
	}

	pos := fs.Args()
	llgoRoot := resolveEffectiveLLGORootInDir(fileEnv, wd)

	var (
		inputWasm  string
		outputName = strings.TrimSpace(fl.name)
		cleanupDir string
	)
	if len(pos) == 1 && isWasmArtifactArg(wd, pos[0]) {
		inputWasm = resolvePathFromDir(wd, pos[0])
	} else {
		patterns := pos
		if len(patterns) == 0 {
			patterns = []string{"."}
		}
		tmpDir, bWasm, defaultStem, berr := buildWasmForPack(wd, patterns, &fl, fileEnv, stderr)
		if berr != nil {
			fmt.Fprintf(stderr, "llgo wasmpack: %v\n", berr)
			return 1
		}
		cleanupDir = tmpDir
		defer os.RemoveAll(cleanupDir)
		inputWasm = bWasm
		if outputName == "" {
			outputName = defaultStem + ".wasm"
		}
		if outDir == "" {
			outDir = resolvePathFromDir(wd, defaultStem+".wasmpack")
		}
	}

	opts := wasmpack.PackOptions{
		InputWasm:          inputWasm,
		OutputDir:          outDir,
		OutputName:         outputName,
		StripMode:          strings.ToLower(strings.TrimSpace(fl.strip)),
		DebugExternal:      fl.debugExternal || strings.TrimSpace(fl.debugFile) != "",
		DebugFileName:      strings.TrimSpace(fl.debugFile),
		SourceMap:          fl.sourcemap || strings.TrimSpace(fl.sourcemapURL) != "",
		SourceMapURL:       strings.TrimSpace(fl.sourcemapURL),
		SourcePathMappings: []wasmpack.PathMapping(fl.sourceMaps),
		EmbedSources:       fl.embedSources,
		PclntabSidecar:     fl.pclntabSidecar,
		PclntabLoad:        pclnLoad,
		BrowserGlue:        fl.browserGlue,
		IncludeBrowserFS:   fl.browserFS || fl.workers > 1,
		Workers:            fl.workers,
		LLGoRoot:           llgoRoot,
		EmitManifest:       fl.manifest,
	}
	res, err := wasmpack.Pack(opts)
	if err != nil {
		fmt.Fprintf(stderr, "llgo wasmpack: %v\n", err)
		return 1
	}

	if fl.jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res.Manifest); err != nil {
			fmt.Fprintf(stderr, "llgo wasmpack: encode JSON: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "llgo wasmpack: packaged %d artifact(s) into %s\n", len(res.Artifacts), res.OutputDir)
	for _, a := range res.Artifacts {
		fmt.Fprintf(stdout, "  %-14s %s (%d bytes)\n", a.Role, a.Name, a.Size)
	}
	if res.ManifestPath != "" {
		fmt.Fprintf(stdout, "  %-14s %s\n", "manifest", filepath.Base(res.ManifestPath))
	}
	return 0
}

func buildWasmForPack(
	wd string,
	patterns []string,
	fl *wasmpackCLIFlags,
	fileEnv map[string]string,
	stderr io.Writer,
) (tmpDir, builtWasm, defaultStem string, err error) {
	bfl := cliFlags{
		forceRebuild: fl.forceRebuild,
		optO0:        fl.optO0,
		optO1:        fl.optO1,
		optO2:        fl.optO2,
		optO3:        fl.optO3,
		optOs:        fl.optOs,
		optOz:        fl.optOz,
		optSelected:  fl.optSelected,
		optVal:       fl.optVal,
		ldflags:      fl.ldflags,
		pclntab:      "none",
		cacheDir:     fl.cacheDir,
		gcProfile:    fl.gcProfile,
		scheduler:    fl.scheduler,
		tags:         fl.tags,
		trimpath:     fl.trimpath,
		verbose:      fl.verbose,
		targetName:   strings.TrimSpace(fl.targetName),
		wasmProfile:  strings.TrimSpace(fl.wasmProfile),
		wasmFS:       strings.TrimSpace(fl.wasmFS),
	}

	// Default to wasi when neither -target nor GOOS/GOARCH selects a Wasm target.
	if bfl.targetName == "" {
		envTarget := pickEnvValue("LLGO_TARGET", fileEnv, "")
		goos := pickEnvValue("GOOS", fileEnv, "")
		goarch := pickEnvValue("GOARCH", fileEnv, "")
		if envTarget == "" && goarch != "wasm" && goos != "wasip1" && goos != "js" {
			bfl.targetName = "wasi"
		}
	}

	buildEnv := fileEnv
	if fl.workers > 1 {
		cloned := make(map[string]string, len(fileEnv)+1)
		for k, v := range fileEnv {
			cloned[k] = v
		}
		cloned[wasmworkers.EnvVar] = strconv.Itoa(fl.workers)
		buildEnv = cloned
	}

	// Emit DWARF in the intermediate build when any debug/sourcemap/pclntab artifact needs it.
	if fl.debugExternal || strings.TrimSpace(fl.debugFile) != "" ||
		fl.sourcemap || strings.TrimSpace(fl.sourcemapURL) != "" ||
		fl.pclntabSidecar {
		bfl.debugInfo = true
	}

	cfg, err := bfl.toBuildConfigWithEnv(wd, false, buildEnv)
	if err != nil {
		return "", "", "", err
	}
	if cfg.Target == nil || !cfg.Target.IsWasm() {
		name := ""
		if cfg.Target != nil {
			name = cfg.Target.Name
		}
		return "", "", "", fmt.Errorf("target %q is not a WebAssembly target", name)
	}

	stem := inferPackStem(wd, patterns)
	tmpDir, err = os.MkdirTemp("", "llgo-wasmpack-*")
	if err != nil {
		return "", "", "", err
	}
	outFile := filepath.Join(tmpDir, stem+".wasm")
	ldSpec, _ := build.ParseLDFlags(cfg.LDFlags)
	if isEmccLinker(cfg.Target, ldSpec) {
		outFile = filepath.Join(tmpDir, stem+".mjs")
	}
	cfg.OutputPath = outFile

	drv, err := newDriverForBuildConfig(&cfg, buildEnv, wd)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", "", "", err
	}
	cfg.Driver = drv
	sess, err := build.NewSession(cfg)
	if err != nil {
		_ = drv.Close()
		_ = os.RemoveAll(tmpDir)
		return "", "", "", err
	}
	defer sess.Close()

	res, err := sess.Build(context.Background(), patterns...)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", "", "", err
	}
	if fl.verbose {
		printMetrics(stderr, drv.LastMetrics())
	}
	return tmpDir, res.OutputPath, stem, nil
}

func inferPackStem(wd string, patterns []string) string {
	if len(patterns) > 0 {
		p := strings.TrimSpace(patterns[0])
		if strings.HasSuffix(p, ".go") {
			base := strings.TrimSuffix(filepath.Base(p), ".go")
			if base != "" {
				return base
			}
		}
		if p != "." && p != "./" && p != "./..." {
			base := filepath.Base(strings.TrimSuffix(p, "/..."))
			if base != "" && base != "." && base != string(filepath.Separator) {
				return base
			}
		}
	}
	if wd != "" {
		base := filepath.Base(wd)
		if base != "" && base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return "app"
}
