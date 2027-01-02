package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/browser"
	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/firmware"
	"github.com/xgo-dev/llgo/internal/flash"
	"github.com/xgo-dev/llgo/internal/sizereport"
	"github.com/xgo-dev/llgo/internal/wasmdebug"
	"github.com/xgo-dev/llgo/internal/wasmpack"
	"github.com/xgo-dev/llgo/internal/wasmworkers"
	"github.com/xgo-dev/llgo/target"
)

type byteSizeFlag struct {
	value int64
	set   bool
}

func (b *byteSizeFlag) String() string {
	if b == nil {
		return "0"
	}
	return strconv.FormatInt(b.value, 10)
}

func (b *byteSizeFlag) Set(raw string) error {
	n, err := build.ParseByteSize(raw)
	if err != nil {
		return err
	}
	b.value = n
	b.set = true
	return nil
}

func (f *cliFlags) bindToolingFlags(fs *flag.FlagSet, allowOutput bool) {
	fs.BoolVar(&f.sizeReport, "size", false, "print binary size report after link")
	fs.StringVar(&f.sizeFormat, "size-format", "", "binary size report format: text or json (default: text)")
	fs.StringVar(&f.sizeLevel, "size-level", "", "binary size report granularity: full, package, or module (default: module)")
	fs.StringVar(&f.debugArtifact, "debug-artifact", "", "DWARF artifact mode: embedded, external, host, or none")
	if allowOutput {
		fs.BoolVar(&f.outBin, "obin", false, "generate raw binary firmware output (.bin)")
		fs.BoolVar(&f.outHex, "ohex", false, "generate Intel HEX firmware output (.hex)")
		fs.BoolVar(&f.outImg, "oimg", false, "generate flash image firmware output (.img)")
		fs.BoolVar(&f.outUF2, "ouf2", false, "generate UF2 bootloader firmware output (.uf2)")
		fs.BoolVar(&f.outZip, "ozip", false, "generate Nordic DFU firmware archive (.zip)")
	}
	fs.BoolVar(&f.emulator, "emulator", false, "run compiled binary using the target's configured emulator")
	fs.StringVar(&f.port, "port", "", "target serial port for flashing or monitoring")
	fs.IntVar(&f.baudRate, "baudrate", 115200, "serial baud rate for flashing or monitoring")
	fs.StringVar(&f.wasmStrip, "wasm-strip", "", "WebAssembly metadata stripping: none, debug, or all (default: none)")
	fs.StringVar(&f.wasmFS, "wasm-fs", "", "Emscripten virtual filesystem mode: full, auto, or none (default: full)")
	fs.BoolVar(&f.forceEspClang, "force-esp-clang", false, "force using the Espressif Clang (esp-clang) toolchain")
	fs.BoolVar(&f.forceEspClang, "force-espclang", false, "alias for -force-esp-clang")
	fs.BoolVar(&f.msan, "msan", false, "enable memory sanitizer instrumentation")
	fs.Var(&f.pthreadStackSize, "pthread-stack-size", "stack size for runtime worker threads and WebAssembly goroutines, e.g. 2MB (0 uses platform default)")
	fs.Var(&f.pthreadStackSize, "goroutine-stack-size", "alias for -pthread-stack-size")
}

func (f *cliFlags) wantsSizeReport() bool {
	return f.sizeReport || strings.TrimSpace(f.sizeFormat) != "" || strings.TrimSpace(f.sizeLevel) != ""
}

func (f *cliFlags) requestedOutFormats() firmware.OutFormats {
	return firmware.OutFormats{
		Bin: f.outBin,
		Hex: f.outHex,
		Img: f.outImg,
		UF2: f.outUF2,
		Zip: f.outZip,
	}
}

