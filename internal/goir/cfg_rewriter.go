package goir

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// WiredPredEdge records one already-wired incoming CFG edge into an original
// target block during a reverse-postorder CFG rebuild.
type WiredPredEdge struct {
	PredIdx   int         // Original predecessor slot index in target block's Preds/OpPhis
	SrcOldBlk ssa.BlockID // Original predecessor BlockID
}

// PhiEmitOpts customizes OpPhi cloning for passes that remap cross-package
// types, override incoming operand resolution, inject flags, skip original
// memory Phis, or preserve Phi source locations.
type PhiEmitOpts struct {
	MapType    func(Type) (TypeID, error)
	ResolveArg func(oldPhi Value, arg ssa.ValueID, predBlk ssa.BlockID) ssa.ValueID
	ExtraFlags func(oldID ssa.ValueID) ValueFlags
	SkipMemPhi bool
	CopyLoc    bool
}

// TermWireOpts customizes block terminator wiring for passes that override
// operand lookup, customize back-edge Phi resolution, append synthetic Phi
// incomings, or omit source location copying (for cross-package cloning).
type TermWireOpts struct {
	Lookup        func(ssa.ValueID) ssa.ValueID
	ResolvePhiArg func(oldPhi Value, arg ssa.ValueID, srcOldBlk ssa.BlockID) ssa.ValueID
	ExtraEdgePhis func(tgtOld ssa.BlockID, dst []PhiIncoming) []PhiIncoming
	SkipTermLoc   bool
}

// ValueCloneOpts customizes cross-package or call-expanding value cloning.
type ValueCloneOpts struct {
	DstPkg    *Package
	CrossPkg  bool
	MapType   func(Type) (TypeID, error)
	EmitCalls bool
	OnCloned  func(oldV Value, newID ssa.ValueID, tupleElems []ssa.ValueID)
}

// CFGRewriter rebuilds a GoIR function CFG (or splices a callee CFG into an
// open FuncBuilder) in reverse postorder. It centralizes old->new block maps,
// flat ValueID remapping, tuple-expansion maps, forward/back-edge OpPhi
// operand patching, optional linear-memory tracking, and metadata remapping
// while reusing scratch slices to avoid per-instruction heap allocations.
type CFGRewriter struct {
	srcFn      Func
	fb         *FuncBuilder
	rpo        []ssa.BlockID
	copyScopes bool

	inRPO    []bool
	oldToNew []ssa.BlockID

	valMap   []ssa.ValueID
	tupleMap map[ssa.ValueID][]ssa.ValueID

	wiredPreds  [][]WiredPredEdge
	emittedPhis [][]ssa.ValueID
	oldPhis     [][]ssa.ValueID

	liveMem     bool
	origInMem   []ssa.ValueID
	origLiveMem ssa.ValueID
	curLiveMem  ssa.ValueID

	argsBuf      []ssa.ValueID
	targetsBuf   []ssa.BlockID
	controlsBuf  []ssa.ValueID
	casesBuf     []int64
	phiArgsBuf   []ssa.ValueID
	incomingsBuf []PhiIncoming
}

// NewCFGRewriter clones fn into mutable pkg, resets its CFG while preserving
// inlining sites, and pre-allocates one new block per block in rpo (defaulting
// to fn.DomTree().RPO() when rpo is empty).
func NewCFGRewriter(pkg *Package, fn Func, rpo []ssa.BlockID) *CFGRewriter {
	fb := fn.CloneInto(pkg)
	fb.ResetCFG()
	fn.CopyInlSites(fb)
	fn.CopyScopes(fb)
	return NewCFGRewriterInto(fb, fn, rpo, ssa.NoBlock)
}

// NewCFGRewriterInto initializes a CFGRewriter targeting an already-open
// FuncBuilder fb (used for specialized sibling clones, signature-changed
// rebuilds, and multi-block callee splicing). When entryTarget != ssa.NoBlock,
// rpo[0] maps to entryTarget instead of allocating a new block.
func NewCFGRewriterInto(fb *FuncBuilder, srcFn Func, rpo []ssa.BlockID, entryTarget ssa.BlockID) *CFGRewriter {
	if len(rpo) == 0 && srcFn.NumBlocks() > 0 {
		rpo = srcFn.DomTree().RPO()
	}
	nOld := srcFn.NumBlocks()
	oldToNew := make([]ssa.BlockID, nOld)
	for i := range oldToNew {
		oldToNew[i] = ssa.NoBlock
	}
	for i, bid := range rpo {
		if i == 0 && entryTarget != ssa.NoBlock {
			oldToNew[bid] = entryTarget
		} else {
			oldToNew[bid] = fb.AddBlock()
		}
	}
	rw := NewCFGRewriterWithBlocks(fb, srcFn, rpo, oldToNew)
	if entryTarget != ssa.NoBlock {
		rw.copyScopes = false
	}
	return rw
}

