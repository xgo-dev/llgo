package goir

import (
	"math"
	"slices"
	"sync/atomic"

	"github.com/xgo-dev/llgo/internal/ssa"
)

type loopCacheEntry struct {
	loops []*ssa.Loop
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
)

const featComputedBit uint32 = 1 << 31

type funcData struct {
	sym            string
	sigID          TypeID
	policy         FuncPolicy
	targetFeatures string // Non-empty for Stage 4 FMV clones (e.g. "+avx2")
	blocks         []blockData
	values         []valueData
	args           []ssa.ValueID // Flat operand arena shared across all Values
	pkg            *Package
	committed      bool   // Shared commit flag so copying FuncBuilder cannot bypass sealing
	cfgGen         uint64 // Incremented on ResetCFG to invalidate old FuncView/BlockView handles
	domCache       atomic.Pointer[ssa.DomTree]
	loopCache      atomic.Pointer[loopCacheEntry]
	featCache      atomic.Uint32
}

// Func is an immutable, read-only value handle to one Go-semantic SSA function
// registered in a Package. Registered function symbols are strictly immutable;
// passes obtain a single-owner *FuncBuilder via CloneInto or CloneVariantInto.
type Func struct {
	rec *funcData
}

var _ ssa.FuncView = Func{}

func (f Func) Valid() bool                            { return f.rec != nil }
func (f Func) IsDecl() bool                           { return f.rec != nil && len(f.rec.blocks) == 0 }
func (f Func) IsDefined() bool                        { return f.rec != nil && len(f.rec.blocks) > 0 }
func (f Func) Sym() string                            { return f.rec.sym }
func (f Func) SigID() TypeID                          { return f.rec.sigID }
func (f Func) Sig() Type                              { return f.rec.pkg.Type(f.rec.sigID) }
func (f Func) Policy() FuncPolicy                     { return f.rec.policy }
func (f Func) TargetFeatures() string                 { return f.rec.targetFeatures }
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
func (f Func) HasUintptrEscapes() bool    { return f.rec.policy&PolicyUintptrEscapes != 0 }
func (f Func) SuppressLoopPreempt() bool  { return f.rec.policy&PolicyNoLoopPreempt != 0 }
func (f Func) SkipCrossPkgInline() bool   { return f.rec.policy&PolicySkipCrossInl != 0 }
func (f Func) IsExported() bool           { return f.rec.policy&PolicyExported != 0 }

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
		case OpForeignCall, OpPyCall:
			mask |= FeatHasForeignCall
		case OpAlloc:
			mask |= FeatHasAllocSite
			if vd.flags&FlagDStack == 0 {
				mask |= FeatHasStackAlloc
			}
		case OpHeapAlloc, OpSliceMake, OpMapMake, OpMakeClosure, OpMakeIface, OpConvert:
			mask |= FeatHasAllocSite
		case OpNilCheck, OpBoundsCheck, OpSliceBoundsCheck,
			OpLoad, OpStore, OpIndexAddr, OpStringIndex:
			mask |= FeatHasCheckOrMem
		case OpDeferPush:
			mask |= FeatHasDefer
		case OpDeferRun:
			mask |= FeatHasDefer | FeatHasSuspendOp
		case OpChanSend, OpChanRecv, OpChanSelect, OpPreemptCheck:
			mask |= FeatHasSuspendOp
		case OpCoroAllocFrame, OpCoroSuspend:
			mask |= FeatHasCoroOp
		}
	}
	return mask
}

// DomTree returns the shared read-only Cooper-Harvey-Kennedy dominator tree
// for f. Once f is committed to a Package (making its CFG permanently immutable),
// the result is lazily cached lock-free via atomic.Pointer on first real query
// (Package.Verify does not populate the cache eagerly) so repeated queries across
// Stage 4, 5, and 6 and concurrent workers reuse the same *ssa.DomTree.
// Callers must treat the returned *ssa.DomTree and its slice views as read-only.
func (f Func) DomTree() *ssa.DomTree {
	if !f.rec.committed {
		return ssa.BuildDomTree(f)
	}
	if dt := f.rec.domCache.Load(); dt != nil {
		return dt
	}
	dt := ssa.BuildDomTree(f)
	if f.rec.domCache.CompareAndSwap(nil, dt) {
		return dt
	}
	return f.rec.domCache.Load()
}

// Loops returns the natural loop nesting forest for f. Once f is committed to
// a Package, the computed forest is lazily cached lock-free and each call
// HasLoops reports whether f's reachable CFG contains at least one directed
// cycle without constructing or pinning a DomTree or Loop cache.
func (f Func) HasLoops() bool {
	if f.rec == nil || len(f.rec.blocks) == 0 {
		return false
	}
	if lc := f.rec.loopCache.Load(); lc != nil {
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

// Loops returns natural loops in f, lazily computed and cached on committed
// functions. To preserve read-only immutability on frozen Packages, Loops
// returns a defensive deep copy of the slice, *ssa.Loop structs, and Parent
// links so callers cannot mutate or race on shared cache state.
func (f Func) Loops() []*ssa.Loop {
	if !f.rec.committed {
		return f.DomTree().Loops(f)
	}
	if lc := f.rec.loopCache.Load(); lc != nil {
		return cloneLoops(lc.loops)
	}
	lc := &loopCacheEntry{loops: f.DomTree().Loops(f)}
	if f.rec.loopCache.CompareAndSwap(nil, lc) {
		return cloneLoops(lc.loops)
	}
	return cloneLoops(f.rec.loopCache.Load().loops)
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
	return f.cloneInto(dst, f.rec.sym, f.rec.policy, f.rec.targetFeatures)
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
	if !opts.KeepExported {
		pol &^= PolicyExported
	}
	pol &^= opts.ClearPolicy
	pol |= opts.SetPolicy
	tf := f.rec.targetFeatures
	if opts.TargetFeatures != "" {
		tf = opts.TargetFeatures
	}
	return f.cloneInto(dst, newSym, pol, tf)
}

func (f Func) cloneInto(dst *Package, sym string, policy FuncPolicy, targetFeatures string) *FuncBuilder {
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
		}
	}
	return &FuncBuilder{rec: cp}
}

