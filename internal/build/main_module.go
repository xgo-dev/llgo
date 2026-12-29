/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Package build contains the llgo compiler build orchestration logic.
//
// The main_module.go file generates the entry point module for llgo programs,
// which contains the main() function, initialization sequence, and global
// variables like argc/argv. This module is generated differently depending on
// BuildMode (exe, c-archive, c-shared).

package build

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/packages"
	llssa "github.com/xgo-dev/llgo/ssa"
	llvm "github.com/xgo-dev/llvm"
)

type genConfig struct {
	defaultGODEBUG string
	rtInit         bool
	pyInit         bool
	abiInit        int
	packageInits   []string
	methodByIndex  map[int]none
	methodByName   map[string]none
	abiSymbols     map[string]none
	abiTypes       []llssa.AbiTypeInfo
	funcInfo       []funcInfoRecord
	pcLineInfo     []pcLineRecord
	cExports       []cExport
}

type cExport struct {
	goName string
	cName  string
	sig    *types.Signature
}

const (
	processEntrySymbol = "main"
	runtimeMainSymbol  = "runtime.main"
	runtimeGoexitName  = "runtime.goexit"
)

func needsRuntimeMainFrame(ctx *context) bool {
	conf := ctx.buildConf
	return conf.BuildMode == BuildModeExe && !isWasmTarget(conf.Goos) && conf.PCLNMode != PCLNNone
}

func needsWasmRuntimeScheduler(ctx *context) bool {
	if ctx.emscriptenDirectMain || ctx.buildConf.BuildMode != BuildModeExe {
		return false
	}
	if ctx.crossCompile.WasmPostLink.Asyncify {
		return true
	}
	return ctx.crossCompile.WasmProfile == crosscompile.WasmProfileJ32 ||
		ctx.crossCompile.WasmProfile == crosscompile.WasmProfileJ64
}

// baremetalFiberTags reports whether the target/source tag combination is
// one the fiber scheduler backend compiles for: baremetal fiber targets
// (llgo.baremetal.fiber, set by the riscv32-esp and esp32s3 target
// definitions) without nogc.
func baremetalFiberTags(export *crosscompile.Export, conf *Config) bool {
	tags := export.BuildTags
	if slices.Contains(tags, "nogc") || slices.Contains(splitSourcePatchBuildTags(conf.Tags), "nogc") {
		return false
	}
	return slices.Contains(tags, "baremetal") && slices.Contains(tags, "llgo.baremetal.fiber")
}

// needsBaremetalFiberScheduler reports whether the native entry must hand
// package initialization and main.main to the baremetal fiber scheduler
// (runtime.RunMain) instead of running them on the C startup stack. The
// runtime backend compiles only for baremetal RV32 targets with the
// conservative collector; nogc builds keep the legacy entry.
func needsBaremetalFiberScheduler(ctx *context) bool {
	return ctx.buildConf.BuildMode == BuildModeExe && baremetalFiberTags(&ctx.crossCompile, ctx.buildConf)
}

// fiberDefaultGoroutineStackSize injects the target default-stack-size for
// baremetal fiber targets that have no explicit stack size, floored at the
// 2048 bytes the targets configure.
func fiberDefaultGoroutineStackSize(conf *Config, export *crosscompile.Export) uint64 {
	if conf.BuildMode != BuildModeExe || !baremetalFiberTags(export, conf) {
		return 0
	}
	stack := export.DefaultStackSize
	if stack < 2048 {
		stack = 2048
	}
	return stack
}

// validateBaremetalFiber rejects build modes the baremetal fiber scheduler
// cannot serve, mirroring the wasm workers target gate: RunMain owns the
// whole program, so a library on a fiber target has no scheduler contract.
func validateBaremetalFiber(conf *Config, export *crosscompile.Export) error {
	if conf.BuildMode == BuildModeExe || !baremetalFiberTags(export, conf) {
		return nil
	}
	return fmt.Errorf("baremetal fiber targets do not support build mode %s", conf.BuildMode)
}