// NewCFGRewriterWithBlocks initializes a CFGRewriter over caller-allocated
// old->new block mappings (preserving exact block numbering when a pass
// interleaves synthetic blocks during pre-allocation).
func NewCFGRewriterWithBlocks(fb *FuncBuilder, srcFn Func, rpo []ssa.BlockID, oldToNew []ssa.BlockID) *CFGRewriter {
	if len(rpo) == 0 && srcFn.NumBlocks() > 0 {
		rpo = srcFn.DomTree().RPO()
	}
	nOld := srcFn.NumBlocks()
	inRPO := make([]bool, nOld)
	for _, bid := range rpo {
		inRPO[bid] = true
	}
	return &CFGRewriter{
		srcFn:       srcFn,
		fb:          fb,
		rpo:         rpo,
		copyScopes:  fb.Sym() == srcFn.Sym() && len(srcFn.rec.scopes) > 0 && len(fb.rec.scopes) == len(srcFn.rec.scopes),
		inRPO:       inRPO,
		oldToNew:    oldToNew,
		valMap:      make([]ssa.ValueID, srcFn.NumValues()),
		wiredPreds:  make([][]WiredPredEdge, nOld),
		emittedPhis: make([][]ssa.ValueID, nOld),
		oldPhis:     make([][]ssa.ValueID, nOld),
	}
}

func (r *CFGRewriter) Builder() *FuncBuilder                { return r.fb }
func (r *CFGRewriter) Src() Func                            { return r.srcFn }
func (r *CFGRewriter) RPO() []ssa.BlockID                   { return r.rpo }
func (r *CFGRewriter) Block(oldBid ssa.BlockID) ssa.BlockID { return r.oldToNew[oldBid] }
func (r *CFGRewriter) BlockHandle(oldBid ssa.BlockID) Block {
	return r.fb.Block(r.oldToNew[oldBid])
}

func (r *CFGRewriter) Reachable(oldBid ssa.BlockID) bool {
	return int(oldBid) >= 0 && int(oldBid) < len(r.inRPO) && r.inRPO[oldBid]
}

func (r *CFGRewriter) MapValue(oldID, newID ssa.ValueID) {
	r.valMap[oldID] = newID
}

func (r *CFGRewriter) Lookup(oldID ssa.ValueID) ssa.ValueID {
	if oldID == ssa.NoValue || int(oldID) >= len(r.valMap) {
		return ssa.NoValue
	}
	return r.valMap[oldID]
}

func (r *CFGRewriter) LookupValue(oldID ssa.ValueID) Value {
	return r.fb.Value(r.Lookup(oldID))
}

func (r *CFGRewriter) MapTuple(oldID ssa.ValueID, elems []ssa.ValueID) {
	if r.tupleMap == nil {
		r.tupleMap = make(map[ssa.ValueID][]ssa.ValueID, 8)
	}
	r.tupleMap[oldID] = elems
}

// ResolveSelectN checks whether v is an OpSelectN referencing an expanded
// tuple registered via MapTuple. When matched, it returns the element ValueID
// (which may be ssa.NoValue for an intentionally elided projection) and true.
func (r *CFGRewriter) ResolveSelectN(v Value) (ssa.ValueID, bool) {
	if v.Op() != OpSelectN || r.tupleMap == nil {
		return ssa.NoValue, false
	}
	elems, ok := r.tupleMap[v.ArgID(0)]
	if !ok {
		return ssa.NoValue, false
	}
	return elems[int(v.AuxInt())], true
}

func (r *CFGRewriter) WiredPreds(oldBid ssa.BlockID) []WiredPredEdge {
	return r.wiredPreds[oldBid]
}

func (r *CFGRewriter) RecordPredEdge(tgtOld, srcOld ssa.BlockID, predIdx int) {
	r.wiredPreds[tgtOld] = append(r.wiredPreds[tgtOld], WiredPredEdge{
		PredIdx:   predIdx,
		SrcOldBlk: srcOld,
	})
}

