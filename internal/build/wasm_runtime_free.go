package build

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"

	llabi "github.com/xgo-dev/llgo/internal/abi"
	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/packages"
	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

// A closed program with no Go allocation, panic, callbacks or scheduler use
// needs neither logical frames nor runtime initialization. Prove this before
// lowering: frame bookkeeping itself would otherwise introduce allocations.
// Emscripten uses the same proof to omit runtime startup and the scheduler at
// final link. The instrumentation in cached archives keeps its usual ABI.
func configureRuntimeFree(ctx *context) {
	if ctx.frontend != nil && ctx.frontend.program != nil {
		if ctx.frontend.program.RuntimeFree {
			enableWasmRuntimeFree(ctx)
		}
		return
	}
	conf := ctx.buildConf
	embedded := embeddedSizePruningConfig(conf, ctx.crossCompile, ctx.frontendOptions)
	directMain := canUseEmscriptenDirectMain(ctx)
	if len(ctx.initial) != 1 || ctx.initial[0].Types == nil || ctx.initial[0].Types.Name() != "main" ||
		conf.BuildMode != BuildModeExe || ctx.mode == ModeGen || conf.Coverage != nil ||
		conf.OptLevel == optlevel.O0 || conf.PCLNLoad.startsAtEntry() ||
		ctx.frontendOptions.DebuggerFrames || (!directMain && needsWasmRuntimeScheduler(ctx)) ||
		conf.LinkOptions.ExternalLinker != "" {
		return
	}
	if flags, err := ctx.userLinkerFlags(); err != nil || len(flags) != 0 {
		return
	}
	if !embedded && !directMain && (conf.Goarch != "wasm" || ctx.prog.Target().WasmProvider != "wasi" ||
		conf.Target != "" && conf.Target != "wasi" || len(ctx.crossCompile.ExtraFiles) != 0) {
		return
	}
	linkname := func(fn *ssa.Function) string {
		if fn.Pkg == nil {
			return ""
		}
		name, _ := ctx.prog.Linkname(llssa.FullName(fn.Pkg.Pkg, fn.Name()))
		return name
	}
	globalSafe := func(global *ssa.Global) bool {
		name := llssa.FullName(global.Pkg.Pkg, global.Name())
		if _, linked := ctx.prog.Linkname(name); linked {
			return false
		}
		_, locality, ok, err := ctx.prog.ResolveLocalityFor(global.Pkg.Pkg, name)
		return err == nil && (!ok || locality.Locality == llssa.LocalityNone)
	}
	// Check reachable globals even inside the trusted runtime tree. Most
	// programs also fail this proof without needing any filesystem checks.
	runtimeFree, usesCPrintf := wasmRuntimeFreeFunctions(wasmReflectRoots(ctx), linkname, globalSafe)
	if !runtimeFree {
		return
	}
	// Foreign objects and exported entries can hide calls back into Go.
	runtimeDir, err := filepath.EvalSymlinks(env.LLGoRuntimeDir())
	if err != nil {
		return
	}
	resolvedDirs := make(map[string]string)
	for _, pkg := range ctx.pkgByID {
		dir, resolved := resolvedDirs[pkg.Dir]
		if !resolved {
			dir, err = filepath.EvalSymlinks(pkg.Dir)
			if err != nil {
				return
			}
			resolvedDirs[pkg.Dir] = dir
		}
		if rel, err := filepath.Rel(runtimeDir, dir); err == nil && rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if len(pkg.OtherFiles) != 0 || len(pkg.EmbedFiles) != 0 {
			return
		}
		for _, file := range pkg.Syntax {
			for _, imp := range file.Imports {
				if imp.Path.Value == `"C"` || imp.Path.Value == "`C`" {
					return
				}
			}
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
					if symbol, linked := ctx.prog.Linkname(llssa.FullName(pkg.Types, fn.Name.Name)); linked && !strings.HasPrefix(symbol, "llgo.") {
						return
					}
				}
			}
			for _, group := range file.Comments {
				for _, comment := range group.List {
					fields := strings.Fields(strings.TrimPrefix(comment.Text, "//"))
					if len(fields) > 0 && (fields[0] == "export" || fields[0] == "go:wasmexport" || fields[0] == "llgo:export") {
						return
					}
				}
			}
		}
		if flags, imports := collectGoCgoPragmas(pkg.Syntax); len(flags) != 0 || len(imports) != 0 {
			return
		}
		for _, name := range []string{"LLGoFiles", "LLGoPackage"} {
			if value, ok := pkg.Types.Scope().Lookup(name).(*types.Const); ok && value.Val().Kind() == constant.String {
				text := constant.StringVal(value.Val())
				if name == "LLGoFiles" && text != "" || name == "LLGoPackage" && strings.HasPrefix(text, "link") {
					return
				}
			}
		}
		for _, name := range pkg.Types.Scope().Names() {
			if _, variable := pkg.Types.Scope().Lookup(name).(*types.Var); !variable {
				continue
			}
			if _, locality, ok, err := ctx.prog.ResolveLocalityFor(pkg.Types, llssa.FullName(pkg.Types, name)); err != nil || ok && locality.Locality != llssa.LocalityNone {
				return
			}
		}
		if _, err := os.Stat(filepath.Join(pkg.Dir, "_wrap")); err == nil || !os.IsNotExist(err) {
			return
		}
	}
	if directMain {
		ctx.emscriptenDirectMain = true
		if conf.Verbose || conf.PrintCommands {
			fmt.Fprintln(os.Stderr, "llgo: omit Emscripten scheduler for a synchronous executable")
		}
	} else if embedded {
		ctx.embeddedRuntimeFree = true
		// The ordinary stdio path shares buffering with C callers. Switch
		// only when every reachable write is a Go builtin print.
		ctx.embeddedDirectConsole = !usesCPrintf &&
			slices.Contains(ctx.crossCompile.BuildTags, embeddedConsoleTag)
		if conf.Verbose || conf.PrintCommands {
			fmt.Fprintln(os.Stderr, "llgo: runtime startup omitted: proven allocation-free bare-metal program")
			if ctx.embeddedDirectConsole {
				fmt.Fprintln(os.Stderr, "llgo: write bare-metal builtin output directly to the console")
			}
		}
	} else {
		enableWasmRuntimeFree(ctx)
	}
}