// genMainModule generates the main entry module for an llgo program.
//
// The module contains argc/argv globals and, for executable build modes,
// the entry function that wires initialization and main. C archive and shared
// library modes also arrange runtime initialization before exported Go code.
func genMainModule(ctx *context, rtPkgPath string, pkg *packages.Package, cfg *genConfig) Package {
	prog := ctx.prog
	mainPkg := prog.NewPackage("", pkg.ID+".main")
	argcVar := mainPkg.NewVarEx("__llgo_argc", prog.Pointer(prog.Int32()))
	argcVar.Init(prog.Zero(prog.Int32()))

	argvValueType := prog.Pointer(prog.CStr())
	argvVar := mainPkg.NewVarEx("__llgo_argv", prog.Pointer(argvValueType))
	argvVar.InitNil()
	// Match Go's islibrary/isarchive linker flags, read by runtime.init.
	// https://github.com/golang/go/blob/go1.27.3/src/cmd/link/internal/ld/lib.go#L805-L819
	islibrary := mainPkg.NewVarEx("runtime.islibrary", prog.Pointer(prog.Bool()))
	islibrary.Init(prog.BoolVal(ctx.buildConf.BuildMode == BuildModeCShared))
	isarchive := mainPkg.NewVarEx("runtime.isarchive", prog.Pointer(prog.Bool()))
	isarchive.Init(prog.BoolVal(ctx.buildConf.BuildMode == BuildModeCArchive))
	mainPkg.Module().NamedGlobal("runtime.islibrary").SetVisibility(llvm.HiddenVisibility)
	mainPkg.Module().NamedGlobal("runtime.isarchive").SetVisibility(llvm.HiddenVisibility)
	if slices.Contains(ctx.crossCompile.BuildTags, embeddedConsoleTag) {
		flag := mainPkg.NewVarEx(embeddedConsoleFlag, prog.Pointer(prog.Bool()))
		flag.Init(prog.BoolVal(ctx.embeddedDirectConsole))
		value := mainPkg.Module().NamedGlobal(embeddedConsoleFlag)
		value.SetGlobalConstant(true)
		value.SetVisibility(llvm.HiddenVisibility)
	}
	funcInfo := cfg.funcInfo
	if needsRuntimeMainFrame(ctx) {
		// The native process entry is the physical frame below runtime.main,
		// which is runtime.goexit in a Go traceback. Keep the required C symbol
		// while giving both generated frames their logical Go names.
		tailRecords := []funcInfoRecord{
			{symbol: runtimeMainSymbol, name: runtimeMainSymbol},
			{symbol: processEntrySymbol, name: runtimeGoexitName},
		}
		funcInfo = append(funcInfo, tailRecords...)
		// Entry sites are emitted after these generated functions have bodies.
		// Keep matching metadata in this module so the generic site emitter can
		// attach the symbol IDs without adding a special PCLN path.
		for _, rec := range tailRecords {
			mainPkg.EmitFuncInfo(rec.symbol, rec.name, "", 0, 0)
		}
	}
	emitFuncInfoTable(ctx, mainPkg, funcInfo, cfg.pcLineInfo)

	exportFile := pkg.ExportFile
	if exportFile == "" {
		exportFile = pkg.PkgPath
	}
	mainAPkg := &aPackage{
		Package: &packages.Package{
			PkgPath:    pkg.PkgPath + ".main",
			ExportFile: exportFile + "-main",
		},
		LPkg: mainPkg,
	}

	runtimeStub := defineWeakNoArgStub(mainPkg, "runtime.init")
	var godebugInit llssa.Function
	if _, ok := cfg.abiSymbols["runtime.godebugDefault"]; ok && cfg.defaultGODEBUG != "" {
		godebugInit = defineDefaultGODEBUGInit(mainPkg, cfg.defaultGODEBUG)
	}
	// TODO(lijie): workaround for syscall patch
	defineWeakNoArgStub(mainPkg, "syscall.init")
	if emscriptenSchedulerProofEnabled(ctx) && !ctx.probeEmscriptenScheduler {
		defineEmscriptenSchedulerMarker(mainPkg)
	}

	var pyInit llssa.Function
	var pyFinalize llssa.Function
	if cfg.pyInit {
		pyInit = declareNoArgFunc(mainPkg, "Py_Initialize")
		pyFinalize = declareNoArgFunc(mainPkg, "Py_Finalize")
	}

	wasmRuntimeScheduler := needsWasmRuntimeScheduler(ctx)
	baremetalFiberScheduler := needsBaremetalFiberScheduler(ctx)
	var gcInit llssa.Function
	if cfg.rtInit {
		gcInit = declareNoArgFunc(mainPkg, rtPkgPath+".InitGC")
	}
	var rtInit llssa.Function
	if cfg.rtInit || wasmRuntimeScheduler || baremetalFiberScheduler {
		rtInit = declareNoArgFunc(mainPkg, rtPkgPath+".init")
	}
	var processExit, stdioFlush llssa.Function
	if ctx.buildConf.Goos == "windows" {
		processExit = declareRuntimeExit(mainPkg, "runtime.exit")
		stdioFlush = mainPkg.NewFunc("fflush", newSignature(
			[]types.Type{types.Typ[types.UnsafePointer]},
			[]types.Type{types.Typ[types.Int32]},
		), llssa.CDecl)
	}

	var abiInit llssa.Function
	if cfg.abiInit != 0 {
		mainPkg.RegisterAbiTypes(cfg.abiTypes)
		abiInit = mainPkg.InitAbiTypesFor("init$abitypes", func(sym *llssa.AbiSymbol) bool {
			if _, ok := cfg.abiSymbols[sym.Name]; !ok {
				return false
			}
			return filterAbiSymbol(cfg.abiInit, sym)
		})
	}

	var pkgPath string
	if pkg.Types != nil && pkg.Types.Name() == "main" {
		pkgPath = "main"
	} else {
		pkgPath = pkg.PkgPath
	}

	mainInit := declareNoArgFunc(mainPkg, pkgPath+".init")
	mainMain := declareNoArgFunc(mainPkg, pkgPath+".main")
	packageInits := make([]llssa.Function, len(cfg.packageInits))
	for i, name := range cfg.packageInits {
		packageInits[i] = declareNoArgFunc(mainPkg, name)
	}
	defineRootInitTask(mainPkg, pkgPath)

	if ctx.buildConf.BuildMode != BuildModeExe {
		initArraySection := ""
		if ctx.buildConf.BuildMode == BuildModeCShared && ctx.buildConf.Goos == "linux" {
			initArraySection = ".init_array"
		}
		inits := []llssa.Function{godebugInit, pyInit, gcInit, rtInit, abiInit, runtimeStub}
		// Windows already enables this during runtime initialization because
		// callbacks in ordinary executables also enter from foreign threads.
		// Other platforms enable it at startup when linked C exports exist.
		if len(cfg.cExports) != 0 && ctx.buildConf.Goos != "windows" {
			inits = append(inits, declareNoArgFunc(
				mainPkg, llssa.PkgRuntime+".EnableForeignThreadRegistration",
			))
		}
		// The C test runner supplies argc/argv before calling the generated
		// test main package's init and main functions.
		if ctx.mode != ModeTest {
			inits = append(inits, packageInits...)
			inits = append(inits, mainInit)
		}
		var ensureInit llssa.Function
		if ctx.buildConf.BuildMode == BuildModeCShared && ctx.buildConf.Goos == "windows" {
			ensureInit = defineWindowsSharedRuntimeInit(mainPkg, ctx.buildConf.Goarch, inits...)
		} else {
			defineLibraryRuntimeInit(
				mainPkg, initArraySection, argcVar, argvVar, argvValueType,
				libraryConstructorReceivesProcessArgs(ctx.buildConf.Goos), inits...,
			)
		}
		defineCExportWrappers(mainPkg, cfg.cExports, ensureInit)
		return mainAPkg
	}

	var callbackInit llssa.Function
	if len(cfg.cExports) != 0 {
		if ctx.buildConf.Goos != "windows" {
			callbackInit = declareNoArgFunc(mainPkg, llssa.PkgRuntime+".EnableForeignThreadRegistration")
		}
		defineCExportWrappers(mainPkg, cfg.cExports, nil)
	}
	var wasmRunMain llssa.Function
	var baremetalRunMain llssa.Function
	var startPCLN llssa.Function
	if ctx.buildConf.PCLNLoad.startsAtEntry() {
		startPCLN = declareNoArgFunc(mainPkg, rtPkgPath+".StartWasmPCLN")
	}
	if wasmRuntimeScheduler {
		defineWasmMainTask(mainPkg, startPCLN, packageInits, mainInit, mainMain)
		startPCLN = nil
		if ctx.probeEmscriptenScheduler {
			wasmRunMain = mainPkg.NewFunc(emscriptenMainDispatch, llssa.NoArgsNoRet, llssa.CDecl)
		} else {
			wasmRunMain = declareNoArgFunc(mainPkg, rtPkgPath+".RunWasmMain")
		}
	}
	if baremetalFiberScheduler {
		defineBaremetalMainTask(mainPkg, startPCLN, packageInits, mainInit, mainMain)
		startPCLN = nil
		baremetalRunMain = declareNoArgFunc(mainPkg, rtPkgPath+".RunMain")
	}
	var coverageExit llssa.Function
	if ctx.buildConf.Coverage != nil {
		// os.Exit runs this hook through os.runtime_beforeExit. Ordinary
		// main returns bypass os.Exit, so the generated entry must flush too,
		// before Windows terminates the process or we leave the local context.
		coverageExit = mainPkg.NewFunc("runtime.runCoverageExitHook",
			newSignature([]types.Type{types.Typ[types.Int]}, nil), llssa.GoDecl)
	}
	entryFn := defineEntryFunction(ctx, mainPkg, argcVar, argvVar, argvValueType, entryFunctions{
		godebugInit:      godebugInit,
		runtimeStub:      runtimeStub,
		mainInit:         mainInit,
		mainMain:         mainMain,
		wasmRunMain:      wasmRunMain,
		baremetalRunMain: baremetalRunMain,
		startPCLN:        startPCLN,
		pyInit:           pyInit,
		pyFinalize:       pyFinalize,
		gcInit:           gcInit,
		rtInit:           rtInit,
		callbackInit:     callbackInit,
		processExit:      processExit,
		stdioFlush:       stdioFlush,
		coverageExit:     coverageExit,
		abiInit:          abiInit,
		packageInits:     packageInits,
	})

	if needStart(ctx) && !ctx.crossCompile.WasmRuntime.RunMainTask {
		defineStart(mainPkg, entryFn, argvValueType)
	}
	emitFuncInfoEntrySites(ctx, mainPkg)

	return mainAPkg
}