func (r *CFGRewriter) RecordPhi(oldBid ssa.BlockID, oldPhiID, newPhiID ssa.ValueID) {
	r.emittedPhis[oldBid] = append(r.emittedPhis[oldBid], newPhiID)
	r.oldPhis[oldBid] = append(r.oldPhis[oldBid], oldPhiID)
}

func (r *CFGRewriter) EmittedPhis(oldBid ssa.BlockID) (oldIDs, newIDs []ssa.ValueID) {
	return r.oldPhis[oldBid], r.emittedPhis[oldBid]
}

// EnableLiveMem enables automatic per-block incoming/live linear memory token
// tracking for passes that bypass or insert memory operations.
func (r *CFGRewriter) EnableLiveMem() {
	r.liveMem = true
	r.origInMem = ComputeBlockInMem(r.srcFn, r.rpo)
}

func (r *CFGRewriter) CurMem() ssa.ValueID      { return r.curLiveMem }
func (r *CFGRewriter) SetCurMem(id ssa.ValueID) { r.curLiveMem = id }

// MapMem records oldID -> newMemID and advances the live-memory chain when
// live-memory tracking is enabled.
func (r *CFGRewriter) MapMem(oldID, newMemID ssa.ValueID) {
	r.valMap[oldID] = newMemID
	if r.liveMem {
		r.origLiveMem = oldID
		r.curLiveMem = newMemID
	}
}

// ResolveMem translates oldMem using the live-memory chain when live-memory
// tracking is enabled, falling back to the standard value map otherwise.
func (r *CFGRewriter) ResolveMem(oldMem ssa.ValueID) ssa.ValueID {
	if r.liveMem && oldMem == r.origLiveMem && r.curLiveMem != ssa.NoValue {
		return r.curLiveMem
	}
	return r.Lookup(oldMem)
}

// BypassMem maps a dropped memory-producing instruction oldID onto its incoming
// memory token (or CurMem when origMemIn == ssa.NoValue) and advances liveMem.
func (r *CFGRewriter) BypassMem(oldID, origMemIn ssa.ValueID) {
	memIn := r.curLiveMem
	if origMemIn != ssa.NoValue {
		memIn = r.ResolveMem(origMemIn)
	}
	r.valMap[oldID] = memIn
	r.origLiveMem = oldID
	r.curLiveMem = memIn
}

// SeedBlockMem initializes per-block live memory tracking at entry to oldBid.
func (r *CFGRewriter) SeedBlockMem(oldBid ssa.BlockID) {
	r.origLiveMem = ssa.NoValue
	r.curLiveMem = ssa.NoValue
	if r.liveMem && oldBid != 0 && r.origInMem[oldBid] != ssa.NoValue {
		r.origLiveMem = r.origInMem[oldBid]
		r.curLiveMem = r.Lookup(r.origLiveMem)
	}
}

// BeginBlock seeds live-memory state (if enabled), emits original OpPhi nodes
// for oldBid, and returns the destination Block handle.
func (r *CFGRewriter) BeginBlock(oldBid ssa.BlockID) Block {
	r.SeedBlockMem(oldBid)
	r.EmitPhis(oldBid)
	return r.fb.Block(r.oldToNew[oldBid])
}

// EmitPhis clones the leading OpPhi prefix of oldBid using all already-wired
// forward predecessor edges and returns the (oldID, newID) of any memory Phi.
func (r *CFGRewriter) EmitPhis(oldBid ssa.BlockID) (memOldID, memNewID ssa.ValueID) {
	memOldID, memNewID, _ = r.EmitPhisWith(oldBid, PhiEmitOpts{})
	return memOldID, memNewID
}

