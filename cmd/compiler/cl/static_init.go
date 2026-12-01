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
	"github.com/xgo-dev/llgo/types"
	"go/constant"
	"go/token"
	"sort"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/ssa"
)

// Static folding is an optimization. Keep sparse large non-byte arrays in the
// package initializer instead of materializing every zero element as an LLVM
// constant. Byte arrays use a compact LLVM string constant and are not capped.
const maxStaticInitArrayElements = 1 << 16

type staticInitPathElem struct {
	index int
}

type staticInitStore struct {
	store    *ssa.Store
	path     []staticInitPathElem
	value    *ssa.Const
	function *ssa.Function
	slice    *staticSliceInit
	pointer  *staticPointerInit
}

type staticInitCandidate struct {
	stores  []staticInitStore
	slice   *staticSliceInit
	instrs  []ssa.Instruction
	invalid bool
}

type staticSliceInit struct {
	store  *ssa.Store
	slice  *ssa.Slice
	alloc  *ssa.Alloc
	array  *types.Array
	stores []staticInitStore
	instrs []ssa.Instruction
}

type staticPointerInit struct {
	alloc  *ssa.Alloc
	stores []staticInitStore
	instrs []ssa.Instruction
}

type staticInitNode struct {
	value    *ssa.Const
	function *ssa.Function
	slice    *staticSliceInit
	pointer  *staticPointerInit
	children map[int]*staticInitNode
}

func (p *context) collectStaticGlobalInits(pkg *ssa.Package) {
	initFn := pkg.Func("init")
	if initFn == nil || initFn.Synthetic != "package initializer" {
		return
	}

	globals := make(map[*ssa.Global]none)
	for name, member := range pkg.Members {
		if _, skip := p.skips[name]; skip {
			continue
		}
		if strings.HasSuffix(name, "init$guard") {
			continue
		}
		if global, ok := member.(*ssa.Global); ok {
			if isCgoFuncPtrVar(global.Name()) {
				continue
			}
			globalName, vtype, define := p.varName(global.Pkg.Pkg, global)
			if !define || vtype != goVar {
				continue
			}
			if _, rewritten := p.rewriteValue(globalName); rewritten {
				continue
			}
			if info, ok := p.resolveLocality(global.Pkg.Pkg, llvmgen.FullName(global.Pkg.Pkg, global.Name())); ok && info.Locality != llvmgen.LocalityNone {
				// Local initializers must remain executable so they can populate the
				// current context rather than a process-wide LLVM initializer.
				continue
			}
			globals[global] = none{}
		}
	}
	if len(globals) == 0 {
		return
	}

	candidates := make(map[*ssa.Global]*staticInitCandidate)
	candidateOf := func(global *ssa.Global) *staticInitCandidate {
		candidate := candidates[global]
		if candidate == nil {
			candidate = new(staticInitCandidate)
			candidates[global] = candidate
		}
		return candidate
	}

	for _, block := range initFn.Blocks {
		for _, instr := range block.Instrs {
			store, ok := instr.(*ssa.Store)
			if !ok {
				continue
			}
			global := staticInitRootGlobal(store.Addr)
			if global == nil {
				continue
			}
			if _, ok := globals[global]; !ok {
				continue
			}

			candidate := candidateOf(global)
			path, ok := staticInitStorePath(store.Addr)
			if !ok {
				candidate.invalid = true
				continue
			}
			if len(path) == 0 {
				if slice, ok := staticSliceInitOf(store); ok {
					if candidate.slice != nil || len(candidate.stores) != 0 {
						candidate.invalid = true
					} else {
						candidate.slice = slice
					}
					continue
				}
			}
			if collectStaticInitLeaf(store, path, &candidate.stores, &candidate.instrs, nil) {
				continue
			}
			if unop, ok := store.Val.(*ssa.UnOp); ok && unop.Op == token.MUL {
				if alloc, ok := unop.X.(*ssa.Alloc); ok && !alloc.Heap {
					if !collectAllocStores(alloc, unop, store, path, &candidate.stores, &candidate.instrs, make(map[*ssa.Alloc]bool)) {
						candidate.invalid = true
						continue
					}
					candidate.instrs = append(candidate.instrs, store)
				} else {
					candidate.invalid = true
					continue
				}
				continue
			}
			candidate.invalid = true
		}
	}

	orderedGlobals := make([]*ssa.Global, 0, len(candidates))
	for global := range candidates {
		orderedGlobals = append(orderedGlobals, global)
	}
	sort.Slice(orderedGlobals, func(i, j int) bool {
		return p.globalFullName(orderedGlobals[i]) < p.globalFullName(orderedGlobals[j])
	})

	for _, global := range orderedGlobals {
		candidate := candidates[global]
		if candidate.invalid || (len(candidate.stores) == 0 && candidate.slice == nil) {
			continue
		}
		var init llvmgen.Expr
		var ok bool
		if candidate.slice != nil {
			init, ok = p.buildStaticSliceInit(global, candidate.slice)
		} else {
			init, ok = p.buildStaticGlobalInit(global, candidate.stores)
		}
		if !ok {
			continue
		}
		p.ensureStaticInitState()
		p.staticGlobalInits[global] = init
		if candidate.slice != nil {
			for _, instr := range candidate.slice.instrs {
				p.staticInitInstrs[instr] = none{}
			}
		}
		for _, instr := range candidate.instrs {
			p.staticInitInstrs[instr] = none{}
		}
		for _, store := range candidate.stores {
			p.staticInitStores[store.store] = none{}
		}
	}
	p.collectStaticGlobalCopies(initFn, globals)
}