// FuncBuilder is a single-owner mutable function builder used during Stage 2
// construction or Stage 4/5 passes prior to committing via AddFunc or ReplaceFunc.
type FuncBuilder struct {
	rec *funcData
}

func requireOpenRecord(r *funcData) {
	if r == nil {
		panic("goir: nil FuncBuilder")
	}
	if r.committed {
		panic("goir: FuncBuilder already committed to Package")
	}
	r.pkg.requireMutable()
}

func (f *FuncBuilder) requireOpen() {
	if f == nil {
		panic("goir: nil FuncBuilder")
	}
	requireOpenRecord(f.rec)
}

func (f *FuncBuilder) validValueID(id ssa.ValueID) bool {
	return id != ssa.NoValue && uint64(id) < uint64(len(f.rec.values))
}

func (f *FuncBuilder) valueType(id ssa.ValueID) Type {
	return f.rec.pkg.Type(f.rec.values[id].typeID)
}

func (f *FuncBuilder) isMemValue(id ssa.ValueID) bool {
	return f.validValueID(id) && f.valueType(id).IsMemory()
}

func (f *FuncBuilder) ensureValueZero() {
	if len(f.rec.values) == 0 {
		f.rec.values = append(f.rec.values, valueData{id: ssa.NoValue, op: OpInvalid})
	}
}

func (f *FuncBuilder) Sym() string            { return f.rec.sym }
func (f *FuncBuilder) SigID() TypeID          { return f.rec.sigID }
func (f *FuncBuilder) Sig() Type              { return f.rec.pkg.Type(f.rec.sigID) }
func (f *FuncBuilder) Policy() FuncPolicy     { return f.rec.policy }
func (f *FuncBuilder) TargetFeatures() string { return f.rec.targetFeatures }
func (f *FuncBuilder) NumBlocks() int         { return len(f.rec.blocks) }
func (f *FuncBuilder) NumValues() int         { return len(f.rec.values) }

func (f *FuncBuilder) SetSigID(id TypeID) {
	f.requireOpen()
	if !f.rec.pkg.validTypeID(id) || f.rec.pkg.types[id].kind != TypeFunc || f.rec.pkg.types[id].incomplete {
		panic("goir: FuncBuilder.SetSigID requires a valid complete TypeFunc TypeID in target Package")
	}
	f.rec.sigID = id
}

func (f *FuncBuilder) SetPolicy(policy FuncPolicy) {
	f.requireOpen()
	f.rec.policy = policy
}

func (f *FuncBuilder) AddPolicy(flags FuncPolicy) {
	f.requireOpen()
	f.rec.policy |= flags
}

func (f *FuncBuilder) ClearPolicy(flags FuncPolicy) {
	f.requireOpen()
	f.rec.policy &^= flags
}

func (f *FuncBuilder) SetTargetFeatures(features string) {
	f.requireOpen()
	f.rec.targetFeatures = features
}

// ResetCFG clears all blocks, values, and operand arenas on an open builder and
// increments cfgGen so all previously captured FuncView/BlockView handles panic.
func (f *FuncBuilder) ResetCFG() {
	f.requireOpen()
	f.rec.cfgGen++
	f.rec.blocks = nil
	f.rec.values = nil
	f.rec.args = nil
}

// AddBlock appends a new basic block to f and returns its BlockID.
func (f *FuncBuilder) AddBlock() ssa.BlockID {
	f.requireOpen()
	id := ssa.BlockID(len(f.rec.blocks))
	f.rec.blocks = append(f.rec.blocks, blockData{id: id})
	return id
}

// NewBlock appends a new basic block to f and returns its OOP Block handle.
func (f *FuncBuilder) NewBlock() Block {
	return Block{fn: f.rec, id: f.AddBlock()}
}

// Block returns an OOP Block handle for id inside open builder f.
func (f *FuncBuilder) Block(id ssa.BlockID) Block {
	f.requireOpen()
	if uint64(id) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.Block BlockID out of range")
	}
	return Block{fn: f.rec, id: id}
}

// BlockAt returns an OOP Block handle for block index i inside open builder f.
func (f *FuncBuilder) BlockAt(i int) Block {
	return f.Block(ssa.BlockID(i))
}

// Value returns an OOP Value handle for id inside open builder f.
func (f *FuncBuilder) Value(id ssa.ValueID) Value {
	f.requireOpen()
	if !f.validValueID(id) {
		panic("goir: FuncBuilder.Value ValueID out of range")
	}
	return Value{fn: f.rec, id: id}
}

// InitMem returns (creating if needed) the unique OpInitMem memory-state token
// at the start of entry block b0 with dedicated kind TypeMem.
func (f *FuncBuilder) InitMem() ssa.ValueID {
	f.requireOpen()
	if len(f.rec.blocks) == 0 {
		panic("goir: FuncBuilder.InitMem requires entry block b0 (call AddBlock first)")
	}
	for _, vid := range f.rec.blocks[0].values {
		if f.rec.values[vid].op == OpInitMem {
			return vid
		}
	}
	f.ensureValueZero()
	memTID := f.rec.pkg.MemType()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: 0,
		op:      OpInitMem,
		typeID:  memTID,
		mem:     ssa.NoValue,
	})
	f.rec.blocks[0].values = slices.Insert(f.rec.blocks[0].values, 0, vid)
	return vid
}

