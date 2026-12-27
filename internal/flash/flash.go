package flash

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/internal/firmware"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const (
	defaultFlashBaudRate = 115200
	defaultResetWait     = 5 * time.Second
	defaultPollInterval  = 100 * time.Millisecond
	defaultResetRetryGap = time.Second
)

// CommandRunner executes external flashing tools such as esptool, avrdude,
// bossac, openocd, or gdb.
type CommandRunner interface {
	Run(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error
}

// CommandRunnerFunc adapts a function to CommandRunner.
type CommandRunnerFunc func(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error

func (f CommandRunnerFunc) Run(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
	return f(ctx, name, args, stdout, stderr)
}

// ExecRunner runs commands via os/exec.CommandContext.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, name string, args []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// Options configures a board flash operation.
type Options struct {
	Spec      *target.Spec
	ELF       string // Linked ELF executable path.
	Bin       string // Optional pre-emitted .bin firmware path.
	Hex       string // Optional pre-emitted .hex firmware path.
	Img       string // Optional pre-emitted .img firmware path.
	UF2       string // Optional pre-emitted .uf2 firmware path.
	Zip       string // Optional pre-emitted .zip firmware path.
	Port      string // Requested serial port or comma-separated candidates.
	BaudRate  int    // Optional baud rate for {baudrate} template expansion.
	Method    string // Optional override: "command", "openocd", "msd", "bmp".
	LLGoRoot  string // Optional {root} template value.
	WorkDir   string // Optional working directory for auto-emitted firmware images.
	Toolchain *toolchain.NativeToolchain
	Objcopy   string
	Stdout    io.Writer
	Stderr    io.Writer
	Verbose   bool

	// Timing knobs (sensible defaults used when zero; overridable in tests).
	ResetWait     time.Duration
	PollInterval  time.Duration
	ResetRetryGap time.Duration

	// Optional dependency injection hooks for headless unit testing.
	Serial    SerialBackend
	Runner    CommandRunner
	MSDFinder VolumeFinder
	LookPath  func(file string) (string, error)
	HostOS    string
}

// Flash materializes any required firmware artifacts from opts.ELF using
// internal/firmware, optionally performs a 1200-bps bootloader touch-reset and
// port re-enumeration, and programs the target board using the configured flash
// method (command, openocd, msd, or bmp).
func Flash(ctx context.Context, opts Options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.Spec == nil {
		return errors.New("flash: target spec is required")
	}

	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	serialBackend := opts.Serial
	if serialBackend == nil {
		serialBackend = DefaultSerialBackend()
	}
	runner := opts.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	msdFinder := opts.MSDFinder
	if msdFinder == nil {
		msdFinder = DefaultVolumeFinder()
	}
	hostOS := opts.HostOS
	if hostOS == "" {
		hostOS = runtime.GOOS
	}
	resetWait := opts.ResetWait
	if resetWait <= 0 {
		resetWait = defaultResetWait
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	resetRetryGap := opts.ResetRetryGap
	if resetRetryGap <= 0 {
		resetRetryGap = defaultResetRetryGap
	}

	method := EffectiveMethod(opts.Spec, opts.Method)
	switch method {
	case "command", "openocd", "msd", "bmp":
	default:
		return fmt.Errorf("flash: unsupported flash method %q", method)
	}

	artifacts, cleanup, err := prepareFirmwareArtifacts(opts, method, stderr)
	if err != nil {
		return err
	}
	defer cleanup()

	if method == "openocd" {
		args, err := ResolveOpenOCDArgs(opts.Spec, artifacts.ELF)
		if err != nil {
			return err
		}
		if opts.Verbose {
			fmt.Fprintf(stderr, "Flashing using method: openocd\n")
			fmt.Fprintf(stderr, "OpenOCD command: openocd %s\n", strings.Join(args, " "))
		}
		return runner.Run(ctx, "openocd", args, stdout, stderr)
	}

	if method == "msd" {
		return flashMSD(ctx, opts, artifacts, serialBackend, msdFinder, hostOS, resetWait, pollInterval, resetRetryGap, stderr)
	}

	needsPort := method == "bmp" ||
		opts.Spec.Flash1200BpsReset ||
		commandNeedsPort(opts.Spec.FlashCommand)

	port := strings.TrimSpace(opts.Port)
	if needsPort {
		port, err = SelectPortWith(opts.Spec, opts.Port, serialBackend.ListPorts)
		if err != nil {
			return fmt.Errorf("flash: failed to select serial port: %w", err)
		}
	}

	if opts.Verbose {
		fmt.Fprintf(stderr, "Flashing using method: %s\n", method)
		if port != "" {
			fmt.Fprintf(stderr, "Using port: %s\n", port)
		}
	}

	if opts.Spec.Flash1200BpsReset && port != "" {
		beforePorts, _ := serialBackend.ListPorts()
		if opts.Verbose {
			fmt.Fprintf(stderr, "Triggering 1200-bps reset on port: %s\n", port)
		}
		if err := touchSerialPortAt1200Bps(ctx, serialBackend, hostOS, resetRetryGap, port); err != nil {
			return fmt.Errorf("flash: 1200-bps reset failed: %w", err)
		}
		newPort, err := waitForPortAfterReset(ctx, serialBackend, opts.Spec, port, beforePorts, resetWait, pollInterval)
		if err != nil {
			return err
		}
		if newPort != "" && newPort != port && opts.Verbose {
			fmt.Fprintf(stderr, "Re-enumerated bootloader port: %s\n", newPort)
		}
		if newPort != "" {
			port = newPort
		}
	}

	switch method {
	case "command":
		vars := TemplateVars{
			ELF:      artifacts.ELF,
			Bin:      artifacts.Bin,
			Hex:      artifacts.Hex,
			UF2:      artifacts.UF2,
			Img:      artifacts.Img,
			Zip:      artifacts.Zip,
			Port:     port,
			BaudRate: opts.BaudRate,
			Root:     opts.LLGoRoot,
			TmpDir:   os.TempDir(),
		}
		argv, err := ResolveFlashCommand(opts.Spec, vars)
		if err != nil {
			return err
		}
		if opts.Verbose {
			fmt.Fprintf(stderr, "Flash command: %s\n", strings.Join(argv, " "))
		}
		return runner.Run(ctx, argv[0], argv[1:], stdout, stderr)

	case "bmp":
		gdbBin, args, err := ResolveBMPCommand(opts.Spec, artifacts.ELF, port, opts.LookPath)
		if err != nil {
			return err
		}
		if opts.Verbose {
			fmt.Fprintf(stderr, "BMP command: %s %s\n", gdbBin, strings.Join(args, " "))
		}
		return runner.Run(ctx, gdbBin, args, stdout, stderr)
	}
	return nil
}

func prepareFirmwareArtifacts(opts Options, method string, stderr io.Writer) (firmware.Outputs, func(), error) {
	noop := func() {}
	artifacts := firmware.Outputs{
		ELF: opts.ELF,
		Bin: opts.Bin,
		Hex: opts.Hex,
		Img: opts.Img,
		UF2: opts.UF2,
		Zip: opts.Zip,
	}

	req := RequiredFormats(opts.Spec, method)
	toEmit := firmware.Outputs{ELF: opts.ELF}
	needEmit := false

	workDir := opts.WorkDir
	var tempDir string
	ensureDir := func() (string, error) {
		if workDir != "" {
			if err := os.MkdirAll(workDir, 0o755); err != nil {
				return "", err
			}
			return workDir, nil
		}
		if tempDir == "" {
			d, err := os.MkdirTemp("", "llgo-flash-*")
			if err != nil {
				return "", err
			}
			tempDir = d
		}
		return tempDir, nil
	}

	assign := func(needed bool, current *string, target *string, ext string) error {
		if !needed || *current != "" {
			return nil
		}
		dir, err := ensureDir()
		if err != nil {
			return err
		}
		base := "firmware"
		if opts.ELF != "" {
			stem := strings.TrimSuffix(filepath.Base(opts.ELF), filepath.Ext(opts.ELF))
			if stem != "" {
				base = stem
			}
		}
		outPath := filepath.Join(dir, base+ext)
		*current = outPath
		*target = outPath
		needEmit = true
		return nil
	}

	if err := assign(req.Bin, &artifacts.Bin, &toEmit.Bin, ".bin"); err != nil {
		return firmware.Outputs{}, noop, err
	}
	if err := assign(req.Hex, &artifacts.Hex, &toEmit.Hex, ".hex"); err != nil {
		return firmware.Outputs{}, noop, err
	}
	if err := assign(req.Img, &artifacts.Img, &toEmit.Img, ".img"); err != nil {
		return firmware.Outputs{}, noop, err
	}
	if err := assign(req.UF2, &artifacts.UF2, &toEmit.UF2, ".uf2"); err != nil {
		return firmware.Outputs{}, noop, err
	}
	if err := assign(req.Zip, &artifacts.Zip, &toEmit.Zip, ".zip"); err != nil {
		return firmware.Outputs{}, noop, err
	}

	cleanup := func() {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
	}

	if needEmit {
		fwOpts := firmware.OptionsFromSpec(opts.Spec)
		fwOpts.Toolchain = opts.Toolchain
		fwOpts.Objcopy = opts.Objcopy
		if opts.Verbose {
			fwOpts.Stderr = stderr
		}
		if err := firmware.Emit(toEmit, fwOpts); err != nil {
			cleanup()
			return firmware.Outputs{}, noop, fmt.Errorf("flash: emit firmware: %w", err)
		}
	}
	return artifacts, cleanup, nil
}

func flashMSD(
	ctx context.Context,
	opts Options,
	artifacts firmware.Outputs,
	serialBackend SerialBackend,
	finder VolumeFinder,
	hostOS string,
	resetWait, pollInterval, resetRetryGap time.Duration,
	stderr io.Writer,
) error {
	if len(opts.Spec.MSDVolumeName) == 0 {
		return errors.New("flash: MSD volume names not specified")
	}
	if strings.TrimSpace(opts.Spec.MSDFirmwareName) == "" {
		return errors.New("flash: MSD firmware name not specified")
	}

	srcFmt := msdSourceFormat(opts.Spec.MSDFirmwareName, opts.Spec.BinaryFormat)
	var srcPath string
	switch srcFmt {
	case "uf2":
		srcPath = artifacts.UF2
	case "hex":
		srcPath = artifacts.Hex
	case "bin":
		srcPath = artifacts.Bin
	}
	if srcPath == "" {
		return fmt.Errorf("flash: missing %s firmware file for MSD flashing", srcFmt)
	}

	// If the bootloader volume is already mounted (e.g. hardware BOOTSEL mode),
	// copy firmware directly without requiring an active serial port.
	mountPoint, err := finder.FindVolume(opts.Spec.MSDVolumeName)
	if err != nil {
		if opts.Spec.Flash1200BpsReset {
			port, perr := SelectPortWith(opts.Spec, opts.Port, serialBackend.ListPorts)
			if perr != nil {
				return fmt.Errorf("flash: MSD volume not mounted (%v) and failed to find serial port for 1200-bps reset: %w", err, perr)
			}
			if opts.Verbose {
				fmt.Fprintf(stderr, "Triggering 1200-bps reset on port %s to mount MSD volume\n", port)
			}
			if terr := touchSerialPortAt1200Bps(ctx, serialBackend, hostOS, resetRetryGap, port); terr != nil {
				return fmt.Errorf("flash: 1200-bps reset failed: %w", terr)
			}
			mountPoint, err = waitForMSDVolume(ctx, finder, opts.Spec.MSDVolumeName, resetWait, pollInterval)
		}
		if err != nil {
			return fmt.Errorf("flash: %w", err)
		}
	}

	destPath := filepath.Join(mountPoint, opts.Spec.MSDFirmwareName)
	if opts.Verbose {
		fmt.Fprintf(stderr, "Flashing using method: msd\n")
		fmt.Fprintf(stderr, "Copying %s to %s\n", srcPath, destPath)
	}
	return copyFirmwareFile(srcPath, destPath)
}

func waitForMSDVolume(ctx context.Context, finder VolumeFinder, names []string, timeout, interval time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if mount, err := finder.FindVolume(names); err == nil && mount != "" {
			return mount, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", fmt.Errorf("%w after %s: expected one of %v", ErrMSDVolumeNotFound, timeout, names)
		}
		wait := interval
		if wait > remaining {
			wait = remaining
		}
		if err := sleepContext(ctx, wait); err != nil {
			return "", err
		}
	}
}

func waitForPortAfterReset(
	ctx context.Context,
	backend SerialBackend,
	spec *target.Spec,
	oldPort string,
	beforePorts []PortInfo,
	timeout, interval time.Duration,
) (string, error) {
	beforeSet := make(map[string]bool, len(beforePorts))
	for _, p := range beforePorts {
		beforeSet[p.Name] = true
	}
	var preferredIDs [][2]uint16
	if spec != nil {
		preferredIDs, _ = parseUSBInterfaceList(spec.SerialPort)
	}

	deadline := time.Now().Add(timeout)
	sawGone := false
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		curPorts, err := backend.ListPorts()
		if err == nil {
			var newPreferred []string
			var newUSB []string
			oldPresent := false
			for _, p := range curPorts {
				if p.Name == oldPort {
					oldPresent = true
				}
				if beforeSet[p.Name] {
					continue
				}
				if p.IsUSB {
					if matchesPreferredUSB(p, preferredIDs) {
						newPreferred = append(newPreferred, p.Name)
					} else {
						newUSB = append(newUSB, p.Name)
					}
				}
			}
			if len(newPreferred) > 0 {
				return newPreferred[0], nil
			}
			if len(newUSB) > 0 {
				return newUSB[0], nil
			}
			if !oldPresent {
				sawGone = true
			} else if sawGone {
				return oldPort, nil
			}
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		wait := interval
		if wait > remaining {
			wait = remaining
		}
		if err := sleepContext(ctx, wait); err != nil {
			return "", err
		}
	}

	// If the device kept the exact same port name without disconnecting cleanly,
	// reuse oldPort if still present, or fall back to SelectPortWith.
	if curPorts, err := backend.ListPorts(); err == nil {
		for _, p := range curPorts {
			if p.Name == oldPort {
				return oldPort, nil
			}
		}
	}
	if spec != nil {
		if p, err := SelectPortWith(spec, "", backend.ListPorts); err == nil && p != "" {
			return p, nil
		}
	}
	return oldPort, nil
}