// Copies of already initialized package pointers can share their static
// backing objects, including when stored in a slice literal. Only examine
// the straight-line initializers before any call can observe the destination
// or mutate a source.
func (p *context) collectStaticGlobalCopies(init *ssa.Function, globals map[*ssa.Global]none) {
	if len(p.staticGlobalInits) == 0 || len(init.Blocks) != 3 {
		return
	}
	entry, body, done := init.Blocks[0], init.Blocks[1], init.Blocks[2]
	if len(entry.Instrs) != 2 || len(entry.Succs) != 2 || len(body.Preds) != 1 || body.Preds[0] != entry ||
		len(body.Succs) != 1 || body.Succs[0] != done || len(done.Succs) != 0 {
		return
	}
	loadGuard, _ := entry.Instrs[0].(*ssa.UnOp)
	branch, _ := entry.Instrs[1].(*ssa.If)
	if loadGuard == nil || branch == nil || branch.Cond != loadGuard || loadGuard.Op != token.MUL {
		return
	}
	if guard, ok := loadGuard.X.(*ssa.Global); !ok || guard.Name() != "init$guard" {
		return
	}
	writes := make(map[*ssa.Global]int)
	for _, block := range init.Blocks {
		for _, instr := range block.Instrs {
			if store, ok := instr.(*ssa.Store); ok {
				writes[staticInitRootGlobal(store.Addr)]++
			}
		}
	}

	seen := make(map[*ssa.Global]bool)
	available := make(map[*ssa.Global]llvmgen.Expr)
	loads := make(map[*ssa.UnOp]llvmgen.Expr)
	allocs := initializerAllocPositions(body)
	var operands []*ssa.Value
	for i, instr := range body.Instrs {
		if _, ok := instr.(ssa.CallInstruction); ok {
			return
		}
		if _, ok := instr.(*ssa.DebugRef); ok {
			continue
		}
		store, _ := instr.(*ssa.Store)
		load, _ := instr.(*ssa.UnOp)
		switch {
		case load != nil && load.Op == token.MUL:
			if source, _ := load.X.(*ssa.Global); source != nil {
				if value, ok := available[source]; ok {
					loads[load] = value
				}
			}
		case store != nil:
			dest, _ := store.Addr.(*ssa.Global)
			if _, ok := globals[dest]; !ok || seen[dest] || writes[dest] != 1 {
				break
			}
			ptr := dest.Type().(*types.Pointer)
			if _, ok := ptr.Elem().Underlying().(*types.Pointer); !ok {
				if _, slice := ptr.Elem().Underlying().(*types.Slice); slice {
					p.foldStaticPointerSlice(dest, store, i, loads, allocs)
				}
				break
			}
			if value, ok := p.staticGlobalInits[dest]; ok {
				available[dest] = value
				break
			}
			aliasedLoad, _ := store.Val.(*ssa.UnOp)
			if value, ok := loads[aliasedLoad]; ok && types.Identical(aliasedLoad.Type(), ptr.Elem()) {
				p.staticGlobalInits[dest] = value
				available[dest] = value
				p.staticInitStores[store] = none{}
				if singleNonDebugReferrer(aliasedLoad) == store {
					p.staticInitInstrs[aliasedLoad] = none{}
				}
			}
		}

		operands = instr.Operands(operands[:0])
		for _, operand := range operands {
			if global, ok := (*operand).(*ssa.Global); ok {
				seen[global] = true
				// A direct load reads the variable but cannot modify its
				// address. Any other use may expose it to a later store.
				read := load != nil && load.Op == token.MUL
				initialize := store != nil && store.Addr == global && writes[global] == 1
				if !read && !initialize {
					delete(available, global)
				}
			}
		}
	}
}

func (p *context) foldStaticPointerSlice(dest *ssa.Global, store *ssa.Store, i int, loads map[*ssa.UnOp]llvmgen.Expr, allocs map[*ssa.Alloc]int) {
	if _, folded := p.staticGlobalInits[dest]; folded {
		return
	}
	block := store.Block()
	start := optionalSliceInitializerStart(block, i, store, allocs)
	if start < 0 {
		return
	}
	slice := store.Val.(*ssa.Slice)
	alloc := slice.X.(*ssa.Alloc)
	array := alloc.Type().Underlying().(*types.Pointer).Elem().Underlying().(*types.Array)
	elem := array.Elem()
	if _, ok := elem.Underlying().(*types.Pointer); !ok || !staticInitBoundedArraySizeAllowed(array) {
		return
	}
	zero := p.prog.Zero(p.type_(elem, llvmgen.GoDecl))
	values := make([]llvmgen.Expr, int(array.Len()))
	for i := range values {
		values[i] = zero
	}
	for _, instr := range block.Instrs[start:i] {
		element, ok := instr.(*ssa.Store)
		if !ok {
			continue
		}
		index, _ := staticInitConstIndex(element.Addr.(*ssa.IndexAddr).Index)
		if c, ok := element.Val.(*ssa.Const); ok && c.IsNil() {
			values[index] = zero
			continue
		}
		load, _ := element.Val.(*ssa.UnOp)
		value, ok := loads[load]
		if !ok || !types.Identical(load.Type(), elem) {
			return
		}
		values[index] = value
	}
	typ := p.type_(slice.Type(), llvmgen.GoDecl)
	p.staticGlobalInits[dest] = p.pkg.ConstSlice(p.globalFullName(dest)+"$data", typ, values)
	for _, instr := range block.Instrs[start : i+1] {
		p.staticInitInstrs[instr] = none{}
	}
}

