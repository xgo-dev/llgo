package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/browser"
	"github.com/xgo-dev/llgo/internal/browserdebug"
	"github.com/xgo-dev/llgo/internal/debuggers/gdb"
	"github.com/xgo-dev/llgo/internal/debuggers/lldb"
	"github.com/xgo-dev/llgo/internal/debuggers/session"
	"github.com/xgo-dev/llgo/internal/wasidebug"
	"github.com/xgo-dev/llgo/target"
)

type sourceMapsFlag []browserdebug.PathMapping

func (m *sourceMapsFlag) String() string {
	vals := make([]string, 0, len(*m))
	for _, mapping := range *m {
		vals = append(vals, mapping.From+"="+mapping.To)
	}
	return strings.Join(vals, ", ")
}

func (m *sourceMapsFlag) Set(value string) error {
	mapping, err := browserdebug.ParsePathMapping(value)
	if err != nil {
		return err
	}
	*m = append(*m, mapping)
	return nil
}

type debugCLIFlags struct {
	cliFlags
	backend         string
	lldbPath        string
	gdbPath         string
	wasiHost        string
	remote          string
	server          string
	load            bool
	chrome          string
	browserDevtools bool
	sourceMaps      sourceMapsFlag
}

func (f *debugCLIFlags) bind(fs *flag.FlagSet) {
	f.cliFlags.bind(fs)
	fs.StringVar(&f.backend, "backend", "auto", "debug backend: auto, lldb, gdb, wasmtime, or browser")
	fs.StringVar(&f.lldbPath, "lldb", "", "path to LLDB (default $LLGO_LLDB or auto-detect)")
	fs.StringVar(&f.gdbPath, "gdb", "", "path to GDB (default $LLGO_GDB, target candidates, or auto-detect)")
	fs.StringVar(&f.wasiHost, "wasi-host", "", "path to WASI debug host (default $LLGO_WASI_HOST or wasmtime)")
	fs.StringVar(&f.remote, "remote", "", "connect to an existing GDB RSP debug server at host:port")
	fs.StringVar(&f.server, "server", "", "debug-server template ({} = artifact, {debug-stdio}, {debug-port})")
	fs.BoolVar(&f.load, "load", false, "reset, load image, and halt an existing remote or custom debug server")
	fs.StringVar(&f.chrome, "chrome", "", "path to Chrome/Chromium (default $LLGO_CHROME or auto-detect)")
	fs.BoolVar(&f.browserDevtools, "browser-devtools", true, "open browser DevTools automatically")
	fs.Var(&f.sourceMaps, "source-map", "map recorded source prefix to local files: FROM=TO (repeatable)")
}

type gdbCLIFlags struct {
	dir        string
	targetName string
	gdbPath    string
}

func (f *gdbCLIFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.dir, "C", "", "change to dir before running the command (must be first flag)")
	fs.StringVar(&f.targetName, "target", "", "named target preset or target JSON path (for target GDB candidates)")
	fs.StringVar(&f.gdbPath, "gdb", "", "path to GNU GDB with Python support (default $LLGO_GDB or auto-detect)")
}

type lldbCLIFlags struct {
	dir        string
	targetName string
	lldbPath   string
}

func (f *lldbCLIFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.dir, "C", "", "change to dir before running the command (must be first flag)")
	fs.StringVar(&f.targetName, "target", "", "named target preset or target JSON path")
	fs.StringVar(&f.lldbPath, "lldb", "", "path to upstream LLDB 18+ or Apple LLDB (default $LLGO_LLDB or auto-detect)")
}

var (
	runDebugSessionFunc = session.Run
	runBrowserDebugFunc = browser.Run
	runWasiDebugFunc    = runWasiDebugSession
	runGDBFunc          = func(configured string, spec *target.Spec, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		if spec != nil {
			return gdb.RunForTarget(configured, spec, nil, args, stdin, stdout, stderr)
		}
		return gdb.Run(configured, nil, args, stdin, stdout, stderr)
	}
	runLLDBFunc = func(configured string, spec *target.Spec, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		if spec != nil {
			return lldb.RunForTarget(configured, spec, nil, args, stdin, stdout, stderr)
		}
		return lldb.Run(configured, args, stdin, stdout, stderr)
	}
)

