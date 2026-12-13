package plan9asm

import (
	"errors"
	"fmt"
	"go/ast"
	"go/types"
	"regexp"
	"strings"

	"github.com/xgo-dev/llgo/internal/packages"
	intllvm "github.com/xgo-dev/llgo/internal/xtool/llvm"
	llssaabi "github.com/xgo-dev/llgo/ssa/abi"
	gllvm "github.com/xgo-dev/llvm"
	extplan9asm "github.com/xgo-dev/plan9asm"
)

type FunctionInfo struct {
	TextSymbol     string `json:"text_symbol"`
	ResolvedSymbol string `json:"resolved_symbol"`
}

type FileTranslation struct {
	LLVMIR     string                         `json:"-"`
	Signatures map[string]extplan9asm.FuncSig `json:"signatures"`
	Functions  []FunctionInfo                 `json:"functions"`
}

type ModuleTranslation struct {
	Module     gllvm.Module
	Signatures map[string]extplan9asm.FuncSig
	Functions  []FunctionInfo
}

type TranslateOptions struct {
	// NativeBDWGC and NativeHybridGC protect foreign stack switches by saving
	// the managed stack for the selected collector.
	NativeBDWGC    bool
	NativeHybridGC bool
	AnnotateSource bool
	GOROOT         string
	Overlay        map[string][]byte
	GO386          string
	GOARM          string
	GOAMD64        string
	GOARM64        string
	// SourceGoVersion selects SDK-specific assembler behavior, including Windows/386 TLS.
	SourceGoVersion string
	// Environment is the compiler invocation's selected source-tool environment.
	Environment []string
	// ToolTags is the actual selected Go SDK's resolved feature-tag snapshot.
	// Experiments become assembler macros only for its registered package roles.
	ToolTags []string
	// SourcePreprocessed is for internal compiler callers retaining the exact
	// output of PreprocessSourceForPkg. Target and ABI checks still apply.
	SourcePreprocessed bool
	// X87Mode controls explicit 386 x87 assembly lowering. The zero value uses
	// the Go-compatible hardware lowering.
	X87Mode extplan9asm.X87Mode
}

func TranslateFileForPkg(pkg *packages.Package, sfile string, goos string, goarch string, overlay map[string][]byte) (*FileTranslation, error) {
	return TranslateFileForPkgWithOptions(pkg, sfile, goos, goarch, overlay, TranslateOptions{})
}

func TranslateFileForPkgWithOptions(pkg *packages.Package, sfile string, goos string, goarch string, overlay map[string][]byte, opt TranslateOptions) (*FileTranslation, error) {
	if pkg == nil {
		return nil, fmt.Errorf("nil package")
	}
	if overlay != nil {
		opt.Overlay = overlay
	}
	file, _, err := assemblyPackageFile(pkg, sfile)
	if err != nil {
		return nil, err
	}
	src, err := ReadFileWithOverlay(opt.Overlay, file)
	if err != nil {
		return nil, err
	}
	return TranslateSourceForPkgWithOptions(pkg, sfile, src, goos, goarch, opt)
}

func TranslateSourceForPkg(pkg *packages.Package, sfile string, src []byte, goos string, goarch string) (*FileTranslation, error) {
	return TranslateSourceForPkgWithOptions(pkg, sfile, src, goos, goarch, TranslateOptions{})
}

func TranslateSourceForPkgWithOptions(pkg *packages.Package, sfile string, src []byte, goos string, goarch string, opt TranslateOptions) (*FileTranslation, error) {
	tr, err := TranslateSourceModuleForPkgWithOptions(pkg, sfile, src, goos, goarch, opt)
	if err != nil {
		return nil, err
	}
	defer tr.Module.Dispose()
	return &FileTranslation{LLVMIR: tr.Module.String(), Signatures: tr.Signatures, Functions: tr.Functions}, nil
}