func instructionConsumes(instr ssa.Instruction, val ssa.Value) bool {
	switch instr := instr.(type) {
	case *ssa.Store:
		return instr != nil && instr.Val == val
	case *ssa.MapUpdate:
		return instr != nil && instr.Value == val
	default:
		return false
	}
}

// collectAllocStores recursively traces store instructions made to an alloc,
// recording constant stores into out and tracking intermediate instructions for suppression.
// terminal must be the exact load or full-slice value consumed only by consumer,
// which may be a *ssa.Store or *ssa.MapUpdate; any other escaping use rejects
// the fold. The visited map guards against cyclic pointer graphs.
// A false result may leave partial entries in out and instrs; callers must discard the entire
// candidate on failure.
func collectAllocStores(alloc *ssa.Alloc, terminal ssa.Value, consumer ssa.Instruction, basePath []staticInitPathElem, out *[]staticInitStore, instrs *[]ssa.Instruction, visited map[*ssa.Alloc]bool) bool {
	if visited[alloc] {
		return false
	}
	switch terminal := terminal.(type) {
	case *ssa.UnOp:
		if terminal.Op != token.MUL || terminal.X != alloc {
			return false
		}
	case *ssa.Slice:
		if terminal.X != alloc || terminal.Low != nil || terminal.High != nil || terminal.Max != nil {
			return false
		}
	default:
		return false
	}
	if consumer == nil || !instructionConsumes(consumer, terminal) {
		return false
	}
	terminalRefs, ok := nonDebugReferrers(terminal)
	if !ok || len(terminalRefs) != 1 || terminalRefs[0] != consumer {
		return false
	}
	visited[alloc] = true
	*instrs = append(*instrs, alloc)

	refs, ok := nonDebugReferrers(alloc)
	if !ok {
		return false
	}
	seenTerminal := false
	for _, ref := range refs {
		switch ref := ref.(type) {
		case *ssa.Slice:
			if ref != terminal || seenTerminal {
				return false
			}
			seenTerminal = true
			*instrs = append(*instrs, ref)
		case *ssa.UnOp:
			if ref != terminal || seenTerminal {
				return false
			}
			seenTerminal = true
			*instrs = append(*instrs, ref)
		case *ssa.FieldAddr:
			if !collectAddrStores(ref, alloc, basePath, out, instrs, visited) {
				return false
			}
			*instrs = append(*instrs, ref)
		case *ssa.IndexAddr:
			if !collectAddrStores(ref, alloc, basePath, out, instrs, visited) {
				return false
			}
			*instrs = append(*instrs, ref)
		case *ssa.Store:
			if ref.Addr != alloc {
				return false
			}
			if !handleStoreVal(ref, appendStaticInitPath(basePath, nil), out, instrs, visited) {
				return false
			}
			*instrs = append(*instrs, ref)
		default:
			return false
		}
	}
	return seenTerminal
}

// collectAddrStores recursively visits field/index address projections derived from rootAlloc,
// recording constant stores and intermediate instructions.
func collectAddrStores(addr ssa.Value, rootAlloc *ssa.Alloc, basePath []staticInitPathElem, out *[]staticInitStore, instrs *[]ssa.Instruction, visited map[*ssa.Alloc]bool) bool {
	switch addr := addr.(type) {
	case *ssa.FieldAddr:
	case *ssa.IndexAddr:
		if _, ok := staticInitConstIndex(addr.Index); !ok {
			return false
		}
	default:
		return false
	}
	refs, ok := nonDebugReferrers(addr)
	if !ok {
		return false
	}
	seenStore := false
	for _, ref := range refs {
		switch ref := ref.(type) {
		case *ssa.FieldAddr:
			if !collectAddrStores(ref, rootAlloc, basePath, out, instrs, visited) {
				return false
			}
			*instrs = append(*instrs, ref)
		case *ssa.IndexAddr:
			if !collectAddrStores(ref, rootAlloc, basePath, out, instrs, visited) {
				return false
			}
			*instrs = append(*instrs, ref)
		case *ssa.Store:
			if ref.Addr != addr || seenStore {
				return false
			}
			seenStore = true
			subPath, ok := staticInitStorePathToAlloc(addr, rootAlloc)
			if !ok {
				return false
			}
			if !handleStoreVal(ref, appendStaticInitPath(basePath, subPath), out, instrs, visited) {
				return false
			}
			*instrs = append(*instrs, ref)
		default:
			return false
		}
	}
	return true
}

// appendStaticInitPath concatenates base and sub paths into a newly allocated slice
// to avoid slice-aliasing hazards when branching across multiple struct fields or array elements.
func appendStaticInitPath(base, sub []staticInitPathElem) []staticInitPathElem {
	res := make([]staticInitPathElem, len(base)+len(sub))
	copy(res, base)
	copy(res[len(base):], sub)
	return res
}

