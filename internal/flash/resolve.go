package flash

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/firmware"
	"github.com/xgo-dev/llgo/target"
)

// TemplateVars supplies values for flash-command template expansion.
type TemplateVars struct {
	ELF      string
	Bin      string
	Hex      string
	UF2      string
	Img      string
	Zip      string
	Port     string
	BaudRate int
	Root     string
	TmpDir   string
	Extra    map[string]string
}

// EffectiveMethod resolves the active flash method for spec with an optional
// explicit override.
func EffectiveMethod(spec *target.Spec, override string) string {
	if m := strings.ToLower(strings.TrimSpace(override)); m != "" {
		return m
	}
	if spec != nil {
		if m := strings.ToLower(strings.TrimSpace(spec.FlashMethod)); m != "" {
			return m
		}
	}
	return "command"
}

// RequiredFormats reports which derived firmware formats must be emitted from
// the ELF executable before flashing spec with method.
func RequiredFormats(spec *target.Spec, method string) firmware.OutFormats {
	if spec == nil {
		return firmware.OutFormats{}
	}
	var out firmware.OutFormats
	switch EffectiveMethod(spec, method) {
	case "command":
		for _, key := range TemplatePlaceholders(spec.FlashCommand) {
			if key == "" {
				key = firmware.BinaryFormatToEnvName(spec.BinaryFormat)
			}
			markFormat(&out, key)
		}
	case "msd":
		markFormat(&out, msdSourceFormat(spec.MSDFirmwareName, spec.BinaryFormat))
	}
	return out
}

func markFormat(out *firmware.OutFormats, key string) {
	switch key {
	case "bin":
		out.Bin = true
	case "hex":
		out.Hex = true
	case "img":
		out.Img = true
	case "uf2":
		out.UF2 = true
	case "zip":
		out.Zip = true
	}
}

func commandNeedsPort(cmd string) bool {
	return strings.Contains(cmd, "{port}")
}

// ResolveFlashCommand parses spec.FlashCommand and expands all `{...}`
// placeholders using vars. Expanding per parsed argv token preserves paths
// containing spaces or Windows backslashes.
func ResolveFlashCommand(spec *target.Spec, vars TemplateVars) ([]string, error) {
	if spec == nil {
		return nil, errors.New("flash: target spec is required")
	}
	tmpl := strings.TrimSpace(spec.FlashCommand)
	if tmpl == "" {
		return nil, errors.New("flash: flash command not specified")
	}

	rawArgs, err := ParseShellCommand(tmpl)
	if err != nil {
		return nil, err
	}
	if len(rawArgs) == 0 {
		return nil, errors.New("flash: empty flash command")
	}

	tmpDir := vars.TmpDir
	if tmpDir == "" {
		tmpDir = os.TempDir()
	}
	baud := vars.BaudRate
	if baud <= 0 {
		baud = defaultFlashBaudRate
	}

	envMap := map[string]string{
		"elf":      vars.ELF,
		"out":      vars.ELF,
		"bin":      vars.Bin,
		"hex":      vars.Hex,
		"uf2":      vars.UF2,
		"img":      vars.Img,
		"zip":      vars.Zip,
		"port":     vars.Port,
		"baudrate": strconv.Itoa(baud),
		"root":     vars.Root,
		"tmpDir":   tmpDir,
	}
	for k, v := range vars.Extra {
		if k != "" {
			envMap[k] = v
		}
	}

	defaultArtifact := chooseDefaultArtifact(spec.BinaryFormat, vars)
	for _, key := range TemplatePlaceholders(tmpl) {
		switch key {
		case "":
			if defaultArtifact == "" {
				return nil, errors.New("flash: command template requires {} artifact path but none was provided")
			}
		case "elf", "out", "bin", "hex", "uf2", "img", "zip", "port":
			if envMap[key] == "" {
				return nil, fmt.Errorf("flash: command template requires {%s} but no value was provided", key)
			}
		}
	}

	args := make([]string, len(rawArgs))
	for i, tok := range rawArgs {
		args[i] = ExpandTemplate(tok, envMap, defaultArtifact)
	}
	return args, nil
}

