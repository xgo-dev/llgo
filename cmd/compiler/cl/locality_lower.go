/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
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
	"go/token"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/locality"
	localitylayout "github.com/xgo-dev/llgo/cmd/compiler/locality/layout"
	"github.com/xgo-dev/llgo/ssa"
)

// localInitReady is part of the compiler/runtime ABI. Keep it in sync with
// runtime/internal/runtime.localInitReady.
const localInitReady = 2

type localVariable struct {
	planned localitylayout.Variable
	owner   *localPackage
}

type localPackage struct {
	plan          localitylayout.Package
	typ           llvmgen.Type
	blockFunc     llvmgen.Function
	blockFields   map[string]int
	glsTyp        llvmgen.Type
	glsBlockFunc  llvmgen.Function
	glsFields     map[string]int
	glsInitFields localInitializerFields
	direct        map[string]llvmgen.Global
	init          map[locality.Kind]*localInitializer
}

type localInitializer struct {
	guard        llvmgen.Global
	failureCache llvmgen.Global
	logical      bool
	fields       localInitializerFields
	dispatch     llvmgen.Function
	ensure       llvmgen.Function
}

type localInitializerFields struct {
	guard   int
	failure int
}

type localBaseCacheKey struct {
	block      *ssa.BasicBlock
	owner      *localPackage
	logicalGLS bool
}

type localEnsureCacheKey struct {
	block *ssa.BasicBlock
	owner *localPackage
	kind  locality.Kind
}

// localityLowering owns all compiler state for TLS/GLS lowering. Only this
// value is embedded in the general compiler context.
type localityLowering struct {
	packages  map[string]*localPackage
	variables map[*ssa.Global]*localVariable
	function  localityFunction
}

type localityFunction struct {
	block          *ssa.BasicBlock
	packageBases   map[localBaseCacheKey]llvmgen.Expr
	packageEnsures map[localEnsureCacheKey]bool
	entry          *localEntryContext
}

type localEntryContext struct {
	context  llvmgen.Expr
	previous llvmgen.Expr
	entered  bool
}

func (p *context) prepareExportedLocalContext(f *ssa.Function) {
	if !p.prog.NeedsLocalContext() || f == nil || f.Pkg == nil {
		return
	}
	fullName := funcName(f.Pkg.Pkg, f, false)
	if _, exported := p.pkg.ExportFuncs()[fullName]; !exported {
		return
	}
	p.locality.function.entry = &localEntryContext{}
}

func (p *context) enterExportedLocalContext(b llvmgen.Builder) {
	entry := p.locality.function.entry
	if entry == nil || entry.entered {
		return
	}
	context, previous := b.EnterLocalContext()
	entry.context = context
	entry.previous = previous
	entry.entered = true
}

func (p *context) leaveExportedLocalContext(b llvmgen.Builder) {
	entry := p.locality.function.entry
	if entry != nil && entry.entered {
		b.LeaveLocalContext(entry.context, entry.previous)
	}
}

func (p *context) prepareLocalVariables(pkg llvmgen.Package, globals []*ssa.Global) {
	define := p.cguDefinesGlobals()
	_, err := p.localPackageFor(p.goTyps, pkg, define)
	if err != nil {
		panic(err)
	}
	if p.locality.variables == nil {
		p.locality.variables = make(map[*ssa.Global]*localVariable)
	}
	for _, global := range globals {
		variable, ok, err := p.localVariableFor(pkg, global, define)
		if err != nil {
			panic(err)
		}
		if !ok {
			continue
		}
		p.locality.variables[global] = variable
	}
}

