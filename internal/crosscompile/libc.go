package crosscompile

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/xgo-dev/llgo/internal/crosscompile/compile"
	"github.com/xgo-dev/llgo/internal/crosscompile/compile/libc"
	"github.com/xgo-dev/llgo/internal/crosscompile/compile/rtlib"
)

// needSkipDownload disables remote downloads during offline configuration tests.
var needSkipDownload = false

var llvmVersionPattern = regexp.MustCompile(`[0-9]+\.[0-9]+(?:\.[0-9]+)?`)

func compilerVersionCacheKey(versionOutput string, payloadContract []byte) (string, error) {
	var versionLine string
	for _, line := range strings.Split(versionOutput, "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(strings.ToLower(line), "version") {
			continue
		}
		if llvmVersionPattern.MatchString(line) {
			versionLine = line
			break
		}
	}
	version := llvmVersionPattern.FindString(versionLine)
	if version == "" {
		return "", fmt.Errorf("parse compiler version from %q", strings.TrimSpace(versionOutput))
	}
	identity := append([]byte(versionLine+"\x00"), payloadContract...)
	digest := sha256.Sum256(identity)
	return fmt.Sprintf("llvm-%s-%x", version, digest[:6]), nil
}

func compilerCacheKey(cc string) (string, error) {
	output, err := exec.Command(cc, "--version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("query compiler %q version: %w: %s", cc, err, strings.TrimSpace(string(output)))
	}
	payloadContract, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(cc)), "LLGO-LLVM-MANIFEST.txt"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read compiler payload contract: %w", err)
	}
	return compilerVersionCacheKey(string(output), payloadContract)
}

func compiledLibraryCacheKey(compilerKey string, flagGroups ...[]string) string {
	identity := compilerKey
	for _, flags := range flagGroups {
		identity += "\x00" + strings.Join(flags, "\x00") + "\x01"
	}
	digest := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%s-%x", compilerKey, digest[:6])
}

func compiledLibraryDir(baseDir string, library compile.LibConfig, compilerKey string, config compile.CompileConfig) string {
	var inputs [][]string
	for _, group := range config.Groups {
		inputs = append(inputs, []string{group.OutputFileName}, group.Files, group.CFlags, group.CCFlags, group.LDFlags)
	}
	return filepath.Join(baseDir, library.String()+"-"+compiledLibraryCacheKey(compilerKey, inputs...))
}

// getLibcCompileConfigByName retrieves libc compilation configuration by name.
// Returns the compiled library output dir, compilation config, and any error.
func getLibcCompileConfigByName(baseDir, libcName, targetTriple, mcpu, compiledLibraryKey string) (outputDir string, cfg compile.CompileConfig, err error) {
	if libcName == "" {
		err = fmt.Errorf("libc name cannot be empty")
		return
	}
	var sourceDir string
	var config compile.LibConfig
	var compileConfig compile.CompileConfig

	switch libcName {
	case "picolibc":
		config = libc.GetPicolibcConfig()
		sourceDir = filepath.Join(baseDir, config.String())
		compileConfig = libc.GetPicolibcCompileConfig(sourceDir, targetTriple)
	case "newlib-esp32":
		config = libc.GetNewlibESP32Config()
		sourceDir = filepath.Join(baseDir, config.String())
		compileConfig = libc.GetNewlibESP32CompileConfig(sourceDir, targetTriple, mcpu)
	default:
		err = fmt.Errorf("unsupported libc: %s", libcName)
		return
	}
	outputDir = compiledLibraryDir(baseDir, config, compiledLibraryKey, compileConfig)
	if needSkipDownload {
		return outputDir, compileConfig, nil
	}

	if err = checkDownloadAndExtractLib(config.Url, sourceDir, config.ResourceSubDir); err != nil {
		return
	}

	if config.Name == "newlib-esp32" {
		// Rewrite the RISC-V setjmp.S F-register displacements to literal
		// offsets so hard-float targets assemble with LLVM's integrated
		// assembler (see newlibsetjmp.go). Soft-float targets preprocess the
		// block out, so the rewrite is inert for them.
		if err = patchNewlibRVSetjmp(sourceDir); err != nil {
			return
		}
	}

	return outputDir, compileConfig, nil
}

// rtCompileConfigByName builds the rtlib compile configuration by name.
// Pure path construction: it never downloads or compiles.
func rtCompileConfigByName(baseDir, rtName, targetTriple, llgoRoot string) (config compile.LibConfig, compileConfig compile.CompileConfig, err error) {
	switch rtName {
	case "compiler-rt":
		config = rtlib.GetCompilerRTConfig()
		compileConfig = rtlib.GetCompilerRTCompileConfig(filepath.Join(baseDir, config.String()), targetTriple, llgoRoot)
	default:
		err = fmt.Errorf("unsupported rt: %s", rtName)
	}
	return
}

// rtlibVendoredHashes returns content digests of the rtlib sources that ship
// in the llgo root rather than the version-pinned download. The compile step
// only stats the output archive, so editing a repo-vendored source would
// otherwise keep serving a stale archive.
func rtlibVendoredHashes(baseDir, rtName, targetTriple, llgoRoot string) ([]string, error) {
	_, compileConfig, err := rtCompileConfigByName(baseDir, rtName, targetTriple, llgoRoot)
	if err != nil {
		return nil, err
	}
	var hashes []string
	for _, group := range compileConfig.Groups {
		for _, file := range group.Files {
			if llgoRoot == "" || !strings.HasPrefix(file, llgoRoot) {
				continue // downloaded sources are pinned by the version tag
			}
			content, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(content)
			hashes = append(hashes, fmt.Sprintf("content:%x", sum))
		}
	}
	return hashes, nil
}

// getRTCompileConfigByName retrieves runtime library compilation configuration by name.
// Returns the compiled library output dir, compilation config, and any error.
func getRTCompileConfigByName(baseDir, rtName, targetTriple, compiledLibraryKey, llgoRoot string) (outputDir string, cfg compile.CompileConfig, err error) {
	if rtName == "" {
		err = fmt.Errorf("rt name cannot be empty")
		return
	}
	config, compileConfig, err := rtCompileConfigByName(baseDir, rtName, targetTriple, llgoRoot)
	if err != nil {
		return
	}
	outputDir = compiledLibraryDir(baseDir, config, compiledLibraryKey, compileConfig)
	if needSkipDownload {
		return outputDir, compileConfig, nil
	}

	sourceDir := filepath.Join(baseDir, config.String())
	if err = checkDownloadAndExtractLib(config.Url, sourceDir, config.ResourceSubDir); err != nil {
		return
	}

	return outputDir, compileConfig, nil
}