// EmitPhisWith clones the leading OpPhi prefix of oldBid with custom type
// mapping, operand resolution, extra flags, or memory-Phi skipping.
func (r *CFGRewriter) EmitPhisWith(oldBid ssa.BlockID, opts PhiEmitOpts) (memOldID, memNewID ssa.ValueID, err error) {
	ob := r.srcFn.Block(oldBid)
	dstBlk := r.oldToNew[oldBid]
	preds := r.wiredPreds[oldBid]
	for vi := range ob.NumValues() {
		v := ob.Value(vi)
		if v.Op() != OpPhi {
			break
		}
		if opts.SkipMemPhi && v.IsMemory() {
			memOldID = v.ID()
			continue
		}
		tid := v.TypeID()
		if opts.MapType != nil {
			var terr error
			tid, terr = opts.MapType(v.Type())
			if terr != nil {
				return ssa.NoValue, ssa.NoValue, terr
			}
		}
		r.phiArgsBuf = r.phiArgsBuf[:0]
		for _, wp := range preds {
			arg := v.ArgID(wp.PredIdx)
			if opts.ResolveArg != nil {
				r.phiArgsBuf = append(r.phiArgsBuf, opts.ResolveArg(v, arg, wp.SrcOldBlk))
			} else {
				r.phiArgsBuf = append(r.phiArgsBuf, r.valMap[arg])
			}
		}
		newPhi := r.fb.AddPhi(dstBlk, tid, r.phiArgsBuf...)
		fl := v.Flags()
		if opts.ExtraFlags != nil {
			fl |= opts.ExtraFlags(v.ID())
		}
		if fl != 0 {
			r.fb.Value(newPhi).SetFlags(fl)
		}
		if opts.CopyLoc {
			if loc := v.Loc(); loc.IsValid() {
				r.fb.Value(newPhi).SetLoc(loc)
			}
			if site := v.InlSite(); site != 0 {
				r.fb.Value(newPhi).SetInlSite(site)
			}
			if r.copyScopes && v.InlSite() == 0 {
				if sc := v.Scope(); sc != 0 {
					r.fb.Value(newPhi).SetScope(sc)
				}
			}
		}
		r.valMap[v.ID()] = newPhi
		r.emittedPhis[oldBid] = append(r.emittedPhis[oldBid], newPhi)
		r.oldPhis[oldBid] = append(r.oldPhis[oldBid], v.ID())
		if v.IsMemory() {
			memOldID = v.ID()
			memNewID = newPhi
			if r.liveMem {
				r.origLiveMem = v.ID()
				r.curLiveMem = newPhi
			}
		}
	}
	return memOldID, memNewID, nil
}

func (r *CFGRewriter) cloneLeafOp(dstBlk ssa.BlockID, v Value, mapType func(Type) (TypeID, error)) (ssa.ValueID, bool, error) {
	op := v.Op()
	switch op {
	case OpInitMem:
		return r.fb.InitMem(), true, nil
	case OpParam:
		return r.fb.Param(int(v.AuxInt())), true, nil
	case OpConstInt, OpConstNil, OpConstString, OpUndef:
	default:
		return ssa.NoValue, false, nil
	}
	tid := v.TypeID()
	if mapType != nil {
		var err error
		tid, err = mapType(v.Type())
		if err != nil {
			return ssa.NoValue, true, err
		}
	}
	var id ssa.ValueID
	switch op {
	case OpConstInt:
		id = r.fb.AddConstInt(dstBlk, tid, v.AuxInt())
	case OpConstNil:
		id = r.fb.AddConstNil(dstBlk, tid)
	case OpConstString:
		id = r.fb.AddConstString(dstBlk, tid, v.SymName())
	case OpUndef:
		id = r.fb.AddUndef(dstBlk, tid)
	}
	if fl := v.Flags(); fl != 0 {
		r.fb.Value(id).SetFlags(fl)
	}
	return id, true, nil
}

// CloneValue emits a same-package clone of non-Phi instruction v into dstBlk,
// records its remapped ValueID, and advances live memory when enabled.
func (r *CFGRewriter) CloneValue(dstBlk ssa.BlockID, v Value) ssa.ValueID {
	return r.CloneValueWith(dstBlk, v, nil, nil)
}