// localVariableFor validates one Go SSA global and finds its declaring package
// plan. Both definitions and references use this path so forbidden linkname
// aliases and layout validation cannot diverge between lowering cases.
func (p *context) localVariableFor(pkg llvmgen.Package, global *ssa.Global, defineCurrent bool) (*localVariable, bool, error) {
	fullName := llvmgen.FullName(global.Pkg.Pkg, global.Name())
	canonical, info, ok, err := p.prog.ResolveLocalityFor(global.Pkg.Pkg, fullName)
	if err != nil {
		return nil, false, err
	}
	if !ok || info.Locality == locality.None {
		return nil, false, nil
	}
	typesPkg := p.localTypesPackage(canonical)
	if typesPkg == nil {
		return nil, false, fmt.Errorf("missing types package for local variable %s", canonical)
	}
	owner, err := p.localPackageFor(typesPkg, pkg, defineCurrent && typesPkg == p.goTyps)
	if err != nil {
		return nil, false, err
	}
	planned, ok := owner.plan.Lookup(canonical)
	if !ok {
		return nil, false, fmt.Errorf("missing locality layout for %s", canonical)
	}
	return &localVariable{planned: planned, owner: owner}, true, nil
}

func (p *context) localityGlobalStorage(pkg llvmgen.Package, global *ssa.Global, name string, typ types.Type, cc llvmgen.CallConv) (llvmgen.Global, bool) {
	info, ok := p.resolveLocality(global.Pkg.Pkg, llvmgen.FullName(global.Pkg.Pkg, global.Name()))
	if !ok || info.Locality == locality.None {
		return pkg.NewVar(name, typ, cc), false
	}
	variable := p.locality.variables[global]
	if variable == nil {
		panic(fmt.Sprintf("missing locality layout for %s", name))
	}
	if p.prog.LogicalGoroutineLocalityEnabled() && variable.planned.Info.Locality == locality.Goroutine {
		return nil, true
	}
	if variable.planned.Storage == localitylayout.StoragePackage {
		return nil, true
	}
	return variable.owner.direct[variable.planned.Name], false
}

func (p *context) localityAllowsGlobalDebug(global *ssa.Global) bool {
	variable := p.locality.variables[global]
	return variable == nil ||
		(!p.prog.LogicalGoroutineLocalityEnabled() || variable.planned.Info.Locality != locality.Goroutine) &&
			variable.planned.Storage == localitylayout.StorageNativeTLS
}

func (p *context) localTypesPackage(fullName string) *types.Package {
	matches := func(pkg *types.Package) bool {
		if pkg == nil {
			return false
		}
		prefix := llvmgen.PathOf(pkg) + "."
		if !strings.HasPrefix(fullName, prefix) {
			return false
		}
		name := strings.TrimPrefix(fullName, prefix)
		_, ok := pkg.Scope().Lookup(name).(*types.Var)
		return ok
	}
	if matches(p.goTyps) {
		return p.goTyps
	}
	if p.goProg != nil {
		for _, pkg := range p.goProg.AllPackages() {
			if pkg != nil && matches(pkg.Pkg) {
				return pkg.Pkg
			}
		}
	}
	for pkg := range p.loaded {
		if matches(pkg) {
			return pkg
		}
	}
	return nil
}

func (p *context) localPackageFor(typesPkg *types.Package, pkg llvmgen.Package, define bool) (*localPackage, error) {
	if typesPkg == nil {
		return nil, nil
	}
	ownerPath := typesPkg.Path()
	if owner := p.locality.packages[ownerPath]; owner != nil {
		return owner, nil
	}
	plan, err := planLocalPackage(p.prog, typesPkg)
	if err != nil {
		return nil, err
	}
	if len(plan.Variables) == 0 {
		return nil, nil
	}
	if p.locality.packages == nil {
		p.locality.packages = make(map[string]*localPackage)
	}
	owner := &localPackage{
		plan:   plan,
		direct: make(map[string]llvmgen.Global),
		init:   make(map[locality.Kind]*localInitializer),
	}
	p.locality.packages[ownerPath] = owner
	p.buildLocalPackage(pkg, owner, define)
	return owner, nil
}

