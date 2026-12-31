package crosscompile

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/crosscompile/compile"
	"github.com/xgo-dev/llgo/target"
)

// normalizeLibraryName maps the bare-metal target sentinel "none" (meaning
// "no libc" / "no runtime library", as the linker already interprets it) to
// the empty name, so it is skipped instead of being resolved as a library.
func normalizeLibraryName(name string) string {
	name = strings.TrimSpace(name)
	if strings.EqualFold(name, "none") {
		return ""
	}
	return name
}

// getCanonicalArchName returns the canonical architecture name for a target triple.
func getCanonicalArchName(triple string) string {
	arch := strings.Split(triple, "-")[0]
	if arch == "arm64" {
		return "aarch64"
	}
	if strings.HasPrefix(arch, "arm") || strings.HasPrefix(arch, "thumb") {
		return "arm"
	}
	if arch == "mipsel" {
		return "mips"
	}
	return arch
}

// ldFlagsFromFileName extracts the library name from an archive filename for -l flags.
func ldFlagsFromFileName(fileName string) string {
	return strings.TrimPrefix(strings.TrimSuffix(fileName, ".a"), "lib")
}

func formatDetailFromSpec(spec *target.Spec) string {
	if spec != nil && spec.BinaryFormat == "uf2" {
		return spec.UF2FamilyID
	}
	return ""
}

// compileWithConfig compiles libraries according to compileConfig and returns
// linker flags for linking against the compiled archives.
func compileWithConfig(
	compileConfig compile.CompileConfig,
	outputDir string, options compile.CompileOptions,
) (ldflags []string, err error) {
	if err = os.MkdirAll(outputDir, 0o755); err != nil {
		return nil, fmt.Errorf("create compiled library cache %q: %w", outputDir, err)
	}
	ldflags = append(ldflags, "-nostdlib", "-L"+outputDir)

	for _, group := range compileConfig.Groups {
		err = group.Compile(outputDir, options)
		if err != nil {
			break
		}
		if filepath.Ext(group.OutputFileName) == ".o" {
			continue
		}
		ldflags = append(ldflags, "-l"+ldFlagsFromFileName(group.OutputFileName))
	}
	return
}

// UseTarget loads configuration from a named target (e.g., "rp2040", "esp32").
func UseTarget(targetName string, level OptLevel, ltoMode LTOMode) (Export, error) {
	return UseTargetWithConfig(EnvConfig{}, targetName, level, ltoMode)
}

// UseTargetWithConfig loads configuration from a named target using an explicit EnvConfig.
func UseTargetWithConfig(cfg EnvConfig, targetName string, level OptLevel, ltoMode LTOMode) (Export, error) {
	return useTarget(cfg, targetName, nil, level, ltoMode, compileWithConfig)
}