func (f *cliFlags) validateToolingFlags() error {
	if f.wantsSizeReport() {
		if _, err := sizereport.ValidateFormat(f.sizeFormat); err != nil {
			return err
		}
		if _, err := sizereport.ValidateLevel(f.sizeLevel); err != nil {
			return err
		}
	}
	if _, err := build.ParseDebugArtifactMode(f.debugArtifact); err != nil {
		return err
	}
	if s := strings.TrimSpace(f.wasmStrip); s != "" {
		if _, err := wasmworkers.ParseStripMode(s); err != nil {
			return err
		}
	}
	if s := strings.TrimSpace(f.wasmFS); s != "" {
		if _, err := wasmworkers.ParseFSMode(s); err != nil {
			return err
		}
	}
	if f.baudRate < 0 {
		return fmt.Errorf("serial baud rate must be >= 0 (got %d)", f.baudRate)
	}
	if f.asan && f.race {
		return errors.New("-asan and -race cannot be enabled together")
	}
	if f.msan && (f.asan || f.race) {
		return errors.New("-msan cannot be enabled together with -asan or -race")
	}
	return nil
}

func (f *cliFlags) applyWasmTooling(
	spec *target.Spec,
	cfg *build.Config,
	ldSpec build.LDFlagsSpec,
	fileEnv map[string]string,
	llgoRoot string,
	isIR bool,
) error {
	rawWorkers := pickEnvValue(wasmworkers.EnvVar, fileEnv, "")
	workers, err := wasmworkers.Parse(rawWorkers)
	if err != nil {
		return err
	}
	var stripMode wasmworkers.StripMode
	if s := strings.TrimSpace(f.wasmStrip); s != "" {
		stripMode, err = wasmworkers.ParseStripMode(s)
		if err != nil {
			return err
		}
	}
	var fsMode wasmworkers.FSMode
	if s := strings.TrimSpace(f.wasmFS); s != "" {
		fsMode, err = wasmworkers.ParseFSMode(s)
		if err != nil {
			return err
		}
	}
	artCfg := wasmworkers.ArtifactConfig{
		Workers: workers,
		Strip:   stripMode,
		FS:      fsMode,
	}
	if !spec.IsWasm() && !workers.Enabled() && stripMode == "" && fsMode == "" {
		return nil
	}
	effDbg := !build.EffectiveOmitDWARFWithArtifact(spec, cfg.Mode, isIR, cfg.DebugInfo, ldSpec, cfg.DebugArtifact)
	embeddedDWARF := effDbg && cfg.DebugArtifact != build.DebugArtifactExternal
	resolved, err := artCfg.Validate(spec, ldSpec.Strip, embeddedDWARF)
	if err != nil {
		return err
	}
	f.resolvedWasmStrip = resolved.Strip
	f.resolvedWasmFS = resolved.FS
	f.resolvedWasmWorkers = resolved.Workers

	if resolved.Workers.Enabled() {
		cfg.BuildTags = append(cfg.BuildTags, resolved.Workers.BuildTags()...)
		spec.CFlags = append(spec.CFlags, resolved.Workers.CFlags()...)
		if isEmccLinker(spec, ldSpec) {
			spec.LDFlags = append(spec.LDFlags, resolved.Workers.LinkArgs(llgoRoot)...)
		}
	}
	if spec.IsWasm() && strings.EqualFold(spec.WasmProvider, "emscripten") && resolved.FS != "" {
		if resolved.FS == wasmworkers.FSNone {
			if err := wasmworkers.CheckNoFilesystemSettings(spec.LDFlags, pickEnvValue("EMCC_CFLAGS", fileEnv, "")); err != nil {
				return err
			}
			if isEmccLinker(spec, ldSpec) {
				spec.LDFlags = wasmworkers.ApplyFSLinkArgs(resolved.FS, spec.LDFlags, llgoRoot, true)
			}
		} else if isEmccLinker(spec, ldSpec) {
			spec.LDFlags = wasmworkers.ApplyFSLinkArgs(resolved.FS, spec.LDFlags, llgoRoot, false)
		}
	}
	return nil
}