func TranslateSourceModuleForPkg(pkg *packages.Package, sfile string, src []byte, goos string, goarch string) (*ModuleTranslation, error) {
	return TranslateSourceModuleForPkgWithOptions(pkg, sfile, src, goos, goarch, TranslateOptions{})
}

func TranslateSourceModuleForPkgWithOptions(pkg *packages.Package, sfile string, src []byte, goos string, goarch string, opt TranslateOptions) (result *ModuleTranslation, resultErr error) {
	if pkg == nil {
		return nil, fmt.Errorf("nil package")
	}
	if pkg.PkgPath == "" {
		return nil, fmt.Errorf("empty package path")
	}
	if pkg.Types == nil || pkg.Types.Scope() == nil {
		return nil, fmt.Errorf("%s: missing types (needed for asm signatures)", pkg.PkgPath)
	}
	if goos == "windows" && goarch == "386" && (opt.GOROOT != "" || opt.SourceGoVersion == "") {
		opt.GOROOT = assemblySourceRoot(opt.GOROOT)
		version, err := AssemblySDKVersion(opt.GOROOT)
		if err != nil {
			return nil, fmt.Errorf("read selected SDK version: %w", err)
		}
		opt.SourceGoVersion = version
	}
	src, err := PreprocessSourceForPkg(pkg, sfile, src, goos, goarch, opt)
	if err != nil {
		return nil, err
	}
	selection, err := arm64TailSourceSelection(pkg, src, goarch, opt.Overlay)
	if err != nil {
		return nil, err
	}

	// Match the symbol identity used by LLGo's frontend. In particular, an
	// executable package named main is linked as "main" even when go list
	// reports its module-qualified import path.
	symbolPkgPath := llssaabi.PathOf(pkg.Types)
	resolve := resolveSymFuncForTarget(symbolPkgPath, goos, goarch)
	physicalTails, physicalOnly, err := nativeTailSignatures(pkg, src, resolve, goos, goarch)
	if err != nil {
		return nil, err
	}
	keep := func(textSym, resolved string) bool {
		_, physical := physicalTails[resolved]
		return !physical && shouldKeepResolvedFunc(pkg.PkgPath, goos, goarch, resolved)
	}
	imports := make(map[string]*types.Package, len(pkg.Imports))
	importSyntax := make(map[string][]*ast.File, len(pkg.Imports))
	for path, imp := range pkg.Imports {
		if imp != nil && imp.Types != nil {
			imports[path] = imp.Types
			// Pass the same selected dependency graph as the type checker.
			// Do not reload ambient source or infer storage from a symbol name.
			importSyntax[path] = imp.Syntax
		}
	}
	goPkg := extplan9asm.GoPackage{
		Path:            symbolPkgPath,
		Types:           pkg.Types,
		Imports:         imports,
		Syntax:          pkg.Syntax,
		ImportSyntax:    importSyntax,
		SourceSelection: selection,
	}
	target := intllvm.GetTargetTripleWithGOARM(goos, goarch, opt.GOARM)
	var boundSigs map[string]extplan9asm.FuncSig
	usedExtra := false
	extraSigs := extraAsmSigsAndDeclMap(pkg.PkgPath, goarch)
	var manualErr error
	manualSig := func(resolved string) (extplan9asm.FuncSig, bool) {
		if sig, ok := boundSigs[resolved]; ok {
			return sig, true
		}
		if sig, ok := physicalTails[resolved]; ok {
			return sig, true
		}
		if goarch == "arm64" && resolved == "runtime.memmove" {
			sig, err := arm64RuntimeMemmoveSig(pkg)
			manualErr = err
			return sig, err == nil
		}
		fs, ok := extraSigs[resolved]
		usedExtra = usedExtra || ok
		if ok && fs.Name == "" {
			fs.Name = resolved
		}
		return fs, ok
	}
	moduleOptions := extplan9asm.GoModuleOptions{
		SourceGoVersion:    opt.SourceGoVersion,
		SourcePreprocessed: true,
		FileName:           sfile,
		GOOS:               goos,
		GOARCH:             goarch,
		Sizes:              pkg.TypesSizes,
		FrameSizes:         types.SizesFor("gc", goarch),
		TargetTriple:       target,
		X87Mode:            opt.X87Mode,
		AnnotateSource:     opt.AnnotateSource,
		ResolveSym:         resolve,
		KeepFunc:           keep,
		ManualSig:          manualSig,
	}
	var tr *extplan9asm.GoModuleTranslation
	if physicalOnly {
		// No virtual body or DATA remains for Core; emit only the validated
		// physical entries without fabricating a source stub or swallowing an error.
		tr = &extplan9asm.GoModuleTranslation{Module: gllvm.GlobalContext().NewModule(pkg.PkgPath), Signatures: make(map[string]extplan9asm.FuncSig)}
		tr.Module.SetTarget(target)
	} else {
		tr, err = extplan9asm.TranslateGoModule(goPkg, src, moduleOptions)
	}
	if manualErr != nil {
		if tr != nil {
			tr.Module.Dispose()
		}
		return nil, manualErr
	}
	// Preserve the existing ordinary ABI0 path. A physical source lease is
	// needed only when that path lacks context or uses a legacy ABI override.
	if goarch == "amd64" && (errors.Is(err, extplan9asm.ErrProbeNeedsContext) || usedExtra) {
		var finish func() error
		var bindErr error
		boundSigs, finish, bindErr = bindAMD64Frame(pkg, src, sfile, goos, goarch, opt, goPkg, target, resolve)
		if bindErr != nil {
			if tr != nil {
				tr.Module.Dispose()
			}
			return nil, bindErr
		}
		if finish != nil {
			if tr != nil {
				tr.Module.Dispose()
			}
			defer func() {
				if err := finish(); err != nil {
					if result != nil {
						result.Module.Dispose()
					}
					result, resultErr = nil, errors.Join(resultErr, err)
				}
			}()
			tr, err = extplan9asm.TranslateGoModule(goPkg, src, moduleOptions)
		}
	}
	if err != nil {
		if tr != nil {
			tr.Module.Dispose()
		}
		return nil, err
	}

	if err := declareNativeTailEntries(tr, physicalTails, src, resolve); err != nil {
		tr.Module.Dispose()
		return nil, err
	}
	blockingSym := ""
	if opt.NativeHybridGC {
		blockingSym = "llgo_hgc_do_blocking"
	} else if opt.NativeBDWGC {
		blockingSym = "GC_do_blocking"
	}
	if err := lowerNativeTailTransfers(tr.Module, src, tr.Signatures, resolve, goos, goarch, blockingSym, physicalTails); err != nil {
		tr.Module.Dispose()
		return nil, err
	}

	funcs := make([]FunctionInfo, 0, len(tr.Functions))
	for _, fn := range tr.Functions {
		funcs = append(funcs, FunctionInfo{TextSymbol: fn.TextSymbol, ResolvedSymbol: fn.ResolvedSymbol})
	}
	return &ModuleTranslation{Module: tr.Module, Signatures: tr.Signatures, Functions: funcs}, nil
}

