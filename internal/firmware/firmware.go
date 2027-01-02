// Package firmware converts linked ELF executables into embedded firmware
// image formats (.bin, .hex, ESP .img/.bin, .uf2, and Nordic DFU .zip) in pure Go.
package firmware

import (
	"fmt"
	"io"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// OutFormats selects which embedded firmware formats to generate.
type OutFormats struct {
	Bin bool // Raw binary (.bin / -obin)
	Hex bool // Intel HEX (.hex / -ohex)
	Img bool // Flash image (.img / -oimg, e.g. ESP32 QEMU image)
	UF2 bool // UF2 bootloader image (.uf2 / -ouf2)
	Zip bool // Nordic DFU archive (.zip / -ozip)
}

// Any reports whether at least one firmware output format is requested.
func (f OutFormats) Any() bool {
	return f.Bin || f.Hex || f.Img || f.UF2 || f.Zip
}

// Outputs specifies the source ELF path and destination paths for each format.
// Empty destination fields are skipped by Emit.
type Outputs struct {
	ELF string
	Bin string
	Hex string
	Img string
	UF2 string
	Zip string
}

// Options configures embedded firmware image generation.
type Options struct {
	BinaryFormat string
	UF2FamilyID  string
	// FormatDetail carries per-format metadata (UF2 family ID or ESP
	// flash-size in MiB) to the image writer.
	FormatDetail    string
	RP2040BootPatch bool
	Objcopy         string
	Toolchain       *toolchain.NativeToolchain
	Stderr          io.Writer
}

// OptionsFromSpec derives firmware emission options from a resolved target.Spec.
func OptionsFromSpec(spec *target.Spec) Options {
	if spec == nil {
		return Options{}
	}
	return Options{
		BinaryFormat:    spec.BinaryFormat,
		UF2FamilyID:     spec.UF2FamilyID,
		FormatDetail:    spec.FormatDetail(),
		RP2040BootPatch: spec.RP2040BootPatch,
	}
}

func (o Options) logf(format string, args ...any) {
	if o.Stderr != nil {
		fmt.Fprintf(o.Stderr, format, args...)
	}
}

// Emit generates every non-empty output in outputs from outputs.ELF.
func Emit(outputs Outputs, opts Options) error {
	if outputs.ELF == "" {
		return fmt.Errorf("firmware: missing input ELF path")
	}
	if outputs.Bin != "" {
		var err error
		if strings.HasPrefix(opts.BinaryFormat, "esp") {
			opts.logf("Generating firmware image: %s -> %s (format: %s)\n", outputs.ELF, outputs.Bin, opts.BinaryFormat)
			err = EmitESPImageWithDetail(outputs.ELF, outputs.Bin, opts.BinaryFormat, opts.FormatDetail)
		} else {
			err = EmitBin(outputs.ELF, outputs.Bin, opts)
		}
		if err != nil {
			return fmt.Errorf("failed to convert to bin format: %w", err)
		}
	}
	if outputs.Hex != "" {
		if err := EmitHex(outputs.ELF, outputs.Hex, opts); err != nil {
			return fmt.Errorf("failed to convert to hex format: %w", err)
		}
	}
	if outputs.Img != "" {
		imgFmt := opts.BinaryFormat
		if imgFmt != "" && !strings.HasSuffix(imgFmt, "-img") {
			imgFmt += "-img"
		}
		if !strings.HasPrefix(imgFmt, "esp") {
			return fmt.Errorf("failed to convert to img format: unsupported firmware format: %s", imgFmt)
		}
		opts.logf("Generating firmware image: %s -> %s (format: %s)\n", outputs.ELF, outputs.Img, imgFmt)
		if err := EmitESPImageWithDetail(outputs.ELF, outputs.Img, imgFmt, opts.FormatDetail); err != nil {
			return fmt.Errorf("failed to convert to img format: %w", err)
		}
	}
	if outputs.UF2 != "" {
		if opts.BinaryFormat != "" && opts.BinaryFormat != "uf2" {
			return fmt.Errorf("failed to convert to uf2 format: unsupported firmware format: %s", opts.BinaryFormat)
		}
		opts.logf("Generating firmware image: %s -> %s (format: uf2, family: %s)\n", outputs.ELF, outputs.UF2, opts.UF2FamilyID)
		if err := EmitUF2(outputs.ELF, outputs.UF2, opts); err != nil {
			return fmt.Errorf("failed to convert to uf2 format: %w", err)
		}
	}
	if outputs.Zip != "" {
		if opts.BinaryFormat != "" && opts.BinaryFormat != "nrf-dfu" {
			return fmt.Errorf("failed to convert to zip format: unsupported firmware format: %s", opts.BinaryFormat)
		}
		opts.logf("Generating firmware image: %s -> %s (format: nrf-dfu)\n", outputs.ELF, outputs.Zip)
		if err := EmitDFUZip(outputs.ELF, outputs.Zip); err != nil {
			return fmt.Errorf("failed to convert to zip format: %w", err)
		}
	}
	return nil
}

// ExtractFileFormatFromCommand extracts a firmware placeholder format
// ("bin", "hex", "zip", "img", or "uf2") from a flash or emulator command template.
func ExtractFileFormatFromCommand(cmd string) string {
	for _, format := range []string{"bin", "hex", "zip", "img", "uf2"} {
		if strings.Contains(cmd, "{"+format+"}") {
			return format
		}
	}
	return ""
}

// ConvertFormats generates all requested embedded output formats declared in envMap
// ("out" is the input ELF; optional keys "bin", "hex", "img", "uf2", "zip" are outputs).
func ConvertFormats(binFmt, fmtDetail string, envMap map[string]string) error {
	return Emit(Outputs{
		ELF: envMap["out"],
		Bin: envMap["bin"],
		Hex: envMap["hex"],
		Img: envMap["img"],
		UF2: envMap["uf2"],
		Zip: envMap["zip"],
	}, Options{
		BinaryFormat: binFmt,
		UF2FamilyID:  fmtDetail,
		FormatDetail: fmtDetail,
	})
}