func libraryConstructorReceivesProcessArgs(goos string) bool {
	return goos == "linux" || goos == "darwin"
}

// defineLibraryRuntimeInit arranges for the LLGo runtime to be initialized
// before a C program calls an exported Go function. Linux and Darwin c-shared
// and c-archive constructors receive the host process argc/argv; these values
// must be stored before package initialization so os.Args sees them. Linux
// c-shared libraries use .init_array explicitly because the raw LLVM target
// machine lowers llvm.global_ctors to legacy .ctors. Linux c-archive and Darwin
// library modes use LLVM's platform-specific global constructor lowering.
func defineLibraryRuntimeInit(
	pkg llssa.Package, initArraySection string,
	argcVar, argvVar llssa.Global, argvType llssa.Type,
	receivesProcessArgs bool, inits ...llssa.Function,
) {
	const ctorName = "__llgo_runtime_ctor"
	ctorSig := llssa.NoArgsNoRet
	if receivesProcessArgs {
		ctorSig = newSignature(
			[]types.Type{types.Typ[types.Int32], argvType.RawType()},
			nil,
		)
	}
	ctor := pkg.NewFunc(ctorName, ctorSig, llssa.CDecl)
	ctorValue := pkg.Module().NamedFunction(ctorName)
	ctorValue.SetLinkage(llvm.InternalLinkage)
	b := ctor.MakeBody(1)
	if receivesProcessArgs {
		b.Store(argcVar.Expr, ctor.Param(0))
		b.Store(argvVar.Expr, ctor.Param(1))
	}
	for _, init := range inits {
		if init != nil {
			b.Call(init.Expr)
		}
	}
	b.Return()

	mod := pkg.Module()
	if initArraySection != "" {
		initEntry := llvm.AddGlobal(mod, ctorValue.Type(), "__llgo_runtime_ctor_init")
		initEntry.SetInitializer(ctorValue)
		initEntry.SetGlobalConstant(true)
		initEntry.SetSection(initArraySection)
		initEntry.SetVisibility(llvm.HiddenVisibility)
		return
	}
	llvmCtx := mod.Context()
	priority := llvm.ConstInt(llvmCtx.Int32Type(), 65535, false)
	entry := llvmCtx.ConstStruct([]llvm.Value{
		priority,
		ctorValue,
		llvm.ConstNull(ctorValue.Type()),
	}, false)
	init := llvm.ConstArray(entry.Type(), []llvm.Value{entry})
	ctors := llvm.AddGlobal(mod, init.Type(), "llvm.global_ctors")
	ctors.SetInitializer(init)
	ctors.SetLinkage(llvm.AppendingLinkage)
}

