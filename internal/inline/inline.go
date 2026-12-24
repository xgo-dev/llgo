// Package inline implements Stage 4.2 unified intra- and cross-package
// cost-model inlining (single-block and multi-block CFG splicing) over a
// mutable working GoIR package (mirroring cmd/compile/internal/inline).
package inline

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// DefaultMaxCost mirrors cmd/compile/internal/inline's default inline budget.
const DefaultMaxCost int32 = 80

const (
	maxInlinesPerCaller = 16
	maxCallerValueLimit = 4096
	loopDepthBonusStep  = 20
	maxLoopDepthBonus   = 60
)

// BodyReader resolves a frozen cross-package callee function body by canonical
// symbol name from the L2 canonical GoIR cache (mirroring cmd/compile's
// importBodyReader). Stage 3 IPA stays strictly metadata-only; Stage 4 inline
// fetches callee IR bodies on demand through this callback, and ONLY expands a
// cross-package callee when it is recorded in ProgramFacts.InlineCandidate with
// a matching InlineBodyHash so L3 SliceHash caching remains sound.
type BodyReader func(sym string) (goir.Func, bool)

// Options configures inline budget, PGO hot-edge overrides, cross-package body
// lookup, cache reuse, and -m diagnostics.
type Options struct {
	MaxCost    int32
	HotMaxCost int32             // Optional budget for PGO-hot call sites (defaults to 4*MaxCost)
	HotEdges   map[string]uint64 // Optional PGO hotness weights keyed by "callerSym->calleeSym"
	ReadBody   BodyReader        // Resolves imported frozen callee bodies from L2 cache
	Cache      *ssa.Cache
	Debug      int       // -m diagnostic verbosity (0=off)
	DiagWriter io.Writer // Optional destination for -m diagnostics
}

// ComputeCost estimates the instruction/CFG inlining cost of fn over its
// reachable CFG. Returns a negative value if fn has no reachable BlockRet or
// contains an op that must never be inlined (e.g., OpRecover, OpDeferPush,
// OpDeferRun, or Stage 5 OpCoro* ops).
func ComputeCost(fn goir.Func) int32 {
	if !fn.Valid() || !fn.IsDefined() {
		return -1
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	var cost int32
	hasRet := false
	for idx, bid := range rpo {
		b := fn.Block(bid)
		if b.Kind() == goir.BlockRet {
			hasRet = true
		}
		if idx > 0 {
			cost += 2
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpInvalid, goir.OpRecover, goir.OpDeferPush, goir.OpDeferRun,
				goir.OpCoroAllocFrame, goir.OpCoroSuspend:
				return -1
			case goir.OpInitMem, goir.OpParam, goir.OpSelectN, goir.OpUndef:
				// Zero-cost SSA plumbing.
			case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect, goir.OpForeignCall, goir.OpPyCall:
				cost += 5
			case goir.OpGoSpawn, goir.OpChanSelect:
				cost += 40
			case goir.OpAlloc, goir.OpHeapAlloc, goir.OpSliceMake, goir.OpMapMake, goir.OpChanMake,
				goir.OpMakeClosure, goir.OpMakeIface:
				cost += 2
			default:
				cost++
			}
		}
	}
	if !hasRet {
		return -1
	}
	return cost
}

func isBasicScalarKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
		goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
		goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
		return true
	}
	return false
}

func isUnnamedBasicScalar(t goir.Type) bool {
	return t.Name() == "" && isBasicScalarKind(t.Kind())
}

type typeBucketKey struct {
	kind goir.TypeKind
	name string
}

// pkgTypeIndex indexes pkg's types by (TypeKind, Name) bucket so repeated
// cross-package type lookups avoid O(pkg.NumTypes()) scans per value.
type pkgTypeIndex struct {
	pkg     *goir.Package
	indexed int
	buckets map[typeBucketKey][]goir.TypeID
}

func newPkgTypeIndex(pkg *goir.Package) *pkgTypeIndex {
	idx := &pkgTypeIndex{
		pkg:     pkg,
		buckets: make(map[typeBucketKey][]goir.TypeID, pkg.NumTypes()),
	}
	idx.sync()
	return idx
}

func (t *pkgTypeIndex) sync() {
	n := t.pkg.NumTypes()
	for id := goir.TypeID(t.indexed); int(id) < n; id++ {
		ty := t.pkg.Type(id)
		k := typeBucketKey{kind: ty.Kind(), name: ty.Name()}
		t.buckets[k] = append(t.buckets[k], id)
	}
	t.indexed = n
}

