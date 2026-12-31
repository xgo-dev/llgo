package goir

import (
	"slices"
	"sync/atomic"
	"weak"

	"github.com/xgo-dev/llgo/internal/ssa"
)

type domCacheSlot struct {
	wp weak.Pointer[ssa.DomTree]
}

type loopCacheEntry struct {
	loops []*ssa.Loop
}

type loopCacheSlot struct {
	wp weak.Pointer[loopCacheEntry]
}

// FuncFeatures is a compact bitmask summarizing op families present in a
// goir.Func so Stage 4/5/6 passes can skip unaffected functions in O(1)
// without walking blocks or computing DomTree/Loops.
type FuncFeatures uint32

const (
	FeatHasDirectCall FuncFeatures = 1 << iota
	FeatHasIfaceCall
	FeatHasIndirectCall
	FeatHasForeignCall
	FeatHasAllocSite
	FeatHasStackAlloc
	FeatHasCheckOrMem
	FeatHasDefer
	FeatHasSuspendOp
	FeatHasCoroOp
	FeatHasInvalidOp
	FeatHasTypeAssert
)

const featComputedBit uint32 = 1 << 31

type funcData struct {
	sym            string
	sigID          TypeID
	policy         FuncPolicy
	targetFeatures string        // Non-empty for Stage 4 FMV clones (e.g. "+avx2")
	wasmImportMod  string        // Explicit //go:wasmimport module provenance
	wasmImportName string        // Explicit //go:wasmimport name provenance
	wasmExportName string        // Explicit //go:wasmexport name provenance
	loc            SrcLoc        // Cache-serializable declaration source location
	vars           []VarDebug    // Logical Go parameter and local variable debug identities
	inlSites       []InlSite     // Inlined call-site chains inside this function
	retSlots       []ssa.ValueID // Explicit entry-block named-result slot pointers
	blocks         []blockData
	values         []valueData
	args           []ssa.ValueID // Flat operand arena shared across all Values
	pkg            *Package
	committed      bool   // Shared commit flag so copying FuncBuilder cannot bypass sealing
	cfgGen         uint64 // Incremented on ResetCFG to invalidate old FuncView/BlockView handles
	domCache       atomic.Pointer[domCacheSlot]
	loopCache      atomic.Pointer[loopCacheSlot]
	featCache      atomic.Uint32
}

func (r *funcData) cachedDomTree() *ssa.DomTree {
	if r == nil {
		return nil
	}
	if slot := r.domCache.Load(); slot != nil {
		return slot.wp.Value()
	}
	return nil
}

func (r *funcData) cachedLoops() *loopCacheEntry {
	if r == nil {
		return nil
	}
	if slot := r.loopCache.Load(); slot != nil {
		return slot.wp.Value()
	}
	return nil
}

// Func is an immutable, read-only value handle to one Go-semantic SSA function
// registered in a Package. Registered function symbols are strictly immutable;
// passes obtain a single-owner *FuncBuilder via CloneInto or CloneVariantInto.
type Func struct {
	rec *funcData
}

var _ ssa.FuncView = Func{}

func (f Func) Valid() bool            { return f.rec != nil }
func (f Func) IsDecl() bool           { return f.rec != nil && len(f.rec.blocks) == 0 }
func (f Func) IsDefined() bool        { return f.rec != nil && len(f.rec.blocks) > 0 }
func (f Func) Sym() string            { return f.rec.sym }
func (f Func) SigID() TypeID          { return f.rec.sigID }
func (f Func) Sig() Type              { return f.rec.pkg.Type(f.rec.sigID) }
func (f Func) Policy() FuncPolicy     { return f.rec.policy }
func (f Func) TargetFeatures() string { return f.rec.targetFeatures }
func (f Func) WasmImportMod() string  { return f.rec.wasmImportMod }
func (f Func) WasmImportName() string { return f.rec.wasmImportName }
func (f Func) WasmExportName() string { return f.rec.wasmExportName }
func (f Func) IsWeak() bool           { return f.rec != nil && f.rec.policy&PolicyWeak != 0 }
func (f Func) NumResultSlots() int    { return len(f.rec.retSlots) }
func (f Func) ResultSlot(i int) ssa.ValueID {
	if f.rec == nil || i < 0 || i >= len(f.rec.retSlots) {
		return ssa.NoValue
	}
	return f.rec.retSlots[i]
}