// CloneValueWith emits a same-package clone of non-Phi instruction v into
// dstBlk using optional custom argument and memory operand resolvers.
func (r *CFGRewriter) CloneValueWith(
	dstBlk ssa.BlockID,
	v Value,
	resolveArg func(ssa.ValueID) ssa.ValueID,
	resolveMem func(ssa.ValueID) ssa.ValueID,
) ssa.ValueID {
	newID, handled, _ := r.cloneLeafOp(dstBlk, v, nil)
	if !handled {
		memID := ssa.NoValue
		if !v.IsPure() {
			if resolveMem != nil {
				memID = resolveMem(v.MemoryArg())
			} else {
				memID = r.ResolveMem(v.MemoryArg())
			}
		}
		r.argsBuf = r.argsBuf[:0]
		for ai := range v.NumArgs() {
			aid := v.ArgID(ai)
			if resolveArg != nil {
				r.argsBuf = append(r.argsBuf, resolveArg(aid))
			} else {
				r.argsBuf = append(r.argsBuf, r.valMap[aid])
			}
		}
		auxSym := SymID(0)
		if v.Op().UsesAuxSym() {
			auxSym = v.AuxSym()
		}
		auxType := TypeID(0)
		if v.Op().UsesAuxType() {
			auxType = v.AuxType()
		}
		nv := r.fb.Block(dstBlk).AddOp(v.Op(), v.TypeID(), memID, v.AuxInt(), auxSym, auxType, r.argsBuf...)
		if fl := v.Flags(); fl != 0 {
			nv.SetFlags(fl)
		}
		nv.SetLoc(v.Loc())
		nv.SetInlSite(v.InlSite())
		if r.copyScopes && v.InlSite() == 0 {
			if sc := v.Scope(); sc != 0 {
				nv.SetScope(sc)
			}
		}
		newID = nv.ID()
	}
	r.valMap[v.ID()] = newID
	if r.liveMem && v.IsMemory() {
		r.origLiveMem = v.ID()
		r.curLiveMem = newID
	}
	return newID
}

// CloneValueMapped clones non-Phi instruction v into dstBlk with cross-package
// type/symbol remapping and tuple-with-trailing-mem expansion. Returns either
// (newID, nil, nil) or (NoValue, tupleElems, nil) when expanded into SelectNs.
func (r *CFGRewriter) CloneValueMapped(dstBlk ssa.BlockID, v Value, opts ValueCloneOpts) (ssa.ValueID, []ssa.ValueID, error) {
	if id, handled, err := r.cloneLeafOp(dstBlk, v, opts.MapType); handled {
		return id, nil, err
	}
	mapType := func(t Type) (TypeID, error) {
		if opts.MapType != nil {
			return opts.MapType(t)
		}
		return t.ID(), nil
	}
	mapResultTypes := func(t Type) ([]TypeID, error) {
		if !t.IsTuple() {
			return nil, nil
		}
		nRes := t.NumTupleElems() - 1
		resTypes := make([]TypeID, nRes)
		for ri := range nRes {
			tid, err := mapType(t.TupleElem(ri))
			if err != nil {
				return nil, err
			}
			resTypes[ri] = tid
		}
		return resTypes, nil
	}

	r.argsBuf = r.argsBuf[:0]
	for ai := range v.NumArgs() {
		r.argsBuf = append(r.argsBuf, r.valMap[v.ArgID(ai)])
	}
	auxSym := SymID(0)
	if v.Op().UsesAuxSym() {
		if opts.CrossPkg && opts.DstPkg != nil {
			auxSym = opts.DstPkg.InternSymbol(v.SymName())
		} else {
			auxSym = v.AuxSym()
		}
	}
	auxType := TypeID(0)
	if v.Op().UsesAuxType() && v.AuxType() != 0 {
		if opts.CrossPkg {
			t, ok := v.AuxTypeHandle()
			if !ok {
				return ssa.NoValue, nil, fmt.Errorf("goir: cannot resolve auxType %d for %s", v.AuxType(), v.Op())
			}
			tid, err := mapType(t)
			if err != nil {
				return ssa.NoValue, nil, err
			}
			auxType = tid
		} else {
			auxType = v.AuxType()
		}
	}

	if (opts.EmitCalls && v.Op() == OpCall) || IsTupleWithTrailingMem(v.Type()) {
		resTypes, err := mapResultTypes(v.Type())
		if err != nil {
			return ssa.NoValue, nil, err
		}
		var res []ssa.ValueID
		var nextMem ssa.ValueID
		if opts.EmitCalls && v.Op() == OpCall {
			res, nextMem = r.fb.AddCall(dstBlk, r.valMap[v.MemoryArg()], auxSym, resTypes, r.argsBuf...)
		} else {
			res, nextMem = r.fb.addMemOp(dstBlk, v.Op(), r.valMap[v.MemoryArg()], v.AuxInt(), auxSym, auxType, resTypes, r.argsBuf...)
		}
		if len(resTypes) == 0 {
			if fl := v.Flags(); fl != 0 {
				r.fb.Value(nextMem).SetFlags(fl)
			}
			if opts.OnCloned != nil {
				opts.OnCloned(v, nextMem, nil)
			}
			return nextMem, nil, nil
		}
		opID := r.fb.Value(res[0]).ArgID(0)
		if fl := v.Flags(); fl != 0 {
			r.fb.Value(opID).SetFlags(fl)
		}
		elems := append(res, nextMem)
		if opts.OnCloned != nil {
			opts.OnCloned(v, opID, elems)
		}
		return ssa.NoValue, elems, nil
	}

	tid, err := mapType(v.Type())
	if err != nil {
		return ssa.NoValue, nil, err
	}
	memArg := ssa.NoValue
	if !v.IsPure() {
		memArg = r.valMap[v.MemoryArg()]
	}
	nv := r.fb.Block(dstBlk).AddOp(v.Op(), tid, memArg, v.AuxInt(), auxSym, auxType, r.argsBuf...)
	if fl := v.Flags(); fl != 0 {
		nv.SetFlags(fl)
	}
	if opts.OnCloned != nil {
		opts.OnCloned(v, nv.ID(), nil)
	}
	return nv.ID(), nil, nil
}