func (p *context) buildLocalPackage(pkg llvmgen.Package, owner *localPackage, define bool) {
	logicalGLS := p.prog.LogicalGoroutineLocalityEnabled()
	blockVariables := owner.plan.Block
	var glsVariables []localitylayout.Variable
	if logicalGLS {
		blockVariables = nil
		for _, variable := range owner.plan.Variables {
			if variable.Info.Locality == locality.Goroutine {
				glsVariables = append(glsVariables, variable)
				continue
			}
			if variable.Storage == localitylayout.StoragePackage {
				blockVariables = append(blockVariables, variable)
			}
		}
	}
	for _, variable := range owner.plan.Variables {
		if logicalGLS && variable.Info.Locality == locality.Goroutine {
			continue
		}
		if variable.Storage != localitylayout.StorageNativeTLS {
			continue
		}
		typ := types.NewPointer(p.patchType(variable.Type))
		global := pkg.NewThreadLocalVar(variable.Name, typ, llvmgen.GoDecl)
		owner.direct[variable.Name] = global
	}
	if len(blockVariables) != 0 {
		fields := make([]*types.Var, len(blockVariables))
		owner.blockFields = make(map[string]int, len(blockVariables))
		for index, variable := range blockVariables {
			fields[index] = types.NewField(token.NoPos, nil, fmt.Sprintf("v%d", index), p.patchType(variable.Type), false)
			owner.blockFields[variable.Name] = index
		}
		structType := types.NewStruct(fields, nil)
		owner.typ = p.prog.Type(structType, llvmgen.GoDecl)
		cache := pkg.NewThreadLocalVar(localitylayout.BlockCacheName(owner.plan.Path), types.NewPointer(types.Typ[types.Uintptr]), llvmgen.GoDecl)
		if define {
			cache.InitNil()
		}
		result := types.NewPointer(structType)
		owner.blockFunc = pkg.NewFunc(localitylayout.BlockName(owner.plan.Path), noArgResultSignature(result), llvmgen.GoDecl)
		owner.blockFunc.Inline(llvmgen.AlwaysInline)
		if define && !owner.blockFunc.HasBody() {
			owner.blockFunc.BuildLocalPackageAccessor(
				cache.Expr,
				p.prog.IntVal(p.prog.SizeOf(owner.typ), p.prog.Uintptr()),
				p.prog.IntVal(p.prog.AlignOf(owner.typ), p.prog.Uintptr()),
			)
		}
	}
	if len(glsVariables) != 0 {
		fields := make([]*types.Var, 0, len(glsVariables)+2)
		owner.glsFields = make(map[string]int, len(glsVariables))
		for _, variable := range glsVariables {
			owner.glsFields[variable.Name] = len(fields)
			fields = append(fields, types.NewField(
				token.NoPos, nil, fmt.Sprintf("v%d", len(fields)), p.patchType(variable.Type), false,
			))
		}
		if len(owner.plan.Initializers(locality.Goroutine)) != 0 {
			owner.glsInitFields.guard = len(fields)
			fields = append(fields, types.NewField(token.NoPos, nil, "initGuard", types.Typ[types.Uint8], false))
			owner.glsInitFields.failure = len(fields)
			fields = append(fields, types.NewField(token.NoPos, nil, "initFailure", p.prog.Any().RawType(), false))
		}
		structType := types.NewStruct(fields, nil)
		owner.glsTyp = p.prog.Type(structType, llvmgen.GoDecl)
		key := pkg.NewVar(localitylayout.GoroutineBlockKeyName(owner.plan.Path), types.NewPointer(types.Typ[types.Uintptr]), llvmgen.GoDecl)
		if define {
			key.InitNil()
		}
		result := types.NewPointer(structType)
		owner.glsBlockFunc = pkg.NewFunc(localitylayout.GoroutineBlockName(owner.plan.Path), noArgResultSignature(result), llvmgen.GoDecl)
		owner.glsBlockFunc.Inline(llvmgen.AlwaysInline)
		if define && !owner.glsBlockFunc.HasBody() {
			owner.glsBlockFunc.BuildGoroutineLocalPackageAccessor(
				key.Expr,
				p.prog.IntVal(p.prog.SizeOf(owner.glsTyp), p.prog.Uintptr()),
				p.prog.IntVal(p.prog.AlignOf(owner.glsTyp), p.prog.Uintptr()),
			)
		}
	}
	for _, kind := range []locality.Kind{locality.Thread, locality.Goroutine} {
		initializers := owner.plan.Initializers(kind)
		if len(initializers) == 0 {
			continue
		}
		owner.init[kind] = p.buildLocalInitializer(pkg, owner, kind, initializers, define)
	}
}

