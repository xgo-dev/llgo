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

package cl

import (
	"fmt"
	"github.com/xgo-dev/llgo/types"
	"go/ast"
	"go/constant"
	"go/token"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/cl/blocks"
	"github.com/xgo-dev/llgo/cmd/compiler/cl/ssawrap"
	"github.com/xgo-dev/llgo/cmd/compiler/genmethod"
	"github.com/xgo-dev/llgo/cmd/compiler/goembed"
	"github.com/xgo-dev/llgo/cmd/compiler/goescape"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/ssaopt"
	"github.com/xgo-dev/llgo/cmd/compiler/typepatch"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/ssa"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
)

// -----------------------------------------------------------------------------

type dbgFlags = int

const (
	DbgFlagInstruction dbgFlags = 1 << iota
	DbgFlagGoSSA

	DbgFlagAll = DbgFlagInstruction | DbgFlagGoSSA
)

var (
	debugInstr    bool
	debugGoSSA    bool
	disableInline bool
)

// Options contains frontend behavior for one package compilation.
type Options struct {
	// GuardPackageInitCalls lists package initializers with a weak enabled
	// default. A closed final link may override the default.
	GuardPackageInitCalls []string
	// GuardedInitializers emits weak defaults for selected package variables.
	// The final link can override a default after proving the variable unused.
	GuardedInitializers map[*ssa.BasicBlock][]OptionalInitializer
	// EscapeAnalysis contains immutable storage decisions prepared before
	// backend workers. Direct API callers may omit it to analyze their input.
	EscapeAnalysis *goescape.Result
	// EscapeImports are validated contracts owned by cached dependency archives.
	EscapeImports    map[*ssa.Function]goescape.Summary
	EscapeImportKeys map[*ssa.Function]string
	// EscapeRoots includes methods materialized from exported runtime types.
	EscapeRoots []*ssa.Function
	// DeclarationsOnly preserves source/type bindings for a cached archive;
	// its definitions and link metadata are supplied by that archive's export.
	DeclarationsOnly bool
	Debug            bool
	DebugSymbols     bool
	Trace            bool
	ExportRename     bool
	// AllowInternalDirectives permits directives reserved for LLGo's runtime.
	// Package loaders set it only for verified Go standard-library sources.
	AllowInternalDirectives bool
	// CExportWrappers keeps //export implementations under their Go symbols;
	// the final-link module supplies the public C entry points.
	// It does not apply to package C, which defines its exports directly.
	CExportWrappers        bool
	ShadowStack            bool
	DisableSafepoints      bool
	CompactCallerLocations bool
	// DebuggerFrames retains logical stacks for every eligible function in
	// opt-in Wasm debugger builds, including parked goroutines.
	DebuggerFrames bool
	// DisableInlineBodyImports leaves cross-package inlining to the linker.
	DisableInlineBodyImports bool
	// ImportedBodies are certified, detached definitions for optimization-only imports.
	ImportedBodies map[*ssa.Function]*ssa.Function
	// PreloadedSyntax means all Program-side source metadata was collected
	// before lowering and is now shared read-only by backend Programs.
	PreloadedSyntax bool
	// OptLevel controls ssaopt pass aggressiveness when OptPlan is built on
	// demand (e.g. O0 preserves every required semantic check).
	OptLevel optlevel.Level
	// OptPlan provides precomputed, verified pure-Go ssaopt FunctionPlans.
	OptPlan           *ssaopt.ProgramPlan
	UnusedGlobalInits *UnusedGlobalInits
	// StaticByteArrays are package-level [N]byte payloads extracted after
	// type checking and before ssa.Package.Build so go/ssa does not emit
	// one store per element. Keys use StaticByteArrayKey(pkg.Path(), name).
	StaticByteArrays map[string][]byte
	// CGUShard restricts lowering to one codegen unit shard of a package
	// when compiling large pure-Go packages in parallel before LLVM IR generation.
	CGUShard *CGUShard
}