// Native inputs and externally selected flags can introduce suspending calls
// that have no Go SSA body. Use the fixed Emscripten executable profiles.
func canUseEmscriptenDirectMain(ctx *context) bool {
	conf, target := ctx.buildConf, ctx.crossCompile
	tags := splitSourcePatchBuildTags(conf.Tags)
	return !conf.disableSizeSpecialization && sizeCodecBuild(conf, ctx.frontendOptions) &&
		conf.DebugArtifactMode == DebugArtifactNone && conf.Goos == "js" && conf.Goarch == "wasm" &&
		(conf.Target == "emscripten" || conf.Target == "emscripten-memory64") &&
		target.WasmProvider == crosscompile.WasmProviderEmscripten && slices.Contains(target.LDFLAGS, "-sASYNCIFY=1") &&
		len(target.ExtraFiles) == 0 && conf.LinkOptions.ExternalLinker == "" &&
		!slices.Contains(target.BuildTags, "llgo.wasm.workers") && !slices.Contains(tags, "llgo.wasm.workers") &&
		!slices.Contains(tags, wasmReflectLibffiTag) &&
		os.Getenv("EMCC_CFLAGS") == "" && ctx.commands.lookup("EMCC_CFLAGS") == ""
}

// Apply the startup proof to the final link only. Package manifests use the
// original profile, so synchronous and suspending programs can share archives.
func configureEmscriptenDirectLink(target *crosscompile.Export) {
	flags := slices.Clone(target.LDFLAGS)
	for i := 0; i+1 < len(flags); i++ {
		if flags[i] == "--pre-js" && filepath.Base(flags[i+1]) == emscriptenAsyncifyExportsJS {
			flags = slices.Delete(flags, i, i+2)
			break
		}
	}
	target.LDFLAGS = slices.DeleteFunc(flags, func(flag string) bool {
		return strings.HasPrefix(flag, "-sASYNCIFY")
	})
	target.WasmPostLink.Asyncify = false
}