// defineWindowsSharedRuntimeInit defers hosted runtime and package
// initialization until a C export is called. Running it from a PE global
// constructor would hold the Windows loader lock while Go loads DLLs or starts
// threads. The generated public wrappers live in this uncached link module and
// call the returned InitOnce-backed guard before entering Go.
func defineWindowsSharedRuntimeInit(pkg llssa.Package, goarch string, inits ...llssa.Function) llssa.Function {
	const (
		initializeName = "__llgo_runtime_initialize"
		ensureName     = "__llgo_runtime_ensure_initialized"
		callbackName   = "__llgo_runtime_init_once_callback"
	)

	initialize := pkg.NewFunc(initializeName, llssa.NoArgsNoRet, llssa.CDecl)
	initializeValue := pkg.Module().NamedFunction(initializeName)
	initializeValue.SetLinkage(llvm.InternalLinkage)
	b := initialize.MakeBody(1)
	for _, init := range inits {
		if init != nil {
			b.Call(init.Expr)
		}
	}
	b.Return()

	mod := pkg.Module()
	llvmCtx := mod.Context()
	voidType := llvmCtx.VoidType()
	ptrType := llvm.PointerType(voidType, 0)
	i32Type := llvmCtx.Int32Type()
	once := llvm.AddGlobal(mod, ptrType, "__llgo_runtime_init_once")
	once.SetInitializer(llvm.ConstNull(ptrType))
	once.SetLinkage(llvm.InternalLinkage)

	callbackType := llvm.FunctionType(i32Type, []llvm.Type{ptrType, ptrType, ptrType}, false)
	callback := llvm.AddFunction(mod, callbackName, callbackType)
	callback.SetLinkage(llvm.InternalLinkage)
	initOnceType := llvm.FunctionType(i32Type, []llvm.Type{ptrType, ptrType, ptrType, ptrType}, false)
	initOnce := llvm.AddFunction(mod, "InitOnceExecuteOnce", initOnceType)
	initOnce.SetDLLStorageClass(llvm.DLLImportStorageClass)
	if goarch == "386" {
		callback.SetFunctionCallConv(llvm.X86StdcallCallConv)
		initOnce.SetFunctionCallConv(llvm.X86StdcallCallConv)
	}

	builder := llvmCtx.NewBuilder()
	defer builder.Dispose()
	callbackBlock := llvmCtx.AddBasicBlock(callback, "entry")
	builder.SetInsertPointAtEnd(callbackBlock)
	builder.CreateCall(llvm.FunctionType(voidType, nil, false), initializeValue, nil, "")
	builder.CreateRet(llvm.ConstInt(i32Type, 1, false))

	ensure := pkg.NewFunc(ensureName, llssa.NoArgsNoRet, llssa.CDecl)
	ensureValue := mod.NamedFunction(ensureName)
	ensureValue.SetVisibility(llvm.HiddenVisibility)
	block := llvmCtx.AddBasicBlock(ensureValue, "entry")
	builder.SetInsertPointAtEnd(block)
	call := builder.CreateCall(initOnceType, initOnce, []llvm.Value{
		once, callback, llvm.ConstNull(ptrType), llvm.ConstNull(ptrType),
	}, "")
	if goarch == "386" {
		call.SetInstructionCallConv(llvm.X86StdcallCallConv)
	}
	builder.CreateRetVoid()
	return ensure
}

