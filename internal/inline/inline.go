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
	dt := ssa.BuildDomTree(fn)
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
	dt := ssa.BuildDomTree(callee)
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

		dt := ssa.BuildDomTreeWithCache(caller, opts.Cache)
		loops := dt.Loops(caller)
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

func inlineCallerCFG(
	pkg *goir.Package,
	typeIdx *pkgTypeIndex,
	caller goir.Func,
	callerDT *ssa.DomTree,
	lookupSite func(ssa.ValueID) (goir.Func, bool, bool),
) error {
	rpo := callerDT.RPO()
	nOldBlocks := caller.NumBlocks()

	fb := caller.CloneInto(pkg)
	fb.ResetCFG()

	oldToEntry := make([]ssa.BlockID, nOldBlocks)
	for _, oldBid := range rpo {
		oldToEntry[oldBid] = fb.AddBlock()
	}

	valMap := make(map[ssa.ValueID]ssa.ValueID, caller.NumValues()*2)
	tupleMap := make(map[ssa.ValueID][]ssa.ValueID)

	type wiredEdge struct{ oldPredIdx int }
	wiredPreds := make([][]wiredEdge, nOldBlocks)
	emittedPhis := make([][]ssa.ValueID, nOldBlocks)
	oldPhis := make([][]ssa.ValueID, nOldBlocks)

	findOldPredIdx := func(oldSrc ssa.BlockID, oldSuccSlot int, oldTgt ssa.BlockID) int {
		tb := caller.Block(oldTgt)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if pe.Block() == oldSrc && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	for _, oldBid := range rpo {
		ob := caller.Block(oldBid)
		curBlk := oldToEntry[oldBid]

		// 1. Emit OpPhi nodes for oldBid using already-wired forward edges.
		for vi := range ob.NumValues() {
			oldID := ob.ValueID(vi)
			v := caller.Value(oldID)
			if v.Op() != goir.OpPhi {
				break
			}
			preds := wiredPreds[oldBid]
			phiArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[v.ArgID(wp.oldPredIdx)]
			}
			newPhi := fb.AddPhi(curBlk, v.TypeID(), phiArgs...)
			fb.Value(newPhi).SetFlags(v.Flags())
			valMap[oldID] = newPhi
			emittedPhis[oldBid] = append(emittedPhis[oldBid], newPhi)
			oldPhis[oldBid] = append(oldPhis[oldBid], oldID)
		}

		// 2. Emit non-Phi instructions, splicing multi-block callees at chosen OpCall sites.
		for vi := range ob.NumValues() {
			oldID := ob.ValueID(vi)
			v := caller.Value(oldID)
			if v.Op() == goir.OpPhi {
				continue
			}

			if v.Op() == goir.OpSelectN {
				if elems, ok := tupleMap[v.ArgID(0)]; ok {
					valMap[oldID] = elems[int(v.AuxInt())]
					continue
				}
			}

			if v.Op() == goir.OpCall {
				if callee, crossPkg, doInline := lookupSite(oldID); doInline {
					callMem := valMap[v.MemoryArg()]
					callArgs := make([]ssa.ValueID, v.NumArgs())
					for ai := range v.NumArgs() {
						callArgs[ai] = valMap[v.ArgID(ai)]
					}
					nextBlk, outRes, outMem, err := spliceCallee(pkg, typeIdx, fb, curBlk, callMem, callArgs, callee, crossPkg)
					if err != nil {
						return err
					}
					curBlk = nextBlk
					if v.IsMemory() {
						valMap[oldID] = outMem
					} else {
						tupleMap[oldID] = append(outRes, outMem)
					}
					continue
				}
			}

			newID, elems, err := cloneInst(pkg, typeIdx, nil, fb, curBlk, caller, v, valMap, false)
			if err != nil {
				return err
			}
			if elems != nil {
				tupleMap[oldID] = elems
			} else {
				valMap[oldID] = newID
			}
		}

		// 3. Wire block terminator from curBlk (which may be a post-inline merge block).
		nSuccs := ob.NumSuccs()
		targets := make([]ssa.BlockID, nSuccs)
		for si := range nSuccs {
			targets[si] = oldToEntry[ob.Succ(si)]
		}
		controls := make([]ssa.ValueID, ob.NumControls())
		for ci := range ob.NumControls() {
			controls[ci] = valMap[ob.Control(ci)]
		}
		var cases []int64
		if ob.NumSwitchCases() > 0 {
			cases = make([]int64, ob.NumSwitchCases())
			for ci := range ob.NumSwitchCases() {
				cases[ci] = ob.SwitchCase(ci)
			}
		}
		spec := goir.BlockSpec{
			Kind:     ob.Kind(),
			Controls: controls,
			Targets:  targets,
			Cases:    cases,
		}
		for si := range nSuccs {
			tgtOld := ob.Succ(si)
			oldPredIdx := findOldPredIdx(oldBid, si, tgtOld)
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: oldPredIdx})
			if len(emittedPhis[tgtOld]) > 0 {
				incomings := make([]goir.PhiIncoming, len(emittedPhis[tgtOld]))
				for pi, newPhi := range emittedPhis[tgtOld] {
					oldPhi := caller.Value(oldPhis[tgtOld][pi])
					incomings[pi] = goir.PhiIncoming{
						Phi:   newPhi,
						Value: valMap[oldPhi.ArgID(oldPredIdx)],
					}
				}
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		fb.SetBlock(curBlk, spec)
	}

	pkg.ReplaceFunc(fb)
	return nil
}

