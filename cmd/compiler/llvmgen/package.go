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

package llvmgen

import (
	"crypto/sha256"
	"fmt"
	"github.com/xgo-dev/llgo/types"
	"go/token"
	"log"
	"maps"
	"runtime"
	"strconv"

	"github.com/xgo-dev/llgo/cmd/compiler/env"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen/abi"
	"github.com/xgo-dev/llgo/cmd/compiler/meta"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types/typeutil"
	"github.com/xgo-dev/llvm"
)

const (
	PkgPython  = "github.com/goplus/lib/py"
	PkgRuntime = env.LLGoRuntimePkg + "/internal/runtime"
)

// -----------------------------------------------------------------------------

type dbgFlags = int

const (
	DbgFlagInstruction dbgFlags = 1 << iota

	DbgFlagAll = DbgFlagInstruction
)

var (
	debugInstr bool
)

// SetDebug sets debug flags.
func SetDebug(dbgFlags dbgFlags) {
	debugInstr = (dbgFlags & DbgFlagInstruction) != 0
}

func dbgInstrf(format string, args ...any) {
	if debugInstr {
		log.Printf(format, args...)
	}
}

func dbgInstrln(args ...any) {
	if debugInstr {
		log.Println(args...)
	}
}

// -----------------------------------------------------------------------------

// InitFlags is a set of flags for initializing the LLVM library.
type InitFlags int

const (
	InitNativeTarget InitFlags = 1 << iota
	InitAllTargets
	InitAllTargetInfos
	InitAllTargetMCs

	InitNativeAsmPrinter
	InitAllAsmPrinters

	InitAllAsmParsers

	InitNative = InitNativeTarget | InitNativeAsmPrinter
	InitAll    = InitAllTargets | InitAllAsmParsers | InitAllAsmPrinters | InitAllTargetInfos | InitAllTargetMCs
)

// Initialize initializes the LLVM library.
func Initialize(flags InitFlags) {
	if flags&InitAllTargetInfos != 0 {
		llvm.InitializeAllTargetInfos()
	}
	if flags&InitAllTargets != 0 {
		llvm.InitializeAllTargets()
	}
	if flags&InitAllTargetMCs != 0 {
		llvm.InitializeAllTargetMCs()
	}
	if flags&InitAllAsmParsers != 0 {
		llvm.InitializeAllAsmParsers()
	}
	if flags&InitAllAsmPrinters != 0 {
		llvm.InitializeAllAsmPrinters()
	}
	if flags&InitNativeTarget != 0 {
		llvm.InitializeNativeTarget()
	}
	if flags&InitNativeAsmPrinter != 0 {
		llvm.InitializeNativeAsmPrinter()
	}
}

// -----------------------------------------------------------------------------

type aProgram struct {
	ctx      llvm.Context
	funcPtrs map[types.Type]Type
	closures map[*types.Signature]Type
	typs     typeutil.Map // rawType -> Type

	patchType func(types.Type) types.Type

	compileMethods func(Package, types.Type)

	rt    *types.Package
	rtget func() *types.Package

	py    *types.Package
	pyget func() *types.Package

	target  *Target
	td      llvm.TargetData
	tm      llvm.TargetMachine
	named   map[string]Type
	fnnamed map[string]int
	// structLayouts holds target-specific LLVM representation metadata by Go
	// semantic type. LLVM structurally uniques anonymous struct types, so an
	// LLVM type is not a safe identity for this metadata.
	structLayouts    typeutil.Map
	hasStructLayouts bool
	// Canonical types and their native slot-width views map to the same view.
	nativeStorage map[Type]Type
	nativeViews   map[nativeViewKey]Type
	nativeCC      map[Type]CallConv
	goWordSize    int
	typeCtx       *types.Context
	typeSizes     types.Sizes
	// Resolve the physical C ABI once, outside declaration/call lowering.
	nativeIntegerExt types.NativeIntExt

	intType     llvm.Type
	int1Type    llvm.Type
	int8Type    llvm.Type
	int16Type   llvm.Type
	int32Type   llvm.Type
	int64Type   llvm.Type
	voidType    llvm.Type
	voidPtrTy   llvm.Type
	closureType llvm.Type
	// Eight-byte in-memory Go pointer slot used when Core Wasm addresses are
	// 32-bit. Pointer expressions themselves remain native wasm addresses.
	widePtrStorageTy llvm.Type

	c64Type  llvm.Type
	c128Type llvm.Type

	rtStringTy llvm.Type
	rtEfaceTy  llvm.Type
	rtIfaceTy  llvm.Type
	rtSliceTy  llvm.Type
	rtMapTy    llvm.Type
	rtChanTy   llvm.Type

	anyTy     Type
	voidTy    Type
	voidPtr   Type
	voidPPtr  Type
	boolTy    Type
	cstrTy    Type
	cintTy    Type
	cintPtr   Type
	stringTy  Type
	uintptrTy Type
	intTy     Type
	uintTy    Type
	f64Ty     Type
	f32Ty     Type
	c128Ty    Type
	c64Ty     Type
	byteTy    Type
	i32Ty     Type
	u32Ty     Type
	i64Ty     Type
	u64Ty     Type
	u16Ty     Type

	pyObjPtr  Type
	pyObjPPtr Type

	abiTy    Type
	abiTyPtr Type
	deferTy  Type
	deferPtr Type

	pyImpTy      *types.Signature
	pyNewList    *types.Signature
	pyListSetI   *types.Signature
	pyNewTuple   *types.Signature
	pyTupleSetI  *types.Signature
	floatFromDbl *types.Signature
	callNoArgs   *types.Signature
	callOneArg   *types.Signature
	callFOArgs   *types.Signature
	loadPyModS   *types.Signature
	getAttrStr   *types.Signature
	pyUniStr     *types.Signature

	pyBoolFromInt32       *types.Signature
	pyLongFromInt64       *types.Signature
	pyLongFromUint64      *types.Signature
	pyUniFromStrAndSize   *types.Signature
	pyComplexFromDbs      *types.Signature
	pyBytesFromStrAndSize *types.Signature

	mallocTy       *types.Signature
	freeTy         *types.Signature
	memsetInlineTy *types.Signature
	stackSaveTy    *types.Signature
	stackRestoreTy *types.Signature

	routineTy *types.Signature
	setjmpTy  *types.Signature
	longjmpTy *types.Signature

	printfTy *types.Signature

	paramObjPtr_  *types.Var
	packageSyntax *packageSyntaxData
	localities    *localityInfos
	abiSymbol     map[string]*AbiSymbol // abi symbol name => AbiSymbol

	ptrSize int

	abi abi.Builder

	is32Bits bool
	disposed bool

	enableGoGlobalDCE     bool
	enableDeadcodeDrop    bool
	enableGCRoots         bool
	logicalGoroutineLocal bool
	threadLocalGCRoots    bool
	enableSafepoints      bool
	disableBoundsChecks   bool
	pthreadStackSize      uint64
	enableLTOPluginMarker bool

	enableFuncInfoMetadata bool
	enableFuncInfoSites    bool
	debugInfoOptimized     bool
	emitCodeViewDebugInfo  bool
}