func defineCExportWrappers(pkg llssa.Package, exports []cExport, ensureInit llssa.Function) {
	if len(exports) == 0 {
		return
	}
	enterForeignThread := pkg.NewFunc(
		llssa.PkgRuntime+".EnterForeignThread",
		newSignature(nil, []types.Type{types.Typ[types.Bool]}), llssa.GoDecl,
	)
	exitForeignThread := pkg.NewFunc(
		llssa.PkgRuntime+".ExitForeignThread",
		newSignature([]types.Type{types.Typ[types.Bool]}, nil), llssa.GoDecl,
	)
	for _, export := range exports {
		implementation := pkg.NewFunc(export.goName, export.sig, llssa.GoDecl)
		wrapperBackground := llssa.GoDecl
		if target := pkg.Prog.Target(); target != nil && target.GOARCH == "wasm" && target.WasmProfile != "" {
			// Go's wasm32 uintptr is 64-bit, while C size_t and uintptr_t at
			// a Memory32 entry are 32-bit. Keep the implementation on the Go
			// ABI and adapt widths at the externally visible wrapper.
			wrapperBackground = llssa.CDecl
		}
		wrapper := pkg.NewFunc(export.cName, export.sig, wrapperBackground)
		b := wrapper.MakeBody(1)
		if ensureInit != nil {
			b.Call(ensureInit.Expr)
		}
		registered := b.Call(enterForeignThread.Expr)
		args := make([]llssa.Expr, export.sig.Params().Len())
		for i := range args {
			args[i] = wrapper.Param(i)
		}
		result := b.Call(implementation.Expr, args...)
		b.Call(exitForeignThread.Expr, registered)
		if export.sig.Results().Len() == 0 {
			b.Return()
		} else {
			b.Return(result)
		}
	}
}

func filterAbiSymbol(abiInit int, sym *llssa.AbiSymbol) bool {
	switch sym.Raw.(type) {
	case *types.Array:
		if abiInit&llssa.ReflectArrayOf != 0 {
			return true
		}
	case *types.Chan:
		if abiInit&llssa.ReflectChanOf != 0 {
			return true
		}
	case *types.Signature:
		if abiInit&llssa.ReflectFuncOf != 0 {
			return true
		}
		if abiInit&llssa.ReflectMethodMask != 0 {
			return true
		}
	case *types.Map:
		if abiInit&llssa.ReflectMapOf != 0 {
			return true
		}
	case *types.Pointer:
		if abiInit&llssa.ReflectPointerTo != 0 {
			return true
		}
	case *types.Slice:
		if abiInit&llssa.ReflectSliceOf != 0 {
			return true
		}
	case *types.Struct:
		if abiInit&llssa.ReflectStructOf != 0 {
			return true
		}
	}
	return false
}

type entryFunctions struct {
	godebugInit      llssa.Function
	runtimeStub      llssa.Function
	mainInit         llssa.Function
	mainMain         llssa.Function
	wasmRunMain      llssa.Function
	baremetalRunMain llssa.Function
	startPCLN        llssa.Function
	pyInit           llssa.Function
	pyFinalize       llssa.Function
	gcInit           llssa.Function
	rtInit           llssa.Function
	callbackInit     llssa.Function
	processExit      llssa.Function
	stdioFlush       llssa.Function
	coverageExit     llssa.Function
	abiInit          llssa.Function
	packageInits     []llssa.Function
}