// Only consumed ARM64 ABI0 private tails need the complete selected Go bytes.
// Reuse the compiler's existing typed graph and parser overlay; do not reload
// the package, infer declarations from assembly, or widen the x86 contracts.
func arm64TailSourceSelection(pkg *packages.Package, src []byte, goarch string, overlay map[string][]byte) (*extplan9asm.GoSourceSelection, error) {
	if goarch != "arm64" {
		return nil, nil
	}
	file, err := extplan9asm.Parse(extplan9asm.ArchARM64, string(src))
	if err != nil {
		return nil, err
	}
	if !extplan9asm.GoARM64ABI0TailDeclarationBindingNeeded(file) {
		return nil, nil
	}
	if pkg.Fset == nil || pkg.TypesInfo == nil || pkg.TypesSizes == nil ||
		len(pkg.CompiledGoFiles) == 0 || len(pkg.CompiledGoFiles) > 256 ||
		len(pkg.Syntax) != len(pkg.CompiledGoFiles) {
		return nil, fmt.Errorf("%w: ARM64 ABI0 tail needs the complete actual selected Go package", extplan9asm.ErrProbeNeedsContext)
	}
	selection := &extplan9asm.GoSourceSelection{
		Fset: pkg.Fset, TypesInfo: pkg.TypesInfo, Sizes: pkg.TypesSizes,
		SelectedGoFiles: append([]string(nil), pkg.CompiledGoFiles...),
		GoSources:       make(map[string][]byte, len(pkg.CompiledGoFiles)),
	}
	remaining := maxAssemblyInputBytes
	for _, filename := range selection.SelectedGoFiles {
		if _, duplicate := selection.GoSources[filename]; duplicate {
			return nil, fmt.Errorf("%w: duplicate selected Go source %q", extplan9asm.ErrProbeNeedsContext, filename)
		}
		data, err := ReadFileWithOverlay(overlay, filename)
		if err != nil {
			return nil, fmt.Errorf("ARM64 ABI0 tail selected Go source %q: %w", filename, err)
		}
		if len(data) > remaining {
			return nil, fmt.Errorf("%w: ARM64 ABI0 tail selected Go source exceeds its input bound", extplan9asm.ErrProbeNeedsContext)
		}
		remaining -= len(data)
		selection.GoSources[filename] = data
	}
	return selection, nil
}