func isEmccLinker(spec *target.Spec, ldSpec build.LDFlagsSpec) bool {
	tool := strings.TrimSpace(ldSpec.ExtLD)
	if tool == "" && spec != nil {
		tool = strings.TrimSpace(spec.Linker)
	}
	if tool == "" {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(tool, `\`, "/")))
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".bat")
	base = strings.TrimSuffix(base, ".py")
	return base == "emcc" || base == "em++"
}

func resolveFirmwareBase(elfPath string) string {
	ext := strings.ToLower(filepath.Ext(elfPath))
	switch ext {
	case ".elf", ".out", ".exe", ".bin", ".hex", ".img", ".uf2", ".zip":
		return elfPath[:len(elfPath)-len(ext)]
	default:
		return elfPath
	}
}

func emitFirmwareOutputs(
	elfPath string,
	spec *target.Spec,
	fmts firmware.OutFormats,
	stderr io.Writer,
) (firmware.Outputs, []sizereport.Artifact, error) {
	outputs := firmware.Outputs{ELF: elfPath}
	if !fmts.Any() {
		return outputs, nil, nil
	}
	base := resolveFirmwareBase(elfPath)
	if fmts.Bin {
		outputs.Bin = base + ".bin"
	}
	if fmts.Hex {
		outputs.Hex = base + ".hex"
	}
	if fmts.Img {
		outputs.Img = base + ".img"
	}
	if fmts.UF2 {
		outputs.UF2 = base + ".uf2"
	}
	if fmts.Zip {
		outputs.Zip = base + ".zip"
	}
	// If any requested derived image aliases elfPath (e.g. -o app.uf2 -ouf2),
	// copy the ELF input to a temporary file so multi-format emission never
	// reads an already-overwritten output file.
	if outputs.Bin == elfPath || outputs.Hex == elfPath || outputs.Img == elfPath ||
		outputs.UF2 == elfPath || outputs.Zip == elfPath {
		tmpELF, err := os.CreateTemp(filepath.Dir(elfPath), ".llgo-fw-elf-*")
		if err != nil {
			return outputs, nil, err
		}
		tmpPath := tmpELF.Name()
		defer os.Remove(tmpPath)
		rawELF, rerr := os.ReadFile(elfPath)
		if rerr != nil {
			_ = tmpELF.Close()
			return outputs, nil, rerr
		}
		if _, werr := tmpELF.Write(rawELF); werr != nil {
			_ = tmpELF.Close()
			return outputs, nil, werr
		}
		if cerr := tmpELF.Close(); cerr != nil {
			return outputs, nil, cerr
		}
		outputs.ELF = tmpPath
	}
	opts := firmware.OptionsFromSpec(spec)
	opts.Stderr = stderr
	if err := firmware.Emit(outputs, opts); err != nil {
		return outputs, nil, err
	}
	var arts []sizereport.Artifact
	addArt := func(p, format string) {
		if p == "" {
			return
		}
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			arts = append(arts, sizereport.Artifact{
				Path:   p,
				Format: format,
				Role:   "deployment",
				Size:   st.Size(),
			})
		}
	}
	addArt(outputs.Bin, "bin")
	addArt(outputs.Hex, "hex")
	addArt(outputs.Img, "img")
	addArt(outputs.UF2, "uf2")
	addArt(outputs.Zip, "zip")
	return outputs, arts, nil
}

func finalizePostLinkArtifacts(
	outPath string,
	spec *target.Spec,
	cfg build.Config,
	fl *cliFlags,
	stderr, reportOut io.Writer,
	emitFirmware bool,
) ([]sizereport.Artifact, error) {
	if outPath == "" || spec == nil {
		return nil, nil
	}
	ldSpec, _ := build.ParseLDFlags(cfg.LDFlags)

	var wasmNames map[uint32]string
	if spec.IsWasm() && fl != nil && fl.wantsSizeReport() {
		if raw, err := os.ReadFile(debugWasmModulePath(spec, outPath)); err == nil {
			if names, nerr := wasmdebug.FunctionNames(raw); nerr == nil {
				wasmNames = names
			}
		}
	}

	var extraArts []sizereport.Artifact
	dbgArts, err := finalizeDebugArtifact(outPath, spec, cfg, ldSpec, fl != nil && fl.verbose, stderr)
	if err != nil {
		return nil, err
	}
	extraArts = append(extraArts, dbgArts...)

	if spec.IsWasm() && fl != nil && fl.resolvedWasmStrip.NeedsStrip() {
		modPath := debugWasmModulePath(spec, outPath)
		raw, rerr := os.ReadFile(modPath)
		if rerr != nil {
			return nil, rerr
		}
		stripped, serr := wasmworkers.StripMetadata(raw, fl.resolvedWasmStrip)
		if serr != nil {
			return nil, fmt.Errorf("strip WebAssembly metadata (%s): %w", fl.resolvedWasmStrip, serr)
		}
		info, ierr := os.Stat(modPath)
		mode := os.FileMode(0o644)
		if ierr == nil {
			mode = info.Mode()
		}
		if werr := writeFileAtomic(modPath, stripped, mode); werr != nil {
			return nil, werr
		}
		if cfg.PCLNMode == build.PCLNExternal {
			if rerr := wasmpack.RebindPclntabFile(modPath+".pclntab", stripped); rerr != nil {
				return nil, fmt.Errorf("rebind WebAssembly pclntab fingerprint after strip: %w", rerr)
			}
		}
	}

	if emitFirmware && fl != nil && fl.requestedOutFormats().Any() {
		_, fwArts, ferr := emitFirmwareOutputs(outPath, spec, fl.requestedOutFormats(), stderr)
		if ferr != nil {
			return nil, ferr
		}
		extraArts = append(extraArts, fwArts...)
	}

	if fl != nil && fl.wantsSizeReport() && reportOut != nil {
		if err := emitSizeReport(reportOut, outPath, spec, fl.sizeFormat, fl.sizeLevel, wasmNames, extraArts); err != nil {
			return nil, err
		}
	}
	return extraArts, nil
}

var runEmulatorCmdFunc = func(cmd *exec.Cmd) error {
	return cmd.Run()
}

var waitBrowserRunServer = func(ctx context.Context, _ *browser.RunServer) error {
	<-ctx.Done()
	return nil
}

func buildEmulatorCommand(
	spec *target.Spec,
	binPath string,
	progArgs []string,
	port string,
	baudRate int,
	llgoRoot, cacheDir string,
	fileEnv map[string]string,
	stderr io.Writer,
) (*exec.Cmd, error) {
	if spec == nil || strings.TrimSpace(spec.Emulator) == "" {
		name := ""
		if spec != nil {
			name = spec.Name
		}
		return nil, fmt.Errorf("target %q does not define an emulator", name)
	}
	envVars := crosscompile.BuildEnvMap(llgoRoot)
	envVars["out"] = binPath
	if port != "" {
		envVars["port"] = port
	}
	if baudRate > 0 {
		envVars["baudrate"] = strconv.Itoa(baudRate)
	}

	if needFmt := firmware.ExtractFileFormatFromCommand(spec.Emulator); needFmt != "" {
		var fmts firmware.OutFormats
		switch needFmt {
		case "bin":
			fmts.Bin = true
		case "hex":
			fmts.Hex = true
		case "img":
			fmts.Img = true
		case "uf2":
			fmts.UF2 = true
		case "zip":
			fmts.Zip = true
		}
		outs, _, err := emitFirmwareOutputs(binPath, spec, fmts, stderr)
		if err != nil {
			return nil, fmt.Errorf("emit %s firmware for emulator: %w", needFmt, err)
		}
		if outs.Bin != "" {
			envVars["bin"] = outs.Bin
		}
		if outs.Hex != "" {
			envVars["hex"] = outs.Hex
		}
		if outs.Img != "" {
			envVars["img"] = outs.Img
		}
		if outs.UF2 != "" {
			envVars["uf2"] = outs.UF2
		}
		if outs.Zip != "" {
			envVars["zip"] = outs.Zip
		}
	}

	expanded := crosscompile.ExpandTemplate(spec.Emulator, envVars, binPath)
	argv, err := flash.ParseShellCommand(expanded)
	if err != nil {
		return nil, fmt.Errorf("parse emulator command %q: %w", spec.Emulator, err)
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("empty emulator command for target %q", spec.Name)
	}
	exe := argv[0]
	cmdArgs := append(argv[1:], progArgs...)
	envCfg := crosscompile.EnvConfig{
		CacheDir: cacheDir,
		LLGORoot: llgoRoot,
		Getenv: func(k string) string {
			return pickEnvValue(k, fileEnv, "")
		},
	}
	if resolved, rerr := crosscompile.ResolveESPQEMUWithConfig(envCfg, exe, cmdArgs); rerr == nil && resolved != "" {
		exe = resolved
	}
	return exec.Command(exe, cmdArgs...), nil
}

func runBrowserServerForRun(binPath string, stdout, stderr io.Writer) int {
	dir := filepath.Dir(binPath)
	indexPath := filepath.Join(dir, "index.html")
	if _, err := os.Stat(indexPath); errors.Is(err, os.ErrNotExist) {
		base := filepath.Base(binPath)
		html := fmt.Sprintf("<!doctype html><meta charset=utf-8><title>llgo run</title><script>fetch(%q);</script>\n", base)
		if err := os.WriteFile(indexPath, []byte(html), 0o644); err != nil {
			fmt.Fprintf(stderr, "llgo run: write index.html: %v\n", err)
			return 1
		}
	}
	srv, err := browser.StartRunServer(dir)
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: start browser server: %v\n", err)
		return 1
	}
	defer srv.Close()

	fmt.Fprintf(stdout, "llgo run: serving %s at %s\n", dir, srv.URL)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := waitBrowserRunServer(ctx, srv); err != nil {
		fmt.Fprintf(stderr, "llgo run: browser server: %v\n", err)
		return 1
	}
	return 0
}

func hasConfiguredFlash(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	if m := strings.TrimSpace(spec.FlashMethod); m != "" {
		return !strings.EqualFold(m, "command") || strings.TrimSpace(spec.FlashCommand) != ""
	}
	return strings.TrimSpace(spec.FlashCommand) != ""
}

func validateHostRunTarget(spec *target.Spec, fl *runCLIFlags) error {
	return validateRunTarget(spec, fl, runtime.GOOS, runtime.GOARCH)
}

func validateRunTarget(spec *target.Spec, fl *runCLIFlags, hostGOOS, hostGOARCH string) error {
	if spec == nil {
		return nil
	}
	if fl != nil && strings.TrimSpace(fl.execProg) != "" {
		return nil
	}
	useBrowser := (fl != nil && fl.browser) ||
		(spec.IsWasm() && spec.GOOS == "js" &&
			(fl == nil || !fl.emulator) && strings.TrimSpace(spec.Emulator) == "")
	if useBrowser {
		return nil
	}
	useEmulator := (fl != nil && fl.emulator) ||
		(strings.TrimSpace(spec.Emulator) != "" &&
			(spec.IsWasm() || (spec.IsBareMetal() && !hasConfiguredFlash(spec))))
	if useEmulator {
		return nil
	}
	if spec.IsBareMetal() && hasConfiguredFlash(spec) {
		return nil
	}
	if spec.IsWasm() {
		hint := `pass -exec <runner> or use "llgo build"`
		if spec.GOOS == "wasip1" {
			hint = `pass -target=wasi, -exec <runner>, or use "llgo build"`
		}
		return fmt.Errorf("cannot execute %s/%s binary directly on %s/%s host (%s)",
			spec.GOOS, spec.GOARCH, hostGOOS, hostGOARCH, hint)
	}
	if spec.IsBareMetal() {
		name := spec.Name
		if name == "" {
			name = spec.GOOS + "/" + spec.GOARCH
		}
		return fmt.Errorf("cannot execute bare-metal target %q on %s/%s host without an emulator or flash method (pass -exec <runner> or use \"llgo build\")",
			name, hostGOOS, hostGOARCH)
	}
	if spec.GOOS != "" && spec.GOOS != hostGOOS {
		return fmt.Errorf("cannot execute cross-compiled target %s/%s on %s/%s host without -exec or a configured emulator (use \"llgo build\" to cross-compile, or pass -exec <runner>)",
			spec.GOOS, spec.GOARCH, hostGOOS, hostGOARCH)
	}
	return nil
}

func formatRunExecError(spec *target.Spec, execProg, binPath string, err error, hostGOOS, hostGOARCH string) string {
	if strings.TrimSpace(execProg) == "" && spec != nil && spec.GOARCH != "" && spec.GOARCH != hostGOARCH {
		goos := spec.GOOS
		if goos == "" {
			goos = hostGOOS
		}
		return fmt.Sprintf("llgo run: cannot execute %s/%s binary on %s/%s host (%v); use \"llgo build\" or pass -exec <runner>",
			goos, spec.GOARCH, hostGOOS, hostGOARCH, err)
	}
	return fmt.Sprintf("llgo run: exec %s: %v", binPath, err)
}

func runBinaryFileName(spec *target.Spec) string {
	if spec == nil {
		return "llgo-run-bin"
	}
	switch {
	case spec.IsWindows():
		return "llgo-run-bin.exe"
	case spec.IsWasm():
		return "llgo-run-bin.wasm"
	case spec.IsBareMetal():
		return "llgo-run-bin.elf"
	default:
		return "llgo-run-bin"
	}
}

func executeRunTarget(
	wd string,
	binPath string,
	cfg build.Config,
	fl *runCLIFlags,
	progArgs []string,
	fileEnv map[string]string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	spec := cfg.Target
	llgoRoot := resolveEffectiveLLGORootInDirWithCache(fileEnv, wd, cfg.CacheDir)

	useBrowser := fl.browser ||
		(spec != nil && spec.IsWasm() && spec.GOOS == "js" &&
			!fl.emulator && strings.TrimSpace(fl.execProg) == "" && strings.TrimSpace(spec.Emulator) == "")
	if useBrowser {
		return runBrowserServerForRun(binPath, stdout, stderr)
	}

	useEmulator := fl.emulator ||
		(strings.TrimSpace(fl.execProg) == "" && spec != nil && strings.TrimSpace(spec.Emulator) != "" &&
			(spec.IsWasm() || (spec.IsBareMetal() && !hasConfiguredFlash(spec))))
	if useEmulator {
		cmd, err := buildEmulatorCommand(spec, binPath, progArgs, fl.port, fl.baudRate, llgoRoot, cfg.CacheDir, fileEnv, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "llgo run: %v\n", err)
			return 1
		}
		cmd.Dir = wd
		cmd.Stdin = stdin
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		if err := runEmulatorCmdFunc(cmd); err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return exitErr.ExitCode()
			}
			fmt.Fprintf(stderr, "llgo run: emulator: %v\n", err)
			return 1
		}
		return 0
	}

	if strings.TrimSpace(fl.execProg) == "" && spec != nil && spec.IsBareMetal() && hasConfiguredFlash(spec) {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		opts := flash.Options{
			Spec:     spec,
			ELF:      binPath,
			Port:     fl.port,
			BaudRate: fl.baudRate,
			LLGoRoot: llgoRoot,
			WorkDir:  filepath.Dir(binPath),
			Stdout:   stdout,
			Stderr:   stderr,
			Verbose:  fl.verbose,
		}
		if err := runFlashFunc(ctx, opts); err != nil {
			fmt.Fprintf(stderr, "llgo run: flash: %v\n", err)
			return 1
		}
		return 0
	}

	cmd, err := buildRunExecCommand(fl.execProg, binPath, progArgs)
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	cmd.Dir = wd
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintln(stderr, formatRunExecError(spec, fl.execProg, binPath, err, runtime.GOOS, runtime.GOARCH))
		return 1
	}
	return 0
}

func resolveTestEmulatorExec(spec *target.Spec, llgoRoot string) (string, error) {
	if spec == nil || strings.TrimSpace(spec.Emulator) == "" {
		name := ""
		if spec != nil {
			name = spec.Name
		}
		return "", fmt.Errorf("target %q does not define an emulator", name)
	}
	envVars := crosscompile.BuildEnvMap(llgoRoot)
	expanded := crosscompile.ExpandTemplate(spec.Emulator, envVars, "")
	argv, err := flash.ParseShellCommand(expanded)
	if err != nil {
		return "", fmt.Errorf("parse emulator command %q: %w", spec.Emulator, err)
	}
	filtered := make([]string, 0, len(argv))
	for _, tok := range argv {
		if tok != "" {
			filtered = append(filtered, tok)
		}
	}
	if len(filtered) == 0 {
		return "", fmt.Errorf("empty emulator command for target %q", spec.Name)
	}
	return strings.Join(filtered, " "), nil
}