// defineEntryFunction creates the program's entry function. The name is
// "main" for standard targets or a hidden libc entry for WASM commands.
//
// Controlled-thread Linux amd64/arm64 executables first enable the ownership
// protocol and configure the collector, before any runtime/context allocation.
// The entry records argc/argv when provided and manages the local context and
// stdio buffering. Native PCLN builds run the common startup sequence through
// runtime.main; other builds run it inline. That sequence initializes Python,
// the runtime stub/package, ABI types, and packages, calls main.main, and then
// finalizes Python. The entry leaves the local context and returns 0.
func defineEntryFunction(ctx *context, pkg llssa.Package, argcVar, argvVar llssa.Global, argvType llssa.Type, fns entryFunctions) llssa.Function {
	prog := pkg.Prog
	entryName := processEntrySymbol
	sig := newEntrySignature(argvType.RawType())
	// Use libc's zero-argument entry only when the program cannot observe
	// argv. Heap reservation is still handled by the runtime-free proof.
	omitArgs := ctx.wasiOmitArgs || useMinimalWASIStartup(ctx)
	if omitArgs {
		entryName = "__main_void"
		sig = newSignature(nil, []types.Type{types.Typ[types.Int32]})
	} else if isWasmTarget(ctx.buildConf.Goos) &&
		(!needStart(ctx) || ctx.crossCompile.WasmRuntime.RunMainTask) {
		entryName = "__main_argc_argv"
	}
	fn := pkg.NewFunc(entryName, sig, llssa.CDecl)
	fnVal := pkg.Module().NamedFunction(entryName)
	if entryName != processEntrySymbol {
		fnVal.SetVisibility(llvm.HiddenVisibility)
		fnVal.SetUnnamedAddr(true)
	}
	b := fn.MakeBody(1)
	tags := splitSourcePatchBuildTags(ctx.buildConf.Tags)
	// Opt-in is a closed-thread-set contract, not a deduction from build mode.
	// Configure the collector before even the first runtime/context allocation.
	if ctx.buildConf.BuildMode == BuildModeExe && ctx.buildConf.Goos == "linux" &&
		(ctx.buildConf.Goarch == "amd64" || ctx.buildConf.Goarch == "arm64") &&
		slices.Contains(tags, "llgo.allthreads") {
		setup := pkg.NewFunc("llgo_allthreads_enable_controlled", newSignature(
			[]types.Type{types.Typ[types.Int32]}, nil), llssa.CDecl)
		gc := uint64(1)
		if slices.Contains(tags, "nogc") {
			gc = 0
		}
		b.Call(setup.Expr, prog.IntVal(gc, prog.Int32()))
	}
	var localCtx, previousLocalCtx llssa.Expr
	// The single-worker runtime itself uses owner-local state even when the
	// user program has no TLS/GLS declarations. Root that state on the host
	// entry stack before runtime.init and keep it installed while logical Go
	// stacks are dispatched by RunWasmMain.
	// baremetalRunMain is deliberately absent here: baremetal keeps its
	// bootstrap local-context global (local_context_baremetal.go), which the
	// fiber scheduler shares across Gs; entering another local context would
	// shadow it for no benefit.
	hasLocalContext := !ctx.wasmRuntimeFree && (prog.NeedsLocalContext() || fns.wasmRunMain != nil)
	if hasLocalContext {
		localCtx, previousLocalCtx = b.EnterLocalContext()
	}
	if !omitArgs {
		b.Store(argcVar.Expr, fn.Param(0))
		b.Store(argvVar.Expr, fn.Param(1))
	}
	if IsStdioNobuf() {
		emitStdioNobuf(b, pkg, ctx.buildConf.Goos)
	}
	if needsRuntimeMainFrame(ctx) {
		runtimeMain := defineRuntimeMainFunction(pkg, fns)
		b.Call(runtimeMain.Expr)
	} else {
		emitRuntimeMainBody(b, fns)
	}
	if hasLocalContext {
		b.LeaveLocalContext(localCtx, previousLocalCtx)
	}
	b.Return(prog.IntVal(0, prog.Int32()))
	return fn
}

// defineRuntimeMainFunction gives native executables the same logical tail as
// gc: user code is called by runtime.main, while the C entry below it is named
// runtime.goexit in funcinfo metadata. The wrapper is a startup-only call.
func defineRuntimeMainFunction(pkg llssa.Package, fns entryFunctions) llssa.Function {
	fn := pkg.NewFunc(runtimeMainSymbol, llssa.NoArgsNoRet, llssa.GoDecl)
	fn.Inline(llssa.NoInline)
	fn.DisableTailCalls()
	b := fn.MakeBody(1)
	emitRuntimeMainBody(b, fns)
	b.Return()
	return fn
}

func emitRuntimeMainBody(b llssa.Builder, fns entryFunctions) {
	if fns.godebugInit != nil {
		b.Call(fns.godebugInit.Expr)
	}
	if fns.pyInit != nil {
		b.Call(fns.pyInit.Expr)
	}
	if fns.gcInit != nil {
		b.Call(fns.gcInit.Expr)
	}
	if fns.rtInit != nil {
		b.Call(fns.rtInit.Expr)
	}
	if fns.callbackInit != nil {
		b.Call(fns.callbackInit.Expr)
	}
	if fns.abiInit != nil {
		b.Call(fns.abiInit.Expr)
	}
	b.Call(fns.runtimeStub.Expr)
	if fns.startPCLN != nil {
		b.Call(fns.startPCLN.Expr)
	}
	if fns.wasmRunMain != nil {
		b.Call(fns.wasmRunMain.Expr)
	} else if fns.baremetalRunMain != nil {
		b.Call(fns.baremetalRunMain.Expr)
	} else {
		for _, init := range fns.packageInits {
			b.Call(init.Expr)
		}
		b.Call(fns.mainInit.Expr)
		b.Call(fns.mainMain.Expr)
	}
	if fns.pyFinalize != nil {
		b.Call(fns.pyFinalize.Expr)
	}
	if fns.coverageExit != nil {
		b.Call(fns.coverageExit.Expr, b.Prog.IntVal(0, b.Prog.Int()))
	}
	if fns.processExit != nil {
		// Preserve normal C-main stdio flushing before immediate Go termination.
		// Flush while the other threads can still release their stream locks;
		// DLL_PROCESS_DETACH after killing them cannot safely do that cleanup.
		b.Call(fns.stdioFlush.Expr, b.Prog.Nil(b.Prog.VoidPtr()))
		b.Call(fns.processExit.Expr, b.Prog.IntVal(0, b.Prog.Int32()))
	}
}