// handleStoreVal inspects a store value, appending constant stores directly to out (while the caller
// tracks the store instruction in instrs for compilation suppression) or recursing into inner nested
// local allocs reached through pointer indirection (*ssa.UnOp).
func handleStoreVal(store *ssa.Store, fullPath []staticInitPathElem, out *[]staticInitStore, instrs *[]ssa.Instruction, visited map[*ssa.Alloc]bool) bool {
	if collectStaticInitLeaf(store, fullPath, out, instrs, visited) {
		return true
	}
	if unop, ok := store.Val.(*ssa.UnOp); ok && unop.Op == token.MUL {
		if innerAlloc, ok := unop.X.(*ssa.Alloc); ok && !innerAlloc.Heap {
			return collectAllocStores(innerAlloc, unop, store, fullPath, out, instrs, visited)
		}
	}
	return false
}

func collectStaticInitLeaf(store *ssa.Store, fullPath []staticInitPathElem, out *[]staticInitStore, instrs *[]ssa.Instruction, visited map[*ssa.Alloc]bool) bool {
	if val, ok := store.Val.(*ssa.Const); ok {
		*out = append(*out, staticInitStore{
			store: store,
			path:  fullPath,
			value: val,
		})
		return true
	}
	if function, ok := staticInitFunctionOf(store.Val, store); ok {
		*out = append(*out, staticInitStore{
			store:    store,
			path:     fullPath,
			function: function,
		})
		if closure, ok := store.Val.(*ssa.MakeClosure); ok {
			*instrs = append(*instrs, closure)
		}
		return true
	}
	if slice, ok := staticSliceInitOfVisited(store, visited); ok {
		*out = append(*out, staticInitStore{
			store: store,
			path:  fullPath,
			slice: slice,
		})
		*instrs = append(*instrs, slice.instrs...)
		return true
	}
	if pointer, ok := staticPointerInitOfVisited(store, visited); ok {
		*out = append(*out, staticInitStore{
			store:   store,
			path:    fullPath,
			pointer: pointer,
		})
		*instrs = append(*instrs, pointer.instrs...)
		return true
	}
	return false
}

func staticPointerInitOfVisited(store *ssa.Store, visited map[*ssa.Alloc]bool) (*staticPointerInit, bool) {
	if store == nil || store.Block() == nil {
		return nil, false
	}
	alloc, ok := store.Val.(*ssa.Alloc)
	if !ok || alloc.Parent() != store.Parent() {
		return nil, false
	}
	if visited == nil {
		visited = make(map[*ssa.Alloc]bool)
	}
	if visited[alloc] {
		return nil, false
	}
	ptr, ok := alloc.Type().Underlying().(*types.Pointer)
	if !ok || staticInitZeroSized(ptr.Elem()) {
		return nil, false
	}
	refs, ok := nonDebugReferrers(alloc)
	if !ok {
		return nil, false
	}

	visited[alloc] = true
	ret := &staticPointerInit{alloc: alloc, instrs: []ssa.Instruction{store, alloc}}
	seenTerminal := false
	for _, ref := range refs {
		switch ref := ref.(type) {
		case *ssa.FieldAddr:
			if !collectAddrStores(ref, alloc, nil, &ret.stores, &ret.instrs, visited) {
				return nil, false
			}
			ret.instrs = append(ret.instrs, ref)
		case *ssa.IndexAddr:
			if !collectAddrStores(ref, alloc, nil, &ret.stores, &ret.instrs, visited) {
				return nil, false
			}
			ret.instrs = append(ret.instrs, ref)
		case *ssa.Store:
			if ref == store && ref.Val == alloc {
				if seenTerminal {
					return nil, false
				}
				seenTerminal = true
				continue
			}
			if ref.Addr != alloc || !handleStoreVal(ref, nil, &ret.stores, &ret.instrs, visited) {
				return nil, false
			}
			ret.instrs = append(ret.instrs, ref)
		default:
			return nil, false
		}
	}
	if !seenTerminal {
		return nil, false
	}
	return ret, true
}

func staticInitFunctionOf(value ssa.Value, terminalStore *ssa.Store) (*ssa.Function, bool) {
	// A lexical parent does not imply an environment: a function literal with
	// no free variables has the same static code/nil-context value as a named
	// function. buildStaticInitExpr still checks the lowered environment ABI.
	switch value := value.(type) {
	case *ssa.Function:
		if len(value.FreeVars) == 0 {
			return value, true
		}
	case *ssa.MakeClosure:
		if len(value.Bindings) != 0 {
			return nil, false
		}
		function, ok := value.Fn.(*ssa.Function)
		if !ok || len(function.FreeVars) != 0 {
			return nil, false
		}
		refs, ok := nonDebugReferrers(value)
		if !ok || len(refs) != 1 || refs[0] != terminalStore {
			return nil, false
		}
		return function, true
	}
	return nil, false
}

// staticInitStorePathToAlloc resolves the nested path elements from an address expression
// back to the root target alloc.
func staticInitStorePathToAlloc(addr ssa.Value, target *ssa.Alloc) ([]staticInitPathElem, bool) {
	switch addr := addr.(type) {
	case *ssa.Alloc:
		if addr == target {
			return nil, true
		}
		return nil, false
	case *ssa.FieldAddr:
		path, ok := staticInitStorePathToAlloc(addr.X, target)
		if !ok {
			return nil, false
		}
		return append(path, staticInitPathElem{index: addr.Field}), true
	case *ssa.IndexAddr:
		path, ok := staticInitStorePathToAlloc(addr.X, target)
		if !ok {
			return nil, false
		}
		index, ok := staticInitConstIndex(addr.Index)
		if !ok {
			return nil, false
		}
		return append(path, staticInitPathElem{index: index}), true
	default:
		return nil, false
	}
}

func staticSliceInitOf(store *ssa.Store) (*staticSliceInit, bool) {
	return staticSliceInitOfVisited(store, make(map[*ssa.Alloc]bool))
}