// Param returns (creating if needed) the unique OpParam SSA value for signature
// parameter position idx in entry block b0, deriving its exact TypeID from f.Sig().
func (f *FuncBuilder) Param(idx int) ssa.ValueID {
	f.requireOpen()
	if len(f.rec.blocks) == 0 {
		panic("goir: FuncBuilder.Param requires entry block b0 (call AddBlock first)")
	}
	sig := f.Sig()
	if idx < 0 || idx >= sig.NumParams() {
		panic("goir: FuncBuilder.Param index out of range of function signature")
	}
	wantTID := sig.ParamID(idx)
	for _, vid := range f.rec.blocks[0].values {
		vd := &f.rec.values[vid]
		if vd.op == OpParam && vd.auxInt == int64(idx) {
			if vd.typeID != wantTID {
				panic("goir: existing OpParam type mismatches updated signature (call ResetCFG first)")
			}
			return vid
		}
	}
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: 0,
		op:      OpParam,
		typeID:  wantTID,
		mem:     ssa.NoValue,
		auxInt:  int64(idx),
	})
	insertAt := 0
	for insertAt < len(f.rec.blocks[0].values) {
		op := f.rec.values[f.rec.blocks[0].values[insertAt]].op
		if op == OpInitMem || op == OpParam {
			insertAt++
		} else {
			break
		}
	}
	f.rec.blocks[0].values = slices.Insert(f.rec.blocks[0].values, insertAt, vid)
	return vid
}

// AddConstInt appends an OpConstInt value of integer/bool typeID in block blk.
func (f *FuncBuilder) AddConstInt(blk ssa.BlockID, typeID TypeID, val int64) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddConstInt BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddConstInt TypeID out of range")
	}
	k := f.rec.pkg.types[typeID].kind
	if k != TypeBool && !isIntKind(k) {
		panic("goir: FuncBuilder.AddConstInt requires bool or integer TypeKind")
	}
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpConstInt,
		typeID:  typeID,
		mem:     ssa.NoValue,
		auxInt:  val,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

// AddConstNil appends a typed OpConstNil value of nillable typeID in block blk.
func (f *FuncBuilder) AddConstNil(blk ssa.BlockID, typeID TypeID) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddConstNil BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(typeID) || !isNillableKind(f.rec.pkg.types[typeID].kind) {
		panic("goir: FuncBuilder.AddConstNil requires a nillable TypeID")
	}
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpConstNil,
		typeID:  typeID,
		mem:     ssa.NoValue,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

// AddConstString appends an OpConstString value of TypeString in block blk.
func (f *FuncBuilder) AddConstString(blk ssa.BlockID, strType TypeID, s string) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddConstString BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(strType) || f.rec.pkg.types[strType].kind != TypeString {
		panic("goir: FuncBuilder.AddConstString requires TypeString")
	}
	symID := f.rec.pkg.AddSymbol(s)
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpConstString,
		typeID:  strType,
		mem:     ssa.NoValue,
		auxSym:  symID,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

// AddUndef appends an OpUndef value of any complete Go data typeID in block blk.
func (f *FuncBuilder) AddUndef(blk ssa.BlockID, typeID TypeID) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddUndef BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddUndef TypeID out of range")
	}
	r := &f.rec.pkg.types[typeID]
	if r.incomplete || isNonDataKind(r.kind) {
		panic("goir: FuncBuilder.AddUndef requires a complete Go data TypeID")
	}
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpUndef,
		typeID:  typeID,
		mem:     ssa.NoValue,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

// AddPhi inserts an OpPhi node into block blk's Phi prefix with one incoming
// operand per current predecessor edge of blk (in blk.preds order).
func (f *FuncBuilder) AddPhi(blk ssa.BlockID, typeID TypeID, args ...ssa.ValueID) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddPhi BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddPhi TypeID out of range")
	}
	r := &f.rec.pkg.types[typeID]
	if r.incomplete || r.kind == TypeVoid || r.kind == TypeTuple {
		panic("goir: FuncBuilder.AddPhi requires a complete non-void, non-tuple TypeID (Go data type or TypeMem)")
	}
	nPreds := len(f.rec.blocks[blk].preds)
	if nPreds == 0 {
		panic("goir: FuncBuilder.AddPhi requires a block with at least one predecessor")
	}
	if len(args) != nPreds {
		panic("goir: FuncBuilder.AddPhi arg count must equal block predecessor count")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: FuncBuilder.AddPhi operand count exceeds uint16 limit (65535)")
	}
	if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: FuncBuilder.AddPhi operand arena exceeds uint32 capacity")
	}
	wantT := f.rec.pkg.Type(typeID)
	for _, arg := range args {
		if !f.validValueID(arg) {
			panic("goir: FuncBuilder.AddPhi argument ValueID out of range")
		}
		if !typesIdentical(f.valueType(arg), wantT) {
			panic("goir: FuncBuilder.AddPhi argument type mismatch")
		}
	}
	f.ensureValueZero()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpPhi,
		typeID:  typeID,
		mem:     ssa.NoValue,
		argOff:  argOff,
		argLen:  uint16(len(args)),
	})
	insertAt := 0
	for insertAt < len(f.rec.blocks[blk].values) && f.rec.values[f.rec.blocks[blk].values[insertAt]].op == OpPhi {
		insertAt++
	}
	f.rec.blocks[blk].values = slices.Insert(f.rec.blocks[blk].values, insertAt, vid)
	return vid
}

type removedEdge struct {
	tgt     ssa.BlockID
	predIdx int
}

type addedEdge struct {
	slot int
	tgt  ssa.BlockID
}

