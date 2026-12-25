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
			case goir.OpGoSpawn, goir.OpChanSelect, goir.OpPanic:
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

// isStage6HardwareIntrinsic reports whether sym is lowered directly to a
// hardware LLVM intrinsic or bitcast in Stage 6 (internal/lower). Skipping
// Stage 4 inlining preserves the semantic call so software Go fallback bodies
// (e.g. math.sqrt, math/bits.RotateLeft32) are not prematurely expanded.
func isStage6HardwareIntrinsic(sym string) bool {
	switch sym {
	case "math.Sqrt", "math.Abs", "math.Floor", "math.Ceil", "math.Trunc",
		"math.Round", "math.RoundToEven", "math.FMA",
		"math.Float64bits", "math.Float64frombits", "math.Float32bits", "math.Float32frombits",
		"math/bits.TrailingZeros", "math/bits.TrailingZeros64", "math/bits.TrailingZeros32",
		"math/bits.TrailingZeros16", "math/bits.TrailingZeros8",
		"math/bits.LeadingZeros", "math/bits.LeadingZeros64", "math/bits.LeadingZeros32",
		"math/bits.LeadingZeros16", "math/bits.LeadingZeros8",
		"math/bits.OnesCount", "math/bits.OnesCount64", "math/bits.OnesCount32",
		"math/bits.OnesCount16", "math/bits.OnesCount8",
		"math/bits.ReverseBytes", "math/bits.ReverseBytes64", "math/bits.ReverseBytes32", "math/bits.ReverseBytes16",
		"math/bits.Reverse", "math/bits.Reverse64", "math/bits.Reverse32", "math/bits.Reverse16", "math/bits.Reverse8",
		"math/bits.RotateLeft", "math/bits.RotateLeft64", "math/bits.RotateLeft32",
		"math/bits.RotateLeft16", "math/bits.RotateLeft8",
		"internal/runtime/sys.TrailingZeros64", "internal/runtime/sys.TrailingZeros32", "internal/runtime/sys.TrailingZeros8",
		"internal/runtime/sys.LeadingZeros64", "internal/runtime/sys.LeadingZeros32", "internal/runtime/sys.LeadingZeros8",
		"internal/runtime/sys.OnesCount64", "internal/runtime/sys.OnesCount32", "internal/runtime/sys.OnesCount8",
		"internal/runtime/sys.Bswap64", "internal/runtime/sys.Bswap32",
		"runtime.gcTrailingZeros64", "runtime.memclrNoHeapPointers", "runtime.memmove":
		return true
	}
	return false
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
	if isUnnamedBasicScalar(want) {
		return true
	}
	if want.Name() == "" {
		switch want.Kind() {
		case goir.TypePointer, goir.TypeSlice, goir.TypeArray:
			return t.canMap(want.Elem())
		}
	}
	return false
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
	if want.Name() == "" {
		switch want.Kind() {
		case goir.TypePointer:
			elemID, err := t.mapType(want.Elem(), true, memo)
			if err != nil {
				return 0, err
			}
			id := t.pkg.AddPointerType(elemID)
			t.sync()
			if memo != nil {
				memo[want.ID()] = id
			}
			return id, nil
		case goir.TypeSlice:
			elemID, err := t.mapType(want.Elem(), true, memo)
			if err != nil {
				return 0, err
			}
			id := t.pkg.AddSliceType(elemID)
			t.sync()
			if memo != nil {
				memo[want.ID()] = id
			}
			return id, nil
		case goir.TypeArray:
			elemID, err := t.mapType(want.Elem(), true, memo)
			if err != nil {
				return 0, err
			}
			id := t.pkg.AddArrayType(elemID, want.ArrayLen())
			t.sync()
			if memo != nil {
				memo[want.ID()] = id
			}
			return id, nil
		}
	}
	return 0, fmt.Errorf("inline: cannot map cross-package type %s into %s", want, t.pkg.PkgPath())
}

func isTupleWithTrailingMem(t goir.Type) bool {
	return t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMemory()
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

	typeIdx := newPkgTypeIndex(pkg)

	type crossPkgEntry struct {
		fn       goir.Func
		cost     int32
		eligible bool
	}
	crossCache := make(map[string]crossPkgEntry)
	localCostCache := make(map[string]int32)

	resolveCallee := func(sym string) (callee goir.Func, cost int32, crossPkg bool, ok bool) {
		if isStage6HardwareIntrinsic(sym) {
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
		liveBlks := constReachableBlocks(caller)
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

// constReachableBlocks marks blocks reachable from b0 while pruning
// statically-dead constant-condition BlockIf edges (e.g. `if race.Enabled`,
// `if goexperiment.MapSplitGroup`).
func constReachableBlocks(fn goir.Func) []bool {
	n := fn.NumBlocks()
	live := make([]bool, n)
	if n == 0 {
		return live
	}
	live[0] = true
	queue := make([]ssa.BlockID, 1, n)
	queue[0] = 0
	for head := 0; head < len(queue); head++ {
		b := fn.Block(queue[head])
		if b.Kind() == goir.BlockIf && b.NumControls() == 1 && b.NumSuccs() == 2 {
			cond := fn.Value(b.Control(0))
			if cond.Op() == goir.OpConstInt {
				target := b.Succ(1)
				if cond.AuxInt() != 0 {
					target = b.Succ(0)
				}
				if !live[target] {
					live[target] = true
					queue = append(queue, target)
				}
				continue
			}
		}
		for i := range b.NumSuccs() {
			s := b.Succ(i)
			if !live[s] {
				live[s] = true
				queue = append(queue, s)
			}
		}
	}
	return live
}
