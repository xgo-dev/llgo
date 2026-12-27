package compile

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/xgo-dev/llgo/toolchain"
)

const maxCompileWorkers = 4

// CompileOptions configures C/assembly library compilation and archiving.
type CompileOptions struct {
	CC       string   // Compiler executable (defaults to "clang")
	CCArgs   []string // Leading arguments passed to CC before flags
	Linker   string   // Optional linker path associated with the toolchain
	Archiver string   // Optional archiver executable (defaults to llvm-ar sibling of CC or PATH)
	CCFLAGS  []string // Shared compiler flags
	CFLAGS   []string // C-specific compiler flags
	LDFLAGS  []string // Linker flags associated with the build
	Dir      string   // Optional working directory for compiler/archiver commands
	Env      []string // Optional environment for compiler/archiver commands
	Verbose  bool     // Emit executed compiler command lines to Stderr
	Stdout   io.Writer
	Stderr   io.Writer
}

// CompileOptionsFromToolchain derives CompileOptions from a resolved dev
// NativeToolchain. For Xtensa targets with an EspClang handoff compiler,
// EspClang is preferred over the host Clang binary.
func CompileOptionsFromToolchain(nt *toolchain.NativeToolchain) CompileOptions {
	if nt == nil {
		return CompileOptions{}
	}
	cc := nt.EspClang
	if cc == "" {
		cc = nt.Clang
	}
	if cc == "" {
		cc = nt.ClangXX
	}
	return CompileOptions{
		CC:     cc,
		Linker: nt.Linker,
	}
}

// CompileGroup describes a single archive target and its source files and flags.
type CompileGroup struct {
	OutputFileName string
	Files          []string // Source files to compile
	CFlags         []string // C compiler flags
	CCFlags        []string // Shared compiler flags
	LDFlags        []string // Linker flags
}

// IsCompiled checks whether the group's output archive already exists in outputDir.
func (g CompileGroup) IsCompiled(outputDir string) bool {
	archive := filepath.Join(outputDir, filepath.Base(g.OutputFileName))
	_, err := os.Stat(archive)
	return err == nil
}