// spliceCallee expands callee (single-block or multi-block CFG) starting inside
// entryBlk with incoming caller memory callMem and arguments callArgs.
// Returns the continuation block where caller instructions resume, the return
// result ValueIDs, and the outgoing post-call TypeMem token.
func spliceCallee(
	pkg *goir.Package,
	typeIdx *pkgTypeIndex,
	fb *goir.FuncBuilder,
	entryBlk ssa.BlockID,
	callMem ssa.ValueID,
	callArgs []ssa.ValueID,
	callee goir.Func,
	crossPkg bool,
) (contBlk ssa.BlockID, results []ssa.ValueID, outMem ssa.ValueID, err error) {
	var typeMemo map[goir.TypeID]goir.TypeID
	if crossPkg {
		typeMemo = make(map[goir.TypeID]goir.TypeID, 16)
	}
	sig := callee.Sig()
	nRes := sig.NumResults()
	resTypes := make([]goir.TypeID, nRes)
	for ri := range nRes {
		rt, terr := typeIdx.mapType(sig.Result(ri), crossPkg, typeMemo)
		if terr != nil {
			return 0, nil, ssa.NoValue, terr
		}
		resTypes[ri] = rt
	}

	// Fast path: single-block BlockRet callee expands directly into entryBlk.
	if callee.NumBlocks() == 1 && callee.Block(0).Kind() == goir.BlockRet {
		cb := callee.Block(0)
		cMap := make(map[ssa.ValueID]ssa.ValueID, callee.NumValues())
		cTuples := make(map[ssa.ValueID][]ssa.ValueID)
		curMem := callMem

		for ci := range cb.NumValues() {
			cid := cb.ValueID(ci)
			cv := callee.Value(cid)
			switch cv.Op() {
			case goir.OpInitMem:
				cMap[cid] = callMem
				continue
			case goir.OpParam:
				cMap[cid] = callArgs[int(cv.AuxInt())]
				continue
			case goir.OpSelectN:
				if elems, ok := cTuples[cv.ArgID(0)]; ok {
					mapped := elems[int(cv.AuxInt())]
					cMap[cid] = mapped
					if cv.IsMemory() {
						curMem = mapped
					}
					continue
				}
			}
			newID, elems, cerr := cloneInst(pkg, typeIdx, typeMemo, fb, entryBlk, callee, cv, cMap, crossPkg)
			if cerr != nil {
				return 0, nil, ssa.NoValue, cerr
			}
			if elems != nil {
				cTuples[cid] = elems
				curMem = elems[len(elems)-1]
			} else {
				cMap[cid] = newID
				if cv.IsMemory() {
					curMem = newID
				}
			}
		}

		if nRes > 0 {
			results = make([]ssa.ValueID, nRes)
			for ri := range nRes {
				results[ri] = cMap[cb.Control(ri)]
			}
		}
		return entryBlk, results, curMem, nil
	}

	// General multi-block CFG splicing.
	cdt := ssa.BuildDomTree(callee)
	cdt.ComputeFrontiers(callee)
	crpo := cdt.RPO()
	nCBlocks := callee.NumBlocks()

	// Identify memory-modifying blocks in callee and compute iterated dominance
	// frontiers so every join block with differing incoming memory states gets
	// a valid TypeMem Phi even if callee itself had no memory op after the join.
	hasExistingMemPhi := make([]bool, nCBlocks)
	memDefBlocks := make([]ssa.BlockID, 0)
	isMemDef := make([]bool, nCBlocks)
	for _, cbid := range crpo {
		cb := callee.Block(cbid)
		for vi := range cb.NumValues() {
			cv := callee.Value(cb.ValueID(vi))
			switch cv.Op() {
			case goir.OpInitMem:
				continue
			case goir.OpPhi:
				if cv.IsMemory() {
					hasExistingMemPhi[cbid] = true
				}
			default:
				if cv.IsMemory() {
					if !isMemDef[cbid] {
						isMemDef[cbid] = true
						memDefBlocks = append(memDefBlocks, cbid)
					}
				}
			}
		}
	}

	synthMemPhi := make([]bool, nCBlocks)
	if len(memDefBlocks) > 0 {
		inWork := make([]bool, nCBlocks)
		work := make([]ssa.BlockID, 0, len(memDefBlocks))
		for _, b := range memDefBlocks {
			inWork[b] = true
			work = append(work, b)
		}
		for head := 0; head < len(work); head++ {
			b := work[head]
			for _, df := range cdt.Frontier(b) {
				if !hasExistingMemPhi[df] && !synthMemPhi[df] {
					synthMemPhi[df] = true
					if !inWork[df] {
						inWork[df] = true
						work = append(work, df)
					}
				}
			}
		}
	}

	// Count reachable BlockRet exits in callee.
	var retExits []ssa.BlockID
	for _, cbid := range crpo {
		if callee.Block(cbid).Kind() == goir.BlockRet {
			retExits = append(retExits, cbid)
		}
	}
	if len(retExits) == 0 {
		return 0, nil, ssa.NoValue, fmt.Errorf("inline: callee %s has no reachable BlockRet", callee.Sym())
	}

	// Map callee blocks into caller's FuncBuilder: callee entry b0 maps to entryBlk.
	cBlkMap := make([]ssa.BlockID, nCBlocks)
	for _, cbid := range crpo {
		if cbid == 0 {
			cBlkMap[cbid] = entryBlk
		} else {
			cBlkMap[cbid] = fb.AddBlock()
		}
	}

	needMergeBlk := len(retExits) > 1
	var mergeBlk ssa.BlockID
	if needMergeBlk {
		mergeBlk = fb.AddBlock()
	}

	cMap := make(map[ssa.ValueID]ssa.ValueID, callee.NumValues())
	cTuples := make(map[ssa.ValueID][]ssa.ValueID)

	type cWiredEdge struct {
		oldPredIdx int
		srcCBlk    ssa.BlockID
	}
	cWiredPreds := make([][]cWiredEdge, nCBlocks)
	cEmittedPhis := make([][]ssa.ValueID, nCBlocks)
	cOldPhis := make([][]ssa.ValueID, nCBlocks)
	cSynthMemPhiID := make([]ssa.ValueID, nCBlocks)
	cOutMem := make([]ssa.ValueID, nCBlocks)

	findCalleeOldPredIdx := func(src, tgt ssa.BlockID, succSlot int) int {
		tb := callee.Block(tgt)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if pe.Block() == src && pe.Index() == succSlot {
				return pi
			}
		}
		return -1
	}

	var retExitMems []ssa.ValueID
	var retExitVals [][]ssa.ValueID
	if needMergeBlk && nRes > 0 {
		retExitVals = make([][]ssa.ValueID, nRes)
	}
	var singleRetBlk ssa.BlockID
	var singleRetMem ssa.ValueID
	var singleRetVals []ssa.ValueID

	for _, cbid := range crpo {
		cb := callee.Block(cbid)
		nb := cBlkMap[cbid]

		// Determine live incoming memory token for this callee block.
		var curMem ssa.ValueID
		if cbid == 0 {
			curMem = callMem
		}

		// 1. Emit original callee OpPhi nodes for cbid.
		for vi := range cb.NumValues() {
			cid := cb.ValueID(vi)
			cv := callee.Value(cid)
			if cv.Op() != goir.OpPhi {
				break
			}
			tid, terr := typeIdx.mapType(cv.Type(), crossPkg, typeMemo)
			if terr != nil {
				return 0, nil, ssa.NoValue, terr
			}
			preds := cWiredPreds[cbid]
			phiArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				phiArgs[k] = cMap[cv.ArgID(wp.oldPredIdx)]
			}
			newPhi := fb.AddPhi(nb, tid, phiArgs...)
			fb.Value(newPhi).SetFlags(cv.Flags())
			cMap[cid] = newPhi
			cEmittedPhis[cbid] = append(cEmittedPhis[cbid], newPhi)
			cOldPhis[cbid] = append(cOldPhis[cbid], cid)
			if cv.IsMemory() {
				curMem = newPhi
			}
		}

		// Emit synthetic memory Phi if IDF required one and callee didn't have one.
		if synthMemPhi[cbid] {
			preds := cWiredPreds[cbid]
			memArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				memArgs[k] = cOutMem[wp.srcCBlk]
			}
			mPhi := fb.AddPhi(nb, pkg.MemType(), memArgs...)
			cSynthMemPhiID[cbid] = mPhi
			curMem = mPhi
		} else if curMem == ssa.NoValue {
			curMem = cOutMem[cdt.IDom(cbid)]
		}

		// 2. Emit non-Phi instructions in cb.
		for vi := range cb.NumValues() {
			cid := cb.ValueID(vi)
			cv := callee.Value(cid)
			if cv.Op() == goir.OpPhi {
				continue
			}
			switch cv.Op() {
			case goir.OpInitMem:
				cMap[cid] = callMem
				continue
			case goir.OpParam:
				cMap[cid] = callArgs[int(cv.AuxInt())]
				continue
			case goir.OpSelectN:
				if elems, ok := cTuples[cv.ArgID(0)]; ok {
					mapped := elems[int(cv.AuxInt())]
					cMap[cid] = mapped
					if cv.IsMemory() {
						curMem = mapped
					}
					continue
				}
			}
			newID, elems, cerr := cloneInst(pkg, typeIdx, typeMemo, fb, nb, callee, cv, cMap, crossPkg)
			if cerr != nil {
				return 0, nil, ssa.NoValue, cerr
			}
			if elems != nil {
				cTuples[cid] = elems
				curMem = elems[len(elems)-1]
			} else {
				cMap[cid] = newID
				if cv.IsMemory() {
					curMem = newID
				}
			}
		}

		cOutMem[cbid] = curMem

		// 3. Handle block terminator.
		if cb.Kind() == goir.BlockRet {
			if needMergeBlk {
				retExitMems = append(retExitMems, curMem)
				for ri := range nRes {
					retExitVals[ri] = append(retExitVals[ri], cMap[cb.Control(ri)])
				}
				fb.SetBlock(nb, goir.Plain(mergeBlk))
			} else {
				singleRetBlk = nb
				singleRetMem = curMem
				if nRes > 0 {
					singleRetVals = make([]ssa.ValueID, nRes)
					for ri := range nRes {
						singleRetVals[ri] = cMap[cb.Control(ri)]
					}
				}
			}
			continue
		}

		nSuccs := cb.NumSuccs()
		targets := make([]ssa.BlockID, nSuccs)
		for si := range nSuccs {
			targets[si] = cBlkMap[cb.Succ(si)]
		}
		controls := make([]ssa.ValueID, cb.NumControls())
		for ci := range cb.NumControls() {
			controls[ci] = cMap[cb.Control(ci)]
		}
		var cases []int64
		if cb.NumSwitchCases() > 0 {
			cases = make([]int64, cb.NumSwitchCases())
			for ci := range cb.NumSwitchCases() {
				cases[ci] = cb.SwitchCase(ci)
			}
		}
		spec := goir.BlockSpec{
			Kind:     cb.Kind(),
			Controls: controls,
			Targets:  targets,
			Cases:    cases,
		}
		for si := range nSuccs {
			tgtC := cb.Succ(si)
			oldPredIdx := findCalleeOldPredIdx(cbid, tgtC, si)
			cWiredPreds[tgtC] = append(cWiredPreds[tgtC], cWiredEdge{oldPredIdx: oldPredIdx, srcCBlk: cbid})
			var incomings []goir.PhiIncoming
			for pi, newPhi := range cEmittedPhis[tgtC] {
				oldPhi := callee.Value(cOldPhis[tgtC][pi])
				incomings = append(incomings, goir.PhiIncoming{
					Phi:   newPhi,
					Value: cMap[oldPhi.ArgID(oldPredIdx)],
				})
			}
			if mPhi := cSynthMemPhiID[tgtC]; mPhi != ssa.NoValue {
				incomings = append(incomings, goir.PhiIncoming{
					Phi:   mPhi,
					Value: curMem,
				})
			}
			if len(incomings) > 0 {
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		fb.SetBlock(nb, spec)
	}

	if !needMergeBlk {
		return singleRetBlk, singleRetVals, singleRetMem, nil
	}

	// Merge multiple BlockRet exits into mergeBlk with OpPhi for memory and results.
	allSameMem := true
	for i := 1; i < len(retExitMems); i++ {
		if retExitMems[i] != retExitMems[0] {
			allSameMem = false
			break
		}
	}
	if allSameMem {
		outMem = retExitMems[0]
	} else {
		outMem = fb.AddPhi(mergeBlk, pkg.MemType(), retExitMems...)
	}

	if nRes > 0 {
		results = make([]ssa.ValueID, nRes)
		for ri := range nRes {
			results[ri] = fb.AddPhi(mergeBlk, resTypes[ri], retExitVals[ri]...)
		}
	}
	return mergeBlk, results, outMem, nil
}