func shouldKeepResolvedFunc(pkgPath, goos, goarch, resolved string) bool {
	if pkgPath == "syscall" && goos == "linux" && (goarch == "arm64" || goarch == "amd64") && strings.HasSuffix(resolved, "rawVforkSyscall") {
		return false
	}
	return true
}

func FilterFuncs(pkgPath, goos, goarch string, funcs []extplan9asm.Func, resolve func(sym string) string) []extplan9asm.Func {
	if len(funcs) == 0 {
		return funcs
	}
	keep := funcs[:0]
	for _, fn := range funcs {
		resolved := resolve(StripABISuffix(fn.Sym))
		if shouldKeepResolvedFunc(pkgPath, goos, goarch, resolved) {
			keep = append(keep, fn)
		}
	}
	return keep
}

func ResolveSymFunc(pkgPath string) func(sym string) string {
	return resolveSymFuncForTarget(pkgPath, "", "")
}

func resolveSymFuncForTarget(pkgPath, goos, goarch string) func(sym string) string {
	return func(sym string) string {
		sym = StripABISuffix(sym)
		if strings.HasPrefix(sym, "·") {
			return pkgPath + "." + strings.TrimPrefix(sym, "·")
		}
		if !strings.Contains(sym, "·") && !strings.Contains(sym, ".") && !strings.Contains(sym, "/") {
			return pkgPath + "." + sym
		}
		sym = strings.ReplaceAll(sym, "∕", "/")
		return strings.ReplaceAll(sym, "·", ".")
	}
}

func ReadFileWithOverlay(overlay map[string][]byte, path string) ([]byte, error) {
	return readAssemblyFile(overlay, path)
}

func HasAnyTextAsm(overlay map[string][]byte, files []string) (bool, error) {
	for _, f := range files {
		src, err := ReadFileWithOverlay(overlay, f)
		if err != nil {
			return false, err
		}
		if reTextDirective.Match(src) {
			return true, nil
		}
	}
	return false, nil
}

var abiSuffixRe = regexp.MustCompile(`<ABI[^>]*>$`)
var reTextDirective = regexp.MustCompile(`(?m)^\s*TEXT\b`)