// RemapResultSlots copies f's explicit named-result slot table onto dst by
// translating each non-NoValue slot ValueID through lookup (used by passes
// that rebuild a function's CFG after ResetCFG).
func (f Func) RemapResultSlots(dst *FuncBuilder, lookup func(ssa.ValueID) ssa.ValueID) {
	if f.rec == nil || len(f.rec.retSlots) == 0 {
		return
	}
	remapped := make([]ssa.ValueID, len(f.rec.retSlots))
	hasAny := false
	for i, old := range f.rec.retSlots {
		if old == ssa.NoValue {
			continue
		}
		if mapped := lookup(old); mapped != ssa.NoValue {
			remapped[i] = mapped
			hasAny = true
		}
	}
	if hasAny {
		dst.SetResultSlots(remapped)
	}
}
func (f Func) NumBlocks() int                         { return len(f.rec.blocks) }
func (f Func) NumValues() int                         { return len(f.rec.values) }
func (f Func) EntryBlock() ssa.BlockID                { return 0 }
func (f Func) BlockView(id ssa.BlockID) ssa.BlockView { return Block{fn: f.rec, id: id} }
func (f Func) ValueBlock(v ssa.ValueID) ssa.BlockID   { return f.rec.values[v].blockID }
func (f Func) NumValueArgs(v ssa.ValueID) int         { return int(f.rec.values[v].argLen) }
func (f Func) ValueArg(v ssa.ValueID, i int) ssa.ValueID {
	val := &f.rec.values[v]
	return f.rec.args[val.argOff : val.argOff+uint32(val.argLen)][i]
}
func (f Func) ValueMem(v ssa.ValueID) ssa.ValueID { return f.rec.values[v].mem }
func (f Func) IsPhi(v ssa.ValueID) bool           { return f.rec.values[v].op == OpPhi }

func (f Func) Entry() Block               { return Block{fn: f.rec, id: 0} }
func (f Func) Block(id ssa.BlockID) Block { return Block{fn: f.rec, id: id} }
func (f Func) BlockAt(i int) Block        { return Block{fn: f.rec, id: ssa.BlockID(i)} }
func (f Func) Value(id ssa.ValueID) Value { return Value{fn: f.rec, id: id} }
func (f Func) IsNoInline() bool           { return f.rec.policy&PolicyNoInline != 0 }
func (f Func) IsNoSplit() bool            { return f.rec.policy&PolicyNoSplit != 0 }
func (f Func) IsNoRace() bool             { return f.rec != nil && f.rec.policy&PolicyNoRace != 0 }
func (f Func) IsNoInterface() bool        { return f.rec != nil && f.rec.policy&PolicyNoInterface != 0 }
func (f Func) IsNoWriteBarrier() bool     { return f.rec.policy&PolicyNoWriteBarrier != 0 }
func (f Func) IsNoWriteBarrierRec() bool {
	return f.rec != nil && f.rec.policy&PolicyNoWriteBarrierRec != 0
}
func (f Func) IsYesWriteBarrierRec() bool {
	return f.rec != nil && f.rec.policy&PolicyYesWriteBarrierRec != 0
}
func (f Func) HasUintptrEscapes() bool   { return f.rec.policy&PolicyUintptrEscapes != 0 }
func (f Func) SuppressLoopPreempt() bool { return f.rec.policy&PolicyNoLoopPreempt != 0 }
func (f Func) SkipCrossPkgInline() bool  { return f.rec.policy&PolicySkipCrossInl != 0 }
func (f Func) IsExported() bool          { return f.rec.policy&PolicyExported != 0 }
func (f Func) IsWrapper() bool           { return f.rec != nil && f.rec.policy&PolicyWrapper != 0 }
func (f Func) IsCoroResume() bool        { return f.rec != nil && f.rec.policy&PolicyCoroResume != 0 }
func (f Func) IsCoroResumeUnwind() bool {
	return f.rec != nil && f.rec.policy&PolicyCoroResumeUnwind != 0
}

