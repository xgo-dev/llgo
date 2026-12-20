package build

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/packages"
)

func nativeAssemblyFile(path string) bool {
	ext := filepath.Ext(path)
	return ext == ".s" || ext == ".S"
}

// Respect the last Clang language override for LLVM IR emission, object
// fingerprinting, and object reuse. Source ownership is selected separately.
func llgoFileIsAssembly(ctx *context, args []string, path string) bool {
	switch clangInputLanguage(ctx.compilerForSource(path).CompileArguments(args...)) {
	case "assembler", "assembler-with-cpp":
		return true
	case "", "none":
		return nativeAssemblyFile(path)
	}
	return false
}

// clangInputLanguage returns the last explicit driver language. An empty
// value or "none" lets the driver infer the language from the source path.
func clangInputLanguage(args []string) string {
	var result string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return result
		case arg == "-x" || arg == "--language":
			i++
			if i < len(args) && args[i] != "" {
				result = args[i]
			}
		case strings.HasPrefix(arg, "-x") && !strings.HasPrefix(arg, "-xray-"):
			result = strings.TrimPrefix(arg, "-x")
		case strings.HasPrefix(arg, "--language="):
			result = strings.TrimPrefix(arg, "--language=")
		default:
			i += clangOptionOperands(arg)
		}
	}
	return result
}

// clangOptionOperands counts following argv entries consumed by a Clang 23
// driver option (DefaultVis in clang/Options/Options.inc). An operand can look
// exactly like a language option, e.g. -mllvm -x86-asm-syntax=intel or -I -xc.
func clangOptionOperands(arg string) int {
	switch arg {
	case "-sectalign", "-sectcreate", "-sectorder", "-segcreate", "-segprot":
		return 3
	case "-sectobjectsymbols", "-segaddr":
		return 2
	// Separate and JoinedOrSeparate consume an operand only on an exact match.
	case "--CLASSPATH", "--analyzer-output", "--assert", "--bootclasspath", "--classpath", "--config",
		"--cstdlib", "--define-macro", "--dyld-prefix", "--encoding", "--extdirs", "--for-linker",
		"--force-link", "--imacros", "--include", "--include-directory", "--include-directory-after",
		"--include-prefix", "--include-with-prefix", "--include-with-prefix-after",
		"--include-with-prefix-before", "--library-directory", "--mhwdiv", "--no-system-header-prefix",
		"--output", "--output-class-directory", "--param", "--prefix", "--print-file-name",
		"--print-prog-name", "--resource", "--rtlib", "--serialize-diagnostics", "--specs", "--std",
		"--stdlib", "--sysroot", "--system-header-prefix", "--undefine-macro", "--vfsoverlay", "-A", "-B",
		"-D", "-F", "-G", "-I", "-L", "-MF", "-MJ", "-MQ", "-MT", "-T", "-U", "-V", "-Xanalyzer",
		"-Xarch_device", "-Xarch_host", "-Xassembler", "-Xclang", "-Xclangas", "-Xcuda-fatbinary",
		"-Xcuda-ptxas", "-Xlinker", "-Xmicrosoft-visualc-tools-root", "-Xmicrosoft-visualc-tools-version",
		"-Xmicrosoft-windows-sdk-root", "-Xmicrosoft-windows-sdk-version", "-Xmicrosoft-windows-sys-root",
		"-Xopenmp-target", "-Xpreprocessor", "-Zlinker-input", "-alias_list", "-allowable_client",
		"-arch", "-arch_only", "-b", "-bundle_loader", "-ccc-gcc-name", "-ccc-install-dir",
		"-client_name", "-compatibility_version", "-current_version", "-cxx-isystem",
		"-darwin-target-variant", "-darwin-target-variant-triple", "-dependency-dot", "-dependency-file",
		"-dsym-dir", "-dumpdir", "-dylib_file", "-dylinker_install_name", "-e", "-exported_symbols_list",
		"-fdebug-compilation-dir", "-fexperimental-openacc-macro-override", "-filelist",
		"-fmodule-implementation-of", "-fmodules-user-build-path", "-fnew-alignment", "-force_load",
		"-framework", "-ftrapv-handler", "-gen-cdb-fragment-path", "-hlsl-entry", "-iapinotes-modules",
		"-idirafter", "-iframework", "-iframeworkwithsysroot", "-imacros", "-image_base", "-imultilib",
		"-include", "-include-pch", "-init", "-install_name", "-interface-stub-version=", "-iprefix",
		"-iquote", "-isysroot", "-isystem", "-isystem-after", "-ivfsoverlay", "-iwithprefix",
		"-iwithprefixbefore", "-iwithsysroot", "-l", "-lazy_framework", "-lazy_library", "-meabi",
		"-mllvm", "-mmlir", "-module-dependency-dir", "-mthread-model", "-multiply_defined",
		"-multiply_defined_unused", "-o", "-object-file-name", "-pagezero_size", "-read_only_relocs",
		"-reexport_framework", "-reexport_library", "-resource-dir", "-rpath", "-seg1addr",
		"-seg_addr_table", "-seg_addr_table_filename", "-segs_read_only_addr", "-segs_read_write_addr",
		"-serialize-diagnostics", "-specs", "-stdlib++-isystem", "-sub_library", "-sub_umbrella",
		"-target", "-u", "-umbrella", "-undefined", "-unexported_symbols_list", "-validator-version",
		"-vfsoverlay", "-weak_framework", "-weak_library", "-weak_reference_mismatches",
		"-working-directory", "-z", "/validator-version":
		return 1
	}
	// JoinedAndSeparate options also take an operand after the selector.
	if strings.HasPrefix(arg, "-Xarch_") || strings.HasPrefix(arg, "-Xopenmp-target=") ||
		strings.HasPrefix(arg, "-Xoffload-compiler") || strings.HasPrefix(arg, "-Xoffload-linker") {
		return 1
	}
	return 0
}

