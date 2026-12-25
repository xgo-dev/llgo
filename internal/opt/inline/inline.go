// Package inline implements Stage 4.2 unified intra- and cross-package
// cost-model inlining (single-block and multi-block CFG splicing) over a
// mutable working GoIR package (mirroring cmd/compile/internal/inline).
package inline

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// DefaultMaxCost mirrors cmd/compile/internal/inline's default inline budget.
const DefaultMaxCost int32 = 80

const (
	maxInlinesPerCaller = 64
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
	Target     *target.Spec
	MaxCost    int32
	HotMaxCost int32             // Optional budget for PGO-hot call sites (defaults to 4*MaxCost)
	HotEdges   map[string]uint64 // Optional PGO hotness weights keyed by "callerSym->calleeSym"
	ReadBody   BodyReader        // Resolves imported frozen callee bodies from L2 cache
	Cache      *ssa.Cache
	Debug      int       // -m diagnostic verbosity (0=off)
	DiagWriter io.Writer // Optional destination for -m diagnostics
}

// ComputeCost estimates the instruction/CFG inlining cost of fn over its
// reachable CFG (delegating to canonical goir.ComputeInlineCost).
func ComputeCost(fn goir.Func) int32 {
	return goir.ComputeInlineCost(fn)
}

// canMapCalleeTypes verifies without mutating pkg that every type referenced
// anywhere in callee's reachable CFG can be mapped into pkg; if not, optional
// inlining cleanly skips this call site rather than failing compilation.
func canMapCalleeTypes(typeIdx *goir.TypeMapper, callee goir.Func) bool {
	checked := make(map[goir.TypeID]bool, 16)
	checkType := func(t goir.Type) bool {
		if !t.Valid() {
			return false
		}
		if res, ok := checked[t.ID()]; ok {
			return res
		}
		res := typeIdx.CanMap(t)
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
			if goir.IsTupleWithTrailingMem(cv.Type()) {
				nRes := cv.Type().NumTupleElems() - 1
				for ri := range nRes {
					if !checkType(cv.Type().TupleElem(ri)) {
						return false
					}
				}
			} else if !checkType(cv.Type()) {
				return false
			}
			if cv.Op().UsesAuxType() && cv.AuxType() != 0 {
				t, ok := cv.AuxTypeHandle()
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

	typeIdx := goir.NewTypeMapper(pkg)

	type crossPkgEntry struct {
		fn       goir.Func
		cost     int32
		eligible bool
	}
	crossCache := make(map[string]crossPkgEntry)
	localCostCache := make(map[string]int32)

	resolveCallee := func(sym string) (callee goir.Func, cost int32, crossPkg bool, ok bool) {
		if rtcontract.HasStage6HardwareIntrinsic(sym, opts.Target) {
			return goir.Func{}, -1, false, false
		}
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
		if !caller.IsDefined() || !caller.HasFeature(goir.FeatHasDirectCall) {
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
		liveBlks := goir.ConstReachableBlocks(caller)
		sites := make(map[ssa.ValueID]inlineTarget)
		estValues := caller.NumValues()
		for _, bid := range dt.RPO() {
			if !liveBlks[bid] {
				continue
			}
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