// SetBlock atomically replaces block blk's BlockKind, control operands, switch
// cases, and cross-linked outgoing CFG edges while preserving unchanged edges
// and their Phi slots in place, compacting removed edges in O(E) without arena
// bloat, and appending caller-supplied NewEdgePhis on newly added edges.
// Full validation runs before any state mutation; panics leave the CFG untouched.
func (f *FuncBuilder) SetBlock(blk ssa.BlockID, spec BlockSpec) {
	f.requireOpen()
	nBlocks := len(f.rec.blocks)
	if uint64(blk) >= uint64(nBlocks) {
		panic("goir: FuncBuilder.SetBlock BlockID out of range")
	}

	// Phase 1: Validate block kind, controls, targets, and Phi updates.
	for _, ctrl := range spec.Controls {
		if !f.validValueID(ctrl) || isNonDataKind(f.valueType(ctrl).Kind()) {
			panic("goir: FuncBuilder.SetBlock control must be a valid Go data ValueID")
		}
	}
	for _, tgt := range spec.Targets {
		if uint64(tgt) >= uint64(nBlocks) {
			panic("goir: FuncBuilder.SetBlock target BlockID out of range")
		}
		if tgt == 0 {
			panic("goir: FuncBuilder.SetBlock cannot target entry block b0 (entry block must have 0 predecessors)")
		}
	}
	switch spec.Kind {
	case BlockPlain:
		if len(spec.Controls) != 0 || len(spec.Targets) != 1 || len(spec.Cases) != 0 {
			panic("goir: BlockPlain requires 0 controls, 1 target, and 0 switch cases")
		}
	case BlockIf:
		if len(spec.Controls) != 1 || len(spec.Targets) != 2 || len(spec.Cases) != 0 {
			panic("goir: BlockIf requires 1 bool control, 2 targets, and 0 switch cases")
		}
		if f.valueType(spec.Controls[0]).Kind() != TypeBool {
			panic("goir: BlockIf condition must have TypeBool")
		}
	case BlockSwitch:
		if len(spec.Controls) != 1 || len(spec.Targets) != 1+len(spec.Cases) {
			panic("goir: BlockSwitch requires 1 integer control and len(Targets) == 1+len(Cases)")
		}
		if !isIntKind(f.valueType(spec.Controls[0]).Kind()) {
			panic("goir: BlockSwitch tag must have an integer TypeKind")
		}
		seenCases := make(map[int64]struct{}, len(spec.Cases))
		for _, cv := range spec.Cases {
			if _, dup := seenCases[cv]; dup {
				panic("goir: BlockSwitch duplicate case value")
			}
			seenCases[cv] = struct{}{}
		}
	case BlockRet:
		if len(spec.Targets) != 0 || len(spec.Cases) != 0 {
			panic("goir: BlockRet must have 0 targets and 0 switch cases")
		}
		sig := f.Sig()
		if len(spec.Controls) != sig.NumResults() {
			panic("goir: BlockRet return count mismatches function signature")
		}
		for i, rv := range spec.Controls {
			if !typesIdentical(f.valueType(rv), sig.Result(i)) {
				panic("goir: BlockRet return value type mismatches function signature")
			}
		}
	case BlockExit:
		if len(spec.Controls) != 1 || len(spec.Targets) != 0 || len(spec.Cases) != 0 {
			panic("goir: BlockExit requires 1 payload control, 0 targets, and 0 switch cases")
		}
	case BlockUnreachable:
		if len(spec.Controls) != 0 || len(spec.Targets) != 0 || len(spec.Cases) != 0 {
			panic("goir: BlockUnreachable requires 0 controls, 0 targets, and 0 switch cases")
		}
	default:
		panic("goir: invalid BlockKind in SetBlock")
	}

	for edgeIdx := range spec.NewEdgePhis {
		if edgeIdx < 0 || edgeIdx >= len(spec.Targets) {
			panic("goir: SetBlock NewEdgePhis edge index out of range")
		}
	}

	oldSuccs := f.rec.blocks[blk].succs
	retained := make([]bool, len(spec.Targets))
	var removed []removedEdge
	var added []addedEdge

	for i, oldEdge := range oldSuccs {
		if i < len(spec.Targets) && spec.Targets[i] == oldEdge.b {
			if len(spec.NewEdgePhis[i]) > 0 {
				panic("goir: SetBlock NewEdgePhis must not be supplied for an unchanged retained edge")
			}
			retained[i] = true
			continue
		}
		removed = append(removed, removedEdge{tgt: oldEdge.b, predIdx: oldEdge.i})
	}

	addedPhiMaps := make([]map[ssa.ValueID]ssa.ValueID, 0, len(spec.Targets))
	for i, newTgt := range spec.Targets {
		if retained[i] {
			continue
		}
		added = append(added, addedEdge{slot: i, tgt: newTgt})
		tgtPhis := f.blockPhis(newTgt)
		supplied := spec.NewEdgePhis[i]
		phiMap := make(map[ssa.ValueID]ssa.ValueID, len(supplied))
		for _, item := range supplied {
			if _, dup := phiMap[item.Phi]; dup {
				panic("goir: SetBlock duplicate PhiIncoming entry for same Phi")
			}
			if !f.validValueID(item.Phi) || f.rec.values[item.Phi].op != OpPhi || f.rec.values[item.Phi].blockID != newTgt {
				panic("goir: SetBlock PhiIncoming references unknown or non-target Phi")
			}
			if !f.validValueID(item.Value) {
				panic("goir: SetBlock PhiIncoming value out of range")
			}
			if !typesIdentical(f.valueType(item.Value), f.valueType(item.Phi)) {
				panic("goir: SetBlock PhiIncoming value type mismatches Phi type")
			}
			phiMap[item.Phi] = item.Value
		}
		if len(phiMap) != len(tgtPhis) {
			panic("goir: SetBlock must provide a PhiIncoming entry for every existing Phi in new target block")
		}
		for _, pid := range tgtPhis {
			if _, ok := phiMap[pid]; !ok {
				panic("goir: SetBlock missing PhiIncoming entry for existing Phi in target block")
			}
		}
		addedPhiMaps = append(addedPhiMaps, phiMap)
	}

	// Pre-validate Phi operand count and arena capacity before mutating any state.
	if len(added) > 0 {
		remCount := make(map[ssa.BlockID]int, len(removed))
		for _, rem := range removed {
			remCount[rem.tgt]++
		}
		addCount := make(map[ssa.BlockID]int, len(added))
		for _, add := range added {
			addCount[add.tgt]++
		}
		var neededArena uint64
		for tgt, nAdd := range addCount {
			nPhis := len(f.blockPhis(tgt))
			if nPhis == 0 {
				continue
			}
			finalPreds := len(f.rec.blocks[tgt].preds) - remCount[tgt] + nAdd
			if finalPreds > math.MaxUint16 {
				panic("goir: SetBlock Phi operand count exceeds uint16 limit (65535)")
			}
			neededArena += uint64(nPhis) * uint64(finalPreds)
		}
		if uint64(len(f.rec.args))+neededArena > uint64(math.MaxUint32) {
			panic("goir: SetBlock operand arena exceeds uint32 capacity")
		}
	}

	// Phase 2: Atomic commit (cannot fail).
	// 2a. Remove deleted outgoing edges in O(E) per affected target block (updating
	//     reverse indices on any retained edges automatically).
	f.removeIncomingEdges(removed)

	// 2b. Build final cross-linked successor slice, preserving retained edges and
	//     batching newly added edges per target block.
	newSuccs := make([]Edge, len(spec.Targets))
	for i, keep := range retained {
		if keep {
			newSuccs[i] = f.rec.blocks[blk].succs[i]
		}
	}
	f.addIncomingEdges(blk, added, addedPhiMaps, newSuccs)

	// 2c. Replace block control fields cleanly (clearing stale controls / swCases).
	b := &f.rec.blocks[blk]
	b.kind = spec.Kind
	b.controls = slices.Clone(spec.Controls)
	b.succs = newSuccs
	b.swCases = slices.Clone(spec.Cases)
}