// Features returns the op-family bitmask for f, lazily computed in one linear
// pass over f's value arena and cached lock-free once f is committed.
func (f Func) Features() FuncFeatures {
	if f.rec == nil || len(f.rec.blocks) == 0 {
		return 0
	}
	if f.rec.committed {
		if raw := f.rec.featCache.Load(); raw&featComputedBit != 0 {
			return FuncFeatures(raw &^ featComputedBit)
		}
		mask := computeFuncFeatures(f.rec)
		f.rec.featCache.Store(featComputedBit | uint32(mask))
		return mask
	}
	return computeFuncFeatures(f.rec)
}

// HasFeature reports whether f contains at least one op matching any bit in mask.
func (f Func) HasFeature(mask FuncFeatures) bool {
	return f.Features()&mask != 0
}

func computeFuncFeatures(rec *funcData) FuncFeatures {
	var mask FuncFeatures
	for i := 1; i < len(rec.values); i++ {
		vd := &rec.values[i]
		switch vd.op {
		case OpInvalid:
			mask |= FeatHasInvalidOp
		case OpCall:
			mask |= FeatHasDirectCall | FeatHasSuspendOp
		case OpIfaceCall:
			mask |= FeatHasIfaceCall | FeatHasSuspendOp
		case OpCallIndirect:
			mask |= FeatHasIndirectCall | FeatHasSuspendOp
		case OpForeignCall:
			mask |= FeatHasForeignCall
		case OpAlloc:
			mask |= FeatHasAllocSite
			if vd.flags&FlagDStack == 0 {
				mask |= FeatHasStackAlloc
			}
		case OpHeapAlloc, OpSliceMake, OpMapMake, OpMakeClosure, OpMakeIface, OpConvert:
			mask |= FeatHasAllocSite
		case OpNilCheck, OpBoundsCheck, OpSliceBoundsCheck,
			OpLoad, OpStore, OpIndexAddr, OpStringIndex, OpSliceCopy:
			mask |= FeatHasCheckOrMem
		case OpDeferPush:
			mask |= FeatHasDefer
		case OpDeferRun:
			mask |= FeatHasDefer | FeatHasSuspendOp
		case OpChanSend, OpChanRecv, OpChanSelect:
			if vd.flags&FlagNonBlock == 0 {
				mask |= FeatHasSuspendOp
			}
		case OpPreemptCheck:
			if vd.flags&FlagNonBlock == 0 {
				mask |= FeatHasSuspendOp
			}
		case OpCoroAllocFrame, OpCoroSuspend:
			mask |= FeatHasCoroOp
		case OpTypeAssert:
			mask |= FeatHasTypeAssert
		}
	}
	return mask
}

// DomTree returns the shared read-only Cooper-Harvey-Kennedy dominator tree
// for f. Once f is committed to a Package (making its CFG permanently immutable),
// the result is lazily cached lock-free via a weak pointer on first real query
// (Package.Verify does not populate the cache eagerly) so concurrent passes
// reuse the same *ssa.DomTree while idle frozen cached packages release it on GC.
// Callers must treat the returned *ssa.DomTree and its slice views as read-only.
func (f Func) DomTree() *ssa.DomTree {
	if !f.rec.committed {
		return ssa.BuildDomTree(f)
	}
	slot := f.rec.domCache.Load()
	if slot != nil {
		if dt := slot.wp.Value(); dt != nil {
			return dt
		}
	}
	dt := ssa.BuildDomTree(f)
	next := &domCacheSlot{wp: weak.Make(dt)}
	if f.rec.domCache.CompareAndSwap(slot, next) {
		return dt
	}
	if cur := f.rec.domCache.Load(); cur != nil {
		if existing := cur.wp.Value(); existing != nil {
			return existing
		}
	}
	return dt
}