func (t *pkgTypeIndex) lookup(want goir.Type) (goir.TypeID, bool) {
	t.sync()
	k := typeBucketKey{kind: want.Kind(), name: want.Name()}
	for _, id := range t.buckets[k] {
		if t.pkg.Type(id).Identical(want) {
			return id, true
		}
	}
	return 0, false
}

func (t *pkgTypeIndex) canMap(want goir.Type) bool {
	if !want.Valid() {
		return false
	}
	if want.IsMemory() {
		return true
	}
	if _, ok := t.lookup(want); ok {
		return true
	}
	return isUnnamedBasicScalar(want)
}

func (t *pkgTypeIndex) mapType(want goir.Type, crossPkg bool, memo map[goir.TypeID]goir.TypeID) (goir.TypeID, error) {
	if !crossPkg {
		return want.ID(), nil
	}
	if want.IsMemory() {
		return t.pkg.MemType(), nil
	}
	if memo != nil {
		if id, ok := memo[want.ID()]; ok {
			return id, nil
		}
	}
	if id, ok := t.lookup(want); ok {
		if memo != nil {
			memo[want.ID()] = id
		}
		return id, nil
	}
	if isUnnamedBasicScalar(want) {
		id := t.pkg.AddBasicType(want.Kind())
		t.sync()
		if memo != nil {
			memo[want.ID()] = id
		}
		return id, nil
	}
	return 0, fmt.Errorf("inline: cannot map cross-package type %s into %s", want, t.pkg.PkgPath())
}

func opUsesAuxSym(op goir.Op) bool {
	switch op {
	case goir.OpConstString, goir.OpGlobalAddr, goir.OpFuncAddr, goir.OpGoSpawn,
		goir.OpIfaceCall, goir.OpMakeClosure, goir.OpDeferPush, goir.OpCall,
		goir.OpForeignCall, goir.OpPyCall, goir.OpIntrinsic, goir.OpLLVMIntrinsic:
		return true
	}
	return false
}

func opUsesAuxType(op goir.Op) bool {
	switch op {
	case goir.OpAlloc, goir.OpHeapAlloc, goir.OpConvert, goir.OpSliceMake,
		goir.OpMapMake, goir.OpChanMake, goir.OpMakeIface, goir.OpTypeAssert:
		return true
	}
	return false
}

func isTupleWithTrailingMem(t goir.Type) bool {
	return t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMemory()
}

func resolveAuxTypeHandle(fn goir.Func, v goir.Value) (goir.Type, bool) {
	wantID := v.AuxType()
	check := func(t goir.Type) (goir.Type, bool) {
		if !t.Valid() {
			return goir.Type{}, false
		}
		if t.ID() == wantID {
			return t, true
		}
		switch t.Kind() {
		case goir.TypePointer, goir.TypeSlice, goir.TypeArray, goir.TypeChan, goir.TypeVector:
			if t.Elem().ID() == wantID {
				return t.Elem(), true
			}
		case goir.TypeMap:
			if t.Key().ID() == wantID {
				return t.Key(), true
			}
			if t.Elem().ID() == wantID {
				return t.Elem(), true
			}
		case goir.TypeTuple:
			for i := range t.NumTupleElems() {
				et := t.TupleElem(i)
				if et.ID() == wantID {
					return et, true
				}
				if et.Kind() == goir.TypePointer || et.Kind() == goir.TypeSlice {
					if et.Elem().ID() == wantID {
						return et.Elem(), true
					}
				}
			}
		}
		return goir.Type{}, false
	}
	if t, ok := check(v.Type()); ok {
		return t, true
	}
	for ai := range v.NumArgs() {
		if t, ok := check(v.Arg(ai).Type()); ok {
			return t, true
		}
	}
	sig := fn.Sig()
	for pi := range sig.NumParams() {
		if t, ok := check(sig.Param(pi)); ok {
			return t, true
		}
	}
	for ri := range sig.NumResults() {
		if t, ok := check(sig.Result(ri)); ok {
			return t, true
		}
	}
	return goir.Type{}, false
}