// Compile compiles all source files in the group into a static library archive.
// If the archive already exists, compilation is skipped.
func (g CompileGroup) Compile(outputDir string, options CompileOptions) error {
	if g.IsCompiled(outputDir) {
		return nil
	}
	tmpCompileDir, err := os.MkdirTemp("", "compile-group*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpCompileDir)

	cc := options.CC
	if cc == "" {
		cc = "clang"
	}
	stdoutWriter := options.Stdout
	if stdoutWriter == nil {
		stdoutWriter = os.Stdout
	}
	stderrWriter := options.Stderr
	if stderrWriter == nil {
		stderrWriter = os.Stderr
	}

	compileCCFlags := append(slices.Clone(options.CCFLAGS), g.CCFlags...)
	compileCFlags := append(slices.Clone(options.CFLAGS), g.CFlags...)

	// Keep archive members in source order even when compiles finish out of
	// order. Duplicate symbol resolution can depend on archive member order.
	// Each worker writes one distinct index; the backing array is never resized
	// and compileFiles joins every worker before the archive reads it.
	objFiles := make([]string, len(g.Files))

	archive := filepath.Join(outputDir, filepath.Base(g.OutputFileName))
	fmt.Fprintf(stderrWriter, "Start to compile group %s to %s...\n", g.OutputFileName, archive)

	var outMu sync.Mutex
	err = compileFiles(len(g.Files), func(index int) error {
		file := g.Files[index]
		tempObjFile, err := os.CreateTemp(tmpCompileDir, objectFilePattern(file))
		if err != nil {
			return err
		}
		tempObjName := tempObjFile.Name()
		if err = tempObjFile.Close(); err != nil {
			return err
		}

		lang := "c"
		if filepath.Ext(file) == ".S" {
			lang = "assembler-with-cpp"
		}
		args := make([]string, 0, len(options.CCArgs)+len(compileCCFlags)+len(compileCFlags)+6)
		args = append(args, options.CCArgs...)
		args = append(args, compileCCFlags...)
		args = append(args, compileCFlags...)
		args = append(args, "-o", tempObjName, "-x", lang, "-c", file)

		// Buffer each subprocess so concurrent compiles cannot interleave
		// diagnostic lines across files.
		var stdout, stderr bytes.Buffer
		if options.Verbose {
			fmt.Fprintf(&stderr, "%s %s\n", cc, strings.Join(args, " "))
		}
		cmd := exec.Command(cc, args...)
		cmd.Dir = options.Dir
		if options.Env != nil {
			cmd.Env = options.Env
		}
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()

		outMu.Lock()
		if stdout.Len() > 0 {
			_, _ = stdoutWriter.Write(stdout.Bytes())
		}
		if stderr.Len() > 0 {
			_, _ = stderrWriter.Write(stderr.Bytes())
		}
		outMu.Unlock()

		if runErr != nil {
			return fmt.Errorf("compile %s: %w", file, runErr)
		}

		objFiles[index] = tempObjName
		return nil
	})
	if err != nil {
		return err
	}

	llvmAr := resolveArchiver(cc, options.Archiver)
	responseFile, err := writeArchiveResponseFile(tmpCompileDir, objFiles)
	if err != nil {
		return err
	}
	// newlib contains hundreds of object files, whose expanded paths exceed
	// Windows' CreateProcess command-line limit. LLVM tools support response
	// files on every host, so keep the object list out of the process command
	// line rather than splitting one archive update into multiple invocations.
	cmd := exec.Command(llvmAr, "rcs", archive, "@"+responseFile)
	cmd.Dir = options.Dir
	if options.Env != nil {
		cmd.Env = options.Env
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("llvm-ar rcs %s: %w", archive, err)
	}
	return nil
}

func resolveArchiver(cc, explicit string) string {
	if explicit != "" {
		return explicit
	}
	ccDir := filepath.Dir(cc)
	if ccDir == "." || ccDir == "" {
		return "llvm-ar"
	}
	return filepath.Join(ccDir, "llvm-ar")
}

// compileFiles bounds the out-of-process Clang workload independently of the
// number of library sources. Stop assigning work on failure, but join every
// active compile before the caller removes its temporary object directory.
func compileFiles(count int, compileFn func(int) error) error {
	var mu sync.Mutex
	var firstErr error
	next := 0
	var workers sync.WaitGroup
	// Respect restricted Go runtimes and avoid launching one Clang per CPU on
	// large hosts, where other compiler tasks or CI jobs may also be active.
	for range min(count, runtime.GOMAXPROCS(0), maxCompileWorkers) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				mu.Lock()
				if firstErr != nil || next == count {
					mu.Unlock()
					return
				}
				index := next
				next++
				mu.Unlock()
				if err := compileFn(index); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
			}
		}()
	}
	workers.Wait()
	return firstErr
}

func writeArchiveResponseFile(dir string, objFiles []string) (string, error) {
	var contents strings.Builder
	for _, objFile := range objFiles {
		// LLVM's response-file parser accepts forward slashes on Windows. Quote
		// each argument so temporary roots containing spaces remain one path.
		contents.WriteByte('"')
		contents.WriteString(filepath.ToSlash(objFile))
		contents.WriteString("\"\n")
	}
	responseFile := filepath.Join(dir, "objects.rsp")
	if err := os.WriteFile(responseFile, []byte(contents.String()), 0o600); err != nil {
		return "", err
	}
	return responseFile, nil
}

func objectFilePattern(source string) string {
	name := filepath.Base(source)
	name = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, name)
	return fmt.Sprintf("%s-*.o", name)
}

// CompileConfig describes library compilation groups and exported include flags.
type CompileConfig struct {
	Groups       []CompileGroup
	ExportCFlags []string
}

// LibConfig describes a downloadable library source archive and cache identity.
type LibConfig struct {
	Url            string
	Name           string // Library name (e.g., "picolibc", "newlib-esp32", "compiler-rt")
	Version        string
	ResourceSubDir string
}

// String returns the canonical "name-version" identifier for the library.
func (cfg LibConfig) String() string {
	return fmt.Sprintf("%s-%s", cfg.Name, cfg.Version)
}
