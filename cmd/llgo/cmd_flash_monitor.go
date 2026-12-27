package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/flash"
	"github.com/xgo-dev/llgo/internal/monitor"
	"github.com/xgo-dev/llgo/target"
)

var (
	runFlashFunc   = flash.Flash
	runMonitorFunc = monitor.Run
)

type flashCLIFlags struct {
	cliFlags
	method       string
	startMonitor bool
	elfPath      string
}

func (f *flashCLIFlags) bind(fs *flag.FlagSet) {
	f.cliFlags.bind(fs)
	fs.StringVar(&f.method, "method", "", "override target flash method (command|openocd|msd|bmp)")
	fs.BoolVar(&f.startMonitor, "monitor", false, "start serial monitor after flashing completes")
	fs.StringVar(&f.elfPath, "elf", "", "flash an existing ELF executable directly without rebuilding")
}

type monitorCLIFlags struct {
	dir        string
	targetName string
	port       string
	baudRate   int
	pclntab    string
	reconnect  bool
	quiet      bool
	verbose    bool
}

func (f *monitorCLIFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.dir, "C", "", "change to dir before running the command (must be first flag)")
	fs.StringVar(&f.targetName, "target", "", "named target preset or target JSON path (for USB VID:PID port matching)")
	fs.StringVar(&f.port, "port", "", "serial port path or comma-separated candidate paths")
	fs.IntVar(&f.baudRate, "baudrate", 115200, "serial baud rate")
	fs.StringVar(&f.pclntab, "pclntab", "", "explicit external .pclntab sidecar path for crash symbolization")
	fs.BoolVar(&f.reconnect, "reconnect", false, "automatically reconnect after device reset or serial EOF")
	fs.BoolVar(&f.quiet, "quiet", false, "suppress monitor connection banners")
	fs.BoolVar(&f.verbose, "v", false, "print verbose monitor diagnostics")
}

func flashCommand() cliCommand {
	return cliCommand{
		name:    "flash",
		usage:   "llgo flash [flags] [package]",
		summary: "compile and flash firmware onto an embedded target board",
		long:    "Compile a Go package (or flash a prebuilt ELF via -elf) and program it onto the selected target board.",
		run:     runFlash,
		bindFlags: func(fs *flag.FlagSet) {
			var fl flashCLIFlags
			fl.bind(fs)
		},
	}
}

func monitorCommand() cliCommand {
	return cliCommand{
		name:    "monitor",
		usage:   "llgo monitor [flags] [executable]",
		summary: "monitor serial output from a target device with crash symbolization",
		long:    "Connect to a target board serial port, stream output, and automatically symbolize panic and backtrace addresses using DWARF, ELF/Mach-O symbols, and .llgo_pcln sidecars.",
		run:     runMonitor,
		bindFlags: func(fs *flag.FlagSet) {
			var fl monitorCLIFlags
			fl.bind(fs)
		},
	}
}