// removeIncomingEdges deletes all specified incoming edges in one linear pass
// per affected target block, updating cross-linked reverse indices and compacting
// every Phi's operand slice in place (O(E), zero arena bloat).
func (f *FuncBuilder) removeIncomingEdges(removed []removedEdge) {
	if len(removed) == 0 {
		return
	}
	byTarget := make(map[ssa.BlockID][]int, len(removed))
	affected := make([]ssa.BlockID, 0, len(removed))
	for _, rem := range removed {
		if _, exists := byTarget[rem.tgt]; !exists {
			affected = append(affected, rem.tgt)
		}
		byTarget[rem.tgt] = append(byTarget[rem.tgt], rem.predIdx)
	}

	for _, tgt := range affected {
		tb := &f.rec.blocks[tgt]
		nPreds := len(tb.preds)
		drop := make([]bool, nPreds)
		for _, pIdx := range byTarget[tgt] {
			drop[pIdx] = true
		}
		keptIdx := make([]int, 0, nPreds)
		for j := range nPreds {
			if !drop[j] {
				keptIdx = append(keptIdx, j)
			}
		}
		if len(keptIdx) == nPreds {
			continue
		}
		newPreds := make([]Edge, len(keptIdx))
		for w, j := range keptIdx {
			pe := tb.preds[j]
			newPreds[w] = pe
			f.rec.blocks[pe.b].succs[pe.i].i = w
		}
		tb.preds = newPreds
		for _, pid := range f.blockPhis(tgt) {
			vd := &f.rec.values[pid]
			oldArgs := f.rec.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			for w, j := range keptIdx {
				oldArgs[w] = oldArgs[j]
			}
			vd.argLen = uint16(len(keptIdx))
		}
	}
}

// addIncomingEdges appends newly introduced cross-linked outgoing edges from
// block `from`, batched per target block so multi-edge switches stay O(E).
func (f *FuncBuilder) addIncomingEdges(from ssa.BlockID, added []addedEdge, phiMaps []map[ssa.ValueID]ssa.ValueID, newSuccs []Edge) {
	if len(added) == 0 {
		return
	}
	type pendingAdd struct {
		slot   int
		phiMap map[ssa.ValueID]ssa.ValueID
	}
	byTarget := make(map[ssa.BlockID][]pendingAdd, len(added))
	affected := make([]ssa.BlockID, 0, len(added))
	for i, add := range added {
		if _, exists := byTarget[add.tgt]; !exists {
			affected = append(affected, add.tgt)
		}
		byTarget[add.tgt] = append(byTarget[add.tgt], pendingAdd{slot: add.slot, phiMap: phiMaps[i]})
	}
	for _, tgt := range affected {
		tb := &f.rec.blocks[tgt]
		items := byTarget[tgt]
		for _, item := range items {
			pIdx := len(tb.preds)
			tb.preds = append(tb.preds, Edge{b: from, i: item.slot})
			newSuccs[item.slot] = Edge{b: tgt, i: pIdx}
		}
		for _, pid := range f.blockPhis(tgt) {
			vd := &f.rec.values[pid]
			oldArgs := f.rec.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			newLen := len(oldArgs) + len(items)
			if newLen > math.MaxUint16 {
				panic("goir: SetBlock Phi operand count exceeds uint16 limit (65535)")
			}
			if uint64(len(f.rec.args))+uint64(newLen) > uint64(math.MaxUint32) {
				panic("goir: SetBlock operand arena exceeds uint32 capacity")
			}
			newOff := uint32(len(f.rec.args))
			f.rec.args = append(f.rec.args, oldArgs...)
			for _, item := range items {
				f.rec.args = append(f.rec.args, item.phiMap[pid])
			}
			vd.argOff = newOff
			vd.argLen = uint16(newLen)
		}
	}
}

// KeepSucc folds a multi-way BlockIf or BlockSwitch on blk into BlockPlain
// keeping ONLY the exact outgoing edge at index succIdx (0-based into blk.Succs).
// All other outgoing edges and their corresponding Phi operand slots are compacted
// in place in O(E) without arena bloat, while the surviving edge retains its exact
// Phi input and cross-linked reverse index.
func (f *FuncBuilder) KeepSucc(blk ssa.BlockID, succIdx int) {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.KeepSucc BlockID out of range")
	}
	oldSuccs := f.rec.blocks[blk].succs
	if succIdx < 0 || succIdx >= len(oldSuccs) {
		panic("goir: FuncBuilder.KeepSucc successor index out of range")
	}

	removed := make([]removedEdge, 0, len(oldSuccs)-1)
	for i, e := range oldSuccs {
		if i == succIdx {
			continue
		}
		removed = append(removed, removedEdge{tgt: e.b, predIdx: e.i})
	}
	f.removeIncomingEdges(removed)

	// Re-link the surviving edge as Succs[0] of BlockPlain.
	kept := f.rec.blocks[blk].succs[succIdx]
	f.rec.blocks[kept.b].preds[kept.i].i = 0

	b := &f.rec.blocks[blk]
	b.kind = BlockPlain
	b.controls = nil
	b.swCases = nil
	b.succs = []Edge{kept}
}