// canMapCalleeTypes verifies without mutating pkg that every type referenced
// anywhere in callee's reachable CFG can be mapped into pkg; if not, optional
// inlining cleanly skips this call site rather than failing compilation.
func canMapCalleeTypes(typeIdx *pkgTypeIndex, callee goir.Func) bool {
	checked := make(map[goir.TypeID]bool, 16)
	checkType := func(t goir.Type) bool {
		if !t.Valid() {
			return false
		}
		if res, ok := checked[t.ID()]; ok {
			return res
		}
		res := typeIdx.canMap(t)
		checked[t.ID()] = res
		return res
	}
	dt := callee.DomTree()
	for _, bid := range dt.RPO() {
		cb := callee.Block(bid)
		for ci := range cb.NumValues() {
			cv := callee.Value(cb.ValueID(ci))
			if cv.Op() == goir.OpInitMem || cv.Op() == goir.OpParam {
				continue
			}
			if isTupleWithTrailingMem(cv.Type()) {
				nRes := cv.Type().NumTupleElems() - 1
				for ri := range nRes {
					if !checkType(cv.Type().TupleElem(ri)) {
						return false
					}
				}
			} else if !checkType(cv.Type()) {
				return false
			}
			if opUsesAuxType(cv.Op()) && cv.AuxType() != 0 {
				t, ok := resolveAuxTypeHandle(callee, cv)
				if !ok || !checkType(t) {
					return false
				}
			}
		}
	}
	return true
}

// bottomUpFuncOrder returns defined function indices in pkg ordered callees
// before callers (postorder DFS over intra-package direct call edges) so
// transitive local inlining completes in a single forward pass.
func bottomUpFuncOrder(pkg *goir.Package) []int {
	n := pkg.NumFuncs()
	idxBySym := make(map[string]int, n)
	for i := range n {
		f := pkg.FuncAt(i)
		if f.IsDefined() {
			idxBySym[f.Sym()] = i
		}
	}
	adj := make([][]int, n)
	for i := range n {
		f := pkg.FuncAt(i)
		if !f.IsDefined() {
			continue
		}
		seen := make(map[int]bool)
		for bi := range f.NumBlocks() {
			b := f.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpCall {
					if targetIdx, ok := idxBySym[v.SymName()]; ok && targetIdx != i && !seen[targetIdx] {
						seen[targetIdx] = true
						adj[i] = append(adj[i], targetIdx)
					}
				}
			}
		}
	}

	state := make([]uint8, n) // 0=unvisited, 1=visiting, 2=done
	order := make([]int, 0, n)
	type frame struct {
		fnIdx int
		edge  int
	}
	for root := range n {
		if state[root] != 0 || !pkg.FuncAt(root).IsDefined() {
			continue
		}
		state[root] = 1
		stack := []frame{{fnIdx: root}}
		for len(stack) > 0 {
			tos := len(stack) - 1
			u := stack[tos].fnIdx
			if stack[tos].edge < len(adj[u]) {
				v := adj[u][stack[tos].edge]
				stack[tos].edge++
				if state[v] == 0 {
					state[v] = 1
					stack = append(stack, frame{fnIdx: v})
				}
				continue
			}
			state[u] = 2
			order = append(order, u)
			stack = stack[:tos]
		}
	}
	return order
}