type AbiSymbol struct {
	Name       string
	PkgPath    string
	Raw        types.Type
	PublicFunc bool
	Typ        Type
	MSet       *types.MethodSet
}

// AbiTypeInfo is the LLVM-free identity needed to declare one runtime type
// descriptor in another Program.
type AbiTypeInfo struct {
	Name       string
	Raw        types.Type
	PublicFunc bool
}

// A Program presents a program.
type Program = *aProgram

// Dispose releases the LLVM resources owned by the program: the context
// (and with it every module built in it), the target machine and the
// target data. The Program and everything created from it must not be
// used afterwards. In-process drivers that compile many packages
// sequentially (llgen goldens, the cltest run harness) call this between
// compiles; without it each compile's C++-side memory lives until the
// process exits.
func (p Program) Dispose() {
	if p == nil || p.disposed {
		return
	}
	p.disposed = true
	p.tm.Dispose()
	p.td.Dispose()
	p.ctx.Dispose()
}

// NewProgram creates a new program.
func NewProgram(tgt *Target) Program {
	return newProgram(tgt, nil)
}

func newProgram(tgt *Target, sharedTypeCtx *types.Context) Program {
	if tgt == nil {
		tgt = &Target{
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
		}
	}
	ctx := llvm.NewContext()
	td, tm := tgt.targetInfo()
	packageSyntax := newPackageSyntaxData()
	ptrSize := td.PointerSize()
	goWordSize := ptrSize
	if tgt.effectiveGOARCH() == "wasm" && tgt.WasmProfile != "" {
		goWordSize = 8
	}
	spec := target.ResolveSpec(target.Spec{
		GOOS:         tgt.effectiveGOOS(),
		GOARCH:       tgt.effectiveGOARCH(),
		GO386:        tgt.GO386,
		GOAMD64:      tgt.GOAMD64,
		GOARM:        tgt.GOARM,
		GOARM64:      tgt.GOARM64,
		Name:         tgt.Target,
		LLVMTarget:   tgt.LLVMTarget,
		WasmProfile:  tgt.WasmProfile,
		WasmProvider: tgt.WasmProvider,
	})
	spec.PtrSize = ptrSize
	spec.WordSize = goWordSize
	if spec.WordSize > 0 && spec.MaxAlign > spec.WordSize {
		spec.MaxAlign = spec.WordSize
	}
	prog := &aProgram{
		ctx:      ctx,
		funcPtrs: make(map[types.Type]Type),
		closures: make(map[*types.Signature]Type),
		target:   tgt, td: td, tm: tm,
		ptrSize: ptrSize, goWordSize: goWordSize,
		named: make(map[string]Type), fnnamed: make(map[string]int),
		packageSyntax: packageSyntax, localities: newLocalityInfos(),
		abiSymbol:          make(map[string]*AbiSymbol),
		debugInfoOptimized: tgt.effectiveOptLevel() != optlevel.O0,
		nativeIntegerExt:   types.NativeIntExtForSpec(spec),
	}
	if prog.usesWideGoStorage() {
		prog.nativeStorage = make(map[Type]Type)
	}
	if sharedTypeCtx != nil {
		prog.typeCtx = sharedTypeCtx
	} else {
		var simdAlignments [3]int64
		for i, lanes := range []int{16, 32, 64} {
			simdAlignments[i] = int64(td.ABITypeAlignment(llvm.VectorType(ctx.Int8Type(), lanes)))
			// Clang caps fixed-length AArch64 C vector alignment at 128 bits,
			// even when LLVM's raw wide-vector type has a larger ABI alignment.
			if tgt.effectiveGOARCH() == "arm64" {
				simdAlignments[i] = min(simdAlignments[i], 16)
			}
		}
		// Freeze scalar host layouts before concurrent source type checking.
		var hostBasicLayouts [types.UnsafePointer + 1]types.LayoutPair
		for kind := types.Bool; kind <= types.UnsafePointer; kind++ {
			if kind == types.String {
				continue
			}
			raw := types.Typ[kind]
			ll := prog.nativeStorageLLVMType(raw, prog.toType(raw).ll)
			hostBasicLayouts[kind] = types.LayoutPair{Size: int64(td.TypeAllocSize(ll)), Align: int64(td.ABITypeAlignment(ll))}
		}
		prog.typeCtx = types.NewContextWithConfig(types.ContextConfig{
			Spec:             spec,
			HostBasicLayouts: hostBasicLayouts,
			SIMDAlignments:   simdAlignments,
		})
	}
	prog.typeSizes = prog.typeCtx
	prog.is32Bits = prog.GoWordSize() == 4
	prog.abi.Init(uintptr(prog.GoWordSize()), (*goProgram)(prog))
	prog.abi.NativeFuncAliasABI = prog.nativeFuncAliasABI
	prog.abi.NativeFuncType = prog.isNativeFuncType
	return prog
}