func (f *FuncBuilder) blockPhis(blk ssa.BlockID) []ssa.ValueID {
	vals := f.rec.blocks[blk].values
	n := 0
	for n < len(vals) && f.rec.values[vals[n]].op == OpPhi {
		n++
	}
	return vals[:n]
}

// AddCall appends a Go-SSA memory-threading OpCall instruction to block blk:
//   - Consumes a mandatory valid TypeMem memory token `mem` (never ssa.NoValue).
//   - For 0-result calls (len(resultTypes) == 0): emits one OpCall directly
//     producing the post-call TypeMem token and returns (nil, callMemID).
//   - For N-result calls (len(resultTypes) == N >= 1): emits OpCall producing
//     TypeTuple(resultTypes[0], ..., resultTypes[N-1], TypeMem), followed by
//     N+1 OpSelectN projections (0..N-1 = signature results, N = post-call TypeMem),
//     and returns (results, nextMem).
func (f *FuncBuilder) AddCall(blk ssa.BlockID, mem ssa.ValueID, targetSym SymID, resultTypes []TypeID, args ...ssa.ValueID) (results []ssa.ValueID, nextMem ssa.ValueID) {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddCall BlockID out of range")
	}
	if !f.rec.pkg.validSymID(targetSym) {
		panic("goir: FuncBuilder.AddCall SymID out of range")
	}
	for _, rt := range resultTypes {
		f.rec.pkg.validateDataTypeID(rt, false, "AddCall result")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: FuncBuilder.AddCall operand count exceeds uint16 limit (65535)")
	}
	extraArgs := uint64(len(resultTypes) + 1)
	if len(resultTypes) == 0 {
		extraArgs = 0
	}
	if uint64(len(f.rec.args))+uint64(len(args))+extraArgs > uint64(math.MaxUint32) {
		panic("goir: FuncBuilder.AddCall operand arena exceeds uint32 capacity")
	}
	if !f.validValueID(mem) || !f.isMemValue(mem) {
		panic("goir: FuncBuilder.AddCall requires a valid TypeMem memory token (never ssa.NoValue)")
	}
	for _, arg := range args {
		if !f.validValueID(arg) || isNonDataKind(f.valueType(arg).Kind()) {
			panic("goir: FuncBuilder.AddCall argument must be a valid Go data ValueID")
		}
	}

	f.ensureValueZero()
	memTID := f.rec.pkg.MemType()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	callID := ssa.ValueID(len(f.rec.values))

	if len(resultTypes) == 0 {
		f.rec.values = append(f.rec.values, valueData{
			id:      callID,
			blockID: blk,
			op:      OpCall,
			typeID:  memTID,
			mem:     mem,
			argOff:  argOff,
			argLen:  uint16(len(args)),
			auxSym:  targetSym,
		})
		f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, callID)
		return nil, callID
	}

	callTupleTID := f.rec.pkg.internCallResultTuple(resultTypes)
	f.rec.values = append(f.rec.values, valueData{
		id:      callID,
		blockID: blk,
		op:      OpCall,
		typeID:  callTupleTID,
		mem:     mem,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxSym:  targetSym,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, callID)

	results = make([]ssa.ValueID, len(resultTypes))
	for i, rt := range resultTypes {
		rArgOff := uint32(len(f.rec.args))
		f.rec.args = append(f.rec.args, callID)
		rid := ssa.ValueID(len(f.rec.values))
		f.rec.values = append(f.rec.values, valueData{
			id:      rid,
			blockID: blk,
			op:      OpSelectN,
			typeID:  rt,
			mem:     ssa.NoValue,
			argOff:  rArgOff,
			argLen:  1,
			auxInt:  int64(i),
		})
		f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, rid)
		results[i] = rid
	}

	memArgOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, callID)
	memOutID := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      memOutID,
		blockID: blk,
		op:      OpSelectN,
		typeID:  memTID,
		mem:     ssa.NoValue,
		argOff:  memArgOff,
		argLen:  1,
		auxInt:  int64(len(resultTypes)),
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, memOutID)
	return results, memOutID
}

func (f *FuncBuilder) addOp(
	blk ssa.BlockID,
	op Op,
	typeID TypeID,
	mem ssa.ValueID,
	auxInt int64,
	auxSym SymID,
	auxType TypeID,
	args ...ssa.ValueID,
) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: Block.AddOp BlockID out of range")
	}
	if op == OpInvalid || op == OpInitMem || op == OpParam || op == OpPhi {
		panic("goir: Block.AddOp cannot emit Invalid/InitMem/Param/Phi")
	}
	if !f.rec.pkg.validTypeID(typeID) {
		panic("goir: Block.AddOp TypeID out of range")
	}
	if mem != ssa.NoValue && (!f.validValueID(mem) || !f.isMemValue(mem)) {
		panic("goir: Block.AddOp mem argument must be a valid TypeMem ValueID or ssa.NoValue")
	}
	if op.usesAuxSym() && auxSym != 0 && !f.rec.pkg.validSymID(auxSym) {
		panic("goir: Block.AddOp auxSym out of range")
	}
	if op.usesAuxType() && auxType != 0 && !f.rec.pkg.validTypeID(auxType) {
		panic("goir: Block.AddOp auxType out of range")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: Block.AddOp operand count exceeds uint16 limit")
	}
	if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: Block.AddOp operand arena exceeds uint32 capacity")
	}
	for _, arg := range args {
		if !f.validValueID(arg) {
			panic("goir: Block.AddOp argument ValueID out of range")
		}
	}
	f.ensureValueZero()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      op,
		typeID:  typeID,
		mem:     mem,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxInt:  auxInt,
		auxSym:  auxSym,
		auxType: auxType,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