func (p *context) buildLocalInitializer(pkg llvmgen.Package, owner *localPackage, kind locality.Kind, initializers []localitylayout.Initializer, define bool) *localInitializer {
	ret := &localInitializer{}
	ret.logical = p.prog.LogicalGoroutineLocalityEnabled() && kind == locality.Goroutine
	if ret.logical {
		ret.fields = owner.glsInitFields
	} else {
		ret.guard = pkg.NewThreadLocalVar(localitylayout.GuardName(owner.plan.Path, kind), types.NewPointer(types.Typ[types.Uint8]), llvmgen.GoDecl)
		ret.failureCache = pkg.NewThreadLocalVar(localitylayout.FailureCacheName(owner.plan.Path, kind), types.NewPointer(types.Typ[types.Uintptr]), llvmgen.GoDecl)
	}
	ret.dispatch = pkg.NewFunc(localitylayout.InitName(owner.plan.Path, kind), llvmgen.NoArgsNoRet, llvmgen.GoDecl)
	ret.ensure = pkg.NewFunc(localitylayout.EnsureName(owner.plan.Path, kind), llvmgen.NoArgsNoRet, llvmgen.GoDecl)
	ret.ensure.Inline(llvmgen.AlwaysInline)
	if !define {
		return ret
	}
	if !ret.logical {
		ret.guard.InitNil()
		ret.failureCache.InitNil()
	}
	if !ret.dispatch.HasBody() {
		b := ret.dispatch.MakeBody(1)
		for _, initializer := range initializers {
			helper := pkg.NewFunc(initializer.Name, llvmgen.NoArgsNoRet, llvmgen.GoDecl)
			b.Call(helper.Expr)
		}
		b.Return()
		b.EndBuild()
	}
	if !ret.ensure.HasBody() {
		b := ret.ensure.MakeBody(3)
		var guard, failure llvmgen.Expr
		ensureFunc := "EnsureLocalInitializer"
		if ret.logical {
			base := b.Call(owner.glsBlockFunc.Expr)
			guard = b.FieldAddr(base, ret.fields.guard)
			failure = b.FieldAddr(base, ret.fields.failure)
			ensureFunc = "EnsureGoroutineLocalInitializer"
		} else {
			guard = ret.guard.Expr
			failure = ret.failureCache.Expr
		}
		ready := b.BinOp(token.EQL, b.Load(guard), p.prog.IntVal(localInitReady, p.prog.Byte()))
		b.If(ready, ret.ensure.Block(2), ret.ensure.Block(1))
		b.SetBlock(ret.ensure.Block(1))
		closure := b.MakeClosure(ret.dispatch.Expr, nil)
		b.Call(
			pkg.RuntimeFunc(llvmgen.RuntimeSymbol(ensureFunc, "EnsureLocalInitializer", "EnsureGoroutineLocalInitializer")),
			guard,
			failure,
			closure,
		)
		b.Jump(ret.ensure.Block(2))
		b.SetBlock(ret.ensure.Block(2))
		b.Return()
		b.EndBuild()
	}
	return ret
}

func noArgResultSignature(result types.Type) *types.Signature {
	results := types.NewTuple(types.NewVar(token.NoPos, nil, "", result))
	return types.NewSignatureType(nil, nil, nil, nil, results, false)
}