func debugCommand() cliCommand {
	return cliCommand{
		name:    "debug",
		usage:   "llgo debug [-backend auto|lldb|gdb|wasmtime|browser] [-target platform] [build flags] [package] [-- debugger arguments...]",
		summary: "build and debug an LLGo program",
		long:    "Build an LLGo package with debug information and start an interactive debugger session (LLDB, GDB, WASI/Wasmtime, or Browser DevTools).",
		run:     runDebug,
		bindFlags: func(fs *flag.FlagSet) {
			var fl debugCLIFlags
			fl.bind(fs)
		},
	}
}

func gdbCommand() cliCommand {
	return cliCommand{
		name:    "gdb",
		usage:   "llgo gdb [-C dir] [-target platform] [-gdb path] [--] executable [gdb arguments...]",
		summary: "debug an LLGo executable with GDB",
		long:    "Launch GNU GDB with the embedded LLGo runtime inspection plugin.",
		run:     runGDB,
		bindFlags: func(fs *flag.FlagSet) {
			var fl gdbCLIFlags
			fl.bind(fs)
		},
	}
}

func lldbCommand() cliCommand {
	return cliCommand{
		name:    "lldb",
		usage:   "llgo lldb [-C dir] [-target platform] [-lldb path] [--] executable [lldb arguments...]",
		summary: "debug an LLGo executable with LLDB",
		long:    "Launch LLDB with the embedded LLGo runtime inspection plugin.",
		run:     runLLDB,
		bindFlags: func(fs *flag.FlagSet) {
			var fl lldbCLIFlags
			fl.bind(fs)
		},
	}
}

type debugRoute uint8

const (
	debugRouteNative debugRoute = iota
	debugRouteWasi
	debugRouteBrowser
)

func resolveDebugRoute(requested string, spec *target.Spec) (debugRoute, session.Backend, error) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" {
		req = "auto"
	}
	isWasm := spec != nil && spec.IsWasm()
	switch req {
	case "browser":
		if !isWasm {
			return 0, "", fmt.Errorf("backend %q requires a WebAssembly target", req)
		}
		return debugRouteBrowser, "", nil
	case "wasmtime":
		if !isWasm {
			return 0, "", fmt.Errorf("backend %q requires a WebAssembly target", req)
		}
		return debugRouteWasi, session.BackendLLDB, nil
	case "auto":
		if isWasm {
			if spec.GOOS == "wasip1" {
				return debugRouteWasi, session.BackendLLDB, nil
			}
			return debugRouteBrowser, "", nil
		}
		sel, err := session.SelectBackend(session.BackendAuto, session.ClassifyTarget(spec))
		return debugRouteNative, sel, err
	case "lldb":
		if isWasm {
			return 0, "", errors.New("backend \"lldb\" cannot debug WebAssembly directly; use -backend=wasmtime or -backend=browser")
		}
		sel, err := session.SelectBackend(session.BackendLLDB, session.ClassifyTarget(spec))
		return debugRouteNative, sel, err
	case "gdb":
		if isWasm {
			return 0, "", errors.New("backend \"gdb\" cannot debug WebAssembly targets; use -backend=wasmtime or -backend=browser")
		}
		sel, err := session.SelectBackend(session.BackendGDB, session.ClassifyTarget(spec))
		return debugRouteNative, sel, err
	default:
		return 0, "", fmt.Errorf("unsupported -backend %q (valid: auto, lldb, gdb, wasmtime, browser)", requested)
	}
}

func runWasiDebugSession(
	artifact string,
	spec *target.Spec,
	wasiHost, lldbPath string,
	sourceMaps []browserdebug.PathMapping,
	debuggerArgs []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) error {
	bundle, err := wasidebug.LoadModule(artifact, sourceMaps)
	if err != nil {
		return err
	}
	sessDir, err := os.MkdirTemp("", "llgo-wasidebug-*")
	if err != nil {
		return fmt.Errorf("create WASI debug session dir: %w", err)
	}
	defer os.RemoveAll(sessDir)

	modPath, pluginPath, err := wasidebug.Prepare(sessDir, bundle)
	if err != nil {
		return err
	}
	host := strings.TrimSpace(wasiHost)
	if host == "" {
		host = strings.TrimSpace(os.Getenv("LLGO_WASI_HOST"))
	}
	if host == "" {
		host = "wasmtime"
	}
	lldbArgs := wasidebug.LLDBArguments(host, modPath, pluginPath, debuggerArgs)
	return runLLDBFunc(lldbPath, spec, lldbArgs, stdin, stdout, stderr)
}