func (f *FuncBuilder) addMemOp(
	blk ssa.BlockID,
	op Op,
	mem ssa.ValueID,
	auxInt int64,
	auxSym SymID,
	auxType TypeID,
	resultTypes []TypeID,
	args ...ssa.ValueID,
) (results []ssa.ValueID, nextMem ssa.ValueID) {
	f.requireOpen()
	if !f.validValueID(mem) || !f.isMemValue(mem) {
		panic("goir: Block.AddMemOp requires a valid TypeMem ValueID")
	}
	for _, rt := range resultTypes {
		f.rec.pkg.validateDataTypeID(rt, false, "AddMemOp result")
	}
	memTID := f.rec.pkg.MemType()
	if len(resultTypes) == 0 {
		vid := f.addOp(blk, op, memTID, mem, auxInt, auxSym, auxType, args...)
		return nil, vid
	}
	tupleTID := f.rec.pkg.internCallResultTuple(resultTypes)
	opID := f.addOp(blk, op, tupleTID, mem, auxInt, auxSym, auxType, args...)
	results = make([]ssa.ValueID, len(resultTypes))
	for i, rt := range resultTypes {
		results[i] = f.addOp(blk, OpSelectN, rt, ssa.NoValue, int64(i), 0, 0, opID)
	}
	memOut := f.addOp(blk, OpSelectN, memTID, ssa.NoValue, int64(len(resultTypes)), 0, 0, opID)
	return results, memOut
}

func (f *FuncBuilder) setArg(vid ssa.ValueID, argIdx int, newArg ssa.ValueID) {
	f.requireOpen()
	if !f.validValueID(vid) || !f.validValueID(newArg) {
		panic("goir: Value.SetArg ValueID out of range")
	}
	vd := &f.rec.values[vid]
	if argIdx < 0 || argIdx >= int(vd.argLen) {
		panic("goir: Value.SetArg index out of range")
	}
	f.rec.args[vd.argOff+uint32(argIdx)] = newArg
}

func (f *FuncBuilder) rewriteOp(vid ssa.ValueID, op Op, auxSym SymID, replaceArgs bool, args ...ssa.ValueID) {
	f.requireOpen()
	if !f.validValueID(vid) {
		panic("goir: Value.Rewrite ValueID out of range")
	}
	if op == OpInvalid || op == OpInitMem || op == OpParam || op == OpPhi {
		panic("goir: Value.Rewrite cannot rewrite to Invalid/InitMem/Param/Phi")
	}
	if op.usesAuxSym() && auxSym != 0 && !f.rec.pkg.validSymID(auxSym) {
		panic("goir: Value.Rewrite auxSym out of range")
	}
	vd := &f.rec.values[vid]
	vd.op = op
	if op.usesAuxSym() {
		vd.auxSym = auxSym
	} else {
		vd.auxSym = 0
	}
	if replaceArgs {
		if len(args) > math.MaxUint16 {
			panic("goir: Value.Rewrite operand count exceeds uint16 limit")
		}
		if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
			panic("goir: Value.Rewrite operand arena exceeds uint32 capacity")
		}
		for _, a := range args {
			if !f.validValueID(a) {
				panic("goir: Value.Rewrite arg ValueID out of range")
			}
		}
		off := uint32(len(f.rec.args))
		f.rec.args = append(f.rec.args, args...)
		vd.argOff = off
		vd.argLen = uint16(len(args))
	}
}

func (f *FuncBuilder) insertOpBefore(
	beforeVal ssa.ValueID,
	op Op,
	typeID TypeID,
	auxInt int64,
	auxSym SymID,
	auxType TypeID,
	args ...ssa.ValueID,
) ssa.ValueID {
	f.requireOpen()
	if !f.validValueID(beforeVal) {
		panic("goir: Value.InsertBefore target ValueID out of range")
	}
	beforeOp := f.rec.values[beforeVal].op
	if beforeOp == OpInitMem || beforeOp == OpParam || beforeOp == OpPhi {
		panic("goir: Value.InsertBefore cannot insert before InitMem/Param/Phi")
	}
	if op == OpInvalid || op == OpInitMem || op == OpParam || op == OpPhi {
		panic("goir: Value.InsertBefore cannot emit Invalid/InitMem/Param/Phi")
	}
	if !f.rec.pkg.validTypeID(typeID) || f.rec.pkg.types[typeID].kind == TypeMem {
		panic("goir: Value.InsertBefore requires a valid non-memory TypeID")
	}
	if op.usesAuxSym() && auxSym != 0 && !f.rec.pkg.validSymID(auxSym) {
		panic("goir: Value.InsertBefore auxSym out of range")
	}
	if op.usesAuxType() && auxType != 0 && !f.rec.pkg.validTypeID(auxType) {
		panic("goir: Value.InsertBefore auxType out of range")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: Value.InsertBefore operand count exceeds uint16 limit")
	}
	if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: Value.InsertBefore operand arena exceeds uint32 capacity")
	}
	for _, a := range args {
		if !f.validValueID(a) {
			panic("goir: Value.InsertBefore arg ValueID out of range")
		}
	}

	blk := f.rec.values[beforeVal].blockID
	bd := &f.rec.blocks[blk]
	pos := -1
	for i, vid := range bd.values {
		if vid == beforeVal {
			pos = i
			break
		}
	}
	if pos < 0 {
		panic("goir: Value.InsertBefore target not found in its block")
	}

	f.ensureValueZero()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	newID := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      newID,
		blockID: blk,
		op:      op,
		typeID:  typeID,
		mem:     ssa.NoValue,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxInt:  auxInt,
		auxSym:  auxSym,
		auxType: auxType,
	})
	bd.values = slices.Insert(bd.values, pos, newID)
	return newID
}