// WireTerminator connects exitBlk to oldBid's original successors, patching
// PhiIncoming entries on any already-emitted target Phis and copying TermLoc.
func (r *CFGRewriter) WireTerminator(oldBid, exitBlk ssa.BlockID) {
	r.WireTerminatorWith(oldBid, exitBlk, TermWireOpts{})
}

// WireTerminatorWith connects exitBlk to oldBid's original successors with
// optional custom operand lookup, Phi argument resolution, and extra Phis.
func (r *CFGRewriter) WireTerminatorWith(oldBid, exitBlk ssa.BlockID, opts TermWireOpts) {
	ob := r.srcFn.Block(oldBid)
	nSuccs := ob.NumSuccs()
	r.targetsBuf = r.targetsBuf[:0]
	for si := range nSuccs {
		r.targetsBuf = append(r.targetsBuf, r.oldToNew[ob.Succ(si)])
	}
	r.controlsBuf = r.controlsBuf[:0]
	for ci := range ob.NumControls() {
		cid := ob.Control(ci)
		if opts.Lookup != nil {
			r.controlsBuf = append(r.controlsBuf, opts.Lookup(cid))
		} else {
			r.controlsBuf = append(r.controlsBuf, r.valMap[cid])
		}
	}
	var cases []int64
	if nc := ob.NumSwitchCases(); nc > 0 {
		r.casesBuf = r.casesBuf[:0]
		for ci := range nc {
			r.casesBuf = append(r.casesBuf, ob.SwitchCase(ci))
		}
		cases = r.casesBuf
	}

	spec := BlockSpec{
		Kind:     ob.Kind(),
		Controls: r.controlsBuf,
		Targets:  r.targetsBuf,
		Cases:    cases,
	}
	for si := range nSuccs {
		se := ob.SuccEdge(si)
		tgtOld := se.Block()
		oldPredIdx := se.Index()
		r.wiredPreds[tgtOld] = append(r.wiredPreds[tgtOld], WiredPredEdge{
			PredIdx:   oldPredIdx,
			SrcOldBlk: oldBid,
		})
		r.incomingsBuf = r.incomingsBuf[:0]
		emitted := r.emittedPhis[tgtOld]
		for pi, newPhi := range emitted {
			oldPhi := r.srcFn.Value(r.oldPhis[tgtOld][pi])
			arg := oldPhi.ArgID(oldPredIdx)
			var val ssa.ValueID
			if opts.ResolvePhiArg != nil {
				val = opts.ResolvePhiArg(oldPhi, arg, oldBid)
			} else if opts.Lookup != nil {
				val = opts.Lookup(arg)
			} else {
				val = r.valMap[arg]
			}
			r.incomingsBuf = append(r.incomingsBuf, PhiIncoming{Phi: newPhi, Value: val})
		}
		if opts.ExtraEdgePhis != nil {
			r.incomingsBuf = opts.ExtraEdgePhis(tgtOld, r.incomingsBuf)
		}
		if len(r.incomingsBuf) > 0 {
			if spec.NewEdgePhis == nil {
				spec.NewEdgePhis = make(map[int][]PhiIncoming, nSuccs)
			}
			spec.NewEdgePhis[si] = slices.Clone(r.incomingsBuf)
		}
	}
	r.fb.SetBlock(exitBlk, spec)
	if !opts.SkipTermLoc {
		r.fb.SetBlockLoc(exitBlk, ob.TermLoc(), ob.TermInlSite())
		if r.copyScopes && ob.TermInlSite() == 0 {
			if sc := ob.TermScope(); sc != 0 {
				r.fb.Block(exitBlk).SetTermScope(sc)
			}
		}
	}
}