func runDebug(preWorkDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo debug: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo debug: read LLGOENV: %v\n", err)
		return 1
	}
	cmdArgs, debuggerArgs := session.SplitDebuggerArgs(rest)
	fs := flag.NewFlagSet("debug", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl debugCLIFlags
	fl.bind(fs)
	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		fmt.Fprintf(stderr, "llgo debug: %v\n", err)
		return 2
	}
	if err := fs.Parse(cmdArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	pos := fs.Args()
	if len(pos) > 1 {
		fmt.Fprintln(stderr, "llgo debug: exactly one package may be debugged")
		return 2
	}
	if len(pos) == 0 {
		pos = []string{"."}
	}

	// Default to -O0 and preserving DWARF unless user explicitly overrode them.
	cfg, err := fl.toBuildConfigWithEnv(wd, false, fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo debug: %v\n", err)
		return 1
	}
	if !fl.hasExplicitOpt() {
		cfg.OptLevel = build.OptO0
		cfg.OptLevelAutoPGO = false
	}
	ldSpec, _ := build.ParseLDFlags(cfg.LDFlags)
	if !ldSpec.StripDebugSet && cfg.DebugArtifact == build.DebugArtifactDefault {
		cfg.DebugInfo = true
	}

	route, nativeBackend, err := resolveDebugRoute(fl.backend, cfg.Target)
	if err != nil {
		fmt.Fprintf(stderr, "llgo debug: %v\n", err)
		return 2
	}
	if route == debugRouteBrowser && cfg.DebugArtifact == build.DebugArtifactDefault {
		cfg.DebugArtifact = build.DebugArtifactExternal
	}
	if route == debugRouteNative {
		sessOpts := session.Options{
			Backend:  nativeBackend,
			LLDBPath: fl.lldbPath,
			GDBPath:  fl.gdbPath,
			Remote:   fl.remote,
			Server:   fl.server,
			Load:     fl.load,
			LTO:      strings.TrimSpace(cfg.LTO) != "" && !strings.EqualFold(strings.TrimSpace(cfg.LTO), "off"),
		}
		if err := session.ValidateTarget(cfg.Target, nativeBackend, sessOpts); err != nil {
			fmt.Fprintf(stderr, "llgo debug: %v\n", err)
			return 1
		}
		if cfg.CompressDWARFSet && cfg.CompressDWARF && nativeBackend == session.BackendLLDB && (cfg.Target.IsDarwin() || cfg.Target.IsWindows()) {
			fmt.Fprintln(stderr, "llgo debug: LLDB cannot read compressed Mach-O/PE DWARF; use -ldflags=-compressdwarf=false")
			return 1
		}
	}

	var tmpDir string
	if strings.TrimSpace(cfg.OutputPath) == "" {
		tmpDir, err = os.MkdirTemp("", "llgo-debug-*")
		if err != nil {
			fmt.Fprintf(stderr, "llgo debug: %v\n", err)
			return 1
		}
		defer os.RemoveAll(tmpDir)
		cfg.OutputPath = filepath.Join(tmpDir, "debug"+session.ArtifactExtension(cfg.Target))
	}

	drv, err := newDriverForBuildConfig(&cfg, fileEnv, wd)
	if err != nil {
		fmt.Fprintf(stderr, "llgo debug: %v\n", err)
		return 1
	}
	cfg.Driver = drv
	sess, err := build.NewSession(cfg)
	if err != nil {
		_ = drv.Close()
		fmt.Fprintf(stderr, "llgo debug: %v\n", err)
		return 1
	}
	res, berr := sess.Build(context.Background(), pos...)
	_ = sess.Close()
	if berr != nil {
		fmt.Fprintf(stderr, "llgo debug: %v\n", berr)
		return 1
	}
	artifact := res.OutputPath
	if fl.verbose {
		printMetrics(stderr, drv.LastMetrics())
	}
	if _, perr := finalizePostLinkArtifacts(artifact, cfg.Target, cfg, &fl.cliFlags, stderr, stderr, true); perr != nil {
		fmt.Fprintf(stderr, "llgo debug: %v\n", perr)
		return 1
	}

	switch route {
	case debugRouteBrowser:
		err = runBrowserDebugFunc(artifact, browser.Options{
			Chrome:       fl.chrome,
			ChromeArgs:   debuggerArgs,
			SourceMaps:   []browserdebug.PathMapping(fl.sourceMaps),
			SourceRoots:  []string{wd},
			DisableTools: !fl.browserDevtools,
		}, stdin, stdout, stderr)
	case debugRouteWasi:
		err = runWasiDebugFunc(artifact, cfg.Target, fl.wasiHost, fl.lldbPath, []browserdebug.PathMapping(fl.sourceMaps), debuggerArgs, stdin, stdout, stderr)
	default:
		err = runDebugSessionFunc(session.Config{
			Artifact:     artifact,
			Target:       cfg.Target,
			DebuggerArgs: debuggerArgs,
			Options: session.Options{
				Backend:  nativeBackend,
				LLDBPath: fl.lldbPath,
				GDBPath:  fl.gdbPath,
				Remote:   fl.remote,
				Server:   fl.server,
				Load:     fl.load,
				LTO:      strings.TrimSpace(cfg.LTO) != "" && !strings.EqualFold(strings.TrimSpace(cfg.LTO), "off"),
			},
		}, stdin, stdout, stderr)
	}
	if err != nil {
		fmt.Fprintf(stderr, "llgo debug: %v\n", err)
		return 1
	}
	return 0
}