// This uncached entry initializer runs before runtime and package init, so
// internal/godebug's first update already observes the executable's defaults.
func defineDefaultGODEBUGInit(pkg llssa.Package, defaults string) llssa.Function {
	prog := pkg.Prog
	global := pkg.NewVarEx("runtime.godebugDefault", prog.Pointer(prog.String()))
	// The entry bypasses source-module optimization, which normally names
	// anonymous literals before ThinLTO summary emission. Give these bytes
	// an explicit local name so ThinLTO can rename and import them safely.
	array := prog.Type(types.NewArray(types.Typ[types.Byte], int64(len(defaults))), llssa.GoDecl)
	data := pkg.NewVarEx("__llgo_godebug_data", prog.Pointer(array))
	data.Init(prog.ConstByteArray(array, []byte(defaults)))
	dataValue := pkg.Module().NamedGlobal("__llgo_godebug_data")
	dataValue.SetLinkage(llvm.PrivateLinkage)
	dataValue.SetGlobalConstant(true)
	dataValue.SetUnnamedAddr(true)
	value := prog.ConstStruct(prog.String(), []llssa.Expr{data.Expr, prog.IntVal(uint64(len(defaults)), prog.Uintptr())})
	fn := pkg.NewFunc("__llgo_godebug_init", llssa.NoArgsNoRet, llssa.GoDecl)
	fnValue := pkg.Module().NamedFunction("__llgo_godebug_init")
	fnValue.SetLinkage(llvm.InternalLinkage)
	b := fn.MakeBody(1)
	b.Store(global.Expr, value)
	b.Return()
	return fn
}

func defineWasmMainTask(pkg llssa.Package, startPCLN llssa.Function, packageInits []llssa.Function, mainInit, mainMain llssa.Function) {
	prog := pkg.Prog
	sig := newSignature(
		[]types.Type{types.Typ[types.UnsafePointer]},
		[]types.Type{types.Typ[types.UnsafePointer]},
	)
	fn := pkg.NewFunc(wasmMainTaskSymbol, sig, llssa.CDecl)
	fnVal := pkg.Module().NamedFunction(wasmMainTaskSymbol)
	fnVal.SetVisibility(llvm.HiddenVisibility)
	b := fn.MakeBody(1)
	if startPCLN != nil {
		b.Call(startPCLN.Expr)
	}
	for _, init := range packageInits {
		b.Call(init.Expr)
	}
	b.Call(mainInit.Expr)
	b.Call(mainMain.Expr)
	b.Return(prog.Nil(prog.VoidPtr()))
}

// defineBaremetalMainTask mirrors defineWasmMainTask: the generated task runs
// the startup sequence on the main G's fiber, called through the runtime's
// linknamed baremetalMainTask.
func defineBaremetalMainTask(pkg llssa.Package, startPCLN llssa.Function, packageInits []llssa.Function, mainInit, mainMain llssa.Function) {
	prog := pkg.Prog
	sig := newSignature(
		[]types.Type{types.Typ[types.UnsafePointer]},
		[]types.Type{types.Typ[types.UnsafePointer]},
	)
	fn := pkg.NewFunc("__llgo_baremetal_main", sig, llssa.CDecl)
	fnVal := pkg.Module().NamedFunction("__llgo_baremetal_main")
	fnVal.SetVisibility(llvm.HiddenVisibility)
	b := fn.MakeBody(1)
	if startPCLN != nil {
		b.Call(startPCLN.Expr)
	}
	for _, init := range packageInits {
		b.Call(init.Expr)
	}
	b.Call(mainInit.Expr)
	b.Call(mainMain.Expr)
	b.Return(prog.Nil(prog.VoidPtr()))
}

func defineStart(pkg llssa.Package, entry llssa.Function, argvType llssa.Type) {
	fn := pkg.NewFunc("_start", llssa.NoArgsNoRet, llssa.CDecl)
	pkg.Module().NamedFunction("_start").SetLinkage(llvm.WeakAnyLinkage)
	b := fn.MakeBody(1)
	prog := pkg.Prog
	b.Call(entry.Expr, prog.IntVal(0, prog.Int32()), prog.Nil(argvType))
	b.Return()
}

func declareNoArgFunc(pkg llssa.Package, name string) llssa.Function {
	return pkg.NewFunc(name, llssa.NoArgsNoRet, llssa.CDecl)
}

func declareRuntimeExit(pkg llssa.Package, name string) llssa.Function {
	sig := newSignature([]types.Type{types.Typ[types.Int32]}, nil)
	return pkg.NewFunc(name, sig, llssa.GoDecl)
}

