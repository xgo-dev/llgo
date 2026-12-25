package target

import (
	"slices"
	"strings"
)

type presetEntry struct {
	canonical string
	aliases   []string
	build     func() Spec
}

var builtinBareMetalPresets = []presetEntry{
	{
		canonical: "thumbv6m-none-eabi",
		aliases:   []string{"cortex-m0-none", "arm-cortex-m0", "cortex-m0"},
		build: func() Spec {
			return Spec{
				Name:            "thumbv6m-none-eabi",
				GOOS:            "none",
				GOARCH:          "arm",
				Triple:          "thumbv6m-none-eabi",
				CPU:             "cortex-m0",
				Features:        "+armv6-m,+soft-float,+strict-align,+thumb-mode",
				BuildTags:       []string{"baremetal", "cortexm", "thumbv6m"},
				GC:              "none",
				Scheduler:       "none",
				Libc:            "none",
				Linker:          "ld.lld",
				RelocationModel: "static",
				LDFlags:         []string{"--gc-sections"},
			}
		},
	},
	{
		canonical: "thumbv7m-none-eabi",
		aliases:   []string{"cortex-m3-none", "arm-cortex-m3", "cortex-m3"},
		build: func() Spec {
			return Spec{
				Name:            "thumbv7m-none-eabi",
				GOOS:            "none",
				GOARCH:          "arm",
				Triple:          "thumbv7m-none-eabi",
				CPU:             "cortex-m3",
				Features:        "+armv7-m,+hwdiv,+soft-float,+thumb-mode",
				BuildTags:       []string{"baremetal", "cortexm", "thumbv7m"},
				GC:              "none",
				Scheduler:       "none",
				Libc:            "none",
				Linker:          "ld.lld",
				RelocationModel: "static",
				LDFlags:         []string{"--gc-sections"},
			}
		},
	},
	{
		canonical: "thumbv7em-none-eabi",
		aliases:   []string{"cortex-m4-none", "arm-cortex-m4", "cortex-m4"},
		build: func() Spec {
			return Spec{
				Name:            "thumbv7em-none-eabi",
				GOOS:            "none",
				GOARCH:          "arm",
				Triple:          "thumbv7em-none-eabi",
				CPU:             "cortex-m4",
				Features:        "+armv7e-m,+dsp,+hwdiv,+soft-float,+thumb-mode",
				BuildTags:       []string{"baremetal", "cortexm", "thumbv7em"},
				GC:              "none",
				Scheduler:       "none",
				Libc:            "none",
				Linker:          "ld.lld",
				RelocationModel: "static",
				LDFlags:         []string{"--gc-sections"},
			}
		},
	},
	{
		canonical: "thumbv7em-none-eabihf",
		aliases:   []string{"cortex-m4f", "cortex-m4f-none"},
		build: func() Spec {
			return Spec{
				Name:            "thumbv7em-none-eabihf",
				GOOS:            "none",
				GOARCH:          "arm",
				Triple:          "thumbv7em-none-eabihf",
				CPU:             "cortex-m4",
				Features:        "+armv7e-m,+dsp,+hwdiv,+thumb-mode,+vfp4d16sp",
				BuildTags:       []string{"baremetal", "cortexm", "thumbv7em"},
				GC:              "none",
				Scheduler:       "none",
				Libc:            "none",
				Linker:          "ld.lld",
				RelocationModel: "static",
				LDFlags:         []string{"--gc-sections"},
			}
		},
	},
	{
		canonical: "riscv32-none",
		aliases:   []string{"riscv32-unknown-none-elf", "riscv32imac-unknown-none-elf", "riscv32"},
		build: func() Spec {
			return Spec{
				Name:            "riscv32-none",
				GOOS:            "none",
				GOARCH:          "riscv32",
				Triple:          "riscv32-unknown-none-elf",
				CPU:             "generic-rv32",
				Features:        "+m,+a,+c",
				TargetABI:       "ilp32",
				BuildTags:       []string{"baremetal", "riscv32"},
				GC:              "none",
				Scheduler:       "none",
				Libc:            "none",
				Linker:          "ld.lld",
				RelocationModel: "static",
				LDFlags:         []string{"--gc-sections", "-melf32lriscv"},
			}
		},
	},
	{
		canonical: "esp32c3-none",
		aliases:   []string{"riscv32imc-unknown-none-elf"},
		build: func() Spec {
			return Spec{
				Name:            "esp32c3-none",
				GOOS:            "none",
				GOARCH:          "riscv32",
				Triple:          "riscv32-unknown-none-elf",
				CPU:             "generic-rv32",
				Features:        "+m,+c,-a",
				TargetABI:       "ilp32",
				BuildTags:       []string{"baremetal", "riscv32", "esp32c3"},
				GC:              "none",
				Scheduler:       "none",
				Libc:            "none",
				Linker:          "ld.lld",
				RelocationModel: "static",
				LDFlags:         []string{"--gc-sections", "-melf32lriscv"},
			}
		},
	},
	{
		canonical: "riscv64-none",
		aliases:   []string{"riscv64-unknown-none-elf", "riscv64"},
		build: func() Spec {
			return Spec{
				Name:            "riscv64-none",
				GOOS:            "none",
				GOARCH:          "riscv64",
				Triple:          "riscv64-unknown-none-elf",
				CPU:             "generic-rv64",
				Features:        "+m,+a,+c",
				TargetABI:       "lp64",
				BuildTags:       []string{"baremetal", "riscv64"},
				GC:              "none",
				Scheduler:       "none",
				Libc:            "none",
				Linker:          "ld.lld",
				RelocationModel: "static",
				LDFlags:         []string{"--gc-sections", "-melf64lriscv"},
			}
		},
	},
	{
		canonical: "aarch64-none-elf",
		aliases:   []string{"aarch64-unknown-none-elf", "arm64-none", "arm64-baremetal"},
		build: func() Spec {
			return Spec{
				Name:            "aarch64-none-elf",
				GOOS:            "none",
				GOARCH:          "arm64",
				Triple:          "aarch64-unknown-none-elf",
				CPU:             "generic",
				BuildTags:       []string{"baremetal", "arm64"},
				GC:              "none",
				Scheduler:       "none",
				Libc:            "none",
				Linker:          "ld.lld",
				RelocationModel: "static",
				LDFlags:         []string{"--gc-sections"},
			}
		},
	},
}

// BuiltinPreset resolves a built-in bare-metal target preset or alias
// (e.g. "thumbv6m-none-eabi", "thumbv7em-none-eabihf", "cortex-m4f",
// "riscv32-none", "riscv32imac-unknown-none-elf", "riscv64-none",
// "aarch64-none-elf", "arm64-none") without requiring external targets/*.json
// files on disk.
func BuiltinPreset(name string) (*Spec, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return nil, false
	}
	for _, p := range builtinBareMetalPresets {
		if key == p.canonical || slices.Contains(p.aliases, key) {
			spec := p.build()
			finalizeSpec(&spec)
			return &spec, true
		}
	}
	return nil, false
}

// BuiltinPresetNames returns the sorted list of canonical built-in bare-metal
// target preset names.
func BuiltinPresetNames() []string {
	names := make([]string, len(builtinBareMetalPresets))
	for i, p := range builtinBareMetalPresets {
		names[i] = p.canonical
	}
	slices.Sort(names)
	return names
}