func runGDB(preWorkDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo gdb: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo gdb: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("gdb", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl gdbCLIFlags
	fl.bind(fs)
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(fl.dir) != "" {
		fmt.Fprintln(stderr, "llgo gdb: -C flag must be first")
		return 2
	}
	rem := fs.Args()
	if len(rem) == 0 {
		fmt.Fprintln(stderr, "llgo gdb: no executable specified")
		return 2
	}
	var spec *target.Spec
	if tn := strings.TrimSpace(fl.targetName); tn != "" {
		llgoRoot := resolveEffectiveLLGORootInDir(fileEnv, wd)
		if strings.HasSuffix(tn, ".json") || strings.ContainsAny(tn, `/\`) {
			tn = resolvePathFromDir(wd, tn)
		}
		spec, err = resolveTargetSpecForEnv(pickEnvValue("GOOS", fileEnv, ""), pickEnvValue("GOARCH", fileEnv, ""), tn, llgoRoot)
		if err != nil {
			fmt.Fprintf(stderr, "llgo gdb: %v\n", err)
			return 1
		}
	}
	if err := runGDBFunc(fl.gdbPath, spec, rem, stdin, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "llgo gdb: %v\n", err)
		return 1
	}
	return 0
}

func runLLDB(preWorkDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo lldb: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo lldb: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("lldb", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl lldbCLIFlags
	fl.bind(fs)
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(fl.dir) != "" {
		fmt.Fprintln(stderr, "llgo lldb: -C flag must be first")
		return 2
	}
	rem := fs.Args()
	if len(rem) == 0 {
		fmt.Fprintln(stderr, "llgo lldb: no executable specified")
		return 2
	}
	var spec *target.Spec
	if tn := strings.TrimSpace(fl.targetName); tn != "" {
		llgoRoot := resolveEffectiveLLGORootInDir(fileEnv, wd)
		if strings.HasSuffix(tn, ".json") || strings.ContainsAny(tn, `/\`) {
			tn = resolvePathFromDir(wd, tn)
		}
		spec, err = resolveTargetSpecForEnv(pickEnvValue("GOOS", fileEnv, ""), pickEnvValue("GOARCH", fileEnv, ""), tn, llgoRoot)
		if err != nil {
			fmt.Fprintf(stderr, "llgo lldb: %v\n", err)
			return 1
		}
	}
	if err := runLLDBFunc(fl.lldbPath, spec, rem, stdin, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "llgo lldb: %v\n", err)
		return 1
	}
	return 0
}