// HasLoops reports whether f's reachable CFG contains at least one directed
// cycle without constructing or pinning a DomTree or Loop cache.
func (f Func) HasLoops() bool {
	if f.rec == nil || len(f.rec.blocks) == 0 {
		return false
	}
	if lc := f.rec.cachedLoops(); lc != nil {
		return len(lc.loops) > 0
	}
	n := len(f.rec.blocks)
	// 0 = unvisited, 1 = on DFS stack, 2 = finished.
	state := make([]uint8, n)
	type frame struct {
		b    ssa.BlockID
		succ int
	}
	stack := make([]frame, 0, min(n, 32))
	state[0] = 1
	stack = append(stack, frame{b: 0})
	for len(stack) > 0 {
		tos := len(stack) - 1
		b := stack[tos].b
		succs := f.rec.blocks[b].succs
		if idx := stack[tos].succ; idx < len(succs) {
			stack[tos].succ++
			next := succs[idx].b
			if uint64(next) >= uint64(n) {
				continue
			}
			switch state[next] {
			case 1:
				return true
			case 0:
				state[next] = 1
				stack = append(stack, frame{b: next})
			}
			continue
		}
		state[b] = 2
		stack = stack[:tos]
	}
	return false
}

// Loops returns natural loops in f, lazily computed and weakly cached on
// committed functions so GC can reclaim cached loop forests on idle frozen
// packages. To preserve read-only immutability on frozen Packages, Loops
// returns a defensive deep copy of the slice, *ssa.Loop structs, and Parent
// links so callers cannot mutate or race on shared cache state.
func (f Func) Loops() []*ssa.Loop {
	if !f.rec.committed {
		return f.DomTree().Loops(f)
	}
	slot := f.rec.loopCache.Load()
	if slot != nil {
		if lc := slot.wp.Value(); lc != nil {
			return cloneLoops(lc.loops)
		}
	}
	lc := &loopCacheEntry{loops: f.DomTree().Loops(f)}
	next := &loopCacheSlot{wp: weak.Make(lc)}
	if f.rec.loopCache.CompareAndSwap(slot, next) {
		return cloneLoops(lc.loops)
	}
	if cur := f.rec.loopCache.Load(); cur != nil {
		if existing := cur.wp.Value(); existing != nil {
			return cloneLoops(existing.loops)
		}
	}
	return cloneLoops(lc.loops)
}

func cloneLoops(src []*ssa.Loop) []*ssa.Loop {
	if len(src) == 0 {
		return nil
	}
	dst := make([]*ssa.Loop, len(src))
	byOrig := make(map[*ssa.Loop]*ssa.Loop, len(src))
	for i, l := range src {
		if l == nil {
			continue
		}
		cp := &ssa.Loop{
			Header:    l.Header,
			Preheader: l.Preheader,
			Latches:   slices.Clone(l.Latches),
			Exits:     slices.Clone(l.Exits),
			Blocks:    slices.Clone(l.Blocks),
			Depth:     l.Depth,
		}
		dst[i] = cp
		byOrig[l] = cp
	}
	for i, l := range src {
		if l != nil && l.Parent != nil {
			dst[i].Parent = byOrig[l.Parent]
		}
	}
	return dst
}
func (f Func) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(f, track)
}
func (f Func) Verify() error { return checkFunc(f) }

// CloneVariantOpts configures policy and CPU-feature attributes when creating an
// internal sibling variant via Func.CloneVariantInto (such as an FMV CPU-feature
// specialization or a stackless coroutine resume helper).
type CloneVariantOpts struct {
	SetPolicy      FuncPolicy
	ClearPolicy    FuncPolicy
	TargetFeatures string
	KeepExported   bool // Default false: internal variants strip PolicyExported
}