func chooseDefaultArtifact(binaryFormat string, vars TemplateVars) string {
	switch firmware.BinaryFormatToEnvName(binaryFormat) {
	case "bin":
		if vars.Bin != "" {
			return vars.Bin
		}
	case "uf2":
		if vars.UF2 != "" {
			return vars.UF2
		}
	case "zip":
		if vars.Zip != "" {
			return vars.Zip
		}
	}
	for _, cand := range []string{vars.Bin, vars.Hex, vars.UF2, vars.Img, vars.Zip, vars.ELF} {
		if cand != "" {
			return cand
		}
	}
	return ""
}

// ResolveOpenOCDArgs constructs the OpenOCD command-line arguments for flashing
// elfPath onto spec.
func ResolveOpenOCDArgs(spec *target.Spec, elfPath string) ([]string, error) {
	if spec == nil {
		return nil, errors.New("flash: target spec is required")
	}
	if strings.TrimSpace(spec.OpenOCDInterface) == "" {
		return nil, errors.New("flash: OpenOCD interface not specified")
	}
	if strings.TrimSpace(elfPath) == "" {
		return nil, errors.New("flash: ELF path is required for OpenOCD flashing")
	}

	args := []string{
		"-f", "interface/" + spec.OpenOCDInterface + ".cfg",
	}
	if spec.OpenOCDTransport != "" {
		args = append(args, "-c", "transport select "+spec.OpenOCDTransport)
	}

	// Commands that configure Tcl variables such as `set CPUTAPID ...` must run
	// before sourcing target/*.cfg, whereas CPU event handlers must run after.
	var postTargetCmds []string
	for _, c := range spec.OpenOCDCommands {
		trimmed := strings.TrimSpace(c)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "set ") {
			args = append(args, "-c", trimmed)
		} else {
			postTargetCmds = append(postTargetCmds, trimmed)
		}
	}

	if spec.OpenOCDTarget != "" {
		args = append(args, "-f", "target/"+spec.OpenOCDTarget+".cfg")
	}
	for _, c := range postTargetCmds {
		args = append(args, "-c", c)
	}

	escapedELF := openOCDEscapePath(elfPath)
	args = append(args,
		"-c", "init",
		"-c", "reset init",
		"-c", "flash write_image erase "+escapedELF,
	)
	if spec.OpenOCDVerify {
		args = append(args, "-c", "verify_image "+escapedELF)
	}
	args = append(args,
		"-c", "reset",
		"-c", "shutdown",
	)
	return args, nil
}

func openOCDEscapePath(path string) string {
	slash := filepath.ToSlash(path)
	if strings.ContainsAny(slash, " \t{}") {
		return "{" + slash + "}"
	}
	return slash
}

// ResolveBMPCommand resolves the GDB executable and batch-mode arguments for
// flashing elfPath via a Black Magic Probe serial interface.
func ResolveBMPCommand(spec *target.Spec, elfPath, port string, lookPath func(string) (string, error)) (string, []string, error) {
	if strings.TrimSpace(elfPath) == "" {
		return "", nil, errors.New("flash: ELF path is required for Black Magic Probe flashing")
	}
	if strings.TrimSpace(port) == "" {
		return "", nil, errors.New("flash: serial port is required for Black Magic Probe flashing")
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	gdbBin := ""
	if spec != nil {
		for _, cand := range spec.GDB {
			cand = strings.TrimSpace(cand)
			if cand == "" {
				continue
			}
			if resolved, err := lookPath(cand); err == nil && resolved != "" {
				gdbBin = resolved
				break
			}
		}
		if gdbBin == "" && len(spec.GDB) > 0 && strings.TrimSpace(spec.GDB[0]) != "" {
			gdbBin = strings.TrimSpace(spec.GDB[0])
		}
	}
	if gdbBin == "" {
		if resolved, err := lookPath("arm-none-eabi-gdb"); err == nil && resolved != "" {
			gdbBin = resolved
		} else {
			gdbBin = "arm-none-eabi-gdb"
		}
	}

	remotePort := normalizeWindowsPortPath(port)
	args := []string{
		"-batch",
		"-ex", "target extended-remote " + remotePort,
		"-ex", "monitor swdp_scan",
		"-ex", "attach 1",
		"-ex", "load",
		"-ex", "compare-sections",
		"-ex", "kill",
		"-ex", "quit",
		elfPath,
	}
	return gdbBin, args, nil
}