func useTarget(
	cfg EnvConfig,
	targetName string,
	spec *target.Spec,
	level OptLevel,
	ltoMode LTOMode,
	buildLibrary func(compile.CompileConfig, string, compile.CompileOptions) ([]string, error),
) (export Export, err error) {
	if spec == nil {
		spec, err = target.ResolveWithTargetsDir("", "", targetName, cfg.ResolveTargetsDir())
		if err != nil {
			return export, fmt.Errorf("failed to resolve target %s: %w", targetName, err)
		}
	}
	if targetName == "" {
		targetName = spec.Name
	}

	llvmTarget := spec.Triple
	if llvmTarget == "" {
		return export, fmt.Errorf("target '%s' does not have a valid LLVM target triple", targetName)
	}

	cpu := spec.CPU
	if cpu == "" {
		return export, fmt.Errorf("target '%s' does not have a valid CPU configuration", targetName)
	}
	wasmProfile := WasmProfile(spec.WasmProfile)
	wasmProvider := WasmProvider(spec.WasmProvider)
	if !validWasmSelection(wasmProfile, wasmProvider) {
		return Export{}, fmt.Errorf("target %q has unsupported WebAssembly profile/provider %q/%q", targetName, spec.WasmProfile, spec.WasmProvider)
	}

	// The pinned Espressif toolchain carries all backends used by LLGo's
	// embedded profiles on every supported host.
	clangRoot, clangErr := ResolveESPClangRoot(cfg, true)
	if clangErr != nil {
		return export, clangErr
	}
	export.ClangRoot = clangRoot
	if clangRoot != "" {
		export.ClangBinPath = filepath.Join(clangRoot, "bin")
		export.CC = filepath.Join(clangRoot, "bin", "clang++")
	} else {
		export.CC = "clang++"
	}

	export.BuildTags = slices.Clone(spec.BuildTags)
	export.GOOS = spec.GOOS
	export.GOARCH = spec.GOARCH
	export.DefaultStackSize = spec.DefaultStackSize
	export.WasmProfile = wasmProfile
	export.WasmProvider = wasmProvider
	export.ExtraFiles = slices.Clone(spec.ExtraFiles)
	export.LLVMTarget = llvmTarget
	export.TargetABI = spec.TargetABI
	export.BinaryFormat = spec.BinaryFormat
	export.FormatDetail = formatDetailFromSpec(spec)
	export.GDB = slices.Clone(spec.GDB)
	export.DebugInfo = targetDebugInfoPolicy(spec.Linker, llvmTarget)

	export.Device = DeviceConfig{
		Serial:     spec.Serial,
		SerialPort: slices.Clone(spec.SerialPort),
		Flash: FlashConfig{
			Method:            spec.FlashMethod,
			Command:           spec.FlashCommand,
			Flash1200BpsReset: spec.Flash1200BpsReset,
		},
		MSD: MSDConfig{
			VolumeName:   slices.Clone(spec.MSDVolumeName),
			FirmwareName: spec.MSDFirmwareName,
		},
		OpenOCD: OpenOCDConfig{
			Interface: spec.OpenOCDInterface,
			Transport: spec.OpenOCDTransport,
			Target:    spec.OpenOCDTarget,
		},
	}

	llgoRoot := cfg.ResolveLLGORoot()
	envs := BuildEnvMap(llgoRoot)
	export.Emulator = ExpandTemplate(spec.Emulator, envs, "{}")

	ldflags := []string{"--icf=none"}
	ccflags := []string{level.Flag()}
	cflags := []string{"-Wno-override-module", "-Qunused-arguments", "-Wno-unused-command-line-argument"}
	if llvmTarget != "" {
		cflags = append(cflags, "--target="+llvmTarget)
		ccflags = append(ccflags, "--target="+llvmTarget)
	}
	cflags = append(cflags, ExpandTemplateSlice(spec.CFlags, envs)...)

	if spec.Linker == "ld.lld" && ltoMode.Enabled() {
		if optFlag := ltoLinkerOptFlag(level); optFlag != "" {
			ldflags = append(ldflags, optFlag)
		}
		cflags = append(cflags, ltoMode.ClangFlag())
		ccflags = append(ccflags, ltoMode.ClangFlag())
	}

	if cpu != "" {
		if strings.HasPrefix(llvmTarget, "i386") || strings.HasPrefix(llvmTarget, "x86_64") {
			ccflags = append(ccflags, "-march="+cpu)
		} else if strings.HasPrefix(llvmTarget, "avr") {
			ccflags = append(ccflags, "-mmcu="+cpu)
		} else {
			ccflags = append(ccflags, "-mcpu="+cpu)
		}
		if spec.Linker == "ld.lld" {
			ldflags = append(ldflags, "-mllvm", "-mcpu="+cpu)
		}
	}

	canonicalArch := getCanonicalArchName(llvmTarget)
	switch canonicalArch {
	case "arm":
		parts := strings.Split(llvmTarget, "-")
		if len(parts) > 2 && parts[2] == "linux" {
			ccflags = append(ccflags, "-fno-unwind-tables", "-fno-asynchronous-unwind-tables")
		} else {
			ccflags = append(ccflags, "-fshort-enums", "-fomit-frame-pointer", "-mfloat-abi=soft", "-fno-unwind-tables", "-fno-asynchronous-unwind-tables")
		}
	case "avr":
		ccflags = append(ccflags, "-mdouble=64")
	case "riscv32":
		// ESP series (riscv32-esp-elf) defaults to RV32IMC (no A/D/F
		// extensions); other RISC-V32 targets default to RV32IMAC (with A
		// extension). A target whose cflags carry an explicit -march= (e.g.
		// a hard-float rv32imafc variant) overrides the default: target
		// inheritance appends child cflags after the parent's, so the last
		// -march= is the effective one.
		march := ""
		for _, flag := range cflags {
			if strings.HasPrefix(flag, "-march=") {
				march = strings.TrimPrefix(flag, "-march=")
			}
		}
		if march == "" {
			if llvmTarget == "riscv32-esp-elf" {
				march = "rv32imc"
			} else {
				march = "rv32imac"
			}
		}
		ccflags = append(ccflags, "-march="+march)
		ccflags = append(ccflags, "-fforce-enable-int128")
	case "riscv64":
		ccflags = append(ccflags, "-march=rv64gc")
		ldflags = append(ldflags, "-mllvm", "-march=rv64gc")
	case "mips":
		ccflags = append(ccflags, "-fno-pic")
	}

	if strings.Contains(spec.Features, "soft-float") || strings.Contains(strings.Join(spec.CFlags, " "), "soft-float") {
		ccflags = append(ccflags, "-msoft-float")
	} else if strings.HasPrefix(llvmTarget, "armv5") {
		ccflags = append(ccflags, "-mfpu=vfpv2")
	}

	if spec.Features != "" && spec.Linker == "ld.lld" {
		ldflags = append(ldflags, "-mllvm", "-mattr="+spec.Features)
	}

	if spec.CodeModel != "" {
		ccflags = append(ccflags, "-mcmodel="+spec.CodeModel)
		if ltoMode.Enabled() {
			ldflags = append(ldflags, "-mllvm", "-code-model="+spec.CodeModel)
		}
	}
	if spec.TargetABI != "" {
		ccflags = append(ccflags, "-mabi="+spec.TargetABI)
		if ltoMode.Enabled() {
			ldflags = append(ldflags, "-mllvm", "-target-abi="+spec.TargetABI)
		}
	}
	if spec.RelocationModel != "" {
		switch spec.RelocationModel {
		case "pic":
			ccflags = append(ccflags, "-fPIC")
		case "static":
			ccflags = append(ccflags, "-fno-pic")
		}
	}

	if spec.Linker != "" {
		export.Linker = spec.Linker
		if clangRoot != "" {
			export.Linker = filepath.Join(clangRoot, "bin", spec.Linker)
		}
	}
	if spec.LinkerScript != "" {
		ldflags = append(ldflags, "-T", spec.LinkerScript)
	}

	libcName := normalizeLibraryName(spec.Libc)
	rtlibName := normalizeLibraryName(spec.RTLib)

	var libcIncludeDir []string
	var compiledLibraryKey string
	if libcName != "" || rtlibName != "" {
		var compilerKey string
		compilerKey, err = compilerCacheKey(export.CC)
		if err != nil {
			return
		}
		compiledLibraryKey = compiledLibraryCacheKey(compilerKey, ccflags, ldflags)
	}
	ldflags = append(ldflags, "-L", llgoRoot)

	baseDir := cfg.CrosscompileCacheDir()
	if libcName != "" {
		var outputDir string
		var libcLDFlags []string
		var compileConfig compile.CompileConfig

		outputDir, compileConfig, err = getLibcCompileConfigByName(baseDir, libcName, llvmTarget, cpu, compiledLibraryKey)
		if err != nil {
			return
		}
		libcLDFlags, err = buildLibrary(compileConfig, outputDir, compile.CompileOptions{
			CC:      export.CC,
			Linker:  export.Linker,
			CCFLAGS: ccflags,
			LDFLAGS: ldflags,
		})
		if err != nil {
			return
		}
		cflags = append(cflags, compileConfig.ExportCFlags...)
		ldflags = append(ldflags, libcLDFlags...)

		libcIncludeDir = compileConfig.ExportCFlags
		export.Libc = libcName
	}

	if rtlibName != "" {
		var outputDir string
		var rtLibLDFlags []string
		var compileConfig compile.CompileConfig

		rtKey := compiledLibraryCacheKey(compiledLibraryKey, libcIncludeDir)
		// The archive identity must also cover the contents of repo-vendored
		// rtlib sources (unlike the version-pinned downloads, those can change
		// between builds): the compile step only stats the archive.
		rtHashes, hashErr := rtlibVendoredHashes(baseDir, rtlibName, llvmTarget, llgoRoot)
		if hashErr != nil {
			err = hashErr
			return
		}
		rtKey = compiledLibraryCacheKey(rtKey, rtHashes)
		outputDir, compileConfig, err = getRTCompileConfigByName(baseDir, rtlibName, llvmTarget, rtKey, llgoRoot)
		if err != nil {
			return
		}
		rtLibLDFlags, err = buildLibrary(compileConfig, outputDir, compile.CompileOptions{
			CC:      export.CC,
			Linker:  export.Linker,
			CCFLAGS: ccflags,
			LDFLAGS: ldflags,
			CFLAGS:  libcIncludeDir,
		})
		if err != nil {
			return
		}
		ldflags = append(ldflags, rtLibLDFlags...)
	}

	export.CFLAGS = cflags
	export.CCFLAGS = ccflags
	expandedLDFlags := ExpandTemplateSlice(spec.LDFlags, envs)
	export.LDFLAGS = append(ldflags, expandedLDFlags...)
	return export, nil
}