// Only the executable's own package can omit its polls and caller frames.
// Dependencies still compile with the fixed runtime profile.
func isEmscriptenRuntimeFreeEntry(ctx *context, pkg *packages.Package) bool {
	return ctx.emscriptenDirectMain && pkgExists(ctx.initial, pkg)
}

func useMinimalWASIStartup(ctx *context) bool {
	// An external symbol map may derive its path from argv[0].
	return ctx.wasmRuntimeFree && ctx.buildConf.PCLNMode != PCLNExternal &&
		wasiGuardedStaticData(ctx.buildConf, ctx.crossCompile, ctx.frontendOptions)
}

func enableWasmRuntimeFree(ctx *context) {
	conf := ctx.buildConf
	ctx.wasmRuntimeFree = true
	ctx.frontendOptions.ShadowStack = false
	ctx.prog.EnableGCRoots(false)
	ctx.prog.EnableCooperativeSafepoints(false)
	if conf.Verbose || conf.PrintCommands {
		fmt.Fprintln(os.Stderr, "llgo: runtime startup omitted: proven allocation-free WASI program")
	}
}

func wasmRuntimeFreeFunctions(roots []*ssa.Function, linkname func(*ssa.Function) string, globalSafe func(*ssa.Global) bool) (runtimeFree, usesCPrintf bool) {
	return runtimeFreeFunctions(roots, linkname, globalSafe, nil, true)
}

func runtimeFreeFunctions(roots []*ssa.Function, linkname func(*ssa.Function) string, globalSafe func(*ssa.Global) bool,
	acceptCall func(*ssa.Call) bool, allowPrint bool) (runtimeFree, usesCPrintf bool) {
	if len(roots) == 0 {
		return false, false
	}
	state := make(map[*ssa.Function]uint8)
	var visit func(*ssa.Function) bool
	visit = func(fn *ssa.Function) bool {
		if fn == nil || state[fn] == 1 {
			return false
		}
		if state[fn] == 2 {
			return true
		}
		if len(fn.Blocks) == 0 || len(fn.FreeVars) != 0 {
			return false
		}
		state[fn] = 1
		for _, block := range fn.Blocks {
			for _, instruction := range block.Instrs {
				switch instr := instruction.(type) {
				case *ssa.DebugRef, *ssa.Return, *ssa.Jump, *ssa.If, *ssa.Phi, *ssa.Field:
				case *ssa.Index:
					if !runtimeFreeArrayIndex(instr.X.Type(), instr.Index) {
						return false
					}
				case *ssa.Alloc, *ssa.FieldAddr, *ssa.IndexAddr:
					if !runtimeFreeLocalAddress(instr.(ssa.Value)) {
						return false
					}
				case *ssa.UnOp:
					if instr.Op == token.MUL {
						if !runtimeFreeAddress(instr.X, instr.Type(), globalSafe) {
							return false
						}
					} else if instr.Op != token.NOT && instr.Op != token.SUB && instr.Op != token.XOR {
						return false
					}
				case *ssa.Store:
					if !runtimeFreeAddress(instr.Addr, instr.Val.Type(), globalSafe) {
						return false
					}
				case *ssa.BinOp:
					basic, ok := instr.X.Type().Underlying().(*types.Basic)
					if !ok || basic.Info()&(types.IsInteger|types.IsBoolean) == 0 {
						return false
					}
					switch instr.Op {
					case token.QUO, token.REM, token.SHL, token.SHR:
						return false
					}
				case *ssa.ChangeType:
					if !runtimeFreeScalar(instr.Type()) || !runtimeFreeScalar(instr.X.Type()) {
						return false
					}
				case *ssa.Call:
					if acceptCall != nil && acceptCall(instr) {
						continue
					}
					call := instr.Common()
					if builtin, ok := call.Value.(*ssa.Builtin); ok {
						if !allowPrint || builtin.Name() != "print" && builtin.Name() != "println" {
							return false
						}
						for _, arg := range call.Args {
							if !runtimeFreeScalar(arg.Type()) {
								return false
							}
						}
						continue
					}
					callee := call.StaticCallee()
					if callee == nil {
						return false
					}
					if symbol := linkname(callee); symbol != "" {
						if len(callee.Blocks) != 0 {
							return false
						}
						switch symbol {
						case "llgo.cstr":
							if len(call.Args) != 1 {
								return false
							}
							arg, ok := call.Args[0].(*ssa.Const)
							if !ok || arg.Value == nil || arg.Value.Kind() != constant.String {
								return false
							}
						case "C.printf":
							if len(call.Args) != 2 {
								return false
							}
							args, ok := call.Args[1].(*ssa.Const)
							if !ok || !args.IsNil() {
								return false
							}
							usesCPrintf = true
						default:
							return false
						}
					} else if !visit(callee) {
						return false
					}
				default:
					return false
				}
			}
		}
		state[fn] = 2
		return true
	}
	for _, root := range roots {
		if !visit(root) {
			return false, false
		}
	}
	return true, usesCPrintf
}