func staticSliceInitOfVisited(store *ssa.Store, visited map[*ssa.Alloc]bool) (*staticSliceInit, bool) {
	if store == nil || store.Block() == nil {
		return nil, false
	}
	init, ok := staticSliceInitFromValueVisited(store.Val, store, visited)
	if ok {
		init.store = store
		init.instrs = append(init.instrs, store)
	}
	return init, ok
}

func staticSliceInitFromValue(val ssa.Value, consumer ssa.Instruction) (*staticSliceInit, bool) {
	return staticSliceInitFromValueVisited(val, consumer, make(map[*ssa.Alloc]bool))
}

func staticSliceInitFromValueVisited(val ssa.Value, consumer ssa.Instruction, visited map[*ssa.Alloc]bool) (*staticSliceInit, bool) {
	if consumer == nil || consumer.Block() == nil {
		return nil, false
	}
	slice, ok := val.(*ssa.Slice)
	if !ok || slice.Low != nil || slice.High != nil || slice.Max != nil {
		return nil, false
	}
	alloc, ok := slice.X.(*ssa.Alloc)
	if !ok || alloc.Parent() != consumer.Parent() {
		return nil, false
	}
	if visited == nil {
		visited = make(map[*ssa.Alloc]bool)
	}
	ptr, ok := alloc.Type().Underlying().(*types.Pointer)
	if !ok {
		return nil, false
	}
	array, ok := ptr.Elem().Underlying().(*types.Array)
	if !ok || !staticInitBoundedArraySizeAllowed(array) || staticInitZeroSized(array.Elem()) {
		return nil, false
	}

	ret := &staticSliceInit{
		slice: slice, alloc: alloc, array: array,
		instrs: []ssa.Instruction{},
	}
	if array.Len() == 0 {
		ret.instrs = []ssa.Instruction{alloc, slice}
		refs, ok := nonDebugReferrers(alloc)
		if !ok || len(refs) != 1 || refs[0] != slice {
			return nil, false
		}
		sliceRefs, ok := nonDebugReferrers(slice)
		if !ok || len(sliceRefs) != 1 || sliceRefs[0] != consumer {
			return nil, false
		}
		return ret, true
	}

	if !collectAllocStores(alloc, slice, consumer, nil, &ret.stores, &ret.instrs, visited) {
		return nil, false
	}
	return ret, true
}

func staticInitArraySizeAllowed(array *types.Array) bool {
	if array.Len() < 0 || int64(int(array.Len())) != array.Len() {
		return false
	}
	if basic, ok := array.Elem().Underlying().(*types.Basic); ok && basic.Kind() == types.Uint8 {
		return true
	}
	return array.Len() <= maxStaticInitArrayElements
}

// staticInitBoundedArraySizeAllowed always caps array length, including byte
// arrays. Slice backing stores keep this cap so huge []byte literals stay in
// the package initializer instead of a giant LLVM string constant.
func staticInitBoundedArraySizeAllowed(array *types.Array) bool {
	if array.Len() < 0 || int64(int(array.Len())) != array.Len() {
		return false
	}
	return array.Len() <= maxStaticInitArrayElements
}