// TypeContext returns the canonical target-configured *types.Context shared by
// this Program across type checking, layout, and ABI generation.
func (p Program) TypeContext() *types.Context {
	return p.typeCtx
}

// NewBackendProgram creates a Program with fresh LLVM-owned state and the same
// build configuration as p. Go-side package syntax, type context, and locality
// metadata are shared directly; callers must finish preparing them before
// backend Programs are created and use them read-only afterwards.
func (p Program) NewBackendProgram() Program {
	var target *Target
	if p.target != nil {
		targetCopy := *p.target
		target = &targetCopy
	}
	backend := newProgram(target, p.typeCtx)
	backend.rt, backend.rtget = p.rt, p.rtget
	backend.py, backend.pyget = p.py, p.pyget
	backend.packageSyntax = p.packageSyntax
	backend.localities = p.localities
	backend.enableGoGlobalDCE = p.enableGoGlobalDCE
	backend.enableDeadcodeDrop = p.enableDeadcodeDrop
	backend.enableGCRoots = p.enableGCRoots
	backend.logicalGoroutineLocal = p.logicalGoroutineLocal
	backend.threadLocalGCRoots = p.threadLocalGCRoots
	backend.enableSafepoints = p.enableSafepoints
	backend.disableBoundsChecks = p.disableBoundsChecks
	backend.pthreadStackSize = p.pthreadStackSize
	backend.enableLTOPluginMarker = p.enableLTOPluginMarker
	backend.enableFuncInfoMetadata = p.enableFuncInfoMetadata
	backend.enableFuncInfoSites = p.enableFuncInfoSites
	backend.debugInfoOptimized = p.debugInfoOptimized
	backend.emitCodeViewDebugInfo = p.emitCodeViewDebugInfo
	return backend
}

func (p Program) Target() *Target {
	return p.target
}

func (p Program) TargetData() llvm.TargetData {
	return p.td
}

func (p Program) TargetMachine() llvm.TargetMachine {
	return p.tm
}

func (p Program) DataLayout() string {
	return p.td.String()
}

func (p Program) SetPatch(patchType func(types.Type) types.Type) {
	p.patchType = patchType
}

func (p Program) patch(typ types.Type) types.Type {
	if p.patchType != nil {
		return p.patchType(typ)
	}
	return typ
}

func (p Program) SetCompileMethods(check func(Package, types.Type)) {
	p.compileMethods = check
}

func (p Program) EnableGoGlobalDCE(enable bool) {
	p.enableGoGlobalDCE = enable
}

func (p Program) EnableDeadcodeDrop(enable bool) {
	p.enableDeadcodeDrop = enable
}

func (p Program) DeadcodeDropEnabled() bool {
	return p.enableDeadcodeDrop
}

// useRuntimeStaticItab reports whether T2I can use a compiler-emitted itab as
// the live vtable. LTO and deadcode-drop keep Fun[] from pinning unused methods.
func (p Program) useRuntimeStaticItab() bool {
	return !p.enableLTOPluginMarker && !p.enableDeadcodeDrop
}

// DisableBoundsChecks controls index, slice, and slice-to-array conversion
// bounds checks. Other dynamic validity checks, including nil pointer and
// unsafe builtin checks, are not affected.
func (p Program) DisableBoundsChecks(disable bool) {
	p.disableBoundsChecks = disable
}

// SetPthreadStackSize configures the runtime module's goroutine stack size.
// Goroutine call sites do not embed this value.
func (p Program) SetPthreadStackSize(size uint64) {
	p.pthreadStackSize = size
}

func (p Program) EnableLTOPluginMarkers(enable bool) {
	p.enableLTOPluginMarker = enable
}

// SetDebugInfoOptimized records whether DWARF should mark generated code as
// optimized. It never selects compiler passes.
func (p Program) SetDebugInfoOptimized(enable bool) {
	p.debugInfoOptimized = enable
}

// EnableCodeViewDebugInfo asks LLVM to lower the existing source metadata to
// CodeView in addition to DWARF. The final COFF link may then merge CodeView
// records into a PDB without removing the DWARF used by LLDB and tracebacks.
func (p Program) EnableCodeViewDebugInfo(enable bool) {
	p.emitCodeViewDebugInfo = enable
}