func (p *context) localVariableAddr(b llvmgen.Builder, v *ssa.Global, info llvmgen.VariableLocality, name string) llvmgen.Expr {
	variable := p.locality.variables[v]
	if variable == nil {
		var ok bool
		var err error
		variable, ok, err = p.localVariableFor(p.pkg, v, false)
		if err != nil {
			panic(err)
		}
		if !ok {
			panic(fmt.Sprintf("missing locality metadata for %s", name))
		}
		p.locality.variables[v] = variable
	}
	p.ensureLocalInitializer(b, variable.owner, info.Locality)
	if p.prog.LogicalGoroutineLocalityEnabled() && info.Locality == locality.Goroutine {
		field := requireLocalityField(variable.owner.glsFields, variable.planned.Name, "logical GLS")
		base := p.localPackageBase(b, variable.owner, true)
		return b.FieldAddr(base, field)
	}
	if variable.planned.Storage == localitylayout.StorageNativeTLS {
		direct := variable.owner.direct[variable.planned.Name]
		if direct == nil {
			panic(fmt.Sprintf("missing native TLS storage for %s", name))
		}
		return direct.Expr
	}
	base := p.localPackageBase(b, variable.owner, false)
	field := variable.planned.Field
	if p.prog.LogicalGoroutineLocalityEnabled() {
		field = requireLocalityField(variable.owner.blockFields, variable.planned.Name, "thread-local package")
	}
	return b.FieldAddr(base, field)
}

func requireLocalityField(fields map[string]int, name, storage string) int {
	field, ok := fields[name]
	if !ok {
		panic(fmt.Sprintf("missing %s field for %s", storage, name))
	}
	return field
}

func (p *context) localVariableAddress(b llvmgen.Builder, variable *ssa.Global, name string) (llvmgen.Expr, bool) {
	info, ok := p.resolveLocality(variable.Pkg.Pkg, llvmgen.FullName(variable.Pkg.Pkg, variable.Name()))
	if !ok || info.Locality == locality.None {
		return llvmgen.Expr{}, false
	}
	return p.localVariableAddr(b, variable, info, name), true
}

func (p *context) resolveLocality(pkg *types.Package, name string) (llvmgen.VariableLocality, bool) {
	_, info, ok, err := p.prog.ResolveLocalityFor(pkg, name)
	if err != nil {
		panic(err)
	}
	return info, ok
}

func (p *context) localPackageBase(b llvmgen.Builder, owner *localPackage, logicalGLS bool) llvmgen.Expr {
	state := &p.locality.function
	for block := state.block; block != nil; block = block.Idom() {
		if base, ok := state.packageBases[localBaseCacheKey{block: block, owner: owner, logicalGLS: logicalGLS}]; ok {
			return base
		}
	}
	blockFunc := owner.blockFunc
	if logicalGLS {
		blockFunc = owner.glsBlockFunc
	}
	base := b.Call(blockFunc.Expr)
	if state.block != nil {
		if state.packageBases == nil {
			state.packageBases = make(map[localBaseCacheKey]llvmgen.Expr)
		}
		state.packageBases[localBaseCacheKey{block: state.block, owner: owner, logicalGLS: logicalGLS}] = base
	}
	return base
}

func (p *context) ensureLocalInitializer(b llvmgen.Builder, owner *localPackage, kind locality.Kind) {
	initializer := owner.init[kind]
	if initializer == nil {
		return
	}
	state := &p.locality.function
	for block := state.block; block != nil; block = block.Idom() {
		if state.packageEnsures[localEnsureCacheKey{block: block, owner: owner, kind: kind}] {
			return
		}
	}
	b.Call(initializer.ensure.Expr)
	if state.block != nil {
		if state.packageEnsures == nil {
			state.packageEnsures = make(map[localEnsureCacheKey]bool)
		}
		state.packageEnsures[localEnsureCacheKey{block: state.block, owner: owner, kind: kind}] = true
	}
}

func (p *context) initializeLocalGuards(b llvmgen.Builder) {
	if p.goTyps == nil {
		return
	}
	owner := p.locality.packages[p.goTyps.Path()]
	if owner == nil {
		return
	}
	for _, kind := range []locality.Kind{locality.Thread, locality.Goroutine} {
		if initializer := owner.init[kind]; initializer != nil {
			var guard llvmgen.Expr
			if initializer.logical {
				base := p.localPackageBase(b, owner, true)
				guard = b.FieldAddr(base, initializer.fields.guard)
			} else {
				guard = initializer.guard.Expr
			}
			b.Store(guard, p.prog.IntVal(localInitReady, p.prog.Byte()))
		}
	}
}