// defineRootInitTask exposes the header of the compiler-generated Go init task.
// LLGo runs package initialization through guarded package init functions, so
// there are no runtime-dispatched function entries in this compatibility task.
func defineRootInitTask(pkg llssa.Package, pkgPath string) {
	prog := pkg.Prog
	taskType := prog.Struct(prog.Uint32(), prog.Uint32())
	pkg.NewVarEx(pkgPath+"..inittask", prog.Pointer(taskType)).InitNil()
}

func defineWeakNoArgStub(pkg llssa.Package, name string) llssa.Function {
	fn := pkg.NewFunc(name, llssa.NoArgsNoRet, llssa.CDecl)
	pkg.Module().NamedFunction(name).SetLinkage(llvm.WeakAnyLinkage)
	b := fn.MakeBody(1)
	b.Return()
	return fn
}

const (
	// The Universal CRT assigns _IONBF a different value from the Unix
	// runtimes. Passing the Unix value invokes UCRT's invalid-parameter
	// handler instead of disabling buffering.
	ioNoBufUnix    = 2
	ioNoBufWindows = 4
)

// emitStdioNobuf generates code to disable buffering on stdout and stderr
// when the LLGO_STDIO_NOBUF environment variable is set. Darwin exposes
// pointer globals with alternate names, while the Universal CRT exposes
// standard streams only through __acrt_iob_func.
func emitStdioNobuf(b llssa.Builder, pkg llssa.Package, goos string) {
	prog := pkg.Prog
	streamType := prog.VoidPtr()
	streamPtrType := prog.Pointer(streamType)

	var stdoutPtr, stderrPtr llssa.Expr
	if goos == "windows" {
		indexType := prog.Uint32()
		iob := declareAcrtIobFunc(pkg, streamPtrType, indexType)
		stdoutPtr = b.Call(iob.Expr, prog.IntVal(1, indexType))
		stderrPtr = b.Call(iob.Expr, prog.IntVal(2, indexType))
	} else {
		stdoutName := "stdout"
		stderrName := "stderr"
		if goos == "darwin" {
			stdoutName = "__stdoutp"
			stderrName = "__stderrp"
		}
		stdout := declareExternalPtrGlobal(pkg, stdoutName, streamPtrType)
		stderr := declareExternalPtrGlobal(pkg, stderrName, streamPtrType)
		stdoutPtr = b.Load(stdout)
		stderrPtr = b.Load(stderr)
	}
	sizeType := prog.Uintptr()
	setvbuf := declareSetvbuf(pkg, streamPtrType, prog.CStr(), prog.Int32(), sizeType)

	noBufModeValue := uint64(ioNoBufUnix)
	if goos == "windows" {
		noBufModeValue = ioNoBufWindows
	}
	noBufMode := prog.IntVal(noBufModeValue, prog.Int32())
	zeroSize := prog.Zero(sizeType)
	nullBuf := prog.Nil(prog.CStr())

	b.Call(setvbuf.Expr, stdoutPtr, nullBuf, noBufMode, zeroSize)
	b.Call(setvbuf.Expr, stderrPtr, nullBuf, noBufMode, zeroSize)
}

func declareAcrtIobFunc(pkg llssa.Package, streamPtrType, indexType llssa.Type) llssa.Function {
	sig := newSignature(
		[]types.Type{indexType.RawType()},
		[]types.Type{streamPtrType.RawType()},
	)
	return pkg.NewFunc("__acrt_iob_func", sig, llssa.CDecl)
}

func declareExternalPtrGlobal(pkg llssa.Package, name string, valueType llssa.Type) llssa.Expr {
	global := pkg.NewVarEx(name, valueType)
	pkg.Module().NamedGlobal(name).SetLinkage(llvm.ExternalLinkage)
	return global.Expr
}

func declareSetvbuf(pkg llssa.Package, streamPtrType, bufPtrType, intType, sizeType llssa.Type) llssa.Function {
	sig := newSignature(
		[]types.Type{
			streamPtrType.RawType(),
			bufPtrType.RawType(),
			intType.RawType(),
			sizeType.RawType(),
		},
		[]types.Type{intType.RawType()},
	)
	return pkg.NewFunc("setvbuf", sig, llssa.CDecl)
}

func tupleOf(tys ...types.Type) *types.Tuple {
	if len(tys) == 0 {
		return types.NewTuple()
	}
	vars := make([]*types.Var, len(tys))
	for i, t := range tys {
		vars[i] = types.NewParam(token.NoPos, nil, "", t)
	}
	return types.NewTuple(vars...)
}

func newSignature(params []types.Type, results []types.Type) *types.Signature {
	return types.NewSignatureType(nil, nil, nil, tupleOf(params...), tupleOf(results...), false)
}

func newEntrySignature(argvType types.Type) *types.Signature {
	return newSignature(
		[]types.Type{types.Typ[types.Int32], argvType},
		[]types.Type{types.Typ[types.Int32]},
	)
}