func runtimeFreeScalar(typ types.Type) bool {
	basic, ok := typ.Underlying().(*types.Basic)
	return ok && basic.Info()&(types.IsInteger|types.IsBoolean|types.IsString) != 0
}

func runtimeFreeArrayIndex(t types.Type, index ssa.Value) bool {
	array, ok := t.Underlying().(*types.Array)
	n, known := index.(*ssa.Const)
	if !ok || !known || n.Value == nil {
		return false
	}
	i, exact := constant.Int64Val(n.Value)
	return exact && i >= 0 && i < array.Len()
}

func runtimeFreeAddress(addr ssa.Value, elem types.Type, globalSafe func(*ssa.Global) bool) bool {
	if global, ok := addr.(*ssa.Global); ok {
		return globalSafe(global) && runtimeFreeScalar(elem)
	}
	return runtimeFreeLocalAddress(addr)
}

// Only direct projections of a small stack object are provably non-nil.
// Variable indexes and addresses originating in parameters stay unproven.
func runtimeFreeLocalAddress(addr ssa.Value) bool {
	switch v := addr.(type) {
	case *ssa.Alloc:
		if v.Heap {
			return false
		}
		elem := v.Type().(*types.Pointer).Elem()
		if !runtimeFreeAggregate(elem) {
			return false
		}
		// Bound the size with the widest supported pointer and alignment.
		size := types.SizesFor("gc", "amd64").Sizeof(elem)
		return size >= 0 && uint64(size) <= llabi.MaxStackVarSize
	case *ssa.FieldAddr:
		return runtimeFreeLocalAddress(v.X)
	case *ssa.IndexAddr:
		ptr, ok := v.X.Type().Underlying().(*types.Pointer)
		return ok && runtimeFreeArrayIndex(ptr.Elem(), v.Index) && runtimeFreeLocalAddress(v.X)
	default:
		return false
	}
}

func runtimeFreeAggregate(t types.Type) bool {
	switch value := t.Underlying().(type) {
	case *types.Array:
		return runtimeFreeAggregate(value.Elem())
	case *types.Struct:
		for i := 0; i < value.NumFields(); i++ {
			if !runtimeFreeAggregate(value.Field(i).Type()) {
				return false
			}
		}
		return true
	default:
		return runtimeFreeScalar(t)
	}
}