func StripABISuffix(sym string) string {
	sym = abiSuffixRe.ReplaceAllString(sym, "")
	return strings.TrimSuffix(sym, "<>")
}

func extraAsmSigsAndDeclMap(pkgPath string, goarch string) map[string]extplan9asm.FuncSig {
	manual := map[string]extplan9asm.FuncSig{
		"runtime.memmove": {
			Name: "memmove",
			Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.Ptr, extplan9asm.I64},
			Ret:  extplan9asm.Ptr,
		},
	}
	if goarch == "arm64" {
		// Ordinary Go assembly calls runtime.memmove through ABI0 stack slots.
		// Let the selected runtime declaration supply that source ABI instead
		// of treating it as a register-based C memmove call.
		delete(manual, "runtime.memmove")
	}
	if pkgPath == "internal/bytealg" {
		switch goarch {
		case "386":
			manual["internal/bytealg.cmpbody"] = extplan9asm.FuncSig{
				Args:    []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.I32, extplan9asm.Ptr, extplan9asm.I32, extplan9asm.Ptr},
				Ret:     extplan9asm.Void,
				ArgRegs: []extplan9asm.Reg{extplan9asm.SI, extplan9asm.BX, extplan9asm.DI, extplan9asm.DX, extplan9asm.AX},
			}
			manual["internal/bytealg.memeqbody"] = extplan9asm.FuncSig{
				Args:    []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.Ptr, extplan9asm.I32, extplan9asm.Ptr},
				Ret:     extplan9asm.Void,
				ArgRegs: []extplan9asm.Reg{extplan9asm.SI, extplan9asm.DI, extplan9asm.BX, extplan9asm.AX},
			}
		case "arm":
			manual["internal/bytealg.cmpbody"] = extplan9asm.FuncSig{
				Args:    []extplan9asm.LLVMType{extplan9asm.Ptr, "i32", extplan9asm.Ptr, "i32", extplan9asm.Ptr},
				Ret:     extplan9asm.Void,
				ArgRegs: []extplan9asm.Reg{"R2", "R0", "R3", "R1", "R7"},
			}
			manual["internal/bytealg.memeqbody"] = extplan9asm.FuncSig{
				Args:    []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.Ptr, "i32", extplan9asm.Ptr},
				Ret:     extplan9asm.Void,
				ArgRegs: []extplan9asm.Reg{"R0", "R2", "R1", "R7"},
			}
			manual["internal/bytealg.countbytebody"] = extplan9asm.FuncSig{
				Args:    []extplan9asm.LLVMType{extplan9asm.Ptr, "i32", "i8", extplan9asm.Ptr},
				Ret:     extplan9asm.Void,
				ArgRegs: []extplan9asm.Reg{"R0", "R1", "R2", "R7"},
			}
			manual["internal/bytealg.indexbytebody"] = extplan9asm.FuncSig{
				Args:    []extplan9asm.LLVMType{extplan9asm.Ptr, "i32", "i8", extplan9asm.Ptr},
				Ret:     extplan9asm.Void,
				ArgRegs: []extplan9asm.Reg{"R0", "R1", "R2", "R5"},
			}
		case "arm64":
			manual["internal/bytealg.cmpbody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.I64, extplan9asm.Ptr, extplan9asm.I64}, Ret: extplan9asm.I64}
			manual["internal/bytealg.memeqbody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.Ptr, extplan9asm.I64}, Ret: extplan9asm.I1}
			manual["internal/bytealg.countbytebody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.I64, extplan9asm.LLVMType("i8"), extplan9asm.Ptr}, Ret: extplan9asm.Void, ArgRegs: []extplan9asm.Reg{"R0", "R2", "R1", "R8"}}
			manual["internal/bytealg.indexbody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.I64, extplan9asm.Ptr, extplan9asm.I64, extplan9asm.Ptr}, Ret: extplan9asm.Void, ArgRegs: []extplan9asm.Reg{"R0", "R1", "R2", "R3", "R9"}}
			manual["internal/bytealg.indexbytebody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.LLVMType("i8"), extplan9asm.I64, extplan9asm.Ptr}, Ret: extplan9asm.Void, ArgRegs: []extplan9asm.Reg{"R0", "R1", "R2", "R8"}}
		case "amd64":
			manual["internal/bytealg.cmpbody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.Ptr, extplan9asm.I64, extplan9asm.I64}, Ret: extplan9asm.I64, ArgRegs: []extplan9asm.Reg{extplan9asm.SI, extplan9asm.DI, extplan9asm.BX, extplan9asm.DX}}
			manual["internal/bytealg.countbody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.I64, extplan9asm.LLVMType("i8"), extplan9asm.Ptr}, Ret: extplan9asm.Void, ArgRegs: []extplan9asm.Reg{extplan9asm.SI, extplan9asm.BX, extplan9asm.AX, extplan9asm.Reg("R8")}}
			manual["internal/bytealg.indexbody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.I64, extplan9asm.Ptr, extplan9asm.I64, extplan9asm.Ptr, extplan9asm.Ptr}, Ret: extplan9asm.Void, ArgRegs: []extplan9asm.Reg{extplan9asm.DI, extplan9asm.DX, extplan9asm.Reg("R8"), extplan9asm.AX, extplan9asm.Reg("R10"), extplan9asm.Reg("R11")}}
			manual["internal/bytealg.indexbytebody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.I64, extplan9asm.LLVMType("i8"), extplan9asm.Ptr}, Ret: extplan9asm.Void, ArgRegs: []extplan9asm.Reg{extplan9asm.SI, extplan9asm.BX, extplan9asm.AX, extplan9asm.Reg("R8")}}
			manual["internal/bytealg.memeqbody"] = extplan9asm.FuncSig{Args: []extplan9asm.LLVMType{extplan9asm.Ptr, extplan9asm.Ptr, extplan9asm.I64}, Ret: extplan9asm.I1, ArgRegs: []extplan9asm.Reg{extplan9asm.SI, extplan9asm.DI, extplan9asm.BX}}
		}
	}
	if pkgPath == "internal/runtime/gc/scan" && goarch == "amd64" {
		// Go 1.26 emits local AVX512 scan expanders with no Go declarations.
		// They still need signatures so the translator can keep the asm entry
		// points and wire the packed mask argument through AX.
		for _, n := range []int{
			1, 2, 3, 4, 6, 8, 10, 12, 14, 16, 18, 20, 22, 24, 26, 28, 30, 32,
			36, 40, 44, 48, 52, 56, 60, 64,
		} {
			name := fmt.Sprintf("internal/runtime/gc/scan.expandAVX512_%d", n)
			manual[name] = extplan9asm.FuncSig{
				Args:    []extplan9asm.LLVMType{extplan9asm.Ptr},
				Ret:     extplan9asm.Void,
				ArgRegs: []extplan9asm.Reg{extplan9asm.AX},
			}
		}
	}
	return manual
}

// A plain ARM64 CALL uses the Go ABI0 outgoing stack, not C argument registers.
// Derive it from the selected runtime declaration: imported private functions
// are not present in ordinary export data and cannot be guessed by the Core.
func arm64RuntimeMemmoveSig(pkg *packages.Package) (extplan9asm.FuncSig, error) {
	if runtimePkg := pkg.Imports["runtime"]; runtimePkg != nil && runtimePkg.Types != nil {
		if fn, ok := runtimePkg.Types.Scope().Lookup("memmove").(*types.Func); ok {
			return extplan9asm.DeriveGoFuncABI0Signature("runtime.memmove", fn, "arm64", types.SizesFor("gc", "arm64"))
		}
	}
	return extplan9asm.FuncSig{}, fmt.Errorf("%s: ARM64 runtime.memmove requires its selected Go source declaration", pkg.PkgPath)
}