// WireFoldedEdge connects exitBlk via BlockPlain to oldBid's chosenSuccSlot
// successor, recording the surviving edge and patching already-emitted Phis.
func (r *CFGRewriter) WireFoldedEdge(oldBid, exitBlk ssa.BlockID, chosenSuccSlot int) {
	ob := r.srcFn.Block(oldBid)
	se := ob.SuccEdge(chosenSuccSlot)
	tgtOld := se.Block()
	oldPredIdx := se.Index()
	r.RecordPredEdge(tgtOld, oldBid, oldPredIdx)
	spec := Plain(r.oldToNew[tgtOld])
	r.incomingsBuf = r.AppendEdgePhis(tgtOld, oldPredIdx, nil, r.incomingsBuf[:0])
	if len(r.incomingsBuf) > 0 {
		spec.NewEdgePhis = map[int][]PhiIncoming{0: slices.Clone(r.incomingsBuf)}
	}
	r.fb.SetBlock(exitBlk, spec)
	r.fb.SetBlockLoc(exitBlk, ob.TermLoc(), ob.TermInlSite())
	if r.copyScopes && ob.TermInlSite() == 0 {
		if sc := ob.TermScope(); sc != 0 {
			r.fb.Block(exitBlk).SetTermScope(sc)
		}
	}
}

// AppendEdgePhis appends PhiIncoming entries for every emitted original Phi on
// tgtOld along original predecessor slot predIdx, using lookup (or valMap if nil).
func (r *CFGRewriter) AppendEdgePhis(
	tgtOld ssa.BlockID,
	predIdx int,
	lookup func(ssa.ValueID) ssa.ValueID,
	dst []PhiIncoming,
) []PhiIncoming {
	for pi, newPhi := range r.emittedPhis[tgtOld] {
		oldPhi := r.srcFn.Value(r.oldPhis[tgtOld][pi])
		arg := oldPhi.ArgID(predIdx)
		var mapped ssa.ValueID
		if lookup != nil {
			mapped = lookup(arg)
		} else {
			mapped = r.valMap[arg]
		}
		dst = append(dst, PhiIncoming{Phi: newPhi, Value: mapped})
	}
	return dst
}

// RemapValueStrict translates an original ValueID for result-slot and VarDebug
// remapping. Returning ssa.NoValue is permitted only for NoValue, unreachable
// blocks, or values accepted by allowMissing; missing live values panic.
func (r *CFGRewriter) RemapValueStrict(id ssa.ValueID, allowMissing func(ssa.ValueID) bool, panicPrefix string) ssa.ValueID {
	if id == ssa.NoValue {
		return ssa.NoValue
	}
	if mapped := r.Lookup(id); mapped != ssa.NoValue {
		return mapped
	}
	if allowMissing != nil && allowMissing(id) {
		return ssa.NoValue
	}
	if ov := r.srcFn.Value(id); ov.Valid() && !r.Reachable(ov.BlockID()) {
		return ssa.NoValue
	}
	panic(fmt.Sprintf("%s: missing value remap for live value v%d in %s", panicPrefix, id, r.srcFn.Sym()))
}

// RemapMeta remaps ResultSlots and VarDebug entries from Src onto Builder.
// When panicPrefix is non-empty, missing live values panic via RemapValueStrict.
func (r *CFGRewriter) RemapMeta(allowMissing func(ssa.ValueID) bool, panicPrefix string) {
	var lookup func(ssa.ValueID) ssa.ValueID
	if panicPrefix != "" {
		lookup = func(id ssa.ValueID) ssa.ValueID {
			return r.RemapValueStrict(id, allowMissing, panicPrefix)
		}
	} else {
		lookup = r.Lookup
	}
	r.srcFn.RemapResultSlots(r.fb, lookup)
	r.srcFn.RemapVars(r.fb, lookup)
}

// Finish remaps ResultSlots and VarDebug entries and commits Builder into pkg.
func (r *CFGRewriter) Finish(pkg *Package, allowMissing func(ssa.ValueID) bool, panicPrefix string) {
	r.RemapMeta(allowMissing, panicPrefix)
	pkg.ReplaceFunc(r.fb)
}