// cgoAssemblyInputs follows cmd/go's assembly ownership in cgo packages.
// Both .s and .S go to the C toolchain. In runtime/cgo, only gcc_* goes to
// the C toolchain and the remaining assembly uses the Go assembler.
func cgoAssemblyInputs(ctx *context, pkg *packages.Package, explicit []llgoFileInput) ([]llgoFileInput, error) {
	if cgoDisabled(ctx.commands) {
		return nil, nil
	}
	selected := selectedSFiles(pkg.OtherFiles)
	if len(selected) == 0 {
		return nil, nil
	}
	fset, files, err := selectedOriginalCgoFiles(ctx, pkg)
	if err != nil || len(files) == 0 {
		return nil, err
	}
	var native []string
	for _, file := range selected {
		if pkg.PkgPath != "runtime/cgo" || strings.HasPrefix(filepath.Base(file), "gcc_") {
			native = append(native, file)
		}
	}
	if len(native) == 0 {
		return nil, nil
	}
	for _, file := range native {
		for _, input := range explicit {
			if filepath.Clean(input.path) == filepath.Clean(file) {
				return nil, fmt.Errorf("assembly %s has both cgo and explicit LLGoFiles owners", file)
			}
		}
	}
	buildCtx := cgoBuildContext(ctx)
	preambles, decls, err := parseCgoFilePreambles(ctx.commands, &buildCtx, fset, files, "C", pkg.Dir)
	if err != nil {
		return nil, err
	}
	cflags, _, _, err := cgoCompilationFlags(ctx.commands, preambles, decls, true)
	if err != nil {
		return nil, err
	}
	// GCC's package assembly also needs the package include directory when
	// there is no preamble (notably GAS .include in an unpreprocessed .s).
	if pkg.Dir != "" && len(preambles) == 0 {
		cflags = append([]string{"-I" + pkg.Dir}, cflags...)
	}
	inputs := make([]llgoFileInput, 0, len(native))
	for _, file := range native {
		inputs = append(inputs, llgoFileInput{path: file, compilerArgs: slices.Clone(cflags)})
	}
	return inputs, nil
}

// Syntax/CompiledGoFiles may already contain cgo's rewritten import "unsafe".
// Only selected original GoFiles, with the invocation overlay, establish cgo
// ownership. Do not glob the directory or use a generated file's imports.
func selectedOriginalCgoFiles(ctx *context, pkg *packages.Package) (*token.FileSet, []*ast.File, error) {
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range pkg.GoFiles {
		var source []byte
		var overlaid bool
		if ctx.buildConf != nil {
			source, overlaid = ctx.buildConf.Overlay[name]
		}
		if overlaid && source == nil {
			return nil, nil, fmt.Errorf("selected Go source %s is deleted by overlay", name)
		}
		if !overlaid {
			var err error
			source, err = os.ReadFile(name)
			if err != nil {
				return nil, nil, fmt.Errorf("read selected Go source %s: %w", name, err)
			}
		}
		file, err := parser.ParseFile(fset, name, source, parser.ImportsOnly|parser.ParseComments)
		if err != nil {
			return nil, nil, fmt.Errorf("inspect selected Go imports %s: %w", name, err)
		}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return nil, nil, fmt.Errorf("inspect selected Go import %s: %w", name, err)
			}
			if path == "C" {
				files = append(files, file)
				break
			}
		}
	}
	return fset, files, nil
}

func validateExplicitAssemblyOwners(inputs []llgoFileInput) error {
	seen := make(map[string]bool)
	for _, input := range inputs {
		if !nativeAssemblyFile(input.path) {
			continue
		}
		path := filepath.Clean(input.path)
		if seen[path] {
			return fmt.Errorf("assembly %s has duplicate explicit LLGoFiles owners", input.path)
		}
		seen[path] = true
	}
	return nil
}