// SetDebug sets debug flags.
func SetDebug(dbgFlags dbgFlags) {
	debugInstr = (dbgFlags & DbgFlagInstruction) != 0
	debugGoSSA = (dbgFlags & DbgFlagGoSSA) != 0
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

const maxDirectDerefSize = 1 << 20

func (p *context) isLargeNonPointerValue(t llvmgen.Type) bool {
	raw := types.Unalias(t.RawType())
	if _, ok := raw.Underlying().(*types.Pointer); ok {
		return false
	}
	// Very large values may be addressed far beyond the first guard page. Emit
	// an explicit nil check instead of relying on the eventual load to fault.
	return p.prog.TypeContext().Sizeof(raw) > maxDirectDerefSize
}

func (p *context) isZeroSizedValue(t llvmgen.Type) bool {
	return p.prog.SizeOf(t) == 0
}

func dbgGoSSADump(f interface {
	WriteTo(io.Writer) (int64, error)
}) {
	if debugGoSSA {
		f.WriteTo(os.Stderr)
	}
}

func dbgGoSSAln(args ...any) {
	if debugGoSSA {
		log.Println(args...)
	}
}

// -----------------------------------------------------------------------------

type instrOrValue interface {
	ssa.Instruction
	ssa.Value
}

const (
	PkgNormal = iota
	PkgLLGo
	PkgPyModule   // py.<module>
	PkgNoInit     // noinit: a package that don't need to be initialized
	PkgDeclOnly   // decl: a package that only have declarations
	PkgLinkIR     // link llvm ir (.ll)
	PkgLinkExtern // link external object (.a/.so/.dll/.dylib/etc.)
	// PkgLinkBitCode // link bitcode (.bc)
)

type pkgInfo struct {
	kind int
}

type none = struct{}

type debugStableParam struct {
	home  llvmgen.Expr
	value ssa.Value
	block *ssa.BasicBlock
}

type context struct {
	prog                 llvmgen.Program
	pkg                  llvmgen.Package
	fn                   llvmgen.Function
	goFn                 *ssa.Function
	fset                 *token.FileSet
	goProg               *ssa.Program
	goTyps               *types.Package
	goPkg                *ssa.Package
	pyMod                string
	skips                map[string]none
	loaded               map[*types.Package]*pkgInfo // loaded packages
	bvals                map[ssa.Value]llvmgen.Expr  // block values
	optPlan              *ssaopt.FunctionPlan
	concatPlans          ssaopt.StringConcatPlans
	reflectTypeFactories map[*ssa.Call]*ssa.Function
	methodNilDerefChecks map[*ssa.UnOp]none
	recvNilDerefChecks   map[*ssa.UnOp]token.Pos
	nilCheckBlock        *ssa.BasicBlock
	nilCheckedPointers   map[ssa.Value]bool
	vargs                map[*ssa.Alloc][]llvmgen.Expr // varargs
	funcs                map[*ssa.Function]llvmgen.Function
	variadicErrors       map[*ssa.Function]error
	llvmIntrinsics       map[*ssa.Function]*llvmgen.LLVMIntrinsic
	linkOnceFns          map[*ssa.Function]none
	stackDefers          map[*ssa.Function]bool
	anonDefers           map[*ssa.Function]bool
	recoverFacts         *recoverFacts
	callerTracking       *CallerTracking
	inlineFacts          *inlineFacts
	inlineChecked        map[*ssa.Function]bool
	inlineImports        map[*ssa.Function]int
	inlineCost           int
	debugDIVars          map[*types.Var]llvmgen.DIVar
	debugAllocVars       map[*ssa.Alloc]*types.Var
	debugAllocObjects    map[*types.Var]bool
	debugStableParams    map[*types.Var]debugStableParam
	runtimeCallerFuncs   map[*ssa.Function]bool
	panicSiteFuncs       map[*ssa.Function]bool
	gcRoots              map[ssa.Value][]llvmgen.Expr
	gcClosureRoot        llvmgen.Expr
	safepointEntry       bool
	safepoints           map[ssa.Instruction]struct{}
	pcLineSeq            uint64
	pcLineIDs            map[pcLinePosition]uint64
	panicSitePos         token.Pos
	// The runtime PC-line table stores file and line, but not column. Keep the
	// last emitted position within one SSA basic block so repeated checks for a
	// single source line can share an anchor.
	lastPCLineFile       string
	lastPCLineLine       int
	options              Options
	recoverSlots         map[*ssa.Alloc]none
	implicitDeferResults []llvmgen.Expr
	skipRunDefers        map[*ssa.BasicBlock]bool

	patches          Patches
	blkInfos         []blocks.Info
	srcLines         map[string][]string
	addrOfFieldAddrs map[token.Pos]none

	inits     []func()
	phis      []func()
	initAfter func()

	state   pkgState
	inCFunc bool
	skipall bool

	cgoCalled  bool
	cgoArgs    []llvmgen.Expr
	cgoRet     llvmgen.Expr
	cgoErrno   llvmgen.Expr
	cgoErrnoTy types.Type
	cgoSymbols []string
	rewrites   map[string]string
	embedMap   goembed.VarMap
	embedInits []embedInit

	trackCallerFrames bool
	callerFrameMark   llvmgen.Expr

	staticGlobalInits    map[*ssa.Global]llvmgen.Expr
	staticInitStores     map[*ssa.Store]none
	staticInitInstrs     map[ssa.Instruction]none
	staticMapSliceValues map[*ssa.MapUpdate]llvmgen.Expr
	staticByteArrays     map[string][]byte
	mapLitLoops          map[*ssa.MapUpdate]*mapLitPlan
	locality             localityLowering
}

func (p *context) initStaticByteArrayGlobal(define bool, gbl *ssa.Global, g llvmgen.Global) bool {
	if !define || gbl == nil {
		return false
	}
	data := gbl.StaticBytes
	if len(data) == 0 {
		if len(p.staticByteArrays) == 0 || gbl.Pkg == nil || gbl.Pkg.Pkg == nil {
			return false
		}
		var ok bool
		data, ok = p.staticByteArrays[staticByteArrayDeclKey(gbl)]
		if !ok {
			return false
		}
	}
	ptr, ok := types.Unalias(gbl.Type()).(*types.Pointer)
	if !ok {
		return false
	}
	arr, ok := types.Unalias(ptr.Elem()).Underlying().(*types.Array)
	if !ok || arr.Len() != int64(len(data)) {
		return false
	}
	// Length is the restore-time check. Byte contents are trusted because
	// llgo/ssa and StripLargeStaticByteArrays only accept INT/CHAR literals.
	basic, ok := arr.Elem().Underlying().(*types.Basic)
	if !ok || (basic.Kind() != types.Byte && basic.Kind() != types.Uint8) {
		return false
	}
	g.Init(p.prog.ConstByteArray(p.type_(ptr.Elem(), llvmgen.GoDecl), data))
	return true
}

func (p *context) rewriteValue(name string) (string, bool) {
	if p.rewrites == nil {
		return "", false
	}
	dot := strings.LastIndex(name, ".")
	if dot < 0 || dot == len(name)-1 {
		return "", false
	}
	varName := name[dot+1:]
	val, ok := p.rewrites[varName]
	return val, ok
}

func filesUseRuntimeCaller(files []*ast.File) bool {
	for _, file := range files {
		imports := make(map[string]string)
		dotImports := make(map[string]bool)
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			switch path {
			case "runtime", "runtime/debug":
			default:
				continue
			}
			name := path[strings.LastIndex(path, "/")+1:]
			if imp.Name != nil {
				switch imp.Name.Name {
				case ".":
					dotImports[path] = true
					continue
				case "_":
					continue
				default:
					name = imp.Name.Name
				}
			}
			imports[name] = path
		}
		if len(imports) == 0 && len(dotImports) == 0 {
			continue
		}
		found := false
		ast.Inspect(file, func(n ast.Node) bool {
			if found {
				return false
			}
			switch n := n.(type) {
			case *ast.SelectorExpr:
				ident, ok := n.X.(*ast.Ident)
				if !ok {
					return true
				}
				if runtimeCallerSelector(imports[ident.Name], n.Sel.Name) {
					found = true
					return false
				}
			case *ast.Ident:
				if (dotImports["runtime"] && isRuntimeCallerFrameName(n.Name)) ||
					(dotImports["runtime/debug"] && n.Name == "Stack") {
					found = true
					return false
				}
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

func runtimeCallerSelector(path, name string) bool {
	switch path {
	case "runtime":
		return isRuntimeCallerFrameName(name)
	case "runtime/debug":
		return name == "Stack"
	default:
		return false
	}
}

// isStringPtrType checks if typ is a pointer to the basic string type (*string).
// This is used to validate that -ldflags -X can only rewrite variables of type *string,
// not derived string types like "type T string".
func (p *context) isStringPtrType(typ types.Type) bool {
	ptr, ok := typ.(*types.Pointer)
	if !ok {
		return false
	}
	basic, ok := ptr.Elem().(*types.Basic)
	return ok && basic.Kind() == types.String
}

func (p *context) globalFullName(g *ssa.Global) string {
	name, _, _ := p.varName(g.Pkg.Pkg, g)
	return name
}

func (p *context) rewriteInitStore(store *ssa.Store, g *ssa.Global) (string, bool) {
	if p.rewrites == nil {
		return "", false
	}
	fn := store.Block().Parent()
	if fn == nil || fn.Synthetic != "package initializer" {
		return "", false
	}
	if _, ok := store.Val.(*ssa.Const); !ok {
		return "", false
	}
	if !p.isStringPtrType(g.Type()) {
		return "", false
	}
	value, ok := p.rewriteValue(p.globalFullName(g))
	if !ok {
		return "", false
	}
	return value, true
}

type pkgState byte

const (
	pkgNormal pkgState = iota
	pkgHasPatch
	pkgInPatch

	pkgFNoOldInit = 0x80 // flag if no initFnNameOld
)

func (p *context) compileType(pkg llvmgen.Package, t *ssa.Type) {
	tn := t.Object().(*types.TypeName)
	if tn.IsAlias() { // don't need to compile alias type
		return
	}
	tnName := tn.Name()
	typ := tn.Type()
	name := llvmgen.FullName(tn.Pkg(), tnName)
	dbgInstrln("==> NewType", name, typ)
	p.compileTypeMethods(pkg, typ)
	p.compileTypeMethods(pkg, types.NewPointer(typ))
}

func (p *context) compileTypeMethods(pkg llvmgen.Package, typ types.Type) {
	if p.options.CGUShard == nil {
		p.compileMethods(pkg, typ)
		return
	}
	p.compileMethodsIf(pkg, typ, func(m *ssa.Function) bool {
		if owner, ok := p.options.CGUShard.Plan.OwnerOf(m); ok {
			return owner == p.options.CGUShard.Index
		}
		return p.cguDefinesGlobals()
	})
}

func (p *context) compileMethods(pkg llvmgen.Package, typ types.Type) {
	p.compileMethodsIf(pkg, typ, nil)
}

func (p *context) compileSyntheticMethods(pkg llvmgen.Package, typ types.Type) {
	p.compileMethodsIf(pkg, typ, func(m *ssa.Function) bool {
		return p.needsLinkOnce(m)
	})
}

func (p *context) compileMethodsIf(pkg llvmgen.Package, typ types.Type, keep func(*ssa.Function) bool) {
	prog := p.goProg
	mthds := prog.MethodSets.MethodSet(typ)
	for i, n := 0, mthds.Len(); i < n; i++ {
		mthd := mthds.At(i)
		if genmethod.SupportsGenericMethods && genmethod.IsGenericMethod(mthd.Type()) {
			continue
		}
		if ssaMthd := p.methodValue(mthd); ssaMthd != nil {
			if keep != nil && !keep(ssaMthd) {
				continue
			}
			p.compileFuncDecl(pkg, ssaMthd)
		}
	}
}

// Global variable.
func (p *context) compileGlobal(pkg llvmgen.Package, gbl *ssa.Global) {
	typ := p.patchType(gbl.Type())
	name, vtype, define := p.varName(gbl.Pkg.Pkg, gbl)
	if vtype == pyVar {
		return
	}
	dbgInstrln("==> NewVar", name, typ)
	g, skip := p.localityGlobalStorage(pkg, gbl, name, typ, llvmgen.CallConv(vtype))
	if skip {
		return
	}
	if define && p.options.DebugSymbols && p.options.CGUShard != nil && p.cguDefinesGlobals() && gbl.Pos().IsValid() && p.localityAllowsGlobalDebug(gbl) {
		pkg.DIGlobal(g.Expr, gbl.Name(), p.fset.Position(gbl.Pos()))
	}
	if define && name == llvmgen.RuntimeGoroutineStackSizeVar {
		p.prog.InitPthreadStackSize(g)
		return
	}
	if p.tryEmbedGlobalInit(pkg, gbl, g, name) {
		return
	}
	if p.initStaticByteArrayGlobal(define, gbl, g) {
		return
	}
	if value, ok := p.rewriteValue(name); ok {
		if p.isStringPtrType(gbl.Type()) {
			g.Init(pkg.ConstString(value))
		} else {
			log.Printf("warning: ignoring rewrite for non-string variable %s (type: %v)", name, gbl.Type())
			if define {
				g.InitNil()
			}
		}
	} else if init, ok := p.staticGlobalInits[gbl]; ok {
		g.Init(init)
	} else if define {
		g.InitNil()
	}
}

func (p *context) makeClosureCtx(fn *ssa.Function, pkg *types.Package, vars []*ssa.FreeVar) *types.Var {
	oldGoFn := p.goFn
	p.goFn = fn
	defer func() {
		p.goFn = oldGoFn
	}()

	n := len(vars)
	flds := make([]*types.Var, n)
	for i, v := range vars {
		name := v.Name()
		if name == "" {
			name = "_"
		}
		typ := v.Type()
		if p.options.EscapeAnalysis.CaptureByValue(v) {
			typ = typ.Underlying().(*types.Pointer).Elem()
		}
		flds[i] = types.NewField(token.NoPos, pkg, name, p.patchType(typ), false)
	}
	t := types.NewPointer(types.NewStruct(flds, nil))
	return types.NewParam(token.NoPos, pkg, "$env", t)
}

func (p *context) makeDirectClosureEnv(fn *ssa.Function, pkg *types.Package, v *ssa.FreeVar) *types.Var {
	oldGoFn := p.goFn
	p.goFn = fn
	defer func() {
		p.goFn = oldGoFn
	}()

	typ := v.Type()
	if p.options.EscapeAnalysis.CaptureByValue(v) {
		typ = types.Unalias(typ).Underlying().(*types.Pointer).Elem()
	}
	return types.NewParam(token.NoPos, pkg, "$env", p.patchType(typ))
}

func isDirectClosurePointerType(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Pointer, *types.Map, *types.Chan:
		return true
	case *types.Basic:
		return u.Kind() == types.UnsafePointer
	}
	return false
}

// canUseDirectSinglePtrClosureEnv reports whether a closure with a single
// pointer-typed capture can pass that pointer directly in the closure's
// hidden environment slot instead of allocating a pointer-sized wrapper
// struct. Nullable captures encode nil with the shared non-nil sentinel so
// closure.env != nil continues to distinguish env-bearing entries from no-env
// functions (including native callback conversions and reflection).
func (p *context) canUseDirectSinglePtrClosureEnv(f *ssa.Function) bool {
	if f == nil || len(f.FreeVars) != 1 || p.canElideZeroSizedClosureEnv(f) {
		return false
	}
	if p.prog == nil || !p.prog.HasHiddenClosureEnv() {
		return false
	}
	fv := f.FreeVars[0]
	oldGoFn := p.goFn
	p.goFn = f
	defer func() {
		p.goFn = oldGoFn
	}()
	typ := fv.Type()
	if p.options.EscapeAnalysis.CaptureByValue(fv) {
		ptr, ok := types.Unalias(typ).Underlying().(*types.Pointer)
		if !ok || !p.directCaptureByValueUsesValid(fv) {
			return false
		}
		typ = ptr.Elem()
	}
	return isDirectClosurePointerType(p.patchType(typ))
}

func (p *context) directCaptureByValueUsesValid(fv *ssa.FreeVar) bool {
	refs, ok := nonDebugReferrers(fv)
	if !ok {
		return false
	}
	for _, ref := range refs {
		switch use := ref.(type) {
		case *ssa.UnOp:
			if use.Op != token.MUL || use.X != fv {
				return false
			}
		case *ssa.MakeClosure:
			inner, ok := use.Fn.(*ssa.Function)
			if !ok {
				return false
			}
			for i, binding := range use.Bindings {
				if binding != fv {
					continue
				}
				if i >= len(inner.FreeVars) || !p.options.EscapeAnalysis.CaptureByValue(inner.FreeVars[i]) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

func (p *context) isDirectCaptureByValueFreeVar(fv *ssa.FreeVar) bool {
	return fv != nil && p.fn != nil && p.fn.DirectEnv() && fv.Parent() == p.goFn && p.options.EscapeAnalysis.CaptureByValue(fv)
}

func (p *context) directClosureEnvNullable(f *ssa.Function) bool {
	// Source closures capturing a mutable variable by address receive a
	// non-nil lexical cell pointer; bound wrappers and CaptureByValue pointer
	// captures may hold nil at runtime and use the shared non-nil sentinel.
	return f.Synthetic != "" || p.options.EscapeAnalysis.CaptureByValue(f.FreeVars[0])
}

// canElideZeroSizedClosureEnv reports whether a source closure can recreate
// all of its captured variables from the module's zero-sized sentinel. Go SSA
// represents a lexical capture as a pointer to the captured variable. Captured
// zero-sized variables are heap allocated, and LLGo already gives every such
// allocation the same permitted non-nil sentinel address.
//
// A non-synthetic function with a lexical parent is a source closure.
// Synthetic wrappers are deliberately excluded: a zero-sized method receiver
// can still carry a semantically significant nil/non-nil pointer value.
func (p *context) canElideZeroSizedClosureEnv(f *ssa.Function) bool {
	if f == nil || f.Parent() == nil || f.Synthetic != "" || len(f.FreeVars) == 0 {
		return false
	}
	for _, freeVar := range f.FreeVars {
		if !p.isElidableZeroSizedFreeVar(freeVar) {
			return false
		}
	}
	return true
}

func (p *context) isElidableZeroSizedFreeVar(freeVar *ssa.FreeVar) bool {
	ptr, ok := types.Unalias(p.patchType(freeVar.Type())).Underlying().(*types.Pointer)
	return ok && p.prog.SizeOf(p.type_(ptr.Elem(), llvmgen.GoDecl)) == 0
}

func (p *context) elidedZeroSizedFreeVar(b llvmgen.Builder, freeVar *ssa.FreeVar) llvmgen.Expr {
	typ := p.type_(freeVar.Type(), llvmgen.GoDecl)
	ptr := types.Unalias(p.patchType(freeVar.Type())).Underlying().(*types.Pointer)
	addr := b.Alloc(p.type_(ptr.Elem(), llvmgen.GoDecl), true)
	return b.Convert(typ, addr)
}

func isCgoExternSymbol(f *ssa.Function) bool {
	if f.Synthetic == ssawrap.CallWrapper {
		return false
	}
	name := f.Name()
	return isCgoCfunc(name) || isCgoCmacro(name) || isCgoC2func(name)
}

func isCgoCfpvar(name string) bool {
	return strings.HasPrefix(name, "_Cfpvar_")
}

func isCgoCfunc(name string) bool {
	return strings.HasPrefix(name, "_Cfunc_")
}

func isCgoC2func(name string) bool {
	return strings.HasPrefix(name, "_C2func_")
}

func isCgoCmacro(name string) bool {
	return strings.HasPrefix(name, "_Cmacro_")
}

func isCgoVar(name string) bool {
	return strings.HasPrefix(name, "_cgo_") || isCgoFuncPtrVar(name)
}

func isCgoFuncPtrVar(name string) bool {
	return strings.HasPrefix(name, "__cgo_")
}

func (p *context) methodValue(sel *types.Selection) *ssa.Function {
	f := p.goProg.MethodValue(sel)
	if f != nil && f.Pkg == nil && hasGenericInstantiation(f) {
		p.markLinkOnce(f)
	}
	return f
}

func (p *context) markLinkOnce(f *ssa.Function) {
	if p.linkOnceFns == nil {
		p.linkOnceFns = make(map[*ssa.Function]none)
	}
	p.linkOnceFns[f] = none{}
}

// needsLinkOnce reports whether f may be synthesized in multiple packages and
// therefore needs linkonce linkage when emitted on demand.
func (p *context) needsLinkOnce(f *ssa.Function) bool {
	if p.isCGULocalSynthetic(f) {
		return true
	}
	for ; f != nil; f = f.Parent() {
		if _, ok := p.linkOnceFns[f]; ok {
			return true
		}
		if hasGenericInstantiation(f) {
			return true
		}
	}
	return false
}

func hasGenericInstantiation(f *ssa.Function) bool {
	if f.Origin() != nil || len(f.TypeArgs()) != 0 {
		return true
	}
	if sig, ok := f.Type().(*types.Signature); ok && hasInstantiatedRecv(sig.Recv()) {
		return true
	}
	return hasInstantiatedMethodObject(f)
}

func hasInstantiatedMethodObject(f *ssa.Function) bool {
	obj, ok := f.Object().(*types.Func)
	if !ok {
		return false
	}
	if obj.Origin() != obj {
		return true
	}
	sig, ok := obj.Type().(*types.Signature)
	return ok && hasInstantiatedRecv(sig.Recv())
}

func hasInstantiatedRecv(recv *types.Var) bool {
	if recv == nil {
		return false
	}
	if recv.Origin() != recv {
		return true
	}
	if named := recvNamedOk(recv.Type()); named != nil {
		return hasTypeArgs(named)
	}
	return false
}

func (p *context) compileFuncDecl(pkg llvmgen.Package, f *ssa.Function) (llvmgen.Function, llvmgen.PyObjRef, int) {
	pkgTypes, name, ftype := p.funcName(f)
	if ftype == llvmIntrinsic {
		p.resolveLLVMIntrinsic(f, name)
		return nil, nil, llvmIntrinsic
	}
	simd, simdDecl := lookupSIMD(f, p.prog.Target().GOARCH)
	isMethodThunk := false
	if obj, ok := f.Object().(*types.Func); ok {
		if objSig, ok := obj.Type().(*types.Signature); ok && objSig.Recv() != nil && f.Signature.Recv() == nil {
			isMethodThunk = true
		}
	}
	simdDecl = simdDecl && !isMethodThunk && p.goPkg != nil && p.goPkg.Pkg != nil && simdPackageOf(f) == p.goPkg.Pkg
	if simdDecl {
		// Intrinsics also need real symbols for indirect calls and linker aliases.
		// Ordinary direct calls still use the same table to inline their lowering.
		obj := f.Object().(*types.Func)
		pkgTypes = obj.Pkg()
		name = llvmgen.FuncName(pkgTypes, obj.Name(), f.Signature.Recv(), false)
		ftype = goFunc
	}
	if ftype != goFunc {
		return nil, nil, ignoredFunc
	}
	sig := func() *types.Signature {
		oldGoFn := p.goFn
		p.goFn = f
		defer func() {
			p.goFn = oldGoFn
		}()
		return p.patchType(f.Signature).(*types.Signature)
	}()
	state := p.state
	isInit := (f.Name() == "init" && sig.Recv() == nil)
	if isInit && state == pkgHasPatch {
		name = initFnNameOfHasPatch(name)
		// TODO(xsw): pkg.init$guard has been set, change ssa.If to ssa.Jump
		if !p.options.DeclarationsOnly {
			block := f.Blocks[0].Instrs[1].(*ssa.If).Block()
			block.Succs[0], block.Succs[1] = block.Succs[1], block.Succs[0]
		}
	}

	fn := pkg.FuncOf(name)
	hasFreeVars := len(f.FreeVars) > 0
	elideFreeVarEnv := p.canElideZeroSizedClosureEnv(f)
	hasExplicitEnv := f.HasClosureEnv
	if !hasExplicitEnv {
		if decl, ok := f.Syntax().(*ast.FuncDecl); ok {
			fullName := declarationFuncName(llvmgen.PathOf(pkgTypes), decl, f.Object(), f.Signature.Recv())
			hasExplicitEnv = p.prog.HasClosureEnvDirective(p.goProg.Fset, fullName, decl.Pos())
		}
	}
	directFreeVarEnv := !elideFreeVarEnv && !hasExplicitEnv && p.canUseDirectSinglePtrClosureEnv(f)
	directFreeVarNullable := directFreeVarEnv && p.directClosureEnvNullable(f)
	hasCtx := hasFreeVars && !elideFreeVarEnv || hasExplicitEnv
	var ctx *types.Var
	if elideFreeVarEnv {
		dbgInstrln("==> NewZeroSizedClosure", name, "type:", sig)
	} else if directFreeVarEnv {
		dbgInstrln("==> NewDirectClosure", name, "type:", sig)
		ctx = p.makeDirectClosureEnv(f, pkgTypes, f.FreeVars[0])
	} else if hasFreeVars {
		dbgInstrln("==> NewClosure", name, "type:", sig)
		ctx = p.makeClosureCtx(f, pkgTypes, f.FreeVars)
	} else if hasExplicitEnv {
		dbgInstrln("==> NewEnvFunc", name, "type:", sig)
		ctx = types.NewVar(token.NoPos, nil, "$env", types.Typ[types.UnsafePointer])
	} else {
		dbgInstrln("==> NewFunc", name, "type:", sig.Recv(), sig, "ftype:", ftype)
	}
	if fn != nil {
		if fn.NeedsEnv() != hasCtx || fn.DirectEnv() != directFreeVarEnv || fn.DirectEnvNullable() != directFreeVarNullable {
			panic("conflicting closure environment ABI for " + name)
		}
		if fn.HasBody() {
			return fn, nil, goFunc
		}
	}
	if fn == nil || p.needsLinkOnce(f) {
		cc := llvmgen.CallConv(ftype)
		if target := p.prog.Target(); target != nil && target.GOARCH == "wasm" && target.WasmProfile != "" {
			// Executable-mode //export functions keep their final C symbol in
			// the defining package instead of going through the library wrapper
			// generated at final link. Give that entry the native wasm ABI so
			// Memory32 size_t/uintptr_t parameters remain i32 while the function
			// body continues to use the Go 64-bit word model.
			for _, exportName := range p.pkg.ExportFuncs() {
				if exportName == name {
					cc = llvmgen.CDecl
					break
				}
			}
		}
		if hasCtx {
			if directFreeVarEnv {
				fn = pkg.NewDirectEnvFunc(name, sig, cc, ctx, directFreeVarNullable, p.needsLinkOnce(f))
			} else {
				fn = pkg.NewEnvFunc(name, sig, cc, ctx, p.needsLinkOnce(f))
			}
		} else {
			fn = pkg.NewFuncEx(name, sig, cc, false, p.needsLinkOnce(f))
		}
	}
	p.markSIMDFMV(fn, f)
	if p.prog.Target().GOARCH == "wasm" {
		if decl, ok := f.Syntax().(*ast.FuncDecl); ok {
			fullName := declarationFuncName(llvmgen.PathOf(pkgTypes), decl, f.Object(), f.Signature.Recv())
			if module, importName, ok := p.prog.WasmImport(fullName); ok {
				fn.SetWasmImport(module, importName)
			}
		}
	}
	noInlineDirective := hasNoInlineDirective(f)
	runtimeStackNoInline := needsRuntimeStackNoInline(pkgTypes, f)
	pcLineNoInline := p.needsPCLineNoInline(f)
	usesRecover := p.functionUsesRecover(f)
	if disableInline || noInlineDirective || runtimeStackNoInline || pcLineNoInline || usesRecover {
		fn.Inline(llvmgen.NoInline)
	}
	if noInlineDirective || runtimeStackNoInline || pcLineNoInline || usesRecover {
		fn.DisableTailCalls()
	}
	if !disableInline && !noInlineDirective && (runtimeStackNoInline || pcLineNoInline || usesRecover) {
		fn.AllowSIMDDispatcherInlining()
	}
	p.funcs[f] = fn
	if p.options.DeclarationsOnly || !p.cguOwnsFunc(f) {
		return fn, nil, goFunc
	}
	isCgo := isCgoExternSymbol(f)
	if (len(f.Blocks) != 0 || simdDecl) && p.prog.FuncInfoMetadataEnabled() && p.inlineImports[f] == 0 {
		goName := fn.Name()
		if pkgTypes != nil {
			goName = funcName(pkgTypes, f, false)
		}
		pos := p.funcInfoPosition(f)
		if p.prog.Target().GOOS == "windows" && isRecoverTransparentWrapper(f) {
			pkg.EmitFuncInfoFlags(fn.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column, llvmgen.FuncInfoFlagWrapper)
		} else {
			pkg.EmitFuncInfo(fn.Name(), funcInfoDisplayName(goName), pos.Filename, pos.Line, pos.Column)
		}
	}
	if simdDecl {
		// Keep the defining entry visible to external linkname aliases, while
		// allowing it to share a COFF group with imported function-value entries.
		fn.Coalesce()
		p.buildSIMDMethodBody(fn, f, simd)
		return fn, nil, goFunc
	}
	if len(f.Blocks) != 0 {
		if result := simdPartialLoadType(f, p.prog.Target().GOARCH); result != nil {
			b := fn.MakeBody(1)
			value, count := b.SIMDLoadPartial(p.prog.Type(result, llvmgen.GoDecl), fn.Param(0))
			b.Return(value, count)
			b.EndBuild()
			b.Dispose()
			return fn, nil, goFunc
		}
	}
	if nblk := len(f.Blocks); nblk > 0 {
		var childInits []func()
		if len(f.AnonFuncs) > 0 {
			parentInits := p.inits
			p.inits = nil
			for _, af := range f.AnonFuncs {
				p.compileFuncDecl(pkg, af)
			}
			childInits = append(childInits, p.inits...)
			p.inits = parentInits
		}
		p.cgoCalled = false
		p.cgoArgs = nil
		p.cgoErrno = llvmgen.Nil
		if isCgo {
			fn.MakeBlocks(1)
		} else {
			fn.MakeBlocks(nblk) // to set fn.HasBody() = true
		}
		if f.Recover != nil { // set recover block
			fn.SetRecover(fn.Block(f.Recover.Index))
		}
		dbgEnabled := p.options.Debug
		dbgSymsEnabled := p.options.DebugSymbols && (f == nil || f.Origin() == nil)
		p.inits = append(p.inits, func() {
			oldFn, oldGoFn, oldOptPlan, oldMethodNilDerefChecks, oldCallerFrameMark := p.fn, p.goFn, p.optPlan, p.methodNilDerefChecks, p.callerFrameMark
			oldRecvNilDerefChecks := p.recvNilDerefChecks
			oldLocalityFunction := p.locality.function
			oldRecoverSlots, oldImplicitDeferResults := p.recoverSlots, p.implicitDeferResults
			oldSkipRunDefers := p.skipRunDefers
			oldGCRoots, oldGCClosureRoot := p.gcRoots, p.gcClosureRoot
			oldConcatPlans := p.concatPlans
			oldSafepointEntry, oldSafepoints := p.safepointEntry, p.safepoints
			p.fn = fn
			p.goFn = f
			fn.SetEscapeStackBytes(p.options.EscapeAnalysis.StackBytes(f))
			p.callerFrameMark = llvmgen.Nil
			p.locality.function = localityFunction{}
			p.state = state // restore pkgState when compiling funcBody
			p.skipRunDefers = nil
			if f.Recover != nil {
				p.recoverSlots = make(map[*ssa.Alloc]none)
			} else {
				p.recoverSlots = nil
			}
			defer func() {
				p.fn, p.goFn, p.optPlan, p.methodNilDerefChecks, p.callerFrameMark = oldFn, oldGoFn, oldOptPlan, oldMethodNilDerefChecks, oldCallerFrameMark
				p.recvNilDerefChecks = oldRecvNilDerefChecks
				p.locality.function = oldLocalityFunction
				p.recoverSlots = oldRecoverSlots
				p.implicitDeferResults = oldImplicitDeferResults
				p.skipRunDefers = oldSkipRunDefers
				p.gcRoots, p.gcClosureRoot = oldGCRoots, oldGCClosureRoot
				p.concatPlans = oldConcatPlans
				p.safepointEntry, p.safepoints = oldSafepointEntry, oldSafepoints
			}()
			p.phis = nil
			if dbgSymsEnabled {
				p.debugDIVars = make(map[*types.Var]llvmgen.DIVar)
				p.debugAllocVars = collectDebugAllocVariables(f)
				p.debugAllocObjects = collectDebugAllocObjects(p.debugAllocVars)
				p.debugStableParams = make(map[*types.Var]debugStableParam)
			} else {
				p.debugDIVars = nil
				p.debugAllocVars = nil
				p.debugAllocObjects = nil
				p.debugStableParams = nil
			}
			dbgGoSSADump(f)
			dbgInstrln("==> FuncBody", name)
			b := fn.NewBuilder()
			if dbgEnabled {
				pos := p.goProg.Fset.Position(f.Pos())
				bodyPos := p.getFuncBodyPos(f)
				b.DebugFunction(fn, debugFunctionScope(f), pos, bodyPos)
			}
			p.prepareExportedLocalContext(f)
			p.bvals = make(map[ssa.Value]llvmgen.Expr)
			p.mapLitLoops = collectLargeMapLits(f)
			p.applyMapLitPlans(p.mapLitLoops)
			p.prepareStringConcatPlans(f)
			p.optPlan = p.optPlanFor(f)
			if p.optPlan != nil {
				p.methodNilDerefChecks = p.optPlan.MethodNilDerefChecks
				p.recvNilDerefChecks = p.optPlan.RecvNilDerefChecks
			} else {
				p.methodNilDerefChecks = nil
				p.recvNilDerefChecks = nil
			}
			p.prepareCooperativeSafepoints(f, isCgo)
			p.prepareGCRoots(f, hasCtx)
			p.initGCRoots(b, f)
			off := make([]int, len(f.Blocks))
			if isCgo {
				p.cgoArgs = make([]llvmgen.Expr, len(f.Params))
				for i, param := range f.Params {
					p.cgoArgs[i] = p.compileValue(b, param)
				}
			} else {
				for i, block := range f.Blocks {
					off[i] = p.compilePhis(b, block)
				}
			}
			p.blkInfos = blocks.Infos(f.Blocks)
			if !isCgo {
				if p.canElideDeferSetjmp(f) {
					p.fn.SetDeferNoSetjmp(true)
					p.recoverSlots = nil
				}
				p.prepareLazyDeferInit(f)
			}
			i := 0
			for {
				block := f.Blocks[i]
				doModInit := (i == 1 && isInit)
				p.compileBlock(b, block, off[i], doModInit)
				if isCgo {
					// just process first block for performance
					break
				}
				if i = p.blkInfos[i].Next; i < 0 {
					break
				}
			}
			for _, phi := range p.phis {
				phi()
			}
			for _, childInit := range childInits {
				childInit()
			}
			p.panicSitePos = token.NoPos
			b.EndBuild()
		})
	}
	return fn, nil, goFunc
}

// funcInfoDisplayName normalizes anonymous functions to gc's pkg.fn.funcN
// reporting convention (our linker symbols use $N). Linker symbols are not
// affected.
func funcInfoDisplayName(goName string) string {
	return normalizeRuntimeAnonFuncName(goName)
}

func (p *context) optPlanFor(f *ssa.Function) *ssaopt.FunctionPlan {
	if f == nil || len(f.Blocks) == 0 {
		return nil
	}
	if p.options.OptPlan != nil {
		return p.options.OptPlan.Function(f)
	}
	var patchTypes map[string]*types.Package
	if len(p.patches) > 0 {
		patchTypes = make(map[string]*types.Package, len(p.patches))
		for path, patch := range p.patches {
			if patch.Types != nil {
				patchTypes[path] = patch.Types
			}
		}
	}
	plan, _ := ssaopt.PlanFunction(f, ssaopt.Config{
		TypeCtx:               p.prog.TypeContext(),
		OptLevel:              p.options.OptLevel,
		GCRoots:               p.prog.GCRootsEnabled(),
		DeadcodeDrop:          p.prog.DeadcodeDropEnabled(),
		CooperativeSafepoints: p.prog.CooperativeSafepointsEnabled(),
		Escape:                p.options.EscapeAnalysis,
		PatchTypes:            patchTypes,
		RuntimePkg:            p.prog.RuntimePkg(),
	})
	return plan
}

func hasNoInlineDirective(f *ssa.Function) bool {
	if f != nil && f.NoInline {
		return true
	}
	return hasFuncDirective(f, "go:noinline")
}

func hasFuncDirective(f *ssa.Function, name string) bool {
	decl, _ := f.Syntax().(*ast.FuncDecl)
	if decl == nil || decl.Doc == nil {
		return false
	}
	for _, item := range directive.ParseGroup(decl.Doc) {
		if item.Name == name {
			return true
		}
	}
	return false
}

func needsRuntimeStackNoInline(pkg *types.Package, f *ssa.Function) bool {
	if pkg == nil || f == nil || f.Signature.Recv() != nil {
		return false
	}
	switch pkg.Path() {
	case "runtime", "github.com/xgo-dev/llgo/runtime/internal/lib/runtime":
		switch f.Name() {
		case "Caller", "Callers", "callers":
			return true
		}
	case "github.com/xgo-dev/llgo/runtime/internal/clite/debug":
		return f.Name() == "StackTrace"
	}
	return false
}

func (p *context) needsPCLineNoInline(f *ssa.Function) bool {
	if p == nil || f == nil || !p.prog.FuncInfoSitesEnabled() || !p.trackCallerFrames || !p.runtimeCallerFuncs[f] {
		return false
	}
	if !canEmitPCLineLabelsForTarget(p.prog.Target()) {
		return false
	}
	return p.pkg != nil && canTrackCallerFramesForPackage(p.pkg.Path())
}

func (p *context) getFuncBodyPos(f *ssa.Function) token.Position {
	if f.Object() != nil {
		if fn, ok := f.Object().(*types.Func); ok && fn.Scope() != nil {
			return p.goProg.Fset.Position(fn.Scope().Pos())
		}
	}
	return p.goProg.Fset.Position(f.Pos())
}

func (p *context) funcInfoPosition(f *ssa.Function) token.Position {
	if f == nil {
		return token.Position{}
	}
	pos := f.Pos()
	switch syntax := f.Syntax().(type) {
	case *ast.FuncDecl:
		if syntax.Body != nil && len(syntax.Body.List) != 0 {
			pos = syntax.Body.List[0].Pos()
		}
	case *ast.FuncLit:
		if syntax.Body != nil && len(syntax.Body.List) != 0 {
			pos = syntax.Body.List[0].Pos()
		}
	}
	position := p.goProg.Fset.Position(pos)
	position.Filename = runtimeSourceFilename(
		p.prog.Target(),
		directiveFilename(p.goProg.Fset, pos, position.Filename, p.sourceLine),
	)
	return position
}

// runtimeSourceFilename uses the slash-separated spelling emitted by the Go
// toolchain for Windows runtime metadata. In particular, log.Lshortfile strips
// the last slash itself, so storing a native backslash path would expose the
// full source path. Keep the conversion target-aware because a backslash is a
// valid filename character on Unix.
func runtimeSourceFilename(target *llvmgen.Target, filename string) string {
	if target != nil && target.GOOS == "windows" {
		return strings.ReplaceAll(filename, `\`, "/")
	}
	return filename
}

// directiveFilename normalizes a //line-directive-adjusted filename to the
// Go runtime's spelling. The package loader expands a relative directive
// (`//line relative.go:1`) to an absolute path under the declaring
// file's directory, but gc reports the directive text verbatim; empty
// directive filenames print as "??". Positions without a directive pass
// through untouched.
func directiveFilename(fset *token.FileSet, pos token.Pos, adjusted string, sourceLine func(string, int) (string, bool)) string {
	if pos == token.NoPos || fset == nil {
		return adjusted
	}
	originalPos := fset.PositionFor(pos, false)
	original := originalPos.Filename
	if original == "" || adjusted == original {
		return adjusted
	}
	if adjusted == "" {
		return "??"
	}
	// go/scanner expands a relative //line filename against the source
	// directory. On Windows it also treats a leading slash as relative, even
	// though cmd/compile and runtime.Caller preserve that rooted spelling.
	// Recover the directive text before applying the path-based fallback.
	// This is only needed for adjusted positions, so ordinary files do not pay
	// for the backward source scan.
	if filename, ok := precedingLineDirectiveFilename(originalPos, sourceLine); ok {
		return filename
	}
	if rel, err := filepath.Rel(filepath.Dir(original), adjusted); err == nil &&
		rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return adjusted
}

func precedingLineDirectiveFilename(pos token.Position, sourceLine func(string, int) (string, bool)) (string, bool) {
	if sourceLine == nil || pos.Filename == "" || pos.Line <= 1 {
		return "", false
	}
	for line := pos.Line - 1; line >= 1; line-- {
		text, ok := sourceLine(pos.Filename, line)
		if !ok {
			return "", false
		}
		text = strings.TrimSuffix(text, "\r")
		if !strings.HasPrefix(text, "//line ") {
			continue
		}
		filename, previous, ok := parseLineDirectiveFilename(text[len("//line "):])
		if !ok {
			continue
		}
		if previous {
			// //line :line:column inherits the previous adjusted filename;
			// the FileSet already contains the correct value.
			return "", false
		}
		if filename == "" {
			return "??", true
		}
		// cmd/compile and runtime.Caller preserve the spelling in the //line
		// directive. In particular, filepath.Clean would turn a rooted slash
		// path into a backslash path on Windows.
		return filename, true
	}
	return "", false
}

func parseLineDirectiveFilename(text string) (filename string, previous, ok bool) {
	const maxLineColumn = 1 << 30
	last := strings.LastIndexByte(text, ':')
	if last < 0 {
		return "", false, false
	}
	lineOrColumn, err := strconv.ParseUint(text[last+1:], 10, 32)
	if err != nil || lineOrColumn == 0 || lineOrColumn > maxLineColumn {
		return "", false, false
	}

	filename = text[:last]
	if second := strings.LastIndexByte(filename, ':'); second >= 0 {
		if line, err := strconv.ParseUint(filename[second+1:], 10, 32); err == nil {
			if line == 0 || line > maxLineColumn {
				return "", false, false
			}
			filename = filename[:second]
			previous = filename == ""
		}
	}
	return filename, previous, true
}

func isGlobal(v *types.Var) bool {
	// Package scopes, including copies made by typepatch, are direct children
	// of Universe. Avoid formatting every declaration in the scope.
	scope := v.Parent()
	return scope != nil && scope.Parent() == types.Universe
}

func (p *context) debugRefVariable(ref *ssa.DebugRef) *types.Var {
	variable, _ := ref.Object().(*types.Var)
	if variable == nil || variable.IsField() || isGlobal(variable) {
		return nil
	}
	if p.debugAllocObjects[variable] {
		// The variable already has a declaration tied to its real storage.
		// At any optimization level, a value DebugRef for an aggregate would
		// replace it with a snapshot instead of tracking later memory writes.
		return nil
	}
	return variable
}

// needsDebugValue protects source variables before executable lowering omits
// their values. Optimized builds may still discard these debug-only uses.
func (p *context) needsDebugValue(v ssa.Value) bool {
	if !p.options.DebugSymbols || p.prog.Target().OptLevel != optlevel.O0 {
		return false
	}
	refs := v.Referrers()
	if refs == nil {
		return false
	}
	for _, use := range *refs {
		ref, ok := use.(*ssa.DebugRef)
		if !ok || ref.IsAddr || ref.Parent().Origin() != nil {
			continue
		}
		if variable := p.debugRefVariable(ref); variable != nil && variable.Name() != "_" {
			return true
		}
	}
	return false
}

func (p *context) debugRef(b llvmgen.Builder, v *ssa.DebugRef) {
	variable := p.debugRefVariable(v)
	if variable == nil {
		return
	}
	if stable, ok := p.debugStableParams[variable]; ok {
		if stable.value == v.X && stable.block == v.Block() {
			return
		}
		value, exists := p.debugRefValue(b, v.X)
		if !exists {
			return
		}
		b.DIStore(stable.home, value)
		stable.value = v.X
		stable.block = v.Block()
		p.debugStableParams[variable] = stable
		return
	}
	pos := p.goProg.Fset.Position(v.Pos())
	value, exists := p.debugRefValue(b, v.X)
	if !exists {
		return
	}
	fn := v.Parent()
	dbgVar := p.getLocalVariable(b, fn, variable)
	scope := variable.Parent()
	diScope := b.DIScope(p.fn, scope)
	if v.IsAddr {
		if fv, ok := v.X.(*ssa.FreeVar); ok && p.isDirectCaptureByValueFreeVar(fv) {
			b.DIValue(variable, value, dbgVar, diScope, pos, b.Func.Block(v.Block().Index))
			return
		}
		b.DIDeclare(variable, value, dbgVar, diScope, pos, b.Func.Block(v.Block().Index))
	} else {
		b.DIValue(variable, value, dbgVar, diScope, pos, b.Func.Block(v.Block().Index))
	}
}

func (p *context) debugRefValue(b llvmgen.Builder, value ssa.Value) (llvmgen.Expr, bool) {
	if iv, ok := value.(instrOrValue); ok {
		// DebugRef is metadata-only. Do not rematerialize an SSA value that
		// executable lowering deliberately omitted.
		result, exists := p.bvals[iv]
		return result, exists
	}
	return p.compileValue(b, value), true
}

func (p *context) debugParams(b llvmgen.Builder, f *ssa.Function) {
	b.DIClosureEnv(p.fset.Position(f.Pos()), p.fn.Block(0))
	if p.options.DebuggerFrames && p.prog.Target().GOARCH == "wasm" {
		b.DIWasmMemory(p.fset.Position(f.Pos()), p.fn.Block(0))
	}
	params := f.Params
	if llvmgen.HasNameValist(f.Signature) {
		// C ellipsis has no fixed parameter slot. For example, the promoted
		// CFmt.Printf wrapper has only its receiver before the variadic tail.
		params = params[:len(params)-1]
	}
	for i, param := range params {
		variable := param.Object().(*types.Var)
		if p.debugAllocObjects[variable] {
			continue
		}
		pos := p.goProg.Fset.Position(param.Pos())
		v := p.compileValue(b, param)
		ty := param.Type()
		argNo := i + 1
		div := b.DIVarParam(p.fn, pos, param.Name(), p.type_(ty, llvmgen.GoDecl), argNo)
		if p.debugDIVars != nil {
			p.debugDIVars[variable] = div
		}
		if home := b.DIParamWithHome(variable, v, div, p.fn, pos, p.fn.Block(0)); !home.IsNil() {
			p.debugStableParams[variable] = debugStableParam{
				home: home, value: param, block: f.Blocks[0],
			}
		}
	}
}

func (p *context) compileBlock(b llvmgen.Builder, block *ssa.BasicBlock, n int, doModInit bool) llvmgen.BasicBlock {
	// A control-flow edge can enter this block without executing the preceding
	// block's anchor, so deduplication must never cross a block boundary.
	p.lastPCLineFile = ""
	p.lastPCLineLine = 0
	p.panicSitePos = token.NoPos
	oldLocalBlock := p.locality.function.block
	p.locality.function.block = block
	defer func() { p.locality.function.block = oldLocalBlock }()
	var last int
	var pyModInit bool
	var prog = p.prog
	var pkg = p.pkg
	var fn = p.fn
	var instrs = block.Instrs[n:]
	var ret = fn.Block(block.Index)
	b.SetBlock(ret)
	if block.Index == 0 {
		p.prepareImplicitDeferResults(b, block.Parent())
	}
	if block.Index == 0 && p.functionUsesRecover(block.Parent()) {
		b.BindRecoverFrame()
	}
	if block.Index == 0 {
		p.enterExportedLocalContext(b)
	}
	if block.Index == 0 && p.shouldTrackCallerFrames() {
		p.pushCallerLocationFrame(b, block.Parent())
	}
	if block.Index == 0 && p.options.Trace && !strings.HasPrefix(fn.Name(), "github.com/xgo-dev/llgo/runtime/internal/runtime.Print") {
		b.Printf("call " + fn.Name() + "\n\x00")
	}
	// place here to avoid wrong current-block
	if p.options.DebugSymbols && block.Parent().Origin() == nil && block.Index == 0 {
		p.debugParams(b, block.Parent())
	}
	if block.Index == 0 && p.safepointEntry {
		p.emitCooperativeSafepoint(b)
	}

	if doModInit {
		p.initializeLocalGuards(b)
		if p.state != pkgInPatch {
			p.applyEmbedInits(b)
		}
		if pyModInit = p.pyMod != ""; pyModInit {
			last = len(instrs) - 1
			instrs = instrs[:last]
		} else if p.state != pkgHasPatch {
			// TODO(xsw): confirm pyMod don't need to call AfterInit
			p.initAfter = func() {
				pkg.AfterInit(b, ret)
			}
		}
	}

	fnName := block.Parent().Name()
	cgoReturned := false
	isCgoCfunc := isCgoCfunc(fnName)
	isCgoC2 := isCgoC2func(fnName)
	isCgoCmacro := isCgoCmacro(fnName)
	initializers := p.options.GuardedInitializers[block]
	var initEnd llvmgen.BasicBlock
	for i, instr := range instrs {
		if len(initializers) != 0 && instr == initializers[0].First {
			body := fn.MakeBlock()
			initEnd = fn.MakeBlock()
			guard := DefineInitializerGuard(pkg, InitializerGuardName(initializers[0].Global), true)
			b.If(b.Load(guard.Expr), body, initEnd)
			b.SetBlockEx(body, llvmgen.AtEnd, false)
		}
		if p.isCooperativeSafepoint(instr) {
			p.emitCooperativeSafepoint(b)
		}
		if i == 1 && doModInit && p.state == pkgInPatch { // in patch package but no pkgFNoOldInit
			initFnNameOld := initFnNameOfHasPatch(p.fn.Name())
			fnOld := pkg.NewFunc(initFnNameOld, llvmgen.NoArgsNoRet, llvmgen.CDecl)
			b.Call(fnOld.Expr)
		}
		if isCgoCfunc || isCgoC2 || isCgoCmacro {
			switch instr := instr.(type) {
			case *ssa.Alloc:
				// Cfunc/C2func return the direct C call's SSA value. Their gc
				// argument/result frame is unused after this rewrite. Cmacro
				// still loads its result through the generated address.
				if isCgoCmacro {
					p.compileInstr(b, instr)
				}
			case *ssa.UnOp:
				// load cgo function pointer
				varName := instr.X.Name()
				if instr.Op == token.MUL && strings.HasPrefix(varName, "_cgo_") {
					p.cgoSymbols = append(p.cgoSymbols, varName)
					p.compileInstr(b, instr)
				}
			case *ssa.Call:
				if isCgoCmacro {
					p.cgoRet = p.compileValue(b, instr.Call.Args[0])
					p.cgoCalled = true
				} else {
					// call c function
					p.compileInstr(b, instr)
					p.cgoCalled = true
				}
			case *ssa.Return:
				// return cgo function result
				if isCgoCmacro {
					ty := p.type_(instr.Results[0].Type(), llvmgen.GoDecl)
					p.cgoRet.Type = p.prog.Pointer(ty)
					p.cgoRet = b.Load(p.cgoRet)
				} else {
					p.cgoReturn(b, isCgoC2)
					cgoReturned = true
					continue
				}
				b.Return(p.cgoRet)
				cgoReturned = true
			}
		} else {
			p.compileInstr(b, instr)
			if len(initializers) != 0 && instr == initializers[0].Store {
				b.Jump(initEnd)
				b.ContinueAt(initEnd)
				initializers = initializers[1:]
			}
			// llgo.unreachable is an LLVM terminator. Go SSA still appends a
			// synthetic Return for a direct tail call, so do not lower that
			// Return into the already-terminated LLVM block. Restrict this to
			// the tail form; branching successors can carry phis and need a
			// separate control-flow rewrite rather than silently dropping an
			// edge here.
			if p.isDirectTailUnreachableCall(instr, instrs[i+1:]) {
				break
			}
		}
	}
	// is cgo cfunc but not return yet, some funcs has multiple blocks
	if (isCgoCfunc || isCgoC2 || isCgoCmacro) && !cgoReturned {
		if !p.cgoCalled {
			panic("cgo cfunc not called")
		}
		for _, block := range block.Parent().Blocks {
			for _, instr := range block.Instrs {
				if _, ok := instr.(*ssa.Return); ok {
					p.cgoReturn(b, isCgoC2)
					goto end
				}
			}
		}
	}
end:
	if pyModInit {
		jump := block.Instrs[n+last].(*ssa.Jump)
		jumpTo := p.jumpTo(jump)
		modPath := p.pyMod
		modName := pysymPrefix + modPath
		modPtr := pkg.PyNewModVar(modName, true).Expr
		mod := b.Load(modPtr)
		cond := b.BinOp(token.NEQ, mod, prog.Nil(mod.Type))
		newBlk := fn.MakeBlock()
		b.If(cond, jumpTo, newBlk)
		b.SetBlockEx(newBlk, llvmgen.AtEnd, false)
		b.Store(modPtr, b.PyImportMod(modPath))
		b.Jump(jumpTo)
	}
	return ret
}

func (p *context) isDirectTailUnreachableCall(instr ssa.Instruction, tail []ssa.Instruction) bool {
	call, ok := instr.(*ssa.Call)
	if !ok || call.Call.IsInvoke() {
		return false
	}
	fn, ok := call.Call.Value.(*ssa.Function)
	if !ok {
		return false
	}
	_, name, kind := p.funcName(fn)
	if kind != llgoInstr || llgoInstrs[name] != llgoUnreachable {
		return false
	}
	sawRunDefers := false
	for _, instr := range tail {
		switch instr.(type) {
		case *ssa.DebugRef:
		case *ssa.RunDefers:
			if sawRunDefers {
				return false
			}
			sawRunDefers = true
		case *ssa.Return:
			return true
		default:
			return false
		}
	}
	return false
}

const (
	RuntimeInit = llvmgen.PkgRuntime + ".init"
)

func isAny(t types.Type) bool {
	if t, ok := t.Underlying().(*types.Interface); ok {
		return t.Empty()
	}
	return false
}

func intVal(v ssa.Value) int64 {
	if c, ok := v.(*ssa.Const); ok {
		if iv, exact := constant.Int64Val(c.Value); exact {
			return iv
		}
	}
	panic("intVal: ssa.Value is not a const int")
}

type unOpDerefAction uint8

const (
	unOpDerefLoad unOpDerefAction = iota
	unOpDerefSkipDirectFreeVar
	unOpDerefChecked
	unOpDerefElideCompare
	unOpDerefUnusedSkip
	unOpDerefUnusedAssert
	unOpDerefElideLargeMakeInterface
	unOpDerefTrampoline
)

// classifyUnOpDeref is the single source of truth for how *ssa.UnOp{Op: MUL}
// lowers pointer dereferences. Both compileInstrOrValue and defer setjmp
// elision's non-nil proofs consult this helper so elided derefs are never
// mistaken for executed runtime nil checks.
func (p *context) classifyUnOpDeref(v *ssa.UnOp) unOpDerefAction {
	if fv, ok := v.X.(*ssa.FreeVar); ok && p.isDirectCaptureByValueFreeVar(fv) {
		return unOpDerefSkipDirectFreeVar
	}
	if _, ok := p.recvNilDerefChecks[v]; ok {
		return unOpDerefChecked
	}
	if _, ok := p.methodNilDerefChecks[v]; ok {
		return unOpDerefChecked
	}
	if canElideArrayCompareLoad(v) || p.canElideStructZeroCompareLoad(v) {
		return unOpDerefElideCompare
	}
	if first, count := nonDebugUseCount(v); count == 0 {
		if skipUnusedArrayDeref(v) && !isEffectfulArrayPointerDeref(v) {
			return unOpDerefUnusedSkip
		}
		return unOpDerefUnusedAssert
	} else if count == 1 {
		if _, ok := first.(*ssa.MakeInterface); ok {
			if t := p.type_(v.Type(), llvmgen.GoDecl); t.RawType() != nil && p.isLargeNonPointerValue(t) {
				return unOpDerefElideLargeMakeInterface
			}
		}
	}
	if trampolineCName(v.X.Name()) != "" {
		return unOpDerefTrampoline
	}
	return unOpDerefLoad
}

func trampolineCName(name string) string {
	prefix, ok := strings.CutSuffix(name, "_trampoline_addr")
	if !ok {
		return ""
	}
	return strings.TrimPrefix(prefix, "libc_")
}

func skipUnusedArrayDeref(v *ssa.UnOp) bool {
	if v.Op != token.MUL {
		return false
	}
	block := v.Block()
	if block == nil || len(block.Succs) != 1 || !strings.HasPrefix(block.Succs[0].Comment, "rangeindex.") {
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) != 0 {
		return false
	}
	if _, ok := v.Type().Underlying().(*types.Array); !ok {
		return false
	}
	return true
}

func shouldAssertDirectNilDeref(v *ssa.UnOp) bool {
	if v.Op != token.MUL {
		return false
	}
	if _, ok := v.X.(*ssa.Parameter); !ok {
		return false
	}
	switch types.Unalias(v.Type()).Underlying().(type) {
	case *types.Basic, *types.Pointer, *types.Chan, *types.Map, *types.Slice, *types.Interface:
		return true
	}
	return false
}

func (p *context) cgoErrnoType() types.Type {
	if p.cgoErrnoTy != nil {
		return p.cgoErrnoTy
	}
	if pkg := p.goProg.ImportedPackage("syscall"); pkg != nil {
		if obj := pkg.Pkg.Scope().Lookup("Errno"); obj != nil {
			p.cgoErrnoTy = obj.Type()
			return p.cgoErrnoTy
		}
	}
	p.cgoErrnoTy = types.Typ[types.Int32]
	return p.cgoErrnoTy
}

func (p *context) cgoReturn(b llvmgen.Builder, isCgoC2 bool) {
	if !isCgoC2 {
		b.Return(p.cgoRet)
		return
	}
	sig := p.fn.Type.RawType().(*types.Signature)
	if sig.Results().Len() != 2 {
		panic("cgo C2func should return (result, error)")
	}
	p.cgoC2Return(b, p.cgoRet, sig.Results().At(1).Type())
}

func (p *context) cgoC2Return(b llvmgen.Builder, ret llvmgen.Expr, errType types.Type) {
	errTy := p.type_(errType, llvmgen.GoDecl)
	nilSlot := b.AllocU(errTy)
	b.Store(nilSlot, p.prog.Zero(errTy))
	nilErr := b.Load(nilSlot)
	if p.cgoErrno.IsNil() {
		b.Return(ret, nilErr)
		return
	}
	i32 := p.type_(types.Typ[types.Int32], llvmgen.GoDecl)
	errno := p.cgoErrno
	if !types.Identical(errno.RawType(), i32.RawType()) {
		errno = b.Convert(i32, errno)
	}
	zero := p.prog.Zero(i32)
	cond := b.BinOp(token.NEQ, errno, zero)
	errnoVal := b.Convert(p.type_(p.cgoErrnoType(), llvmgen.GoDecl), errno)
	errIface := b.MakeInterface(errTy, errnoVal)
	fn := b.Func
	errBlk := fn.MakeBlock()
	okBlk := fn.MakeBlock()
	b.If(cond, errBlk, okBlk)
	b.SetBlockEx(errBlk, llvmgen.AtEnd, false)
	b.Return(ret, errIface)
	b.SetBlockEx(okBlk, llvmgen.AtEnd, false)
	b.Return(ret, nilErr)
}

func (p *context) isVArgs(v ssa.Value) (ret []llvmgen.Expr, ok bool) {
	switch v := v.(type) {
	case *ssa.Alloc:
		ret, ok = p.vargs[v] // varargs: this is a varargs index
	}
	return
}

func (p *context) checkVArgs(v *ssa.Alloc, t *types.Pointer) bool {
	if v.Comment == "varargs" { // this maybe a varargs allocation
		if arr, ok := t.Elem().(*types.Array); ok {
			if isAny(arr.Elem()) && isAllocVargs(p, v) {
				p.vargs[v] = make([]llvmgen.Expr, arr.Len())
				return true
			}
		}
	}
	return false
}

func (p *context) skipSyntheticMakeSliceAlloc(v *ssa.Alloc) bool {
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) != 1 {
		return false
	}
	slice, ok := refs[0].(*ssa.Slice)
	if !ok {
		return false
	}
	_, ok = p.syntheticMakeSliceCap(slice)
	return ok
}

func (p *context) compileSyntheticMakeSlice(b llvmgen.Builder, v *ssa.Slice) (llvmgen.Expr, bool) {
	capacity, ok := p.syntheticMakeSliceCap(v)
	if !ok {
		return llvmgen.Expr{}, false
	}
	t := p.type_(v.Type(), llvmgen.GoDecl)
	length := p.compileValue(b, v.High)
	alloc := v.X.(*ssa.Alloc)
	if p.stackStorage(alloc) {
		array := alloc.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Array)
		return b.MakeSliceStackCapacity(t, length, capacity, array.Len()), true
	}
	return b.MakeSlice(t, length, capacity), true
}

func (p *context) syntheticMakeSliceCap(v *ssa.Slice) (llvmgen.Expr, bool) {
	alloc, ok := v.X.(*ssa.Alloc)
	if !ok || alloc.Comment != "makeslice" || v.Low != nil || v.High == nil || v.Max != nil {
		return llvmgen.Expr{}, false
	}
	t, ok := alloc.Type().(*types.Pointer)
	if !ok {
		return llvmgen.Expr{}, false
	}
	arr, ok := t.Elem().(*types.Array)
	if !ok {
		return llvmgen.Expr{}, false
	}
	if high, ok := v.High.(*ssa.Const); ok {
		if n, exact := constant.Int64Val(high.Value); exact && n >= 0 && n <= arr.Len() {
			return llvmgen.Expr{}, false
		}
	}
	return p.prog.IntVal(uint64(arr.Len()), p.prog.Int()), true
}

func (p *context) markRecoverSlot(v *ssa.Alloc, heap bool) {
	if p.recoverSlots == nil || heap {
		return
	}
	p.recoverSlots[v] = none{}
}

func (p *context) isRecoverSlotAddr(v ssa.Value) bool {
	if p.recoverSlots == nil {
		return false
	}
	switch v := v.(type) {
	case *ssa.Alloc:
		_, ok := p.recoverSlots[v]
		return ok
	case *ssa.FieldAddr:
		return p.isRecoverSlotAddr(v.X)
	case *ssa.IndexAddr:
		return p.isRecoverSlotAddr(v.X)
	}
	return false
}

func isAllocVargs(ctx *context, v *ssa.Alloc) bool {
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) == 0 {
		return false
	}
	n := len(refs)
	lastref := refs[n-1]
	if i, ok := lastref.(*ssa.Slice); ok {
		if refs, _ = nonDebugReferrers(i); len(refs) == 1 {
			var call *ssa.CallCommon
			switch ref := refs[0].(type) {
			case *ssa.Call:
				call = &ref.Call
			case *ssa.Defer:
				call = &ref.Call
			case *ssa.Go:
				call = &ref.Call
			default:
				return false
			}
			if call.IsInvoke() {
				return llvmgen.HasNameValist(call.Signature())
			}
			return ctx.funcKind(call.Value) == fnHasVArg
		}
	}
	return false
}

func isPhi(i ssa.Instruction) bool {
	_, ok := i.(*ssa.Phi)
	return ok
}

func (p *context) compilePhis(b llvmgen.Builder, block *ssa.BasicBlock) int {
	fn := p.fn
	ret := fn.Block(block.Index)
	b.SetBlockEx(ret, llvmgen.AtEnd, false)
	if ninstr := len(block.Instrs); ninstr > 0 {
		if isPhi(block.Instrs[0]) {
			n := 1
			for n < ninstr && isPhi(block.Instrs[n]) {
				n++
			}
			rets := make([]llvmgen.Expr, n) // TODO(xsw): check to remove this
			for i := 0; i < n; i++ {
				iv := block.Instrs[i].(*ssa.Phi)
				rets[i] = p.compilePhi(b, iv)
			}
			for i := 0; i < n; i++ {
				iv := block.Instrs[i].(*ssa.Phi)
				p.bvals[iv] = rets[i]
				p.publishGCRoot(b, iv, rets[i])
			}
			return n
		}
	}
	return 0
}

func (p *context) compilePhi(b llvmgen.Builder, v *ssa.Phi) (ret llvmgen.Expr) {
	phi := b.Phi(p.type_(v.Type(), llvmgen.GoDecl))
	ret = phi.Expr
	p.phis = append(p.phis, func() {
		preds := v.Block().Preds
		bblks := make([]llvmgen.BasicBlock, len(preds))
		for i, pred := range preds {
			bblks[i] = p.fn.Block(pred.Index)
		}
		edges := v.Edges
		phi.AddIncoming(b, bblks, func(i int, blk llvmgen.BasicBlock) llvmgen.Expr {
			b.SetBlockEx(blk, llvmgen.BeforeLast, false)
			return p.compileValue(b, edges[i])
		})
	})
	return
}

func (p *context) compileInstrOrValue(b llvmgen.Builder, iv instrOrValue, asValue bool) (ret llvmgen.Expr) {
	if cached, ok := p.bvals[iv]; ok {
		if asValue {
			return cached
		}
		if _, ok := iv.(*ssa.Alloc); ok {
			return cached
		}
	}
	if asValue {
		// Allocations are order-independent and are normally emitted in their
		// SSA instruction order. Some self-hosted go/ssa graphs expose an Alloc
		// through an operand first; materialize it on demand and let the cache
		// suppress the later duplicate emission. Keep rejecting every effectful
		// or otherwise order-dependent instruction here.
		if _, ok := iv.(*ssa.Alloc); !ok {
			// Do not format iv through its String method here. An incomplete SSA
			// instruction can panic while formatting, hiding this compiler error and,
			// on affected Windows hosts, turning the diagnostic into a hardware fault.
			log.Panicf("unreachable: %T\n", iv)
		}
	}
	if _, ok := p.gcRoots[iv]; ok {
		defer func() {
			p.publishGCRoot(b, iv, ret)
		}()
	}
	switch v := iv.(type) {
	case *ssa.Call:
		if len(p.options.GuardPackageInitCalls) != 0 && p.compileGuardedPackageInit(b, v) {
			return
		}
		if concrete := p.directReflectTypeFactory(v); concrete != nil {
			ret = p.emitDirectReflectTypeFactory(b, v, concrete)
			break
		}
		if src := ssaopt.FreshNilAppendSource(v); src != nil {
			ret = b.AppendFreshSliceToNil(p.type_(v.Type(), llvmgen.GoDecl), p.compileValue(b, src))
			break
		}
		p.checkMethodCallReceiver(b, v, &v.Call)
		ret = p.callExInstr(b, llvmgen.Call, v, &v.Call, nil)
		if p.rangeFuncCallNeedsDeferDrain(&v.Call) {
			b.DeferStackDrain()
		}
	case *ssa.BinOp:
		if parts, planned := p.concatPlans[v]; planned {
			if parts == nil {
				return
			}
			useStackBuffer := p.stackStorage(v) && concatMayFitStackBuffer(parts)
			ret = b.StringConcat(p.compileValues(b, parts, 0), p.type_(v.Type(), llvmgen.GoDecl), useStackBuffer)
			break
		}
		if value, ok := foldConstComparison(v); ok {
			ret = p.prog.BoolVal(value)
			break
		}
		if isUntypedNilConst(v.X) && isUntypedNilConst(v.Y) {
			switch v.Op {
			case token.EQL:
				ret = p.prog.BoolVal(true)
				break
			case token.NEQ:
				ret = p.prog.BoolVal(false)
				break
			}
			if !ret.IsNil() {
				break
			}
		}
		if typ, ok := v.X.Type().Underlying().(*types.Array); ok && (v.Op == token.EQL || v.Op == token.NEQ) {
			xaddr, yaddr := llvmgen.Nil, llvmgen.Nil
			if !llvmgen.CanInlineArrayEqual(typ) {
				xaddr = p.arrayCompareAddr(b, v.X)
				yaddr = p.arrayCompareAddr(b, v.Y)
			}
			var x, y llvmgen.Expr
			if !xaddr.IsNil() && !yaddr.IsNil() {
				// The runtime helper consumes the proven-stable addresses. Keep
				// typed placeholders for ArrayBinOp without materializing the
				// otherwise unused aggregate loads.
				x = p.prog.Zero(p.type_(v.X.Type(), llvmgen.GoDecl))
				y = p.prog.Zero(p.type_(v.Y.Type(), llvmgen.GoDecl))
			} else {
				x = p.compileValueAs(b, v.X, v.Y.Type())
				y = p.compileValueAs(b, v.Y, v.X.Type())
			}
			ret = b.ArrayBinOp(v.Op, x, y, xaddr, yaddr)
		} else if typ, ok := v.X.Type().Underlying().(*types.Struct); ok && (v.Op == token.EQL || v.Op == token.NEQ) {
			xaddr, yaddr := llvmgen.Nil, llvmgen.Nil
			size := p.prog.SizeOf(p.type_(v.X.Type(), llvmgen.GoDecl))
			if p.prog.IsRegularMemory(v.X.Type()) && !llvmgen.CanInlineStructEqual(typ, size, p.prog.GoWordSize()) {
				xaddr = p.structZeroCompareAddr(b, v.X, v.Y, v)
				yaddr = p.structZeroCompareAddr(b, v.Y, v.X, v)
			}
			x := p.prog.Zero(p.type_(v.X.Type(), llvmgen.GoDecl))
			if xaddr.IsNil() {
				x = p.compileValueAs(b, v.X, v.Y.Type())
			}
			y := p.prog.Zero(p.type_(v.Y.Type(), llvmgen.GoDecl))
			if yaddr.IsNil() {
				y = p.compileValueAs(b, v.Y, v.X.Type())
			}
			ret = b.StructBinOp(v.Op, x, y, xaddr, yaddr)
		} else {
			x := p.compileValueAs(b, v.X, v.Y.Type())
			y := p.compileValueAs(b, v.Y, v.X.Type())
			ret = b.BinOpEx(v.Op, x, y, !p.stackStorage(v))
		}
	case *ssa.UnOp:
		pointerNilChecked := false
		if v.Op == token.MUL {
			switch p.classifyUnOpDeref(v) {
			case unOpDerefSkipDirectFreeVar:
				ret = p.fn.DirectEnvValue(b)
				p.bvals[iv] = ret
				return ret
			case unOpDerefChecked:
				if pos, ok := p.recvNilDerefChecks[v]; ok {
					p.recordPanicSite(b, pos)
				}
				return p.compileCheckedDeref(b, v)
			case unOpDerefElideCompare:
				return
			case unOpDerefUnusedSkip:
				_ = p.compileValue(b, v.X)
				return
			case unOpDerefUnusedAssert:
				x := p.compileValue(b, v.X)
				p.recordPanicSite(b, v.Pos())
				if !skipUnusedArrayDeref(v) {
					// Elide the unused load, but keep an explicit nil check so the
					// Go dereference still panics instead of relying on a trapping load.
					p.assertNilDerefBase(b, v.X)
				}
				b.AssertNilDeref(x)
				return
			case unOpDerefElideLargeMakeInterface:
				// Skip the load: the MakeInterface handler below copies
				// from the original pointer and preserves the nil check.
				return
			case unOpDerefTrampoline:
				// "libc_XXX_trampoline_addr" -> "XXX"
				cname := p.remapTrampolineCName(trampolineCName(v.X.Name()))
				fnSig := p.syscallFnSig(0)
				cfn := b.Pkg.NewFunc(cname, fnSig, llvmgen.CDecl)
				ret = b.Convert(p.type_(types.Typ[types.Uintptr], llvmgen.GoDecl), cfn.Expr)
				p.bvals[iv] = ret
				return ret
			case unOpDerefLoad:
				if isEffectfulArrayPointerDeref(v) {
					x := p.compileValue(b, v.X)
					p.recordPanicSite(b, v.Pos())
					b.AssertNilDeref(x)
					pointerNilChecked = true
				}
			}
		}
		x := p.compileValue(b, v.X)
		if v.Op != token.ARROW {
			p.recordPanicSite(b, v.Pos())
		}
		if v.Op == token.ARROW {
			ret = b.Recv(x, v.CommaOk)
		} else {
			if v.Op == token.MUL {
				nilGuard := p.needsRecoverableNilGuard(v.X)
				typ := p.type_(v.Type(), llvmgen.GoDecl)
				zeroSized := typ.RawType() != nil && p.isZeroSizedValue(typ)
				interfaceCompare := isInterfaceCompareDeref(v)
				if nilGuard || zeroSized || interfaceCompare {
					// Preserve p.bvals: a branch-local reload would break SSA dominance.
					p.emitNilDerefBaseCheck(b, v.X)
				}
				_, field := v.X.(*ssa.FieldAddr)
				checkPointer := !field && (interfaceCompare || shouldAssertDirectNilDeref(v) || nilGuard)
				if checkPointer && !pointerNilChecked {
					b.AssertNilDeref(x)
				}
			}
			ret = b.UnOp(v.Op, x)
			if v.Op == token.MUL && p.isRecoverSlotAddr(v.X) {
				ret = ret.SetVolatile(true)
			}
		}
	case *ssa.ChangeType:
		t := v.Type()
		if isUntypedNilConst(v.X) {
			ret = p.nilOf(t)
			break
		}
		x := p.compileValue(b, v.X)
		ret = b.ChangeType(p.type_(t, llvmgen.GoDecl), x)
	case *ssa.Convert:
		t := v.Type()
		if isUntypedNilConst(v.X) {
			ret = p.nilOf(t)
			break
		}
		x := p.compileValue(b, v.X)
		if decision, ok := p.options.EscapeAnalysis.LookupDecision(v); ok && decision.ReadOnly {
			if _, stringResult := t.Underlying().(*types.Basic); stringResult {
				ret = b.ReadOnlyBytesString(p.type_(t, llvmgen.GoDecl), x)
			} else {
				ret = b.ReadOnlyStringBytes(p.type_(t, llvmgen.GoDecl), x)
			}
		} else {
			ret = b.ConvertEx(p.type_(t, llvmgen.GoDecl), x, !p.stackStorage(v))
		}
	case *ssa.FieldAddr:
		x := p.compileValue(b, v.X)
		p.recordPanicSite(b, v.Pos())
		if p.isAddressOfFieldAddr(v) {
			b.AssertNilDeref(x)
		}
		ret = b.FieldAddr(x, v.Field)
	case *ssa.Alloc:
		var ap ssaopt.AllocPlan
		hasPlan := false
		if p.optPlan != nil {
			ap, hasPlan = p.optPlan.Allocs[v]
		}
		// An allocation with no uses has no observable result. In particular,
		// do not emit a runtime GC call for an unused composite literal.
		if hasPlan {
			if ap.Dead {
				return
			}
		} else if refs, ok := nonDebugReferrers(v); ok && len(refs) == 0 {
			return
		}
		t := v.Type().(*types.Pointer)
		if p.checkVArgs(v, t) { // varargs: this maybe a varargs allocation
			return
		}
		if p.skipSyntheticMakeSliceAlloc(v) {
			return
		}
		elem := p.type_(t.Elem(), llvmgen.GoDecl)
		var heap, hoistToEntry, noScan, uintptrEsc, recoverVolatile bool
		if hasPlan {
			heap = ap.Heap
			hoistToEntry = ap.HoistToEntry
			noScan = ap.NoScan
			uintptrEsc = ap.UintptrEscapes
			recoverVolatile = ap.RecoverVolatile && p.recoverSlots != nil
		} else {
			hoistToEntry = true
			if p.goFn != nil && (p.goFn.Synthetic == "package initializer" || p.goFn.Name() == "init") {
				inLoop := false
				if blk := v.Block(); blk != nil && blk.Index < len(p.blkInfos) {
					inLoop = p.blkInfos[blk.Index].Kind == llvmgen.DeferInLoop
				}
				hoistToEntry = inLoop
			}
			heap = !p.stackStorage(v)
			uintptrEsc = heap && uintptrEscapesBackingArray(v)
			noScan = !elem.RawType().HasPtrData() && !uintptrEsc
			recoverVolatile = !heap && p.recoverSlots != nil
		}
		if heap && uintptrEsc {
			// The pragma gives uintptr arguments pointer lifetime semantics.
			// Pending go/defer calls retain their pointees through this array.
			ret = b.AllocZ(p.prog.IntVal(p.prog.SizeOf(elem), p.prog.Uintptr()))
			ret.Type = p.prog.Pointer(elem)
		} else if recoverVolatile {
			// SjLj restores the entry stack pointer. Recover-visible slots
			// must survive that reset, including in package initializers.
			ret = b.AllocWithPlan(elem, false, true, true, noScan)
		} else {
			ret = b.AllocWithPlan(elem, heap, hoistToEntry, false, noScan)
		}
		p.debugAlloc(b, v, ret)
		p.markRecoverSlot(v, heap)
	case *ssa.IndexAddr:
		vx := v.X
		if _, ok := p.isVArgs(vx); ok { // varargs: this is a varargs index
			return
		}
		x := p.compileValue(b, vx)
		idx := p.compileValue(b, v.Index)
		p.recordPanicSite(b, v.Pos())
		if isPointerGoType(vx.Type()) && p.needsRecoverableNilGuard(vx) {
			p.emitNilDerefBaseCheck(b, vx)
		}
		checkBounds := true
		if p.optPlan != nil {
			if bp, ok := p.optPlan.Bounds[v]; ok {
				checkBounds = bp.CheckBounds
			}
		}
		ret = b.IndexAddrEx(x, idx, checkBounds)
	case *ssa.Index:
		x := p.compileValue(b, v.X)
		idx := p.compileValue(b, v.Index)
		p.recordPanicSite(b, v.Pos())
		checkBounds := true
		if p.optPlan != nil {
			if bp, ok := p.optPlan.Bounds[v]; ok {
				checkBounds = bp.CheckBounds
			}
		}
		ret = b.IndexEx(x, idx, checkBounds, func() (addr llvmgen.Expr, zero bool) {
			switch n := v.X.(type) {
			case *ssa.Const:
				zero = true
			case *ssa.UnOp:
				addr = p.compileValue(b, n.X)
			}
			return
		})
	case *ssa.Lookup:
		x := p.compileValue(b, v.X)
		idx := p.compileValue(b, v.Index)
		ret = b.Lookup(x, idx, v.CommaOk)
	case *ssa.Slice:
		if makeSlice, ok := p.compileSyntheticMakeSlice(b, v); ok {
			ret = makeSlice
			break
		}
		vx := v.X
		if _, ok := p.isVArgs(vx); ok { // varargs: this is a varargs slice
			return
		}
		var low, high, max llvmgen.Expr
		x := p.compileValue(b, vx)
		if v.Low != nil {
			low = p.compileValue(b, v.Low)
		}
		if v.High != nil {
			high = p.compileValue(b, v.High)
		}
		if v.Max != nil {
			max = p.compileValue(b, v.Max)
		}
		p.recordPanicSite(b, v.Pos())
		if isPointerGoType(vx.Type()) && p.needsRecoverableNilGuard(vx) {
			p.emitNilDerefBaseCheck(b, vx)
		}
		checkBounds := true
		if p.optPlan != nil {
			if bp, ok := p.optPlan.Bounds[v]; ok {
				checkBounds = bp.CheckBounds
			}
		}
		ret = b.SliceEx(x, low, high, max, checkBounds)
		ret.Type = p.type_(v.Type(), llvmgen.GoDecl)
	case *ssa.MakeInterface:
		if p.keepAliveDataOnly(v) {
			ret = b.MakeInterfaceDataOnlyEx(p.type_(v.Type(), llvmgen.GoDecl), p.compileValue(b, v.X), !p.stackStorage(v))
			break
		}
		if p.finalizerDataOnly(v) {
			ret = b.MakeInterfaceDataOnly(p.type_(v.Type(), llvmgen.GoDecl), p.compileValue(b, v.X))
			break
		}
		if refs, _ := nonDebugReferrers(v); len(refs) == 1 {
			switch ref := refs[0].(type) {
			case *ssa.Store:
				if va, ok := ref.Addr.(*ssa.IndexAddr); ok {
					if _, ok = p.isVArgs(va.X); ok { // varargs: this is a varargs store
						return
					}
				}
			case *ssa.Call:
				if fn, ok := ref.Call.Value.(*ssa.Function); ok {
					if _, _, ftype := p.funcOf(fn); ftype == llgoFuncAddr || ftype == llgoFuncPCABI0 { // llgo.funcAddr/funcPCABI0
						return
					}
				}
			}
		}
		t := p.type_(v.Type(), llvmgen.GoDecl)
		if isUntypedNilConst(v.X) {
			ret = p.prog.Nil(t)
			break
		}
		if unop, ok := v.X.(*ssa.UnOp); ok && unop.Op == token.MUL {
			if vt := p.type_(unop.Type(), llvmgen.GoDecl); vt.RawType() != nil {
				if p.isLargeNonPointerValue(vt) || p.isZeroSizedValue(vt) {
					if ptr := p.compileValue(b, unop.X); ptr.Type != nil {
						p.assertNilDerefBase(b, unop.X)
						ret = b.MakeInterfaceFromPtr(t, ptr)
						break
					}
				}
			}
		}
		x := p.compileValue(b, v.X)
		heap := !p.stackStorage(v)
		noScan := !x.Type.RawType().HasPtrData()
		if p.optPlan != nil {
			if ib, ok := p.optPlan.IfaceBoxes[v]; ok {
				heap = ib.Kind != ssaopt.IfaceBoxStack
				noScan = ib.NoScan
			}
		}
		ret = b.MakeInterfaceWithPlan(t, x, heap, noScan)
	case *ssa.MakeSlice:
		t := p.type_(v.Type(), llvmgen.GoDecl)
		nLen := p.compileValue(b, v.Len)
		// Only dynamic-length *ssa.MakeSlice uses MakeSliceRounded; constant-length
		// make([]T, k) lowers to an array Alloc whose capacity equals k.
		if ssaopt.FreshNilAppendAllocation(v) {
			ret = b.MakeSliceRounded(t, nLen)
			break
		}
		nCap := p.compileValue(b, v.Cap)
		ret = b.MakeSliceEx(t, nLen, nCap, !p.stackStorage(v))
	case *ssa.MakeMap:
		var nReserve llvmgen.Expr
		t := p.type_(v.Type(), llvmgen.GoDecl)
		if v.Reserve != nil {
			nReserve = p.compileValue(b, v.Reserve)
		}
		ret = b.MakeMapEx(t, nReserve, !p.stackStorage(v))
	case *ssa.MakeClosure:
		p.checkBoundMethodReceiver(b, v)
		fn := p.compileValue(b, v.Fn)
		var bindings []llvmgen.Expr
		goFn, _ := v.Fn.(*ssa.Function)
		if !p.canElideZeroSizedClosureEnv(goFn) {
			bindings = make([]llvmgen.Expr, len(v.Bindings))
			for i, binding := range v.Bindings {
				if goFn != nil && i < len(goFn.FreeVars) && p.options.EscapeAnalysis.CaptureByValue(goFn.FreeVars[i]) {
					if fv, ok := binding.(*ssa.FreeVar); ok && p.isDirectCaptureByValueFreeVar(fv) {
						bindings[i] = p.fn.DirectEnvValue(b)
						continue
					}
					bindings[i] = b.Load(p.compileValue(b, binding))
					continue
				}
				bindings[i] = p.compileValue(b, binding)
			}
		}
		ret = b.MakeClosureEx(fn, bindings, !p.stackStorage(v))
	case *ssa.TypeAssert:
		x := p.compileValue(b, v.X)
		t := p.type_(v.AssertedType, llvmgen.GoDecl)
		p.recordPanicSite(b, v.Pos())
		handled := false
		if p.optPlan != nil {
			if ic, ok := p.optPlan.IfaceConvs[v]; ok {
				if ic.Kind == ssaopt.IfaceConvStaticSuccess && ic.KnownType != nil {
					ret = b.TypeAssertStaticSuccess(x, t, ic.KnownType, v.CommaOk)
					handled = true
				} else if ic.Kind == ssaopt.IfaceConvStaticFail && v.CommaOk {
					ret = b.TypeAssertStaticFailOk(t)
					handled = true
				}
			}
		}
		if !handled {
			ret = b.TypeAssert(x, t, v.CommaOk)
		}
	case *ssa.Extract:
		x := p.compileValue(b, v.Tuple)
		ret = b.Extract(x, v.Index)
	case *ssa.Range:
		x := p.compileValue(b, v.X)
		// Go's opaque iterator is consumed by Next in this invocation; source
		// code cannot publish it or capture it in an asynchronous operation.
		ret = b.RangeBorrowed(x)
	case *ssa.Next:
		var typ llvmgen.Type
		if !v.IsString {
			typ = p.type_(v.Iter.(*ssa.Range).X.Type(), llvmgen.GoDecl)
		}
		iter := p.compileValue(b, v.Iter)
		ret = b.Next(typ, iter, v.IsString)
	case *ssa.ChangeInterface:
		t := p.type_(v.Type(), llvmgen.GoDecl)
		x := p.compileValue(b, v.X)
		if p.optPlan != nil {
			if ic, ok := p.optPlan.IfaceConvs[v]; ok && ic.Kind == ssaopt.IfaceConvKnownConcrete && ic.KnownType != nil {
				ret = b.ChangeInterfaceKnown(t, x, ic.KnownType)
				break
			}
		}
		ret = b.ChangeInterface(t, x)
	case *ssa.Field:
		x := p.compileValue(b, v.X)
		ret = b.Field(x, v.Field)
	case *ssa.MakeChan:
		t := v.Type()
		size := p.compileValue(b, v.Size)
		ret = b.MakeChan(p.type_(t, llvmgen.GoDecl), size)
	case *ssa.Select:
		states := make([]*llvmgen.SelectState, len(v.States))
		for i, s := range v.States {
			states[i] = &llvmgen.SelectState{
				Chan: p.compileValue(b, s.Chan),
				Send: s.Dir == types.SendOnly,
			}
			if s.Send != nil {
				states[i].Value = p.compileValue(b, s.Send)
			}
		}
		ret = b.Select(states, v.Blocking)
	case *ssa.SliceToArrayPointer:
		t := p.type_(v.Type(), llvmgen.GoDecl)
		x := p.compileValue(b, v.X)
		p.recordPanicSite(b, v.Pos())
		checkBounds := true
		if p.optPlan != nil {
			if bp, ok := p.optPlan.Bounds[v]; ok {
				checkBounds = bp.CheckBounds
			}
		}
		ret = b.SliceToArrayPointerEx(x, t, checkBounds)
	default:
		panic(fmt.Sprintf("compileInstrAndValue: unknown instr - %T\n", iv))
	}
	p.bvals[iv] = ret
	return ret
}

// isEffectfulArrayPointerDeref reports whether v is an array dereference that
// must be evaluated even though range, len, or cap only needs the static array
// length. The language specification requires evaluation when the operand
// contains a function call or channel receive. See Go issue 72844.
func isEffectfulArrayPointerDeref(v *ssa.UnOp) bool {
	if v == nil || v.Op != token.MUL {
		return false
	}
	if _, ok := types.Unalias(v.Type()).Underlying().(*types.Array); !ok {
		return false
	}
	if !arrayPointerOperandHasEffectAfter(v.X, v.Pos(), nil) {
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) == 0 {
		return ok
	}
	if len(refs) != 1 {
		return false
	}
	call, ok := refs[0].(*ssa.Call)
	if !ok {
		return false
	}
	builtin, ok := call.Common().Value.(*ssa.Builtin)
	return ok && (builtin.Name() == "len" || builtin.Name() == "cap")
}

func arrayPointerOperandHasEffectAfter(v ssa.Value, after token.Pos, seen map[ssa.Value]bool) bool {
	if v == nil || seen[v] {
		return false
	}
	if seen == nil {
		seen = make(map[ssa.Value]bool)
	}
	seen[v] = true

	instr, ok := v.(ssa.Instruction)
	if !ok {
		return false
	}
	if pos := instr.Pos(); after.IsValid() && pos.IsValid() && pos <= after {
		// SSA eliminates local assignments. Do not mistake a call that produced
		// the assigned value for a call contained in the len, cap, or range
		// expression itself.
		return false
	}
	switch v := v.(type) {
	case *ssa.Call:
		return true
	case *ssa.UnOp:
		if v.Op == token.ARROW {
			return true
		}
	}
	for _, operand := range instr.Operands(nil) {
		if operand != nil && arrayPointerOperandHasEffectAfter(*operand, after, seen) {
			return true
		}
	}
	return false
}

func isInterfaceCompareDeref(v *ssa.UnOp) bool {
	if _, ok := types.Unalias(v.Type()).Underlying().(*types.Interface); !ok {
		return false
	}
	switch v.X.(type) {
	case *ssa.Alloc, *ssa.Extract, *ssa.FieldAddr, *ssa.FreeVar, *ssa.Global, *ssa.IndexAddr:
		return false
	}
	refs, ok := nonDebugReferrers(v)
	if !ok || len(refs) != 1 {
		return false
	}
	bin, ok := refs[0].(*ssa.BinOp)
	return ok && (bin.Op == token.EQL || bin.Op == token.NEQ)
}

func isUntypedNilConst(v ssa.Value) bool {
	c, ok := v.(*ssa.Const)
	if !ok || c.Value != nil {
		return false
	}
	basic, ok := c.Type().Underlying().(*types.Basic)
	return ok && basic.Kind() == types.UntypedNil
}

func foldConstComparison(v *ssa.BinOp) (bool, bool) {
	switch v.Op {
	case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
	default:
		return false, false
	}
	x, xok := v.X.(*ssa.Const)
	y, yok := v.Y.(*ssa.Const)
	if !xok || !yok || x.Value == nil || y.Value == nil {
		return false, false
	}
	return constant.Compare(x.Value, v.Op, y.Value), true
}

func (p *context) nilOf(typ types.Type) llvmgen.Expr {
	return p.prog.Nil(p.type_(typ, llvmgen.GoDecl))
}

func (p *context) compileValueAs(b llvmgen.Builder, v ssa.Value, typ types.Type) llvmgen.Expr {
	if isUntypedNilConst(v) {
		return p.nilOf(typ)
	}
	return p.compileValue(b, v)
}

func (p *context) arrayCompareAddr(b llvmgen.Builder, v ssa.Value) llvmgen.Expr {
	addr, ok := immutableLocalArrayLoadAddr(v)
	if !ok {
		return llvmgen.Nil
	}
	return p.compileValue(b, addr)
}

// structZeroCompareAddr reuses the source address for an immediately compared
// aggregate load. The other operand is a zero constant, so there is no second
// load, and structZeroCompareLoad has verified that no executable instruction
// occurs before the comparison, so the address still holds the loaded value.
func (p *context) structZeroCompareAddr(b llvmgen.Builder, value, other ssa.Value, comparison *ssa.BinOp) llvmgen.Expr {
	load := structZeroCompareLoad(value, other, comparison)
	if load == nil {
		return llvmgen.Nil
	}
	addr := p.compileValue(b, load.X)
	p.recordPanicSite(b, load.Pos())
	p.assertNilDerefBase(b, load.X)
	b.AssertNilDeref(addr)
	return addr
}

func (p *context) canElideStructZeroCompareLoad(load *ssa.UnOp) bool {
	if load == nil {
		return false
	}
	comparison, ok := singleNonDebugReferrer(load).(*ssa.BinOp)
	if !ok || (comparison.Op != token.EQL && comparison.Op != token.NEQ) {
		return false
	}
	typ, ok := load.Type().Underlying().(*types.Struct)
	if !ok {
		return false
	}
	if !p.prog.IsRegularMemory(load.Type()) {
		return false
	}
	size := p.prog.SizeOf(p.type_(load.Type(), llvmgen.GoDecl))
	if llvmgen.CanInlineStructEqual(typ, size, p.prog.GoWordSize()) {
		return false
	}
	other := comparison.X
	if other == load {
		other = comparison.Y
	}
	return structZeroCompareLoad(load, other, comparison) != nil
}

func structZeroCompareLoad(value, other ssa.Value, comparison *ssa.BinOp) *ssa.UnOp {
	load, ok := value.(*ssa.UnOp)
	if !ok || load.Op != token.MUL || load.Block() == nil || load.Block() != comparison.Block() {
		return nil
	}
	zero, ok := other.(*ssa.Const)
	if !ok || zero.Value != nil {
		return nil
	}
	if _, ok := zero.Type().Underlying().(*types.Struct); !ok {
		return nil
	}
	seenLoad := false
	for _, instruction := range load.Block().Instrs {
		switch instruction {
		case load:
			seenLoad = true
		case comparison:
			if seenLoad {
				return load
			}
		default:
			if seenLoad {
				if _, ok := instruction.(*ssa.DebugRef); !ok {
					return nil
				}
			}
		}
	}
	return nil
}

// canElideArrayCompareLoad reports whether every executable use of load is a
// non-inline equality comparison whose two operands can both be read from
// proven-stable local storage. Such comparisons never consume the aggregate
// value itself, so generating its load only increases the pre-optimization IR.
func canElideArrayCompareLoad(load *ssa.UnOp) bool {
	if load == nil || load.Op != token.MUL {
		return false
	}
	typ, ok := load.Type().Underlying().(*types.Array)
	if !ok || llvmgen.CanInlineArrayEqual(typ) {
		return false
	}
	if _, ok := immutableLocalArrayLoadAddr(load); !ok {
		return false
	}
	refs, available := nonDebugReferrers(load)
	if !available || len(refs) == 0 {
		return false
	}
	for _, ref := range refs {
		bin, ok := ref.(*ssa.BinOp)
		if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
			return false
		}
		var other ssa.Value
		switch {
		case bin.X == load:
			other = bin.Y
		case bin.Y == load:
			other = bin.X
		default:
			return false
		}
		if _, ok := immutableLocalArrayLoadAddr(other); !ok {
			return false
		}
	}
	return true
}

// immutableLocalArrayLoadAddr recognizes array values loaded from a local
// allocation that cannot change after the load. Reusing the allocation lets
// equality helpers read the value in place, as cmd/compile does for its
// addressable comparison operands, and avoids scalarizing a copied array.
func immutableLocalArrayLoadAddr(v ssa.Value) (ssa.Value, bool) {
	load, ok := v.(*ssa.UnOp)
	if !ok || load.Op != token.MUL {
		return nil, false
	}
	if _, ok := load.Type().Underlying().(*types.Array); !ok {
		return nil, false
	}
	alloc, ok := load.X.(*ssa.Alloc)
	if !ok || alloc.Heap {
		return nil, false
	}
	if !immutableArrayAddrUses(alloc, load, make(map[ssa.Value]bool)) {
		return nil, false
	}
	return load.X, true
}

func immutableArrayAddrUses(ptr ssa.Value, load *ssa.UnOp, seen map[ssa.Value]bool) bool {
	if seen[ptr] {
		return true
	}
	seen[ptr] = true
	refs, available := nonDebugReferrers(ptr)
	if !available {
		return false
	}
	for _, ref := range refs {
		switch ref := ref.(type) {
		case *ssa.IndexAddr:
			if ref.X != ptr || !immutableArrayAddrUses(ref, load, seen) {
				return false
			}
		case *ssa.FieldAddr:
			if ref.X != ptr || !immutableArrayAddrUses(ref, load, seen) {
				return false
			}
		case *ssa.UnOp:
			if ref.X != ptr || ref.Op != token.MUL {
				return false
			}
		case *ssa.Store:
			if ref.Addr != ptr || !instructionPrecedes(ref, load) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func instructionPrecedes(before, after ssa.Instruction) bool {
	block := before.Block()
	if block == nil || block != after.Block() {
		return false
	}
	for _, instr := range block.Instrs {
		if instr == before {
			return true
		}
		if instr == after {
			break
		}
	}
	return false
}

func (p *context) needsRecoverableNilGuard(addr ssa.Value) bool {
	// A derived address can be non-nil while its original base is nil, and
	// aggregate loads may fault inside a lowered memcpy rather than a Go frame.
	// WebAssembly also has mapped address zero and non-recoverable memory traps.
	// Runtime support packages maintain their own pointer invariants; routing an
	// internal failure through the recoverable user-panic path makes almost the
	// entire runtime reachable from every checked load and store.
	if llvmgen.IsRuntimeSupportPackage(p.pkg.Path()) || ssaopt.IsKnownNonNilAddr(addr) || ssaopt.IsWrapNilCheckCall(addr) {
		return false
	}
	if p.prog.Target().GOARCH == "wasm" {
		return true
	}
	if index, ok := addr.(*ssa.IndexAddr); ok {
		if _, slice := types.Unalias(index.X.Type()).Underlying().(*types.Slice); slice {
			// A successful slice bounds check establishes a valid element
			// address. Rechecking its data pointer adds impossible failure
			// returns that can obscure finite string results during LTO.
			return false
		}
	}
	ptr, ok := types.Unalias(addr.Type()).Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	// Small-offset native scalar accesses fault in the unmapped zero page.
	// Guard derived fields only when their combined offset can leave it.
	if field, ok := addr.(*ssa.FieldAddr); ok && p.fieldOutsideNilGuardPage(field) {
		return true
	}
	// Aggregates may be split or lowered to a foreign memcpy instead of
	// faulting at a recoverable Go instruction, even at offset zero.
	switch elem := types.Unalias(ptr.Elem()).Underlying().(type) {
	case *types.Array, *types.Struct, *types.Slice, *types.Interface:
		return true
	case *types.Basic:
		if elem.Kind() == types.String {
			return true
		}
	}
	return false
}

func (p *context) fieldOutsideNilGuardPage(field *ssa.FieldAddr) bool {
	const guardPage = 4096
	offset := 0
	for {
		part, ok := p.offsetOfFieldAddr(field)
		if !ok || part < 0 || part >= guardPage-offset {
			return true
		}
		offset += part
		parent, ok := field.X.(*ssa.FieldAddr)
		if !ok {
			return false
		}
		field = parent
	}
}

// assertNilDerefBase uses pointer-returning checks to rewrite p.bvals. Keep its
// traversal in sync with emitNilDerefBaseCheck, which emits cold failure
// branches while preserving cached addresses and their SSA dominance.
func (p *context) assertNilDerefBase(b llvmgen.Builder, addr ssa.Value) {
	switch addr := addr.(type) {
	case *ssa.UnOp:
		if addr.Op != token.MUL || ssaopt.IsKnownNonNilAddr(addr.X) || ssaopt.IsWrapNilCheckCall(addr.X) {
			return
		}
		p.compileCheckedDeref(b, addr)
	case *ssa.FieldAddr:
		if ssaopt.IsKnownNonNilAddr(addr.X) || ssaopt.IsWrapNilCheckCall(addr.X) {
			return
		}
		p.assertNilDerefBase(b, addr.X)
		base := p.compileValue(b, addr.X)
		if isPointerGoType(addr.X.Type()) {
			base = b.NilDerefCheck(base)
		}
		p.bvals[addr] = b.FieldAddr(base, addr.Field)
	}
}

func (p *context) jumpTo(v *ssa.Jump) llvmgen.BasicBlock {
	fn := p.fn
	succs := v.Block().Succs
	return fn.Block(succs[0].Index)
}

func (p *context) getDebugLocScope(v *ssa.Function, pos token.Pos) *types.Scope {
	funcScope := debugFunctionScope(v)
	if funcScope == nil {
		return nil
	}
	return funcScope.Innermost(pos)
}

func (p *context) compileInstr(b llvmgen.Builder, instr ssa.Instruction) {
	if p.nilCheckBlock != instr.Block() {
		// Facts are local to the current source block. Inlining can revisit
		// the same callee SSA graph from different caller branches.
		p.nilCheckBlock = instr.Block()
		p.nilCheckedPointers = nil
	}
	p.panicSitePos = token.NoPos
	if _, ok := p.staticInitInstrs[instr]; ok {
		return
	}
	if p.options.Debug && instr.Parent().Origin() == nil {
		if _, isDebugRef := instr.(*ssa.DebugRef); !isDebugRef {
			scope := p.getDebugLocScope(instr.Parent(), instr.Pos())
			if scope != nil {
				diScope := b.DIScope(p.fn, scope)
				pos := p.fset.Position(instr.Pos())
				b.DISetCurrentDebugLocation(diScope, pos)
			}
		}
	}
	if iv, ok := instr.(instrOrValue); ok {
		p.compileInstrOrValue(b, iv, false)
		return
	}
	switch v := instr.(type) {
	case *ssa.Store:
		if _, ok := p.staticInitStores[v]; ok {
			return
		}
		va := v.Addr
		if va, ok := va.(*ssa.IndexAddr); ok {
			if args, ok := p.isVArgs(va.X); ok { // varargs: this is a varargs store
				idx := intVal(va.Index)
				val := v.Val
				if vi, ok := val.(*ssa.MakeInterface); ok {
					val = vi.X
				}
				args[idx] = p.compileValue(b, val)
				return
			}
		}
		if isBlankFieldStore(va) {
			_ = p.compileValue(b, v.Val)
			return
		}
		if p.rewrites != nil {
			if g, ok := va.(*ssa.Global); ok {
				if _, ok := p.rewriteInitStore(v, g); ok {
					return
				}
			}
		}
		ptr := p.compileValue(b, va)
		val := p.compileValue(b, v.Val)
		nilGuard := p.needsRecoverableNilGuard(va)
		// Preserve the store's source site for both explicit checks and
		// hardware faults, whose PC points at the store instruction itself.
		if nilGuard || !ssaopt.IsKnownNonNilAddr(va) && !ssaopt.IsWrapNilCheckCall(va) {
			p.recordPanicSite(b, v.Pos())
		}
		if nilGuard {
			// A field assignment evaluates its RHS before faulting on a nil
			// destination. Check the original base here, not at FieldAddr.
			p.emitNilDerefBaseCheck(b, va)
			if _, field := va.(*ssa.FieldAddr); !field {
				b.AssertNilDeref(ptr)
			}
		}
		store := b.Store(ptr, val)
		if p.isRecoverSlotAddr(va) {
			store.SetVolatile(true)
		}
	case *ssa.Jump:
		jmpb := p.jumpTo(v)
		b.Jump(jmpb)
	case *ssa.Return:
		runDefers := p.returnNeedsImplicitRunDefers(v)
		if runDefers {
			p.spillImplicitDeferResults(b, v)
			p.recordPanicLocation(b, p.deferRunPos(v.Pos()))
			p.emitPCLineLabel(b, p.deferRunPos(v.Pos()))
			b.RunDefers()
		}
		var results []llvmgen.Expr
		if n := len(v.Results); n > 0 {
			results = make([]llvmgen.Expr, n)
			for i, r := range v.Results {
				// A deferred call may change a named result independently of the
				// SSA value in Return.Results. An unnamed result, conversely,
				// must retain its pre-defer SSA value even though that value may
				// not dominate the shared RunDefers continuation. Reload either
				// kind from its entry-block storage after RunDefers.
				if runDefers {
					if slot := p.namedResultSlot(i); slot != nil {
						results[i] = b.Load(p.compileValue(b, slot))
						continue
					}
					results[i] = b.Load(p.implicitDeferResultSlot(i))
					continue
				}
				results[i] = p.compileValue(b, r)
			}
		}
		if p.shouldTrackCallerFrames() {
			p.popCallerLocationFrame(b)
		}
		p.leaveExportedLocalContext(b)
		b.Return(results...)
	case *ssa.If:
		fn := p.fn
		cond := p.compileValue(b, v.Cond)
		succs := v.Block().Succs
		thenb := fn.Block(succs[0].Index)
		elseb := fn.Block(succs[1].Index)
		b.If(cond, thenb, elseb)
	case *ssa.MapUpdate:
		if p.compileMapLitUpdate(b, v) {
			return
		}
		m := p.compileValue(b, v.Map)
		key := p.compileValue(b, v.Key)
		var val llvmgen.Expr
		if expr, ok := p.staticMapSliceValues[v]; ok {
			val = expr
		} else {
			val = p.compileValue(b, v.Value)
		}
		p.recordPanicSite(b, v.Pos())
		b.MapUpdate(m, key, val)
	case *ssa.Defer:
		p.checkMethodCallReceiver(b, v, &v.Call)
		if v.DeferStack != nil {
			p.callDeferStack(b, p.blkInfos[v.Block().Index].Kind, &v.Call, v.DeferStack, v.Parent())
			return
		}
		p.call(b, p.blkInfos[v.Block().Index].Kind, &v.Call)
	case *ssa.Go:
		p.checkMethodCallReceiver(b, v, &v.Call)
		p.call(b, llvmgen.Go, &v.Call)
	case *ssa.RunDefers:
		if p.skipRunDefers[v.Block()] {
			return
		}
		p.recordPanicLocation(b, p.deferRunPos(v.Pos()))
		p.emitPCLineLabel(b, p.deferRunPos(v.Pos()))
		b.RunDefers()
	case *ssa.Panic:
		arg := p.compileValue(b, v.X)
		p.recordPanicLocation(b, v.Pos())
		// panic is not a Call instruction, so callEx's statement anchor
		// does not cover it; the panic snapshot attributes the panicking
		// frame to this pc (issue5856 wants the panic line, not the
		// nearest call's).
		p.emitPCLineLabel(b, v.Pos())
		b.Panic(arg)
	case *ssa.Send:
		ch := p.compileValue(b, v.Chan)
		x := p.compileValue(b, v.X)
		p.recordPanicSite(b, v.Pos())
		b.Send(ch, x)
	case *ssa.DebugRef:
		if p.options.DebugSymbols && v.Parent().Origin() == nil {
			p.debugRef(b, v)
		}
	default:
		panic(fmt.Sprintf("compileInstr: unknown instr - %T\n", instr))
	}
}

func (p *context) getLocalVariable(b llvmgen.Builder, fn *ssa.Function, v *types.Var) llvmgen.DIVar {
	if p.debugDIVars != nil {
		if div, ok := p.debugDIVars[v]; ok {
			return div
		}
	}
	pos := p.fset.Position(v.Pos())
	t := p.type_(v.Type(), llvmgen.GoDecl)
	scope := b.DIScope(p.fn, v.Parent())
	div := b.DIVarAuto(scope, pos, v.Name(), t)
	if p.debugDIVars != nil {
		p.debugDIVars[v] = div
	}
	return div
}

func (p *context) compileFunction(v *ssa.Function) (goFn llvmgen.Function, pyFn llvmgen.PyObjRef, kind int) {
	// TODO(xsw) v.Pkg == nil: means auto generated function?
	if v.Pkg == p.goPkg || v.Pkg == nil || v.Synthetic == ssawrap.CallWrapper {
		// function in this package
		goFn, pyFn, kind = p.compileFuncDecl(p.pkg, v)
		if kind != ignoredFunc {
			return
		}
	}
	return p.funcOf(v)
}

func (p *context) compileValue(b llvmgen.Builder, v ssa.Value) llvmgen.Expr {
	if iv, ok := v.(instrOrValue); ok {
		return p.compileInstrOrValue(b, iv, true)
	}
	switch v := v.(type) {
	case *ssa.Parameter:
		fn := v.Parent()
		for idx, param := range fn.Params {
			if param == v {
				return b.Param(idx)
			}
		}
	case *ssa.Function:
		_, _, ftype := p.funcName(v)
		original := v
		if ftype == llvmIntrinsic || ftype == llgoInstr {
			if fn := p.funcs[v]; fn != nil {
				return fn.Expr
			}
			v = ssawrap.MakeCallWrapper(p.goProg, v)
			p.markLinkOnce(v)
		}
		aFn, pyFn, _ := p.compileFunction(v)
		if aFn != nil {
			if v != original {
				p.funcs[original] = aFn
			}
			return aFn.Expr
		}
		return pyFn.Expr
	case *ssa.Global:
		varName := v.Name()
		val := p.varOf(b, v)
		if isCgoVar(varName) {
			p.cgoSymbols = append(p.cgoSymbols, val.Name())
		}
		if p.options.DebugSymbols && p.localityAllowsGlobalDebug(v) && (v.Pkg != p.goPkg || p.cguDefinesGlobals()) {
			pos := p.fset.Position(v.Pos())
			b.DIGlobal(val, v.Name(), pos)
		}
		return val
	case *ssa.Const:
		t := types.Default(v.Type())
		bg := llvmgen.GoDecl
		if p.inCFunc {
			bg = llvmgen.CDecl
		}
		return b.Const(v.Value, p.type_(t, bg))
	case *ssa.FreeVar:
		fn := v.Parent()
		for idx, freeVar := range fn.FreeVars {
			if freeVar == v {
				if p.canElideZeroSizedClosureEnv(fn) {
					return p.elidedZeroSizedFreeVar(b, v)
				}
				if p.isDirectCaptureByValueFreeVar(v) {
					return p.fn.DirectEnvValue(b)
				}
				if p.options.EscapeAnalysis.CaptureByValue(v) {
					return b.FieldAddr(p.fn.Env(), idx)
				}
				return p.fn.FreeVar(b, idx)
			}
		}
	}
	panic(fmt.Sprintf("compileValue: unknown value - %T\n", v))
}

// isBlankFieldStore also recognizes stores into descendants of an aggregate
// blank field. IndexAddr is followed only through an array's in-place storage,
// never through a slice header into its separately allocated backing array.
// The caller still evaluates the stored value for side effects.
func isBlankFieldStore(addr ssa.Value) bool {
	for {
		switch current := addr.(type) {
		case *ssa.FieldAddr:
			_, st, ok := fieldAddrStruct(current)
			if !ok {
				return false
			}
			if st.Field(current.Field).Name() == "_" {
				return true
			}
			addr = current.X
		case *ssa.IndexAddr:
			if current.X == nil || current.X.Type() == nil {
				return false
			}
			ptr, ok := current.X.Type().Underlying().(*types.Pointer)
			if !ok {
				return false
			}
			if _, ok := ptr.Elem().Underlying().(*types.Array); !ok {
				return false
			}
			addr = current.X
		default:
			return false
		}
	}
}

const rangeOverFuncYieldSynthetic = "range-over-func yield"

// prepareLazyDeferInit moves conditional defer-frame setup from the entry block
// to the nearest common non-loop dominator dom of all defer-producing blocks
// whenever at least one RunDefers block is unreachable from dom (so fast-path
// returns bypass ThreadDeferSlot and setjmp). Unreachable RunDefers blocks are
// recorded in p.skipRunDefers so compileInstr emits nothing for them; because
// no path from any defer registration can reach those blocks, no defer can be
// active when they execute.
func (p *context) prepareLazyDeferInit(f *ssa.Function) {
	if f == nil || f.Recover == nil || len(f.Blocks) <= 1 || p.functionHasExplicitStackDeferInAnon(f) {
		return
	}
	var deferBlocks, runDeferBlocks []*ssa.BasicBlock
	for _, blk := range f.Blocks {
		if blk.Index != 0 && blk.Idom() == nil {
			continue
		}
		hasDefer := false
		hasRunDefers := false
		for _, instr := range blk.Instrs {
			switch v := instr.(type) {
			case *ssa.Defer:
				if v.DeferStack == nil {
					hasDefer = true
				}
			case *ssa.Call:
				if p.rangeFuncCallNeedsDeferDrain(&v.Call) {
					hasDefer = true
				} else if bi, ok := v.Call.Value.(*ssa.Builtin); ok && bi.Name() == "ssa:deferstack" {
					hasDefer = true
				}
			case *ssa.RunDefers:
				hasRunDefers = true
			}
		}
		if hasDefer {
			deferBlocks = append(deferBlocks, blk)
		}
		if hasRunDefers {
			runDeferBlocks = append(runDeferBlocks, blk)
		}
	}
	if len(deferBlocks) == 0 || len(runDeferBlocks) == 0 {
		return
	}
	dom := deferBlocks[0]
	for _, blk := range deferBlocks[1:] {
		dom = nearestCommonDominator(dom, blk)
	}
	reachable := make([]bool, len(f.Blocks))
	queue := make([]*ssa.BasicBlock, 0, len(f.Blocks))
	for dom != nil && dom.Index != 0 {
		if p.blkInfos[dom.Index].Kind == llvmgen.DeferInLoop {
			dom = dom.Idom()
			continue
		}
		fillReachableBlocks(dom, reachable, queue)
		needHoist := false
		for _, rblk := range runDeferBlocks {
			if reachable[rblk.Index] && !dom.Dominates(rblk) {
				needHoist = true
				break
			}
		}
		if !needHoist {
			break
		}
		dom = dom.Idom()
	}
	if dom == nil || dom.Index == 0 {
		return
	}
	hasSkipped := false
	for _, rblk := range runDeferBlocks {
		if !reachable[rblk.Index] {
			hasSkipped = true
			break
		}
	}
	if !hasSkipped {
		return
	}
	p.fn.SetDeferInitBlock(p.fn.Block(dom.Index))
	for _, rblk := range runDeferBlocks {
		if !reachable[rblk.Index] {
			if p.skipRunDefers == nil {
				p.skipRunDefers = make(map[*ssa.BasicBlock]bool)
			}
			p.skipRunDefers[rblk] = true
		}
	}
}

func nearestCommonDominator(a, b *ssa.BasicBlock) *ssa.BasicBlock {
	for a != nil && b != nil && a != b {
		if a.Dominates(b) {
			return a
		}
		if b.Dominates(a) {
			return b
		}
		a = a.Idom()
	}
	if a == b {
		return a
	}
	return nil
}

func fillReachableBlocks(start *ssa.BasicBlock, seen []bool, queue []*ssa.BasicBlock) {
	clear(seen)
	queue = append(queue[:0], start)
	seen[start.Index] = true
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, succ := range cur.Succs {
			if !seen[succ.Index] {
				seen[succ.Index] = true
				queue = append(queue, succ)
			}
		}
	}
}

func (p *context) rangeFuncCallNeedsDeferDrain(call *ssa.CallCommon) bool {
	for _, arg := range call.Args {
		closure, ok := arg.(*ssa.MakeClosure)
		if !ok {
			continue
		}
		fn, ok := closure.Fn.(*ssa.Function)
		if !ok || fn.Synthetic != rangeOverFuncYieldSynthetic {
			continue
		}
		if p.functionHasExplicitStackDefer(fn) {
			return true
		}
	}
	return false
}

// Explicit defer stacks live in nested yield closures, but their drain point
// belongs to the enclosing function immediately after the rangefunc call.
func (p *context) functionHasExplicitStackDefer(fn *ssa.Function) bool {
	if p.stackDefers == nil {
		p.stackDefers = make(map[*ssa.Function]bool)
	}
	return p.functionHasExplicitStackDeferSeen(fn, make(map[*ssa.Function]bool))
}

func (p *context) functionHasExplicitStackDeferSeen(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if fn == nil || seen[fn] {
		return false
	}
	if p.stackDefers == nil {
		p.stackDefers = make(map[*ssa.Function]bool)
	}
	if has, ok := p.stackDefers[fn]; ok {
		return has
	}
	seen[fn] = true
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			if d, ok := instr.(*ssa.Defer); ok && d.DeferStack != nil {
				p.stackDefers[fn] = true
				return true
			}
		}
	}
	for _, child := range fn.AnonFuncs {
		if p.functionHasExplicitStackDeferSeen(child, seen) {
			p.stackDefers[fn] = true
			return true
		}
	}
	p.stackDefers[fn] = false
	return false
}

// deferRunPos is where gc attributes a deferred function's caller frame:
// the function's closing brace — defers run at function exit, not at the
// defer statement (goroot issue14646, issue5856).
func (p *context) deferRunPos(fallback token.Pos) token.Pos {
	if p.goFn != nil {
		switch syntax := p.goFn.Syntax().(type) {
		case *ast.FuncDecl:
			if syntax.Body != nil && syntax.Body.Rbrace.IsValid() {
				return syntax.Body.Rbrace
			}
		case *ast.FuncLit:
			if syntax.Body != nil && syntax.Body.Rbrace.IsValid() {
				return syntax.Body.Rbrace
			}
		}
	}
	return fallback
}

// prepareImplicitDeferResults reserves entry-block storage for unnamed return
// values that must survive the shared range-defer dispatcher. Named results
// already have source-level slots that deferred calls are allowed to update.
func (p *context) prepareImplicitDeferResults(b llvmgen.Builder, fn *ssa.Function) {
	p.implicitDeferResults = nil
	if !p.functionHasExplicitStackDeferInAnon(fn) {
		return
	}
	results := fn.Signature.Results()
	p.implicitDeferResults = make([]llvmgen.Expr, results.Len())
	for i := 0; i < results.Len(); i++ {
		if p.namedResultSlot(i) == nil {
			p.implicitDeferResults[i] = b.Alloc(p.type_(results.At(i).Type(), llvmgen.GoDecl), false)
		}
	}
}

// spillImplicitDeferResults stores unnamed return values before RunDefers so
// its continuation can reload the pre-defer values from entry-block slots.
func (p *context) spillImplicitDeferResults(b llvmgen.Builder, ret *ssa.Return) {
	for i, result := range ret.Results {
		if p.namedResultSlot(i) == nil {
			b.Store(p.implicitDeferResultSlot(i), p.compileValue(b, result))
		}
	}
}

// implicitDeferResultSlot makes the entry-block preparation invariant explicit:
// compileBlock visits block 0 before any return block and reserves every unnamed
// result slot needed by the same memoized defer predicate used at the return.
func (p *context) implicitDeferResultSlot(index int) llvmgen.Expr {
	if index < 0 || index >= len(p.implicitDeferResults) {
		panic(fmt.Sprintf("missing implicit defer result slot %d", index))
	}
	slot := p.implicitDeferResults[index]
	if slot.IsNil() {
		panic(fmt.Sprintf("missing implicit defer result slot %d", index))
	}
	return slot
}

func (p *context) returnNeedsImplicitRunDefers(ret *ssa.Return) bool {
	fn := ret.Parent()
	if fn == nil || fn.Synthetic == rangeOverFuncYieldSynthetic || ret.Block() == fn.Recover {
		return false
	}
	if previousNonDebugInstrIsRunDefers(ret) {
		return false
	}
	return p.functionHasExplicitStackDeferInAnon(fn)
}

// namedResultSlot returns the allocation for fn's named result at index.
// The SSA Function API exposes result variables through their source-level
// Alloc instructions, while Return.Results only exposes the values currently
// used to form a particular return tuple.
func (p *context) namedResultSlot(index int) *ssa.Alloc {
	fn := p.goFn
	if fn == nil || index < 0 || index >= fn.Signature.Results().Len() {
		return nil
	}
	result := fn.Signature.Results().At(index)
	if result.Name() == "" {
		return nil
	}
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			alloc, ok := instr.(*ssa.Alloc)
			if ok && alloc.Comment == result.Name() && alloc.Pos() == result.Pos() {
				return alloc
			}
		}
	}
	return nil
}

func previousNonDebugInstrIsRunDefers(ret *ssa.Return) bool {
	block := ret.Block()
	if block == nil {
		return false
	}
	for i := len(block.Instrs) - 1; i >= 0; i-- {
		instr := block.Instrs[i]
		if instr == ret {
			continue
		}
		if _, ok := instr.(*ssa.DebugRef); ok {
			continue
		}
		_, ok := instr.(*ssa.RunDefers)
		return ok
	}
	return false
}

func (p *context) functionHasExplicitStackDeferInAnon(fn *ssa.Function) bool {
	if p.anonDefers == nil {
		p.anonDefers = make(map[*ssa.Function]bool)
	}
	return p.functionHasExplicitStackDeferInAnonSeen(fn, make(map[*ssa.Function]bool))
}

func (p *context) functionHasExplicitStackDeferInAnonSeen(fn *ssa.Function, seen map[*ssa.Function]bool) bool {
	if fn == nil || seen[fn] {
		return false
	}
	if p.anonDefers == nil {
		p.anonDefers = make(map[*ssa.Function]bool)
	}
	if has, ok := p.anonDefers[fn]; ok {
		return has
	}
	seen[fn] = true
	for _, child := range fn.AnonFuncs {
		if p.functionHasExplicitStackDeferSeen(child, seen) {
			p.anonDefers[fn] = true
			return true
		}
	}
	p.anonDefers[fn] = false
	return false
}

func (p *context) compileVArg(ret []llvmgen.Expr, b llvmgen.Builder, v ssa.Value) []llvmgen.Expr {
	_ = b
	switch v := v.(type) {
	case *ssa.Slice: // varargs: this is a varargs slice
		if args, ok := p.isVArgs(v.X); ok {
			return append(ret, args...)
		}
	case *ssa.Const:
		if v.Value == nil {
			return ret
		}
	case *ssa.Parameter:
		if llvmgen.HasNameValist(v.Parent().Signature) {
			return ret
		}
	}
	panic(fmt.Sprintf("compileVArg: unknown value - %T\n", v))
}

func (p *context) compileValues(b llvmgen.Builder, vals []ssa.Value, hasVArg int) []llvmgen.Expr {
	n := len(vals) - hasVArg
	ret := make([]llvmgen.Expr, n)
	for i := 0; i < n; i++ {
		ret[i] = p.compileValue(b, vals[i])
	}
	if hasVArg > 0 {
		ret = p.compileVArg(ret, b, vals[n])
	}
	return ret
}

// -----------------------------------------------------------------------------

// Patch is a patch of some package.
type Patch struct {
	Alt   *ssa.Package
	Types *types.Package
}

// Patches is patches of some packages.
type Patches = map[string]Patch

// NewPackage compiles a Go package to LLVM IR package.
// Deprecated: use NewPackageExWithEmbedMetaOptions with explicit Options.
func NewPackage(prog llvmgen.Program, pkg *ssa.Package, files []*ast.File) (ret llvmgen.Package, err error) {
	ret, _, err = NewPackageEx(prog, nil, nil, pkg, files)
	return
}

// NewPackageEx and NewPackage compile as a one-shot compilation: each
// call gets fresh caller-tracking memoization. Multi-package drivers
// use NewPackageExWithEmbed with a shared CallerTracking instead.

// NewPackageEx compiles a Go package to LLVM IR package.
//
// Parameters:
//   - prog: target LLVM SSA program context
//   - patches: optional package patches applied during compilation
//   - rewrites: per-package string initializers rewritten at compile time
//   - pkg: SSA package to compile
//   - files: parsed AST files that belong to the package
//
// The rewrites map uses short variable names (without package qualifier) and
// only affects string-typed globals defined in the current package.
// Deprecated: use NewPackageExWithEmbedMetaOptions with explicit Options.
func NewPackageEx(prog llvmgen.Program, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File) (ret llvmgen.Package, externs []string, err error) {
	return newPackageEx(prog, nil, patches, rewrites, pkg, files, nil, false, Options{})
}

// NewPackageExWithEmbed compiles a package using pre-loaded go:embed metadata.
//
// This avoids re-scanning directives when the caller already loaded them.
// ct carries the compilation-scoped caller-tracking memoization; drivers
// compiling multiple packages pass the same instance for every package
// of one compilation (like patches). nil means one-shot: a fresh
// instance is created for this call.
// Deprecated: use NewPackageExWithEmbedMetaOptions with explicit Options.
func NewPackageExWithEmbed(prog llvmgen.Program, ct *CallerTracking, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File, embedMap goembed.VarMap) (ret llvmgen.Package, externs []string, err error) {
	return newPackageEx(prog, ct, patches, rewrites, pkg, files, &embedMap, false, Options{})
}

// NewPackageExWithEmbedMeta compiles a package and optionally collects metadata.
// Deprecated: use NewPackageExWithEmbedMetaOptions with explicit Options.
func NewPackageExWithEmbedMeta(prog llvmgen.Program, ct *CallerTracking, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File, embedMap goembed.VarMap, metaCollect bool) (ret llvmgen.Package, externs []string, err error) {
	return newPackageEx(prog, ct, patches, rewrites, pkg, files, &embedMap, metaCollect, Options{})
}

// NewPackageExWithEmbedMetaOptions is NewPackageExWithEmbedMeta with explicit
// per-package frontend options.
func NewPackageExWithEmbedMetaOptions(prog llvmgen.Program, ct *CallerTracking, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File, embedMap goembed.VarMap, metaCollect bool, options Options) (ret llvmgen.Package, externs []string, err error) {
	return newPackageEx(prog, ct, patches, rewrites, pkg, files, &embedMap, metaCollect, options)
}

// PreparePatch merges oldTypes into patch.Types and binds patch.Alt.Pkg once
// on the coordinator before isolated parallel package workers begin lowering.
// After PreparePatch completes, patch.Types is read-only for all workers.
func PreparePatch(patch Patch, oldTypes *types.Package, altFiles []*ast.File) {
	if patch.Types == nil || oldTypes == nil || oldTypes == patch.Types {
		return
	}
	skipMap, skipall := patchSkipNames(altFiles)
	var skips map[string]none
	if len(skipMap) > 0 {
		skips = make(map[string]none, len(skipMap))
		for name := range skipMap {
			skips[name] = none{}
		}
	}
	typepatch.Merge(patch.Types, oldTypes, skips, skipall)
	if patch.Alt != nil {
		patch.Alt.Pkg = patch.Types
	}
}

func newPackageEx(prog llvmgen.Program, ct *CallerTracking, patches Patches, rewrites map[string]string, pkg *ssa.Package, files []*ast.File, embedMap *goembed.VarMap, metaCollect bool, options Options) (ret llvmgen.Package, externs []string, err error) {
	pkgProg := pkg.Prog
	pkgTypes := pkg.Pkg
	oldTypes := pkgTypes
	pkgName, pkgPath := pkgTypes.Name(), llvmgen.PathOf(pkgTypes)
	cPkg := IsCPackage(pkgName)
	// package C's exported names are part of the package object/archive ABI,
	// including automatic X-prefix removal. They must not depend on final-link
	// wrappers, even when an embedding compiler enables this option globally.
	if cPkg {
		options.CExportWrappers = false
	}
	patch, hasPatch := patches[pkgPath]
	if hasPatch {
		pkgTypes = patch.Types
		if pkg.Pkg != pkgTypes {
			pkg.Pkg = pkgTypes
		}
		if patch.Alt.Pkg != pkgTypes {
			patch.Alt.Pkg = pkgTypes
		}
	}
	if !options.PreloadedSyntax {
		if err = ParsePkgSyntaxWithOptions(prog, pkgProg.Fset, pkgTypes, files, options); err != nil {
			return nil, nil, err
		}
	}
	if err = prog.ValidateLocalitiesFor(pkgTypes); err != nil {
		return nil, nil, err
	}
	if err = validateLocalInitializers(prog, pkgTypes); err != nil {
		return nil, nil, err
	}
	if pkgPath == llvmgen.PkgRuntime {
		prog.SetRuntime(pkgTypes)
	}
	ret = prog.NewPackageEx(pkgName, pkgPath, metaCollect)
	if options.CGUShard != nil && options.CGUShard.Index > 0 {
		ret.SetExternOwnGlobals(true)
		ret.SetCGUShardSuffix(fmt.Sprintf("cgu%d", options.CGUShard.Index))
	}
	if options.Debug {
		ret.InitDebug(pkgName, pkgPath, pkgProg.Fset)
		defer ret.FinalizeDebug()
	}

	if ct == nil {
		ct = NewCallerTracking()
	}
	if ct.inlines == nil {
		ct.inlines = newInlineFacts()
	}
	ctx := &context{
		prog:             prog,
		pkg:              ret,
		fset:             pkgProg.Fset,
		goProg:           pkgProg,
		goTyps:           pkgTypes,
		goPkg:            pkg,
		patches:          patches,
		options:          options,
		skips:            make(map[string]none),
		vargs:            make(map[*ssa.Alloc][]llvmgen.Expr),
		funcs:            make(map[*ssa.Function]llvmgen.Function),
		linkOnceFns:      make(map[*ssa.Function]none),
		recoverFacts:     ct.recoverAnalysis(),
		callerTracking:   ct,
		inlineFacts:      ct.inlines,
		addrOfFieldAddrs: collectAddrOfFieldSelectors(files),
		loaded: map[*types.Package]*pkgInfo{
			types.Unsafe: {kind: PkgDeclOnly}, // TODO(xsw): PkgNoInit or PkgDeclOnly?
		},
		cgoSymbols:       make([]string, 0, 128),
		rewrites:         rewrites,
		staticByteArrays: options.StaticByteArrays,

		trackCallerFrames:  options.DebuggerFrames || filesUseRuntimeCaller(files) || packageUsesRuntimeCaller(ct, pkg),
		runtimeCallerFuncs: runtimeCallerFuncSet(ct, pkg),
		panicSiteFuncs:     recoverPanicSiteFuncSet(ct, pkg),
	}
	if embedMap != nil {
		ctx.embedMap = *embedMap
	} else {
		ctx.embedMap, err = goembed.LoadDirectives(ctx.fset, files)
		if err != nil {
			panic(err)
		}
	}
	ctx.initPyModule()
	ctx.initFiles(pkgPath, files, cPkg)
	ctx.prog.SetPatch(ctx.patchType)
	ctx.prog.SetCompileMethods(ctx.checkCompileMethods)
	ret.SetResolveLinkname(ctx.resolveLinkname)
	if ctx.options.EscapeAnalysis == nil {
		ctx.options.EscapeAnalysis = ctx.analyzeEscape()
	}

	if hasPatch {
		skips := ctx.skips
		if oldTypes != pkgTypes {
			typepatch.Merge(pkgTypes, oldTypes, skips, ctx.skipall)
		}
		ctx.skips = nil
		ctx.state = pkgInPatch
		if _, ok := skips["init"]; ok || ctx.skipall {
			ctx.state |= pkgFNoOldInit
		}
		processPkg(ctx, ret, patch.Alt)
		ctx.state = pkgHasPatch
		ctx.skips = skips
	}
	if !ctx.skipall {
		processPkg(ctx, ret, pkg)
	}
	for len(ctx.inits) > 0 {
		inits := ctx.inits
		ctx.inits = nil
		for _, ini := range inits {
			ini()
		}
	}
	if fn := ctx.initAfter; fn != nil {
		ctx.initAfter = nil
		fn()
	}
	if err = ctx.validateCVariadicWrapperUses(); err != nil {
		return nil, nil, err
	}
	if options.CGUShard != nil {
		emitCGUArchiveAnchor(ret, options.CGUShard)
	}
	ret.MaterializePreserveSyms()
	if metaCollect {
		if err := ret.FinishMetaCollection(); err != nil {
			return nil, nil, fmt.Errorf("build meta for %s: %w", pkgPath, err)
		}
	}
	externs = ctx.cgoSymbols
	return
}

func initFnNameOfHasPatch(name string) string {
	return name + "$hasPatch"
}

func processPkg(ctx *context, ret llvmgen.Package, pkg *ssa.Package) {
	type namedMember struct {
		name string
		val  ssa.Member
	}

	if !ctx.options.DeclarationsOnly && ctx.cguDefinesGlobals() {
		ctx.collectStaticGlobalInits(pkg)
		ctx.collectStaticMapInits(pkg)
		ctx.collectUnusedGlobalInits(pkg)
	}

	members := make([]*namedMember, 0, len(pkg.Members))
	skips := ctx.skips
	for name, v := range pkg.Members {
		if _, ok := skips[name]; !ok {
			members = append(members, &namedMember{name, v})
		}
	}
	sort.Slice(members, func(i, j int) bool {
		return members[i].name < members[j].name
	})
	localGlobals := make([]*ssa.Global, 0)
	for _, m := range members {
		global, ok := m.val.(*ssa.Global)
		if !ok || isCgoFuncPtrVar(global.Name()) {
			continue
		}
		localGlobals = append(localGlobals, global)
	}
	// Address accessors and replay guards must exist before any function body
	// can reference a local package variable, regardless of member sort order.
	ctx.prepareLocalVariables(ret, localGlobals)

	for _, m := range members {
		member := m.val
		switch member := member.(type) {
		case *ssa.Function:
			if strings.HasSuffix(member.Name(), "_trampoline") {
				continue
			}
			if member.TypeParams() != nil || member.TypeArgs() != nil {
				if _, name, kind := ctx.funcName(member); kind == llvmIntrinsic {
					ctx.resolveLLVMIntrinsic(member, name)
				}
				// TODO(xsw): don't compile generic functions
				// Do not try to build generic (non-instantiated) functions.
				continue
			}
			if ctx.options.CGUShard != nil && !ctx.cguOwnsFunc(member) {
				continue
			}
			ctx.compileFuncDecl(ret, member)
		case *ssa.Type:
			ctx.compileType(ret, member)
		case *ssa.Global:
			if ctx.cguDefinesGlobals() && !isCgoFuncPtrVar(member.Name()) {
				ctx.compileGlobal(ret, member)
			}
		}
	}
}

func (p *context) type_(typ types.Type, cc llvmgen.CallConv) llvmgen.Type {
	return p.prog.Type(p.patchType(typ), cc)
}

func (p *context) patchType(typ types.Type) (r types.Type) {
	r, _ = p._patchType(typ)
	return
}

func (p *context) _patchType(typ types.Type) (types.Type, bool) {
	switch typ := typ.(type) {
	case *types.Pointer:
		if t, ok := p._patchType(typ.Elem()); ok {
			return types.NewPointer(t), true
		}
	case *types.Slice:
		if t, ok := p._patchType(typ.Elem()); ok {
			return types.NewSlice(t), true
		}
	case *types.Array:
		if t, ok := p._patchType(typ.Elem()); ok {
			return types.NewArray(t, typ.Len()), true
		}
	case *types.Map:
		var patched bool
		key := typ.Key()
		elem := typ.Elem()
		if t, ok := p._patchType(key); ok {
			key = t
			patched = true
		}
		if t, ok := p._patchType(elem); ok {
			elem = t
			patched = true
		}
		if patched {
			return types.NewMap(key, elem), true
		}
	case *types.Chan:
		if t, ok := p._patchType(typ.Elem()); ok {
			return types.NewChan(typ.Dir(), t), true
		}
	case *types.Struct:
		var patched bool
		vars := make([]*types.Var, typ.NumFields())
		tags := make([]string, typ.NumFields())
		for i := 0; i < typ.NumFields(); i++ {
			v := typ.Field(i)
			if t, ok := p._patchType(v.Type()); ok {
				vars[i] = types.NewField(v.Pos(), v.Pkg(), v.Name(), t, v.Anonymous())
				patched = true
			} else {
				vars[i] = v
			}
			tags[i] = typ.Tag(i)
		}
		if patched {
			return types.NewStruct(vars, tags), true
		}
	case *types.Named:
		if t, ok := p.patchLocalGenericNamed(typ); ok {
			return t, true
		}
		o := typ.Obj()
		if pkg := o.Pkg(); typepatch.IsPatched(pkg) {
			if patch, ok := p.patches[pkg.Path()]; ok {
				if obj := patch.Types.Scope().Lookup(o.Name()); obj != nil {
					raw := p.prog.Type(instantiate(obj.Type(), typ), llvmgen.GoDecl).RawType()
					return raw, typ != raw
				}
			}
		}
	case *types.Tuple:
		var patched bool
		vars := make([]*types.Var, typ.Len())
		for i := 0; i < typ.Len(); i++ {
			v := typ.At(i)
			if t, ok := p._patchType(v.Type()); ok {
				vars[i] = types.NewVar(v.Pos(), v.Pkg(), v.Name(), t)
				patched = true
			} else {
				vars[i] = v
			}
		}
		if patched {
			return types.NewTuple(vars...), true
		}
	case *types.Signature:
		recv := typ.Recv()
		if recv != nil {
			if t, ok := p._patchType(recv.Type()); ok {
				recv = types.NewVar(recv.Pos(), recv.Pkg(), recv.Name(), t)
			}
		}
		params, ok1 := p._patchType(typ.Params())
		results, ok2 := p._patchType(typ.Results())
		if recv != typ.Recv() || ok1 || ok2 {
			return types.NewSignature(recv, params.(*types.Tuple), results.(*types.Tuple), typ.Variadic()), true
		}
	}
	return typ, false
}

func (p *context) patchLocalGenericNamed(t *types.Named) (*types.Named, bool) {
	if p.goFn == nil || len(p.goFn.TypeArgs()) == 0 || !p.isGenericLocalType(t.Obj()) {
		return nil, false
	}
	if isPatchedLocalGenericName(t.Obj().Name()) {
		return nil, false
	}
	// The generated name already carries the local type's complete identity.
	// Keep this detached object positionless so ABI naming does not append a
	// loader-relative token.Pos that changes between package-cache processes.
	obj := types.NewTypeName(token.NoPos, t.Obj().Pkg(), p.localNamedName(t, false), nil)
	return types.NewNamed(obj, t.Underlying(), nil), true
}

func isPatchedLocalGenericName(name string) bool {
	// The patched name embeds type arguments in brackets. Go identifiers cannot
	// contain '[', so this also prevents repeatedly expanding the generated name.
	return strings.Contains(name, "[")
}

func (p *context) localNamedName(t *types.Named, suffix bool) string {
	obj := t.Obj()
	name := obj.Name()
	if isPatchedLocalGenericName(name) {
		return name
	}
	outer := p.localTypeOuterArgs(obj)
	own := typeListArgs(t.TypeArgs(), p.typeArgName)
	switch {
	case len(outer) != 0 && len(own) != 0:
		name += "[" + strings.Join(outer, ",") + ";" + strings.Join(own, ",") + "]"
	case len(outer) != 0:
		name += "[" + strings.Join(outer, ",") + "]"
	case len(own) != 0:
		name += "[" + strings.Join(own, ",") + "]"
	}
	if suffix {
		if n := p.localTypeOrdinal(obj); n != 0 {
			name += "·" + strconv.Itoa(n)
		}
	}
	return name
}

func (p *context) localTypeOuterArgs(obj types.Object) []string {
	// localNamedName is also used by non-local type arguments, so keep this
	// guard here even though patchLocalGenericNamed has already checked it.
	if p.goFn == nil || len(p.goFn.TypeArgs()) == 0 || !p.isGenericLocalType(obj) {
		return nil
	}
	args := p.goFn.TypeArgs()
	ret := make([]string, len(args))
	for i, arg := range args {
		ret[i] = p.typeArgName(arg)
	}
	return ret
}

func typeListArgs(list *types.TypeList, nameOf func(types.Type) string) []string {
	if list == nil {
		return nil
	}
	ret := make([]string, list.Len())
	for i := 0; i < list.Len(); i++ {
		ret[i] = nameOf(list.At(i))
	}
	return ret
}

func (p *context) typeArgName(t types.Type) string {
	// Keep this formatter aligned with ssa/abi.typeArgString; this variant must
	// additionally encode local generic type names while patching frontend types.
	switch t := t.(type) {
	case *types.Alias:
		return p.typeArgName(types.Unalias(t))
	case *types.Basic:
		return t.String()
	case *types.Named:
		name := p.localNamedName(t, p.isLocalType(t.Obj()))
		if pkg := t.Obj().Pkg(); pkg != nil {
			return reflectTypeArgPkgPath(pkg) + "." + name
		}
		return name
	case *types.Pointer:
		return "*" + p.typeArgName(t.Elem())
	case *types.Slice:
		return "[]" + p.typeArgName(t.Elem())
	case *types.Array:
		return fmt.Sprintf("[%v]%s", t.Len(), p.typeArgName(t.Elem()))
	case *types.Map:
		return fmt.Sprintf("map[%s]%s", p.typeArgName(t.Key()), p.typeArgName(t.Elem()))
	case *types.Chan:
		s := chanDirName(t.Dir())
		elem := p.typeArgName(t.Elem())
		if t.Dir() == types.SendRecv {
			if ch, ok := t.Elem().(*types.Chan); ok && ch.Dir() == types.RecvOnly {
				elem = "(" + elem + ")"
			}
		}
		return fmt.Sprintf("%s %s", s, elem)
	default:
		return types.TypeString(t, reflectTypeArgPkgPath)
	}
}

func chanDirName(dir types.ChanDir) string {
	switch dir {
	case types.SendRecv:
		return "chan"
	case types.SendOnly:
		return "chan<-"
	case types.RecvOnly:
		return "<-chan"
	default:
		panic("invalid channel direction")
	}
}

func reflectTypeArgPkgPath(pkg *types.Package) string {
	if pkg == nil {
		return ""
	}
	if pkg.Path() == "command-line-arguments" && pkg.Name() != "" {
		return pkg.Name()
	}
	return llvmgen.PathOf(pkg)
}

func (p *context) isGenericLocalType(obj types.Object) bool {
	if !p.isLocalType(obj) {
		return false
	}
	if obj.Parent() == nil {
		return p.inCurrentFunction(obj.Pos())
	}
	for scope := obj.Parent(); scope != nil; scope = scope.Parent() {
		if pkg := obj.Pkg(); pkg != nil && scope == pkg.Scope() {
			return false
		}
		if scopeHasTypeParams(scope) {
			return true
		}
	}
	return false
}

func (p *context) isLocalType(obj types.Object) bool {
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	parent := obj.Parent()
	if parent == nil {
		return obj.Pos().IsValid()
	}
	return parent != obj.Pkg().Scope()
}

func scopeHasTypeParams(scope *types.Scope) bool {
	for _, name := range scope.Names() {
		if isTypeParamObject(scope.Lookup(name)) {
			return true
		}
	}
	return false
}

func (p *context) localTypeOrdinal(obj types.Object) int {
	scope := obj.Parent()
	if scope == nil || !obj.Pos().IsValid() {
		return p.localTypeOrdinalBySyntax(obj.Pos())
	}
	n := 0
	for _, name := range scope.Names() {
		o := scope.Lookup(name)
		if _, ok := o.(*types.TypeName); !ok || isTypeParamObject(o) {
			continue
		}
		if pos := o.Pos(); pos.IsValid() && pos <= obj.Pos() {
			n++
		}
	}
	return n
}

func (p *context) inCurrentFunction(pos token.Pos) bool {
	return p.enclosingFunctionSyntax(pos) != nil
}

func (p *context) localTypeOrdinalBySyntax(pos token.Pos) int {
	syntax := p.enclosingFunctionSyntax(pos)
	if syntax == nil {
		return 0
	}
	n := 0
	ast.Inspect(syntax, func(node ast.Node) bool {
		spec, ok := node.(*ast.TypeSpec)
		if !ok {
			return true
		}
		if spec.Name != nil && spec.Name.Pos().IsValid() && spec.Name.Pos() <= pos {
			n++
		}
		return true
	})
	return n
}

func (p *context) enclosingFunctionSyntax(pos token.Pos) ast.Node {
	if !pos.IsValid() {
		return nil
	}
	// Instantiated local types may lose their scope parent while a nested
	// closure still refers to a declaration in its enclosing generic function.
	for fn := p.goFn; fn != nil; fn = fn.Parent() {
		syntaxFn := fn
		if origin := fn.Origin(); origin != nil {
			syntaxFn = origin
		}
		if syntax := syntaxFn.Syntax(); syntax != nil && syntax.Pos() <= pos && pos <= syntax.End() {
			return syntax
		}
	}
	return nil
}

func isTypeParamObject(obj types.Object) bool {
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return false
	}
	_, ok = tn.Type().(*types.TypeParam)
	return ok
}

func instantiate(orig types.Type, t *types.Named) types.Type {
	if tp := t.TypeArgs(); tp != nil {
		targs := make([]types.Type, tp.Len())
		for i := 0; i < tp.Len(); i++ {
			targs[i] = tp.At(i)
		}
		if typ, err := types.Instantiate(nil, orig, targs, false); err == nil {
			return typ
		}
	}
	return orig
}

func (p *context) resolveLinkname(name string) string {
	if link, ok := p.prog.Linkname(name); ok {
		prefix, ltarget, _ := strings.Cut(link, ".")
		if prefix != "C" {
			panic("resolveLinkname: invalid link: " + link)
		}
		return ltarget
	}
	return name
}

// checkCompileMethods ensures that methods referenced from ABI method tables
// are available to the linker. Generic instances and anonymous structural
// types are emitted in the current SSA package. Package-level non-generic
// named types normally have source methods emitted by their defining package,
// but promoted wrappers can be synthesized only when a use-site asks for a
// method table, so emit those wrappers on demand.
func (p *context) checkCompileMethods(pkg llvmgen.Package, typ types.Type) {
	nt := typ
retry:
	switch t := types.Unalias(nt).(type) {
	case *types.Named:
		if t.TypeArgs() == nil {
			obj := t.Obj()
			// skip package-level type
			if obj.Parent() == obj.Pkg().Scope() {
				p.compileSyntheticMethods(pkg, typ)
				return
			}
		}
		p.compileMethods(pkg, typ)
	case *types.Struct:
		p.compileMethods(pkg, typ)
	case *types.Pointer:
		nt = t.Elem()
		goto retry
	}
}

// -----------------------------------------------------------------------------