// CloneInto returns an isolated single-owner *FuncBuilder deep-copying f's live
// CFG and SSA arenas bound to mutable target package dst (for dst.ReplaceFunc).
func (f Func) CloneInto(dst *Package) *FuncBuilder {
	if !f.Valid() {
		panic("goir: cannot CloneInto an invalid Func")
	}
	return f.cloneInto(dst, f.rec.sym, f.rec.policy, f.rec.targetFeatures,
		f.rec.wasmImportMod, f.rec.wasmImportName, f.rec.wasmExportName)
}

// CloneVariantInto returns an isolated single-owner *FuncBuilder deep-copying f
// under newSym bound to mutable target package dst (for dst.AddFunc).
func (f Func) CloneVariantInto(dst *Package, newSym string, opts CloneVariantOpts) *FuncBuilder {
	if !f.Valid() {
		panic("goir: cannot CloneVariantInto an invalid Func")
	}
	if newSym == "" {
		panic("goir: Func.CloneVariantInto requires a non-empty symbol name")
	}
	pol := f.rec.policy
	wasmMod, wasmName, wasmExp := f.rec.wasmImportMod, f.rec.wasmImportName, f.rec.wasmExportName
	if !opts.KeepExported {
		pol &^= PolicyExported | PolicyWeak
		wasmExp = ""
		wasmMod, wasmName = "", ""
	}
	pol &^= opts.ClearPolicy
	pol |= opts.SetPolicy
	tf := f.rec.targetFeatures
	if opts.TargetFeatures != "" {
		tf = opts.TargetFeatures
	}
	return f.cloneInto(dst, newSym, pol, tf, wasmMod, wasmName, wasmExp)
}

func (f Func) cloneInto(dst *Package, sym string, policy FuncPolicy, targetFeatures, wasmImportMod, wasmImportName, wasmExportName string) *FuncBuilder {
	if dst == nil {
		panic("goir: Func.CloneInto requires a non-nil target Package")
	}
	dst.requireMutable()
	if !dst.isCompatibleDescendantOf(f.rec.pkg) {
		panic("goir: Func.CloneInto target Package is not an un-diverged derivative of source Package")
	}

	// Pack only live operands so cloned functions never inherit dead arena slots.
	totalArgs := 0
	for i := range f.rec.values {
		totalArgs += int(f.rec.values[i].argLen)
	}
	cpValues := slices.Clone(f.rec.values)
	cpArgs := make([]ssa.ValueID, 0, totalArgs)
	for i := range cpValues {
		v := &cpValues[i]
		if v.argLen == 0 {
			v.argOff = 0
			continue
		}
		off := uint32(len(cpArgs))
		cpArgs = append(cpArgs, f.rec.args[v.argOff:v.argOff+uint32(v.argLen)]...)
		v.argOff = off
	}

	cp := &funcData{
		sym:            sym,
		sigID:          f.rec.sigID,
		policy:         policy,
		targetFeatures: targetFeatures,
		wasmImportMod:  wasmImportMod,
		wasmImportName: wasmImportName,
		wasmExportName: wasmExportName,
		loc:            f.rec.loc,
		vars:           slices.Clone(f.rec.vars),
		inlSites:       slices.Clone(f.rec.inlSites),
		retSlots:       slices.Clone(f.rec.retSlots),
		blocks:         make([]blockData, len(f.rec.blocks)),
		values:         cpValues,
		args:           cpArgs,
		pkg:            dst,
	}
	for i := range f.rec.blocks {
		b := &f.rec.blocks[i]
		cp.blocks[i] = blockData{
			id:       b.id,
			preds:    slices.Clone(b.preds),
			succs:    slices.Clone(b.succs),
			values:   slices.Clone(b.values),
			kind:     b.kind,
			controls: slices.Clone(b.controls),
			swCases:  slices.Clone(b.swCases),
			termLoc:  b.termLoc,
			termInl:  b.termInl,
		}
	}
	return &FuncBuilder{rec: cp}
}

// FuncBuilder is a single-owner mutable function builder used during Stage 2
// construction or Stage 4/5 passes prior to committing via AddFunc or ReplaceFunc.