func runFlash(preWorkDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo flash: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo flash: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("flash", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl flashCLIFlags
	fl.bind(fs)
	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		fmt.Fprintf(stderr, "llgo flash: %v\n", err)
		return 2
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	cfg, err := fl.toBuildConfigWithEnv(wd, false, fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo flash: %v\n", err)
		return 1
	}
	spec := cfg.Target
	effMethod := flash.EffectiveMethod(spec, fl.method)
	if effMethod == "" {
		fmt.Fprintf(stderr, "llgo flash: target %q does not define a flash method (specify -target or -method)\n", spec.Name)
		return 1
	}

	tmpDir, err := os.MkdirTemp("", "llgo-flash-*")
	if err != nil {
		fmt.Fprintf(stderr, "llgo flash: %v\n", err)
		return 1
	}
	defer os.RemoveAll(tmpDir)

	var elfPath string
	if rawELF := strings.TrimSpace(fl.elfPath); rawELF != "" {
		elfPath = resolvePathFromDir(wd, rawELF)
	} else {
		patterns := fs.Args()
		if len(patterns) == 1 && strings.HasSuffix(strings.ToLower(patterns[0]), ".elf") {
			elfPath = resolvePathFromDir(wd, patterns[0])
		} else {
			if len(patterns) == 0 {
				patterns = []string{"."}
			}
			if strings.TrimSpace(cfg.OutputPath) == "" {
				cfg.OutputPath = filepath.Join(tmpDir, "firmware.elf")
			}
			drv, err := newDriverForBuildConfig(&cfg, fileEnv, wd)
			if err != nil {
				fmt.Fprintf(stderr, "llgo flash: %v\n", err)
				return 1
			}
			cfg.Driver = drv
			sess, err := build.NewSession(cfg)
			if err != nil {
				_ = drv.Close()
				fmt.Fprintf(stderr, "llgo flash: %v\n", err)
				return 1
			}
			res, berr := sess.Build(context.Background(), patterns...)
			_ = sess.Close()
			if berr != nil {
				fmt.Fprintf(stderr, "llgo flash: %v\n", berr)
				return 1
			}
			elfPath = res.OutputPath
			if fl.verbose {
				printMetrics(stderr, drv.LastMetrics())
			}
			if _, perr := finalizePostLinkArtifacts(elfPath, spec, cfg, &fl.cliFlags, stderr, stdout, true); perr != nil {
				fmt.Fprintf(stderr, "llgo flash: %v\n", perr)
				return 1
			}
		}
	}

	llgoRoot := resolveEffectiveLLGORootInDir(fileEnv, wd)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	flashOpts := flash.Options{
		Spec:     spec,
		ELF:      elfPath,
		Port:     fl.port,
		BaudRate: fl.baudRate,
		Method:   fl.method,
		LLGoRoot: llgoRoot,
		WorkDir:  tmpDir,
		Stdout:   stdout,
		Stderr:   stderr,
		Verbose:  fl.verbose,
	}
	if err := runFlashFunc(ctx, flashOpts); err != nil {
		fmt.Fprintf(stderr, "llgo flash: %v\n", err)
		return 1
	}

	if fl.startMonitor {
		monOpts := monitor.Options{
			Spec:       spec,
			Port:       fl.port,
			BaudRate:   fl.baudRate,
			Executable: elfPath,
			Verbose:    fl.verbose,
			Input:      stdin,
			Output:     stdout,
			Stderr:     stderr,
		}
		if err := runMonitorFunc(ctx, monOpts); err != nil {
			fmt.Fprintf(stderr, "llgo flash: monitor: %v\n", err)
			return 1
		}
	}
	return 0
}

func runMonitor(preWorkDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo monitor: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo monitor: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("monitor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl monitorCLIFlags
	fl.bind(fs)
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(fl.dir) != "" {
		fmt.Fprintln(stderr, "llgo monitor: -C flag must be first")
		return 2
	}
	if fl.baudRate < 0 {
		fmt.Fprintf(stderr, "llgo monitor: baud rate must be >= 0 (got %d)\n", fl.baudRate)
		return 2
	}
	pos := fs.Args()
	if len(pos) > 1 {
		fmt.Fprintln(stderr, "llgo monitor: too many arguments (expected at most one executable)")
		return 2
	}
	var exePath string
	if len(pos) == 1 {
		exePath = resolvePathFromDir(wd, pos[0])
	}
	var pclnPath string
	if p := strings.TrimSpace(fl.pclntab); p != "" {
		pclnPath = resolvePathFromDir(wd, p)
	}

	var spec *target.Spec
	targetName := strings.TrimSpace(fl.targetName)
	if targetName == "" {
		targetName = pickEnvValue("LLGO_TARGET", fileEnv, "")
	}
	if targetName != "" {
		llgoRoot := resolveEffectiveLLGORootInDir(fileEnv, wd)
		if strings.HasSuffix(targetName, ".json") || strings.ContainsAny(targetName, `/\`) {
			targetName = resolvePathFromDir(wd, targetName)
		}
		spec, err = resolveTargetSpecForEnv(
			pickEnvValue("GOOS", fileEnv, ""),
			pickEnvValue("GOARCH", fileEnv, ""),
			targetName,
			llgoRoot,
		)
		if err != nil {
			fmt.Fprintf(stderr, "llgo monitor: %v\n", err)
			return 1
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := monitor.Options{
		Spec:       spec,
		Port:       strings.TrimSpace(fl.port),
		BaudRate:   fl.baudRate,
		Executable: exePath,
		PCLNTab:    pclnPath,
		Reconnect:  fl.reconnect,
		Quiet:      fl.quiet,
		Verbose:    fl.verbose,
		Input:      stdin,
		Output:     stdout,
		Stderr:     stderr,
	}
	if err := runMonitorFunc(ctx, opts); err != nil {
		fmt.Fprintf(stderr, "llgo monitor: %v\n", err)
		return 1
	}
	return 0
}