func staticInitZeroSized(typ types.Type) bool {
	switch typ := types.Unalias(typ).Underlying().(type) {
	case *types.Array:
		return typ.Len() == 0 || staticInitZeroSized(typ.Elem())
	case *types.Struct:
		for i := 0; i < typ.NumFields(); i++ {
			if !staticInitZeroSized(typ.Field(i).Type()) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (p *context) buildStaticSliceInit(global *ssa.Global, init *staticSliceInit) (llvmgen.Expr, bool) {
	if global == nil || global.Object() == nil {
		return llvmgen.Expr{}, false
	}
	sliceType, ok := global.Type().(*types.Pointer)
	if !ok {
		return llvmgen.Expr{}, false
	}
	return p.buildStaticSliceValue(p.globalFullName(global)+"$data", sliceType.Elem(), init)
}

func (p *context) buildStaticSliceValue(name string, typ types.Type, init *staticSliceInit) (llvmgen.Expr, bool) {
	sliceType, ok := typ.Underlying().(*types.Slice)
	if !ok || !types.Identical(sliceType.Elem(), init.array.Elem()) {
		return llvmgen.Expr{}, false
	}
	n := int(init.array.Len())
	elemType := init.array.Elem()
	elemStores := make(map[int][]staticInitStore, n)
	for _, s := range init.stores {
		if len(s.path) == 0 {
			return llvmgen.Expr{}, false
		}
		idx := s.path[0].index
		if idx < 0 || idx >= n {
			return llvmgen.Expr{}, false
		}
		elemStores[idx] = append(elemStores[idx], staticInitStore{
			store:    s.store,
			path:     s.path[1:],
			value:    s.value,
			function: s.function,
			slice:    s.slice,
			pointer:  s.pointer,
		})
	}
	values := make([]llvmgen.Expr, n)
	for i := range values {
		stores := elemStores[i]
		root := new(staticInitNode)
		for _, store := range stores {
			if !root.addStore(store) {
				return llvmgen.Expr{}, false
			}
		}
		var ok bool
		values[i], ok = p.buildStaticInitExprNamed(elemType, root, name+"$"+strconv.Itoa(i))
		if !ok {
			return llvmgen.Expr{}, false
		}
	}
	return p.pkg.ConstSlice(name, p.type_(typ, llvmgen.GoDecl), values), true
}

func (p *context) ensureStaticInitState() {
	if p.staticGlobalInits == nil {
		p.staticGlobalInits = make(map[*ssa.Global]llvmgen.Expr)
	}
	if p.staticInitStores == nil {
		p.staticInitStores = make(map[*ssa.Store]none)
	}
	if p.staticInitInstrs == nil {
		p.staticInitInstrs = make(map[ssa.Instruction]none)
	}
	if p.staticMapSliceValues == nil {
		p.staticMapSliceValues = make(map[*ssa.MapUpdate]llvmgen.Expr)
	}
}

// collectStaticMapInits folds package-level map[K][]T variables whose keys are
// constants and whose values are statically constructible slices. The match is
// by SSA shape, not by variable name. Any non-foldable entry abandons the
// whole map so init keeps the original MakeMap/MapUpdate sequence.
func (p *context) collectStaticMapInits(pkg *ssa.Package) {
	initFn := pkg.Func("init")
	if initFn == nil || initFn.Synthetic != "package initializer" {
		return
	}
	eligible := p.staticMapSliceGlobals(pkg)
	if len(eligible) == 0 {
		return
	}
	stores := findSoleMakeMapStores(initFn, eligible)
	updatesByMap := mapUpdatesInBlockOrder(initFn)
	for global, ms := range stores {
		p.tryStaticMapInit(global, eligible[global], ms.store, ms.makeMap, updatesByMap[ms.makeMap])
	}
}

func (p *context) staticMapSliceGlobals(pkg *ssa.Package) map[*ssa.Global]*types.Map {
	eligible := make(map[*ssa.Global]*types.Map)
	for name, member := range pkg.Members {
		if _, skip := p.skips[name]; skip {
			continue
		}
		global, ok := member.(*ssa.Global)
		if !ok || isCgoFuncPtrVar(global.Name()) {
			continue
		}
		if _, rewritten := p.rewriteValue(p.globalFullName(global)); rewritten {
			continue
		}
		ptr, ok := global.Type().(*types.Pointer)
		if !ok {
			continue
		}
		mapType, ok := ptr.Elem().Underlying().(*types.Map)
		if !ok {
			continue
		}
		if _, ok := mapType.Elem().Underlying().(*types.Slice); !ok {
			continue
		}
		_, vtype, define := p.varName(global.Pkg.Pkg, global)
		if !define || vtype != goVar {
			continue
		}
		if info, ok := p.resolveLocality(global.Pkg.Pkg, llvmgen.FullName(global.Pkg.Pkg, global.Name())); ok && info.Locality != llvmgen.LocalityNone {
			continue
		}
		eligible[global] = mapType
	}
	return eligible
}

type makeMapStore struct {
	store   *ssa.Store
	makeMap *ssa.MakeMap
}

func findSoleMakeMapStores(initFn *ssa.Function, eligible map[*ssa.Global]*types.Map) map[*ssa.Global]makeMapStore {
	found := make(map[*ssa.Global]makeMapStore)
	ambiguous := make(map[*ssa.Global]none)
	for _, block := range initFn.Blocks {
		for _, instr := range block.Instrs {
			s, ok := instr.(*ssa.Store)
			if !ok {
				continue
			}
			global := staticInitRootGlobal(s.Addr)
			if _, ok := eligible[global]; !ok {
				continue
			}
			if _, skip := ambiguous[global]; skip {
				continue
			}
			path, ok := staticInitStorePath(s.Addr)
			if !ok || len(path) != 0 {
				delete(found, global)
				ambiguous[global] = none{}
				continue
			}
			mm, ok := s.Val.(*ssa.MakeMap)
			if !ok {
				delete(found, global)
				ambiguous[global] = none{}
				continue
			}
			if _, dup := found[global]; dup {
				delete(found, global)
				ambiguous[global] = none{}
				continue
			}
			found[global] = makeMapStore{store: s, makeMap: mm}
		}
	}
	return found
}

func mapUpdatesInBlockOrder(initFn *ssa.Function) map[*ssa.MakeMap][]*ssa.MapUpdate {
	updates := make(map[*ssa.MakeMap][]*ssa.MapUpdate)
	for _, block := range initFn.Blocks {
		for _, instr := range block.Instrs {
			update, ok := instr.(*ssa.MapUpdate)
			if !ok {
				continue
			}
			makeMap, ok := update.Map.(*ssa.MakeMap)
			if !ok {
				continue
			}
			updates[makeMap] = append(updates[makeMap], update)
		}
	}
	return updates
}

func (p *context) tryStaticMapInit(global *ssa.Global, mapType *types.Map, store *ssa.Store, makeMap *ssa.MakeMap, ordered []*ssa.MapUpdate) {
	refs, ok := nonDebugReferrers(makeMap)
	if !ok {
		return
	}
	seen := make(map[*ssa.MapUpdate]none, len(ordered))
	for _, ref := range refs {
		switch ref := ref.(type) {
		case *ssa.Store:
			if ref != store {
				return
			}
		case *ssa.MapUpdate:
			if ref.Map != makeMap {
				return
			}
			seen[ref] = none{}
		default:
			return
		}
	}
	if len(ordered) != len(seen) {
		return
	}
	for _, update := range ordered {
		if _, ok := seen[update]; !ok {
			return
		}
	}

	slices := make([]*staticSliceInit, len(ordered))
	for i, update := range ordered {
		if _, ok := update.Key.(*ssa.Const); !ok {
			return
		}
		slice, ok := staticSliceInitFromValue(update.Value, update)
		if !ok {
			return
		}
		slices[i] = slice
	}

	type builtEntry struct {
		update *ssa.MapUpdate
		expr   llvmgen.Expr
		slice  *staticSliceInit
	}
	built := make([]builtEntry, 0, len(ordered))
	globalName, _, _ := p.varName(global.Pkg.Pkg, global)
	for i, update := range ordered {
		name := globalName + "$m" + strconv.Itoa(i)
		expr, ok := p.buildStaticSliceValue(name, mapType.Elem(), slices[i])
		if !ok {
			return
		}
		built = append(built, builtEntry{update: update, expr: expr, slice: slices[i]})
	}

	p.ensureStaticInitState()
	for _, entry := range built {
		p.staticMapSliceValues[entry.update] = entry.expr
		for _, instr := range entry.slice.instrs {
			p.staticInitInstrs[instr] = none{}
		}
		for _, s := range entry.slice.stores {
			p.staticInitStores[s.store] = none{}
		}
	}
}

func staticInitRootGlobal(addr ssa.Value) *ssa.Global {
	switch addr := addr.(type) {
	case *ssa.Global:
		return addr
	case *ssa.FieldAddr:
		return staticInitRootGlobal(addr.X)
	case *ssa.IndexAddr:
		return staticInitRootGlobal(addr.X)
	default:
		return nil
	}
}

func staticInitStorePath(addr ssa.Value) ([]staticInitPathElem, bool) {
	switch addr := addr.(type) {
	case *ssa.Global:
		return nil, true
	case *ssa.FieldAddr:
		path, ok := staticInitStorePath(addr.X)
		if !ok {
			return nil, false
		}
		return append(path, staticInitPathElem{index: addr.Field}), true
	case *ssa.IndexAddr:
		path, ok := staticInitStorePath(addr.X)
		if !ok {
			return nil, false
		}
		index, ok := staticInitConstIndex(addr.Index)
		if !ok {
			return nil, false
		}
		return append(path, staticInitPathElem{index: index}), true
	default:
		return nil, false
	}
}

func staticInitConstIndex(v ssa.Value) (int, bool) {
	c, ok := v.(*ssa.Const)
	if !ok || c.Value == nil || c.Value.Kind() != constant.Int {
		return 0, false
	}
	index, exact := constant.Int64Val(c.Value)
	if !exact || index < 0 || int64(int(index)) != index {
		return 0, false
	}
	return int(index), true
}

func (p *context) buildStaticGlobalInit(global *ssa.Global, stores []staticInitStore) (llvmgen.Expr, bool) {
	ptr, ok := global.Type().(*types.Pointer)
	if !ok {
		return llvmgen.Expr{}, false
	}

	root := new(staticInitNode)
	for _, store := range stores {
		if !root.addStore(store) {
			return llvmgen.Expr{}, false
		}
	}
	return p.buildStaticInitExprNamed(ptr.Elem(), root, p.globalFullName(global)+"$data")
}

func (n *staticInitNode) addStore(store staticInitStore) bool {
	leaf := &staticInitNode{
		value: store.value, function: store.function,
		slice: store.slice, pointer: store.pointer,
	}
	if !leaf.hasLeaf() {
		return false
	}
	return n.addLeaf(store.path, leaf)
}

func (n *staticInitNode) add(path []staticInitPathElem, value *ssa.Const) bool {
	return n.addLeaf(path, &staticInitNode{value: value})
}

func (n *staticInitNode) addLeaf(path []staticInitPathElem, leaf *staticInitNode) bool {
	if len(path) == 0 {
		if n.hasLeaf() || len(n.children) != 0 {
			return false
		}
		n.value, n.function = leaf.value, leaf.function
		n.slice, n.pointer = leaf.slice, leaf.pointer
		return true
	}
	if n.hasLeaf() {
		return false
	}
	head := path[0]
	child := n.children[head.index]
	if child == nil {
		if n.children == nil {
			n.children = make(map[int]*staticInitNode)
		}
		child = new(staticInitNode)
		n.children[head.index] = child
	}
	return child.addLeaf(path[1:], leaf)
}

func (n *staticInitNode) hasLeaf() bool {
	return n.value != nil || n.function != nil || n.slice != nil || n.pointer != nil
}

func (p *context) buildStaticInitExpr(typ types.Type, node *staticInitNode) (llvmgen.Expr, bool) {
	return p.buildStaticInitExprNamed(typ, node, "__llgo.staticinit$data")
}

func (p *context) buildStaticInitExprNamed(typ types.Type, node *staticInitNode, name string) (llvmgen.Expr, bool) {
	lltyp := p.type_(typ, llvmgen.GoDecl)
	if node == nil {
		return p.prog.Zero(lltyp), true
	}
	if node.value != nil {
		return p.staticConstExpr(node.value, lltyp)
	}
	if node.function != nil {
		if _, ok := typ.Underlying().(*types.Signature); !ok {
			return llvmgen.Expr{}, false
		}
		// compileFunction is required here rather than funcOf: source declarations
		// carrying //llgo:env must be materialized with their environment ABI before
		// NeedsEnv is checked. Such functions then fail closed to runtime init.
		function, _, ftype := p.compileFunction(node.function)
		if function == nil || ftype != goFunc || function.NeedsEnv() {
			return llvmgen.Expr{}, false
		}
		return p.prog.ConstStruct(lltyp, []llvmgen.Expr{
			function.Expr,
			p.prog.Nil(p.prog.VoidPtr()),
		}), true
	}
	if node.slice != nil {
		return p.buildStaticSliceValue(name, typ, node.slice)
	}
	if node.pointer != nil {
		return p.buildStaticPointerValue(name, typ, node.pointer)
	}

	switch u := typ.Underlying().(type) {
	case *types.Struct:
		values := make([]llvmgen.Expr, u.NumFields())
		for i := range values {
			child := node.children[i]
			if u.Field(i).Name() == "_" {
				child = nil
			}
			value, ok := p.buildStaticInitExprNamed(u.Field(i).Type(), child, name+"$"+strconv.Itoa(i))
			if !ok {
				return llvmgen.Expr{}, false
			}
			values[i] = value
		}
		if !staticInitChildrenInRange(node, u.NumFields()) {
			return llvmgen.Expr{}, false
		}
		return p.prog.ConstStruct(lltyp, values), true
	case *types.Array:
		if !staticInitArraySizeAllowed(u) {
			return llvmgen.Expr{}, false
		}
		if value, ok := staticInitByteArray(node, u); ok {
			return p.prog.ConstByteArray(lltyp, value), true
		}
		n := int(u.Len())
		values := make([]llvmgen.Expr, n)
		for i := range values {
			child := node.children[i]
			value, ok := p.buildStaticInitExprNamed(u.Elem(), child, name+"$"+strconv.Itoa(i))
			if !ok {
				return llvmgen.Expr{}, false
			}
			values[i] = value
		}
		if !staticInitChildrenInRange(node, n) {
			return llvmgen.Expr{}, false
		}
		return p.prog.ConstArray(lltyp, values), true
	default:
		if len(node.children) == 0 {
			return p.prog.Zero(lltyp), true
		}
		return llvmgen.Expr{}, false
	}
}

func (p *context) buildStaticPointerValue(name string, typ types.Type, init *staticPointerInit) (llvmgen.Expr, bool) {
	ptr, ok := typ.Underlying().(*types.Pointer)
	if !ok {
		return llvmgen.Expr{}, false
	}
	allocPtr, ok := init.alloc.Type().Underlying().(*types.Pointer)
	if !ok || !types.Identical(ptr.Elem(), allocPtr.Elem()) {
		return llvmgen.Expr{}, false
	}
	root := new(staticInitNode)
	for _, store := range init.stores {
		if !root.addStore(store) {
			return llvmgen.Expr{}, false
		}
	}
	value, ok := p.buildStaticInitExprNamed(ptr.Elem(), root, name+"$value")
	if !ok {
		return llvmgen.Expr{}, false
	}
	data := p.pkg.NewVarEx(name, p.prog.Pointer(p.type_(ptr.Elem(), llvmgen.GoDecl)))
	data.Init(value)
	return data.Expr, true
}

func staticInitByteArray(node *staticInitNode, array *types.Array) ([]byte, bool) {
	basic, ok := array.Elem().Underlying().(*types.Basic)
	if !ok || basic.Kind() != types.Uint8 || !staticInitChildrenInRange(node, int(array.Len())) {
		return nil, false
	}
	value := make([]byte, int(array.Len()))
	for index, child := range node.children {
		if child == nil || child.value == nil || child.value.Value == nil || child.value.Value.Kind() != constant.Int ||
			child.function != nil || child.slice != nil || child.pointer != nil || len(child.children) != 0 {
			return nil, false
		}
		v, exact := constant.Uint64Val(constant.ToInt(child.value.Value))
		if !exact || v > 0xff {
			return nil, false
		}
		value[index] = byte(v)
	}
	return value, true
}

func staticInitChildrenInRange(node *staticInitNode, n int) bool {
	for index := range node.children {
		if index < 0 || index >= n {
			return false
		}
	}
	return true
}

func (p *context) staticConstExpr(c *ssa.Const, typ llvmgen.Type) (llvmgen.Expr, bool) {
	if c.Value == nil {
		return p.prog.Zero(typ), true
	}
	raw := typ.RawType().Underlying()
	basic, ok := raw.(*types.Basic)
	if !ok {
		return llvmgen.Expr{}, false
	}
	switch kind := basic.Kind(); {
	case kind == types.Bool:
		return p.prog.BoolVal(constant.BoolVal(c.Value)), true
	case kind >= types.Int && kind <= types.Int64:
		v, exact := constant.Int64Val(constant.ToInt(c.Value))
		if !exact {
			return llvmgen.Expr{}, false
		}
		return p.prog.IntVal(uint64(v), typ), true
	case kind >= types.Uint && kind <= types.Uintptr:
		v, exact := constant.Uint64Val(constant.ToInt(c.Value))
		if !exact {
			return llvmgen.Expr{}, false
		}
		return p.prog.IntVal(v, typ), true
	case kind == types.Float32 || kind == types.Float64:
		v, _ := constant.Float64Val(constant.ToFloat(c.Value))
		return p.prog.FloatVal(v, typ), true
	case kind == types.String:
		return p.pkg.ConstString(constant.StringVal(c.Value)), true
	case kind == types.Complex64 || kind == types.Complex128:
		v := constant.ToComplex(c.Value)
		re, _ := constant.Float64Val(constant.Real(v))
		im, _ := constant.Float64Val(constant.Imag(v))
		return p.prog.ComplexVal(complex(re, im), typ), true
	default:
		return llvmgen.Expr{}, false
	}
}