func cloneInst(
	pkg *goir.Package,
	typeIdx *pkgTypeIndex,
	typeMemo map[goir.TypeID]goir.TypeID,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	srcFn goir.Func,
	v goir.Value,
	valMap map[ssa.ValueID]ssa.ValueID,
	crossPkg bool,
) (ssa.ValueID, []ssa.ValueID, error) {
	switch v.Op() {
	case goir.OpInitMem:
		return fb.InitMem(), nil, nil
	case goir.OpParam:
		return fb.Param(int(v.AuxInt())), nil, nil
	case goir.OpConstInt:
		tid, err := typeIdx.mapType(v.Type(), crossPkg, typeMemo)
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddConstInt(blk, tid, v.AuxInt())
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	case goir.OpConstNil:
		tid, err := typeIdx.mapType(v.Type(), crossPkg, typeMemo)
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddConstNil(blk, tid)
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	case goir.OpConstString:
		tid, err := typeIdx.mapType(v.Type(), crossPkg, typeMemo)
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddConstString(blk, tid, v.SymName())
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	case goir.OpUndef:
		tid, err := typeIdx.mapType(v.Type(), crossPkg, typeMemo)
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddUndef(blk, tid)
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	}

	args := make([]ssa.ValueID, v.NumArgs())
	for ai := range v.NumArgs() {
		args[ai] = valMap[v.ArgID(ai)]
	}
	auxSym := goir.SymID(0)
	if opUsesAuxSym(v.Op()) {
		if crossPkg {
			auxSym = pkg.AddSymbol(v.SymName())
		} else {
			auxSym = v.AuxSym()
		}
	}
	auxType := goir.TypeID(0)
	if opUsesAuxType(v.Op()) && v.AuxType() != 0 {
		if crossPkg {
			t, ok := resolveAuxTypeHandle(srcFn, v)
			if !ok {
				return ssa.NoValue, nil, fmt.Errorf("inline: cannot resolve auxType %d for %s", v.AuxType(), v.Op())
			}
			tid, err := typeIdx.mapType(t, true, typeMemo)
			if err != nil {
				return ssa.NoValue, nil, err
			}
			auxType = tid
		} else {
			auxType = v.AuxType()
		}
	}

	if v.Op() == goir.OpCall {
		var resTypes []goir.TypeID
		if v.Type().IsTuple() {
			nRes := v.Type().NumTupleElems() - 1
			resTypes = make([]goir.TypeID, nRes)
			for ri := range nRes {
				tid, err := typeIdx.mapType(v.Type().TupleElem(ri), crossPkg, typeMemo)
				if err != nil {
					return ssa.NoValue, nil, err
				}
				resTypes[ri] = tid
			}
		}
		res, nextMem := fb.AddCall(blk, valMap[v.MemoryArg()], auxSym, resTypes, args...)
		if len(resTypes) == 0 {
			fb.Value(nextMem).SetFlags(v.Flags())
			return nextMem, nil, nil
		}
		fb.Value(res[0]).Arg(0).SetFlags(v.Flags())
		return ssa.NoValue, append(res, nextMem), nil
	}

	if isTupleWithTrailingMem(v.Type()) {
		nRes := v.Type().NumTupleElems() - 1
		resTypes := make([]goir.TypeID, nRes)
		for ri := range nRes {
			tid, err := typeIdx.mapType(v.Type().TupleElem(ri), crossPkg, typeMemo)
			if err != nil {
				return ssa.NoValue, nil, err
			}
			resTypes[ri] = tid
		}
		res, nextMem := fb.Block(blk).AddMemOp(v.Op(), valMap[v.MemoryArg()], v.AuxInt(), auxSym, auxType, resTypes, args...)
		res[0].Arg(0).SetFlags(v.Flags())
		elems := make([]ssa.ValueID, len(res)+1)
		for i, rv := range res {
			elems[i] = rv.ID()
		}
		elems[len(res)] = nextMem.ID()
		return ssa.NoValue, elems, nil
	}

	tid, err := typeIdx.mapType(v.Type(), crossPkg, typeMemo)
	if err != nil {
		return ssa.NoValue, nil, err
	}
	memArg := ssa.NoValue
	if !v.IsPure() {
		memArg = valMap[v.MemoryArg()]
	}
	nv := fb.Block(blk).AddOp(v.Op(), tid, memArg, v.AuxInt(), auxSym, auxType, args...)
	nv.SetFlags(v.Flags())
	return nv.ID(), nil, nil
}