// Run performs single-pass intra- and cross-package inlining (supporting both
// single-block and multi-block CFGs) inside the mutable working package pkg,
// cloning only caller functions that actually expand a callee (via
// fn.CloneInto(pkg) + pkg.ReplaceFunc). Ownership of Derive/Freeze belongs to opt.Run.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("inline: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("inline: expected mutable working package from opt.Run")
	}
	maxCost := opts.MaxCost
	if maxCost <= 0 {
		maxCost = DefaultMaxCost
	}
	hotMaxCost := opts.HotMaxCost
	if hotMaxCost <= 0 {
		hotMaxCost = maxCost * 4
	}

	typeIdx := newPkgTypeIndex(pkg)

	type crossPkgEntry struct {
		fn       goir.Func
		cost     int32
		eligible bool
	}
	crossCache := make(map[string]crossPkgEntry)
	localCostCache := make(map[string]int32)

	resolveCallee := func(sym string) (callee goir.Func, cost int32, crossPkg bool, ok bool) {
		if local := pkg.Func(sym); local.Valid() {
			if !local.IsDefined() || local.IsNoInline() || local.HasUintptrEscapes() {
				return goir.Func{}, -1, false, false
			}
			c, cached := localCostCache[sym]
			if !cached {
				c = ComputeCost(local)
				localCostCache[sym] = c
			}
			if c < 0 {
				return goir.Func{}, -1, false, false
			}
			return local, c, false, true
		}
		if opts.ReadBody == nil {
			return goir.Func{}, -1, true, false
		}
		if ent, cached := crossCache[sym]; cached {
			return ent.fn, ent.cost, true, ent.eligible
		}
		// Cross-package inlining MUST consult the exact IPA InlineCandidate table
		// hashed into ProgramFacts.SliceHash and verify the body digest matches.
		ent := crossPkgEntry{cost: -1}
		cand, recorded := facts.InlineCandidate(sym)
		if recorded && cand.InlineBodyHash != ([32]byte{}) {
			if f, found := opts.ReadBody(sym); found && f.Valid() && f.IsDefined() {
				if !f.IsNoInline() && !f.HasUintptrEscapes() && !f.SkipCrossPkgInline() &&
					goir.FuncBodyHash(f) == cand.InlineBodyHash {
					if c := ComputeCost(f); c >= 0 && canMapCalleeTypes(typeIdx, f) {
						ent = crossPkgEntry{fn: f, cost: c, eligible: true}
					}
				}
			}
		}
		crossCache[sym] = ent
		return ent.fn, ent.cost, true, ent.eligible
	}

	budgetForSite := func(callerSym, calleeSym string, loopDepth int) int32 {
		budget := maxCost
		if loopDepth > 0 {
			bonus := int32(loopDepth) * loopDepthBonusStep
			if bonus > maxLoopDepthBonus {
				bonus = maxLoopDepthBonus
			}
			budget += bonus
		}
		if len(opts.HotEdges) > 0 {
			if weight := opts.HotEdges[callerSym+"->"+calleeSym]; weight > 0 {
				if hotMaxCost > budget {
					budget = hotMaxCost
				}
			}
		}
		return budget
	}

	canInlineSite := func(caller goir.Func, callVal goir.Value, callee goir.Func, cost int32, loopDepth int) bool {
		if callee.Sym() == caller.Sym() {
			return false
		}
		if cost < 0 || cost > budgetForSite(caller.Sym(), callee.Sym(), loopDepth) {
			return false
		}
		sig := callee.Sig()
		if sig.NumParams() != callVal.NumArgs() {
			return false
		}
		for i := range sig.NumParams() {
			if !sig.Param(i).Identical(caller.Value(callVal.ArgID(i)).Type()) {
				return false
			}
		}
		callResults := 0
		if callVal.Type().IsTuple() {
			callResults = callVal.Type().NumTupleElems() - 1
		}
		if sig.NumResults() != callResults {
			return false
		}
		for i := range callResults {
			if !sig.Result(i).Identical(callVal.Type().TupleElem(i)) {
				return false
			}
		}
		return true
	}

	order := bottomUpFuncOrder(pkg)
	for _, fi := range order {
		caller := pkg.FuncAt(fi)
		if !caller.IsDefined() {
			continue
		}

		hasCall := false
		for bi := range caller.NumBlocks() {
			b := caller.BlockAt(bi)
			for vi := range b.NumValues() {
				if b.Value(vi).Op() == goir.OpCall {
					hasCall = true
					break
				}
			}
			if hasCall {
				break
			}
		}
		if !hasCall {
			continue
		}

		dt := caller.DomTree()
		loops := caller.Loops()
		loopDepth := make([]int, caller.NumBlocks())
		for _, L := range loops {
			for _, bid := range L.Blocks {
				if L.Depth > loopDepth[bid] {
					loopDepth[bid] = L.Depth
				}
			}
		}

		type inlineTarget struct {
			callee   goir.Func
			crossPkg bool
		}
		sites := make(map[ssa.ValueID]inlineTarget)
		estValues := caller.NumValues()
		for _, bid := range dt.RPO() {
			b := caller.Block(bid)
			depth := loopDepth[bid]
			for vi := range b.NumValues() {
				v := caller.Value(b.ValueID(vi))
				if v.Op() != goir.OpCall {
					continue
				}
				if len(sites) >= maxInlinesPerCaller || estValues >= maxCallerValueLimit {
					break
				}
				callee, cost, crossPkg, ok := resolveCallee(v.SymName())
				if !ok {
					continue
				}
				if canInlineSite(caller, v, callee, cost, depth) {
					sites[v.ID()] = inlineTarget{callee: callee, crossPkg: crossPkg}
					estValues += callee.NumValues()
					if opts.Debug > 0 && opts.DiagWriter != nil {
						fmt.Fprintf(opts.DiagWriter, "%s: inlining call to %s\n", caller.Sym(), callee.Sym())
					}
				}
			}
		}
		if len(sites) == 0 {
			continue
		}

		if err := inlineCallerCFG(pkg, typeIdx, caller, dt, func(callID ssa.ValueID) (goir.Func, bool, bool) {
			t, ok := sites[callID]
			return t.callee, t.crossPkg, ok
		}); err != nil {
			return err
		}
		// Invalidate cached cost of caller since its body just expanded for upstream callers.
		delete(localCostCache, caller.Sym())
	}
	return nil
}
