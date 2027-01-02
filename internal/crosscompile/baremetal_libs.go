package crosscompile

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/internal/crosscompile/compile"
	"github.com/xgo-dev/llgo/target"
)

// BareMetalLibOptions configures bare-metal libc and compiler-rt resolution
// using an already-resolved Clang/LLD toolchain.
type BareMetalLibOptions struct {
	ClangPath  string
	LinkerPath string
	OptLevel   OptLevel
	LTO        LTOMode
}

// BareMetalLibs contains compiler include flags and linker archive flags for
// a bare-metal target's libc (picolibc / newlib-esp32) and rtlib (compiler-rt).
type BareMetalLibs struct {
	CFlags  []string
	LDFlags []string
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

// riscv32MarchFlag returns the effective -march value from target CFlags.
// Inherited targets may list a generic -march first and a more specific
// override later; clang uses the last occurrence, so honor the same rule.
func riscv32MarchFlag(cflags []string) string {
	march := ""
	for _, f := range cflags {
		if strings.HasPrefix(f, "-march=") {
			march = strings.TrimPrefix(f, "-march=")
		}
	}
	return march
}

func bareMetalClangTriple(triple, cpu string) string {
	t := strings.TrimSpace(triple)
	if strings.EqualFold(t, "xtensa") {
		c := strings.ToLower(strings.TrimSpace(cpu))
		if strings.HasPrefix(c, "esp") {
			return "xtensa-" + c + "-elf"
		}
		return "xtensa-esp32-elf"
	}
	return t
}

func resolveArchiverForCC(cc string) string {
	if cc != "" {
		names := []string{"llvm-ar"}
		if runtime.GOOS == "windows" {
			names = []string{"llvm-ar.exe", "llvm-ar"}
		}
		dir := filepath.Dir(cc)
		for _, name := range names {
			cand := filepath.Join(dir, name)
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand
			}
		}
	}
	for _, name := range []string{"llvm-ar-23", "llvm-ar", "ar"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func compileBareMetalLibrary(
	compileConfig compile.CompileConfig,
	outputDir string,
	options compile.CompileOptions,
) (libDir string, libs []string, err error) {
	lock, err := acquireLock(outputDir + ".lock")
	if err != nil {
		return "", nil, err
	}
	defer releaseLock(lock)

	if err = os.MkdirAll(outputDir, 0o755); err != nil {
		return "", nil, fmt.Errorf("create compiled library cache %q: %w", outputDir, err)
	}
	for _, group := range compileConfig.Groups {
		if err = group.Compile(outputDir, options); err != nil {
			return "", nil, err
		}
		if filepath.Ext(group.OutputFileName) == ".o" {
			continue
		}
		libs = append(libs, "-l"+ldFlagsFromFileName(group.OutputFileName))
	}
	return outputDir, libs, nil
}

// ResolveBareMetalLibs compiles (and caches) the bare-metal libc and compiler-rt
// archives requested by spec using opts.ClangPath, returning C include flags
// and direct-linker flags suitable for ld.lld.
func ResolveBareMetalLibs(cfg EnvConfig, spec *target.Spec, opts BareMetalLibOptions) (BareMetalLibs, error) {
	if spec == nil || !spec.IsBareMetal() {
		return BareMetalLibs{}, nil
	}
	libcName := strings.TrimSpace(spec.Libc)
	rtName := strings.TrimSpace(spec.RTLib)
	wantLibc := libcName != "" && !strings.EqualFold(libcName, "none")
	wantRT := rtName != "" && !strings.EqualFold(rtName, "none")
	if !wantLibc && !wantRT {
		return BareMetalLibs{}, nil
	}
	triple := strings.TrimSpace(spec.Triple)
	if triple == "" {
		return BareMetalLibs{}, nil
	}
	cpu := strings.TrimSpace(spec.CPU)
	cc := strings.TrimSpace(opts.ClangPath)
	if cc == "" {
		cc = "clang"
	}
	linkerPath := strings.TrimSpace(opts.LinkerPath)
	if linkerPath == "" {
		linkerPath = spec.Linker
	}
	optLevel := opts.OptLevel
	if optLevel == OptUnset {
		optLevel = OptOz
	}

	clangTriple := bareMetalClangTriple(triple, cpu)
	ccflags := []string{
		optLevel.Flag(),
		"--target=" + clangTriple,
		"-Wno-override-module",
		"-Qunused-arguments",
		"-Wno-unused-command-line-argument",
	}
	if cpu != "" && !strings.EqualFold(cpu, "generic") {
		if strings.HasPrefix(triple, "i386") || strings.HasPrefix(triple, "x86_64") {
			ccflags = append(ccflags, "-march="+cpu)
		} else if strings.HasPrefix(triple, "avr") {
			ccflags = append(ccflags, "-mmcu="+cpu)
		} else {
			ccflags = append(ccflags, "-mcpu="+cpu)
		}
	}

	canonicalArch := getCanonicalArchName(triple)
	switch canonicalArch {
	case "arm":
		parts := strings.Split(triple, "-")
		if len(parts) > 2 && parts[2] == "linux" {
			ccflags = append(ccflags, "-fno-unwind-tables", "-fno-asynchronous-unwind-tables")
		} else {
			ccflags = append(ccflags, "-fshort-enums", "-fomit-frame-pointer", "-fno-unwind-tables", "-fno-asynchronous-unwind-tables")
			if !strings.HasSuffix(strings.ToLower(triple), "hf") {
				ccflags = append(ccflags, "-mfloat-abi=soft")
			}
		}
	case "avr":
		ccflags = append(ccflags, "-mdouble=64")
	case "riscv32":
		march := riscv32MarchFlag(spec.CFlags)
		if march == "" {
			if triple == "riscv32-esp-elf" {
				march = "rv32imc"
			} else {
				march = "rv32imac"
			}
		}
		ccflags = append(ccflags, "-march="+march)
		ccflags = append(ccflags, "-fforce-enable-int128")
	case "riscv64":
		ccflags = append(ccflags, "-march=rv64gc")
	case "mips":
		ccflags = append(ccflags, "-fno-pic")
	}

	if strings.Contains(spec.Features, "soft-float") || strings.Contains(strings.Join(spec.CFlags, " "), "soft-float") {
		ccflags = append(ccflags, "-msoft-float")
	} else if strings.HasPrefix(triple, "armv5") {
		ccflags = append(ccflags, "-mfpu=vfpv2")
	}
	if spec.CodeModel != "" {
		ccflags = append(ccflags, "-mcmodel="+spec.CodeModel)
	}
	if spec.TargetABI != "" {
		ccflags = append(ccflags, "-mabi="+spec.TargetABI)
	}
	if spec.RelocationModel == "pic" {
		ccflags = append(ccflags, "-fPIC")
	} else if spec.RelocationModel == "static" {
		ccflags = append(ccflags, "-fno-pic")
	}

	compilerKey, err := compilerCacheKey(cc)
	if err != nil {
		return BareMetalLibs{}, err
	}
	compiledLibraryKey := compiledLibraryCacheKey(compilerKey, ccflags)
	baseDir := cfg.CrosscompileCacheDir()
	llgoRoot := cfg.ResolveLLGORoot()
	archiver := resolveArchiverForCC(cc)

	var out BareMetalLibs
	var libDirs []string
	var libFlags []string
	var libcIncludeDir []string

	if wantLibc {
		outputDir, compileCfg, err := getLibcCompileConfigByName(baseDir, libcName, triple, cpu, compiledLibraryKey)
		if err != nil {
			return BareMetalLibs{}, err
		}
		dir, libs, err := compileBareMetalLibrary(compileCfg, outputDir, compile.CompileOptions{
			CC:       cc,
			Linker:   linkerPath,
			Archiver: archiver,
			CCFLAGS:  ccflags,
		})
		if err != nil {
			return BareMetalLibs{}, err
		}
		out.CFlags = append(out.CFlags, compileCfg.ExportCFlags...)
		libcIncludeDir = compileCfg.ExportCFlags
		libDirs = append(libDirs, "-L"+dir)
		libFlags = append(libFlags, libs...)
	}

	if wantRT {
		rtKey := compiledLibraryCacheKey(compiledLibraryKey, libcIncludeDir)
		rtHashes, hashErr := rtlibVendoredHashes(baseDir, rtName, triple, llgoRoot)
		if hashErr != nil {
			return BareMetalLibs{}, hashErr
		}
		rtKey = compiledLibraryCacheKey(rtKey, rtHashes)
		outputDir, compileCfg, err := getRTCompileConfigByName(baseDir, rtName, triple, rtKey, llgoRoot)
		if err != nil {
			return BareMetalLibs{}, err
		}
		dir, libs, err := compileBareMetalLibrary(compileCfg, outputDir, compile.CompileOptions{
			CC:       cc,
			Linker:   linkerPath,
			Archiver: archiver,
			CCFLAGS:  ccflags,
			CFLAGS:   libcIncludeDir,
		})
		if err != nil {
			return BareMetalLibs{}, err
		}
		libDirs = append(libDirs, "-L"+dir)
		libFlags = append(libFlags, libs...)
	}

	if len(libDirs) > 0 {
		out.LDFlags = append(out.LDFlags, libDirs...)
	}
	if len(libFlags) > 0 {
		out.LDFlags = append(out.LDFlags, "--start-group")
		out.LDFlags = append(out.LDFlags, libFlags...)
		out.LDFlags = append(out.LDFlags, "--end-group")
	}
	return out, nil
}