func (f *FuncBuilder) insertMemOpAfter(prevMem ssa.ValueID, op Op, auxInt int64, auxSym SymID, auxType TypeID, args ...ssa.ValueID) ssa.ValueID {
	f.requireOpen()
	if !f.validValueID(prevMem) || !f.isMemValue(prevMem) {
		panic("goir: Value.InsertMemAfter requires a valid TypeMem Value")
	}
	if op == OpInvalid || op == OpInitMem || op == OpParam || op == OpPhi {
		panic("goir: Value.InsertMemAfter cannot emit Invalid/InitMem/Param/Phi")
	}
	if op.usesAuxSym() && auxSym != 0 && !f.rec.pkg.validSymID(auxSym) {
		panic("goir: Value.InsertMemAfter auxSym out of range")
	}
	if op.usesAuxType() && auxType != 0 && !f.rec.pkg.validTypeID(auxType) {
		panic("goir: Value.InsertMemAfter auxType out of range")
	}
	blk := f.rec.values[prevMem].blockID
	bd := &f.rec.blocks[blk]
	pos := -1
	for i, vid := range bd.values {
		if vid == prevMem {
			pos = i
			break
		}
	}
	if pos < 0 {
		panic("goir: Value.InsertMemAfter prevMem not found in its block")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: Value.InsertMemAfter operand count exceeds uint16 limit")
	}
	if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: Value.InsertMemAfter operand arena exceeds uint32 capacity")
	}
	for _, a := range args {
		if !f.validValueID(a) {
			panic("goir: Value.InsertMemAfter arg ValueID out of range")
		}
	}

	memTID := f.rec.pkg.MemType()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	newID := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      newID,
		blockID: blk,
		op:      op,
		typeID:  memTID,
		mem:     prevMem,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxInt:  auxInt,
		auxSym:  auxSym,
		auxType: auxType,
	})

	insertIdx := pos + 1
	if f.rec.values[prevMem].op == OpInitMem {
		for insertIdx < len(bd.values) && f.rec.values[bd.values[insertIdx]].op == OpParam {
			insertIdx++
		}
	} else if f.rec.values[prevMem].op == OpPhi {
		for insertIdx < len(bd.values) && f.rec.values[bd.values[insertIdx]].op == OpPhi {
			insertIdx++
		}
	}
	bd.values = slices.Insert(bd.values, insertIdx, newID)

	for i := range f.rec.values {
		vd := &f.rec.values[i]
		if vd.id == newID || vd.op == OpInvalid {
			continue
		}
		if vd.mem == prevMem {
			vd.mem = newID
		}
		if vd.op == OpPhi && vd.typeID == memTID {
			argSlice := f.rec.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			for k, a := range argSlice {
				if a == prevMem {
					argSlice[k] = newID
				}
			}
		}
	}
	return newID
}

// View returns a live, strictly read-only ssa.FuncView bound directly to f's
// underlying *funcData record and current cfgGen. Committing f or calling
// ResetCFG immediately invalidates the view and any BlockView obtained from it.
func (f *FuncBuilder) View() ssa.FuncView {
	f.requireOpen()
	return builderFuncView{rec: f.rec, cfgGen: f.rec.cfgGen}
}

func (f *FuncBuilder) DomTree() *ssa.DomTree { return ssa.BuildDomTree(f.View()) }
func (f *FuncBuilder) Loops() []*ssa.Loop    { return f.DomTree().Loops(f.View()) }
func (f *FuncBuilder) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(f.View(), track)
}
func (f *FuncBuilder) Verify() error {
	f.requireOpen()
	return checkFunc(Func{rec: f.rec})
}

type builderFuncView struct {
	rec    *funcData
	cfgGen uint64
}

var _ ssa.FuncView = builderFuncView{}

func (v builderFuncView) requireLive() {
	requireOpenRecord(v.rec)
	if v.rec.cfgGen != v.cfgGen {
		panic("goir: FuncBuilder view invalidated by ResetCFG")
	}
}

func (v builderFuncView) NumBlocks() int {
	v.requireLive()
	return len(v.rec.blocks)
}

func (v builderFuncView) NumValues() int {
	v.requireLive()
	return len(v.rec.values)
}

func (v builderFuncView) EntryBlock() ssa.BlockID {
	v.requireLive()
	return 0
}

func (v builderFuncView) BlockView(id ssa.BlockID) ssa.BlockView {
	v.requireLive()
	if uint64(id) >= uint64(len(v.rec.blocks)) {
		panic("goir: builderFuncView.BlockView BlockID out of range")
	}
	return builderBlockView{rec: v.rec, id: id, cfgGen: v.cfgGen}
}

func (v builderFuncView) ValueBlock(id ssa.ValueID) ssa.BlockID {
	v.requireLive()
	return v.rec.values[id].blockID
}

func (v builderFuncView) NumValueArgs(id ssa.ValueID) int {
	v.requireLive()
	return int(v.rec.values[id].argLen)
}

func (v builderFuncView) ValueArg(id ssa.ValueID, i int) ssa.ValueID {
	v.requireLive()
	val := &v.rec.values[id]
	return v.rec.args[val.argOff : val.argOff+uint32(val.argLen)][i]
}

func (v builderFuncView) ValueMem(id ssa.ValueID) ssa.ValueID {
	v.requireLive()
	return v.rec.values[id].mem
}

func (v builderFuncView) IsPhi(id ssa.ValueID) bool {
	v.requireLive()
	return v.rec.values[id].op == OpPhi
}

type builderBlockView struct {
	rec    *funcData
	id     ssa.BlockID
	cfgGen uint64
}

var _ ssa.BlockView = builderBlockView{}

func (b builderBlockView) requireLive() {
	requireOpenRecord(b.rec)
	if b.rec.cfgGen != b.cfgGen {
		panic("goir: FuncBuilder BlockView invalidated by ResetCFG")
	}
}

func (b builderBlockView) BlockID() ssa.BlockID {
	b.requireLive()
	return b.rec.blocks[b.id].id
}

func (b builderBlockView) NumPreds() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].preds)
}

func (b builderBlockView) Pred(i int) ssa.BlockID {
	b.requireLive()
	return b.rec.blocks[b.id].preds[i].b
}

func (b builderBlockView) NumSuccs() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].succs)
}

func (b builderBlockView) Succ(i int) ssa.BlockID {
	b.requireLive()
	return b.rec.blocks[b.id].succs[i].b
}

func (b builderBlockView) NumValues() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].values)
}

func (b builderBlockView) ValueID(i int) ssa.ValueID {
	b.requireLive()
	return b.rec.blocks[b.id].values[i]
}

func (b builderBlockView) NumControls() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].controls)
}

func (b builderBlockView) Control(i int) ssa.ValueID {
	b.requireLive()
	return b.rec.blocks[b.id].controls[i]
}