// DebugInfoOptimized reports whether generated debug information is marked as
// optimized for this program.
func (p Program) DebugInfoOptimized() bool {
	return p.debugInfoOptimized
}

func (p Program) SetNoInterfaceMethod(fullName string) {
	p.packageSyntax.mu.Lock()
	p.packageSyntax.noInterface[fullName] = none{}
	p.packageSyntax.mu.Unlock()
}

func (p Program) isNoInterfaceMethod(fn *types.Func) bool {
	if fn == nil {
		return false
	}
	if fn.NoInterface() {
		return true
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	p.packageSyntax.mu.RLock()
	_, ok = p.packageSyntax.noInterface[FuncName(fn.Pkg(), fn.Name(), sig.Recv(), true)]
	p.packageSyntax.mu.RUnlock()
	return ok
}

// SetRuntime sets the runtime.
// Its type can be *types.Package or func() *types.Package.
func (p Program) SetRuntime(runtime any) {
	switch v := runtime.(type) {
	case *types.Package:
		p.rt = v
	case func() *types.Package:
		p.rtget = v
	}
}

// RuntimePkg returns the configured runtime *types.Package, if already set.
func (p Program) RuntimePkg() *types.Package {
	if p == nil {
		return nil
	}
	return p.rt
}

// SetTypeCallConv sets the default calling convention for the named type, controlling
// how that type (and functions using it) are lowered.
// For a programmatically constructed native struct, supply its original fields
// so types.Sizes.Offsetsof can identify the enclosing layout without a named
// type or source positions. Source loaders instead call SetNativeStructFields
// before type checking. Synthetic structs must not reuse registered fields.
func (p Program) SetTypeCallConv(typFullName string, cc CallConv, fields ...*types.Var) {
	llCC, _ := toLLCallConv(cc)
	p.typeCtx.SetTypeCallConv(typFullName, llCC)
	if isNativeCallConv(cc) && len(fields) != 0 {
		p.typeCtx.MarkNativeField(fields[0])
	}
}

// SetNativeStructFields supplies the context missing from types.Sizes.Offsetsof:
// its argument contains fields, but not their enclosing named struct. Positions
// must be the valid field identifiers from the same parsed declarations as the
// type calling convention, including the first field.
func (p Program) SetNativeStructFields(positions []token.Pos) {
	p.typeCtx.SetNativeStructFields(positions)
}

func (p Program) SetLinkname(name, link string) {
	p.packageSyntax.mu.Lock()
	p.packageSyntax.linknames[name] = link
	p.packageSyntax.mu.Unlock()
}

func (p Program) Linkname(name string) (link string, ok bool) {
	p.packageSyntax.mu.RLock()
	link, ok = p.packageSyntax.linknames[name]
	p.packageSyntax.mu.RUnlock()
	return
}

// Linknames returns a snapshot of registered source names and linker targets.
func (p Program) Linknames() map[string]string {
	p.packageSyntax.mu.RLock()
	defer p.packageSyntax.mu.RUnlock()
	return maps.Clone(p.packageSyntax.linknames)
}

// SetWasmImport records a //go:wasmimport directive before its declaration is
// lowered into the package's LLVM module.
func (p Program) SetWasmImport(name, module, importName string) {
	p.packageSyntax.mu.Lock()
	p.packageSyntax.wasmImports[name] = wasmImport{module: module, name: importName}
	p.packageSyntax.mu.Unlock()
}

// WasmImport returns the WebAssembly host import attached to name.
func (p Program) WasmImport(name string) (module, importName string, ok bool) {
	p.packageSyntax.mu.RLock()
	entry, ok := p.packageSyntax.wasmImports[name]
	p.packageSyntax.mu.RUnlock()
	if ok {
		module, importName = entry.module, entry.name
	}
	return
}

// HasLinknameTarget reports whether a declaration aliases target. It lets
// build-time dead-code decisions preserve symbols that another package can
// reference only through //go:linkname.
func (p Program) HasLinknameTarget(target string) bool {
	p.packageSyntax.mu.RLock()
	defer p.packageSyntax.mu.RUnlock()
	for _, link := range p.packageSyntax.linknames {
		if link == target {
			return true
		}
	}
	return false
}

type closureEnvDirectiveKey struct {
	fset *token.FileSet
	name string
	pos  token.Pos
}

// SetClosureEnvDirective records that a source function declaration has an
// LLGo closure-environment directive. name and pos identify the declaration
// than its resolved linker symbol, so aliases retain independent ABI metadata.
func (p Program) SetClosureEnvDirective(fset *token.FileSet, name string, pos token.Pos) {
	key := closureEnvDirectiveKey{fset: fset, name: name, pos: pos}
	p.packageSyntax.mu.Lock()
	p.packageSyntax.closureEnvDirectives[key] = none{}
	p.packageSyntax.mu.Unlock()
}

// HasClosureEnvDirective reports whether a source function declaration has the
// cached llgo:env directive.
func (p Program) HasClosureEnvDirective(fset *token.FileSet, name string, pos token.Pos) bool {
	key := closureEnvDirectiveKey{fset: fset, name: name, pos: pos}
	p.packageSyntax.mu.RLock()
	_, ok := p.packageSyntax.closureEnvDirectives[key]
	p.packageSyntax.mu.RUnlock()
	return ok
}

func (p Program) runtime() *types.Package {
	if p.rt == nil {
		p.rt = p.rtget()
	}
	return p.rt
}

func (p Program) rtNamed(name string) *types.Named {
	if rt := p.runtime(); rt != nil {
		if rtScope := rt.Scope(); rtScope != nil {
			if obj := rtScope.Lookup(name); obj != nil {
				t := obj.Type()
				for {
					if alias, ok := t.(*types.Alias); ok {
						t = types.Unalias(alias)
					} else {
						break
					}
				}
				return t.(*types.Named)
			}
		}
	}
	panic(fmt.Errorf("runtime type (%s) not found, install from pre-built package or set LLGO_ROOT", name))
}

func (p Program) rtType(name string) Type {
	return p.rawType(p.rtNamed(name))
}

func (p Program) rtEface() llvm.Type {
	if p.rtEfaceTy.IsNil() {
		p.rtEfaceTy = p.rtType("Eface").ll
	}
	return p.rtEfaceTy
}

func (p Program) rtIface() llvm.Type {
	if p.rtIfaceTy.IsNil() {
		p.rtIfaceTy = p.rtType("Iface").ll
	}
	return p.rtIfaceTy
}

func (p Program) rtMap() llvm.Type {
	if p.rtMapTy.IsNil() {
		p.rtMapTy = p.rtType("Map").ll
	}
	return p.rtMapTy
}

func (p Program) rtSlice() llvm.Type {
	if p.rtSliceTy.IsNil() {
		p.rtSliceTy = p.rtType("Slice").ll
	}
	return p.rtSliceTy
}

func (p Program) rtString() llvm.Type {
	if p.rtStringTy.IsNil() {
		p.rtStringTy = p.rtType("String").ll
	}
	return p.rtStringTy
}

func (p Program) rtChan() llvm.Type {
	if p.rtChanTy.IsNil() {
		p.rtChanTy = p.rtType("Chan").ll
	}
	return p.rtChanTy
}

func (p Program) tyComplex64() llvm.Type {
	if p.c64Type.IsNil() {
		ctx := p.ctx
		f32 := ctx.FloatType()
		p.c64Type = ctx.StructType([]llvm.Type{f32, f32}, false)
	}
	return p.c64Type
}

func (p Program) tyComplex128() llvm.Type {
	if p.c128Type.IsNil() {
		ctx := p.ctx
		f64 := ctx.DoubleType()
		p.c128Type = ctx.StructType([]llvm.Type{f64, f64}, false)
	}
	return p.c128Type
}

// NewPackage creates a new package.
func (p Program) NewPackage(name, pkgPath string) Package {
	return p.NewPackageEx(name, pkgPath, false)
}

func (p Program) NewPackageEx(name, pkgPath string, metaCollect bool) Package {
	mod := p.ctx.NewModule(pkgPath)
	mod.SetDataLayout(p.DataLayout())
	mod.SetTarget(p.Target().Spec().Triple)
	// TODO(lijie): enable target output will check module override, but can't
	// pass the snapshot test, so disable it for now
	// if p.target.GOARCH != runtime.GOARCH && p.target.GOOS != runtime.GOOS {
	// 	mod.SetTarget(p.target.Spec().Triple)
	// }

	// TODO(xsw): Finalize may cause panic, so comment it.
	// mod.Finalize()
	gbls := make(map[string]Global)
	fns := make(map[string]Function)
	pyobjs := make(map[string]PyObjRef)
	pymods := make(map[string]Global)
	strs := make(map[string]llvm.Value)
	glbDbgVars := make(map[glbDbgKey]bool)
	nullPointerIsValidAttr := mod.Context().CreateEnumAttribute(llvm.AttributeKindID("null_pointer_is_valid"), 0)
	framePointerAttr := mod.Context().CreateStringAttribute("frame-pointer", "non-leaf")
	// Don't need reset p.needPyInit here
	// p.needPyInit = false
	ret := &aPackage{
		mod: mod, path: pkgPath, Prog: p, vars: gbls, fns: fns,
		nullPointerIsValidAttr: nullPointerIsValidAttr,
		framePointerAttr:       framePointerAttr,
		pyobjs:                 pyobjs, pymods: pymods, strs: strs,
		di: nil, cu: nil, glbDbgVars: glbDbgVars,
		export:         make(map[string]string),
		preserveSyms:   make(map[string]struct{}),
		llvmUsedValues: make([]llvm.Value, 0, 4),

		abiTypeFakeUseCache: make(map[llvm.Value][]llvm.Value),
	}
	if metaCollect {
		ret.metaBuilder = meta.NewBuilder()
		ret.abiTypeWithUncommon = make(map[llvm.Value]struct{})
	}
	if p.enableGoGlobalDCE {
		p.addVirtualFunctionElimModuleFlag(mod)
	}
	return ret
}

// Struct returns a struct type.
func (p Program) Struct(typs ...Type) Type {
	els := make([]*types.Var, len(typs))
	for i, t := range typs {
		fieldType := t.raw.Type
		if (t.kind == vkFuncDecl || t.kind == vkFuncPtr) && p.IsClosureType(fieldType) {
			if sig, ok := types.Unalias(fieldType).Underlying().(*types.Signature); ok {
				cc := types.CDecl
				if p.isStdcallType(fieldType) {
					cc = types.Stdcall
				}
				fieldType = sig.WithCallConv(cc)
			}
		}
		els[i] = types.NewParam(token.NoPos, nil, "_llgo_f"+strconv.Itoa(i), fieldType)
	}
	return p.rawType(types.NewStruct(els, nil))
}

// Defer returns runtime.Defer type.
func (p Program) Defer() Type {
	if p.deferTy == nil {
		p.deferTy = p.rtType("Defer")
	}
	return p.deferTy
}

// DeferPtr returns *runtime.Defer type.
func (p Program) DeferPtr() Type {
	if p.deferPtr == nil {
		p.deferPtr = p.Pointer(p.Defer())
	}
	return p.deferPtr
}

// AbiType returns abi.Type type.
func (p Program) AbiType() Type {
	if p.abiTy == nil {
		p.abiTy = p.rawType(p.rtNamed("Type"))
	}
	return p.abiTy
}

// AbiTypePtr returns *abi.Type type.
func (p Program) AbiTypePtr() Type {
	if p.abiTyPtr == nil {
		p.abiTyPtr = p.Pointer(p.AbiType())
	}
	return p.abiTyPtr
}

// Void returns void type.
func (p Program) Void() Type {
	if p.voidTy == nil {
		p.voidTy = &aType{p.tyVoid(), rawType{types.Typ[types.Invalid]}, vkInvalid}
	}
	return p.voidTy
}

// VoidPtr returns *void type.
func (p Program) VoidPtr() Type {
	if p.voidPtr == nil {
		p.voidPtr = p.rawType(types.Typ[types.UnsafePointer])
	}
	return p.voidPtr
}

// VoidPtrPtr returns **void type.
func (p Program) VoidPtrPtr() Type {
	if p.voidPPtr == nil {
		p.voidPPtr = p.rawType(types.NewPointer(types.Typ[types.UnsafePointer]))
	}
	return p.voidPPtr
}

// Bool returns bool type.
func (p Program) Bool() Type {
	if p.boolTy == nil {
		p.boolTy = p.rawType(types.Typ[types.Bool])
	}
	return p.boolTy
}

// CStr returns *int8 type.
func (p Program) CStr() Type {
	if p.cstrTy == nil { // *int8
		p.cstrTy = p.rawType(types.NewPointer(types.Typ[types.Int8]))
	}
	return p.cstrTy
}

// String returns string type.
func (p Program) String() Type {
	if p.stringTy == nil {
		p.stringTy = p.rawType(types.Typ[types.String])
	}
	return p.stringTy
}

// Any returns the any (empty interface) type.
func (p Program) Any() Type {
	if p.anyTy == nil {
		p.anyTy = p.rawType(tyAny)
	}
	return p.anyTy
}

/*
// Eface returns the empty interface type.
// It is equivalent to Any.
func (p Program) Eface() Type {
	return p.Any()
}
*/

// CIntPtr returns *c.Int type.
func (p Program) CIntPtr() Type {
	if p.cintPtr == nil {
		p.cintPtr = p.Pointer(p.CInt())
	}
	return p.cintPtr
}

// CInt returns c.Int type.
func (p Program) CInt() Type {
	if p.cintTy == nil { // C.int
		p.cintTy = p.rawType(types.Typ[types.Int32]) // TODO(xsw): support 64-bit
	}
	return p.cintTy
}

// Int returns int type.
func (p Program) Int() Type {
	if p.intTy == nil {
		p.intTy = p.rawType(types.Typ[types.Int])
	}
	return p.intTy
}

// Uint returns uint type.
func (p Program) Uint() Type {
	if p.uintTy == nil {
		p.uintTy = p.rawType(types.Typ[types.Uint])
	}
	return p.uintTy
}

// Uintptr returns uintptr type.
func (p Program) Uintptr() Type {
	if p.uintptrTy == nil {
		p.uintptrTy = p.rawType(types.Typ[types.Uintptr])
	}
	return p.uintptrTy
}

// Float64 returns float64 type.
func (p Program) Float64() Type {
	if p.f64Ty == nil {
		p.f64Ty = p.rawType(types.Typ[types.Float64])
	}
	return p.f64Ty
}

// Float32 returns float32 type.
func (p Program) Float32() Type {
	if p.f32Ty == nil {
		p.f32Ty = p.rawType(types.Typ[types.Float32])
	}
	return p.f32Ty
}

// Complex128 returns complex128 type.
func (p Program) Complex128() Type {
	if p.c128Ty == nil {
		p.c128Ty = p.rawType(types.Typ[types.Complex128])
	}
	return p.c128Ty
}

// Complex64 returns complex64 type.
func (p Program) Complex64() Type {
	if p.c64Ty == nil {
		p.c64Ty = p.rawType(types.Typ[types.Complex64])
	}
	return p.c64Ty
}

// Byte returns byte type.
func (p Program) Byte() Type {
	if p.byteTy == nil {
		p.byteTy = p.rawType(types.Typ[types.Byte])
	}
	return p.byteTy
}

// Int32 returns int32 type.
func (p Program) Int32() Type {
	if p.i32Ty == nil {
		p.i32Ty = p.rawType(types.Typ[types.Int32])
	}
	return p.i32Ty
}

// Uint32 returns uint32 type.
func (p Program) Uint32() Type {
	if p.u32Ty == nil {
		p.u32Ty = p.rawType(types.Typ[types.Uint32])
	}
	return p.u32Ty
}

// Uint16 returns uint16 type.
func (p Program) Uint16() Type {
	if p.u16Ty == nil {
		p.u16Ty = p.rawType(types.Typ[types.Uint16])
	}
	return p.u16Ty
}

// Int64 returns int64 type.
func (p Program) Int64() Type {
	if p.i64Ty == nil {
		p.i64Ty = p.rawType(types.Typ[types.Int64])
	}
	return p.i64Ty
}

// Uint64 returns uint64 type.
func (p Program) Uint64() Type {
	if p.u64Ty == nil {
		p.u64Ty = p.rawType(types.Typ[types.Uint64])
	}
	return p.u64Ty
}

// -----------------------------------------------------------------------------

// A Package is a single analyzed Go package containing Members for
// all package-level functions, variables, constants and types it
// declares.  These may be accessed directly via Members, or via the
// type-specific accessor methods Func, Type, Var and Const.
//
// Members also contains entries for "init" (the synthetic package
// initializer) and "init#%d", the nth declared init function,
// and unspecified other things too.
type glbDbgKey struct {
	val  Expr
	name string
}

type aPackage struct {
	mod  llvm.Module
	path string

	Prog Program

	nullPointerIsValidAttr llvm.Attribute
	framePointerAttr       llvm.Attribute

	di         diBuilder
	cu         CompilationUnit
	glbDbgVars map[glbDbgKey]bool

	vars   map[string]Global
	fns    map[string]Function
	pyobjs map[string]PyObjRef
	pymods map[string]Global
	strs   map[string]llvm.Value
	goStrs map[string]llvm.Value
	fnlink func(string) string

	iRoutine int

	NeedRuntime         bool
	NeedPyInit          bool
	NeedAbiInit         int // bitmask of Reflect* flags indicating which reflect type-construction operations are used
	MethodByIndex       map[int]none
	MethodByName        map[string]none
	Meta                *meta.PackageMeta
	metaBuilder         *meta.Builder
	abiTypeWithUncommon map[llvm.Value]struct{}

	export         map[string]string   // pkgPath.nameInPkg => exportname
	preserveSyms   map[string]struct{} // set of exported symbol names
	llvmUsedValues []llvm.Value

	abiTypeFakeUseCache map[llvm.Value][]llvm.Value
	ifaceBoxByValue     map[llvm.Value]llvm.Value
	staticItabByType    map[staticItabKey]Expr
	staticStringBacking map[llvm.Value]struct{}
	wasmHeaderRanges    map[llvm.Type]llvm.Value

	wasmReflectBridges map[string]wasmReflectBridgePair
	externOwnGlobals   bool
	cguShardSuffix     string
}

type none struct{}

type Package = *aPackage

func (p Package) Module() llvm.Module {
	return p.mod
}

// SetExternOwnGlobals treats package-owned globals as external declarations in
// this module. Non-primary CGU shards use this so zero-sized package variables
// declare external symbols instead of emitting duplicate aliases.
func (p Package) SetExternOwnGlobals(v bool) {
	p.externOwnGlobals = v
}

// SetCGUShardSuffix namespaces per-module synthetic symbol names (such as
// goroutine entry trampolines) so non-primary CGU shards never collide with
// shard 0 or each other at link time.
func (p Package) SetCGUShardSuffix(suffix string) {
	p.cguShardSuffix = suffix
}

func (p Package) FinishMetaCollection() error {
	extractOrdinaryEdges(p.metaBuilder, p.mod, p.abiTypeWithUncommon)
	pm, err := p.metaBuilder.Build()
	if err != nil {
		return err
	}
	p.Meta = pm
	p.metaBuilder = nil
	return nil
}

func (p Package) SetExport(name, export string) {
	p.export[name] = export
	p.preserveSyms[export] = struct{}{}
}

func (p Package) ExportFuncs() map[string]string {
	return p.export
}

func (p Package) isPreservedName(name string) bool {
	_, ok := p.preserveSyms[name]
	return ok
}

func (p Package) markLLVMUsed(v llvm.Value) {
	elemTyp := p.Prog.VoidPtr().ll
	p.llvmUsedValues = append(p.llvmUsedValues, llvm.ConstBitCast(v, elemTyp))
}

func (p Package) MaterializePreserveSyms() {
	if len(p.llvmUsedValues) == 0 {
		return
	}
	elemTyp := p.Prog.VoidPtr().ll
	init := llvm.ConstArray(elemTyp, p.llvmUsedValues)
	global := llvm.AddGlobal(p.mod, init.Type(), "llvm.compiler.used")
	global.SetInitializer(init)
	global.SetLinkage(llvm.AppendingLinkage)
	global.SetSection("llvm.metadata")
}

func (p Package) rtFunc(fnName string) Expr {
	p.NeedRuntime = true
	fn := p.Prog.runtime().Scope().Lookup(fnName).(*types.Func)
	name := FullName(fn.Pkg(), fnName)
	if p.fnlink != nil {
		name = p.fnlink(name)
	}
	sig := fn.Type().(*types.Signature)
	return p.NewFunc(name, sig, GoDecl).Expr
}

// rtEnvFunc returns a runtime entry whose source-level signature excludes its
// compiler-owned environment. Runtime type algorithms use this form when a
// type descriptor supplies the hidden type context.
func (p Package) rtEnvFunc(fnName string) Expr {
	p.NeedRuntime = true
	fn := p.Prog.runtime().Scope().Lookup(fnName).(*types.Func)
	name := FullName(fn.Pkg(), fnName)
	if p.fnlink != nil {
		name = p.fnlink(name)
	}
	sig := fn.Type().(*types.Signature)
	env := types.NewVar(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
	return p.NewEnvFunc(name, sig, GoDecl, env, false).Expr
}

// RuntimeFunc returns a declaration for a function in LLGo's internal runtime.
func (p Package) RuntimeFunc(fnName string) Expr {
	return p.rtFunc(fnName)
}

func (p Package) cFunc(fullName string, sig *types.Signature) Expr {
	return p.NewFunc(fullName, sig, CDecl).Expr
}

// -----------------------------------------------------------------------------

// Path returns the package path.
func (p Package) Path() string {
	return p.path
}

// String returns a string representation of the package.
func (p Package) String() string {
	return p.mod.String()
}

// SetResolveLinkname sets a function to resolve linkname.
func (p Package) SetResolveLinkname(fn func(string) string) {
	p.fnlink = fn
}

// -----------------------------------------------------------------------------

// AfterInit is called after the package is initialized (init all packages that depends on).
func (p Package) AfterInit(b Builder, ret BasicBlock) {
	doPyLoadModSyms := p.pyHasModSyms()
	if doPyLoadModSyms {
		b.SetBlockEx(ret, afterInit, false)
		p.pyLoadModSyms(b)
	}
}

func (p Package) InitDebug(name, pkgPath string, positioner Positioner) {
	p.di = newDIBuilder(p.Prog, p, positioner)
	p.cu = p.di.createCompileUnit(name, pkgPath)
}

// FinalizeDebug resolves temporary debug metadata and releases the package's
// DI builder. No debug records may be added after this call.
func (p Package) FinalizeDebug() {
	if p.di != nil {
		p.di.finalize()
	}
}

func (p Package) createGlobalStr(v string) (ret llvm.Value) {
	if ret, ok := p.strs[v]; ok {
		return ret
	}
	prog := p.Prog
	if v != "" {
		typ := llvm.ArrayType(prog.tyInt8(), len(v))
		var global llvm.Value
		name := ""
		if prog.GCRootsEnabled() && prog.Target().GOARCH == "wasm" {
			// Explicit no-scan sections disable LLVM constant merging. Use
			// the linker's ODR folding for immutable string bytes instead.
			name = fmt.Sprintf("__llgo_noscan_string$%x", sha256.Sum256([]byte(v)))
			global = p.mod.NamedGlobal(name)
		}
		if global.IsNil() {
			global = llvm.AddGlobal(p.mod, typ, name)
			global.SetInitializer(prog.ctx.ConstString(v, false))
			global.SetLinkage(llvm.PrivateLinkage)
			global.SetGlobalConstant(true)
			global.SetUnnamedAddr(true)
			global.SetAlignment(1)
			if name != "" {
				global.SetLinkage(llvm.LinkOnceODRLinkage)
				global.SetVisibility(llvm.HiddenVisibility)
				global.SetSection(WasmGCNoScanSection)
				group := p.mod.Comdat(name)
				group.SetSelectionKind(llvm.AnyComdatSelectionKind)
				global.SetComdat(group)
			}
		}
		if p.staticStringBacking == nil {
			p.staticStringBacking = make(map[llvm.Value]struct{})
		}
		p.staticStringBacking[global] = struct{}{}
		ret = llvm.ConstInBoundsGEP(typ, global, []llvm.Value{prog.Val(0).impl})
	} else {
		ret = llvm.ConstNull(prog.CStr().ll)
	}
	p.strs[v] = ret
	return
}

func (p Package) createGlobalBytes(v []byte) (ret llvm.Value) {
	prog := p.Prog
	if len(v) == 0 {
		return llvm.ConstNull(prog.CStr().ll)
	}
	typ := llvm.ArrayType(prog.tyInt8(), len(v))
	global := llvm.AddGlobal(p.mod, typ, "")
	global.SetInitializer(prog.ctx.ConstString(string(v), false))
	global.SetLinkage(llvm.PrivateLinkage)
	global.SetAlignment(1)
	if prog.GCRootsEnabled() && prog.Target().GOARCH == "wasm" && !global.Initializer().IsNull() {
		global.SetSection(WasmGCNoScanSection)
	}
	return llvm.ConstInBoundsGEP(typ, global, []llvm.Value{prog.Val(0).impl})
}

// -----------------------------------------------------------------------------

/*
type CodeGenFileType = llvm.CodeGenFileType

const (
	AssemblyFile = llvm.AssemblyFile
	ObjectFile   = llvm.ObjectFile
)

func (p *Package) CodeGen(ft CodeGenFileType) (ret []byte, err error) {
	buf, err := p.prog.targetMachine().EmitToMemoryBuffer(p.mod, ft)
	if err != nil {
		return
	}
	ret = buf.Bytes()
	buf.Dispose()
	return
}

func (p *Package) Bitcode() []byte {
	buf := llvm.WriteBitcodeToMemoryBuffer(p.mod)
	ret := buf.Bytes()
	buf.Dispose()
	return ret
}

func (p *Package) WriteTo(w io.Writer) (int64, error) {
	n, err := w.Write(p.Bitcode())
	return int64(n), err
}

func (p *Package) WriteFile(file string) (err error) {
	f, err := os.Create(file)
	if err != nil {
		return
	}
	defer f.Close()
	return llvm.WriteBitcodeToFile(p.mod, f)
}
*/

// -----------------------------------------------------------------------------
