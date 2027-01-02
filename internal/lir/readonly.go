package lir

import (
	"fmt"
	"iter"
	"slices"
	"sync/atomic"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// VerifyStats captures process-wide cumulative verification and shard
// materialization counts for observability, benchmarks, and soundness tests.
type VerifyStats struct {
	CGUsVerified       int64
	FuncsVerified      int64
	DefFuncsVerified   int64
	ShardsMaterialized int64
	FuncsMaterialized  int64
}

var (
	verifyCGUCount          atomic.Int64
	verifyFuncCount         atomic.Int64
	verifyDefFuncCount      atomic.Int64
	shardsMaterializedCount atomic.Int64
	funcsMaterializedCount  atomic.Int64
)

// SnapshotVerifyStats returns a race-free snapshot of cumulative LIR
// verification and shard materialization counters.
func SnapshotVerifyStats() VerifyStats {
	return VerifyStats{
		CGUsVerified:       verifyCGUCount.Load(),
		FuncsVerified:      verifyFuncCount.Load(),
		DefFuncsVerified:   verifyDefFuncCount.Load(),
		ShardsMaterialized: shardsMaterializedCount.Load(),
		FuncsMaterialized:  funcsMaterializedCount.Load(),
	}
}

func (c *CGU) requireMutable() {
	if c == nil {
		panic("lir: nil CGU")
	}
	if c.frozen.Load() {
		panic("lir: cannot mutate frozen CGU")
	}
}

// isFrozenIntact performs an O(1) structural header/slice-length/Debug-pointer
// tamper check on a frozen CGU. It detects mutations to exported header fields,
// top-level slice lengths (types/Globals/Funcs/SrcFiles/DebugTypes), and Debug
// pointer replacement, while mutator methods panic once frozen. In-place
// mutation of exported backing slice elements or struct fields violates the
// post-freeze ownership contract and is not detected in O(1).
func (c *CGU) isFrozenIntact() bool {
	if c == nil || !c.frozen.Load() {
		return false
	}
	return c.ID == c.frozenID &&
		c.AddrSize == c.frozenAddrSize &&
		c.LLVMI64Align == c.frozenLLVMI64Align &&
		c.Hash == c.frozenHash &&
		len(c.types) == c.frozenNumTypes &&
		len(c.Globals) == c.frozenNumGlobals &&
		len(c.Funcs) == c.frozenNumFuncs &&
		len(c.SrcFiles) == c.frozenNumSrcFiles &&
		len(c.DebugTypes) == c.frozenNumDebugTypes &&
		len(c.DebugGlobals) == c.frozenNumDebugGlobals &&
		c.Debug == c.frozenDebug
}

// freezeVerified seals an already-verified CGU using precomputed canonical hash.
func (c *CGU) freezeVerified(hash [32]byte) {
	for _, fn := range c.Funcs {
		if fn != nil {
			fn.sealForFreeze()
		}
	}
	c.srcFileIndex = nil
	c.Hash = hash
	c.frozenID = c.ID
	c.frozenAddrSize = c.AddrSize
	c.frozenLLVMI64Align = c.LLVMI64Align
	c.frozenHash = hash
	c.frozenNumTypes = len(c.types)
	c.frozenNumGlobals = len(c.Globals)
	c.frozenNumFuncs = len(c.Funcs)
	c.frozenNumSrcFiles = len(c.SrcFiles)
	c.frozenNumDebugTypes = len(c.DebugTypes)
	c.frozenNumDebugGlobals = len(c.DebugGlobals)
	c.frozenDebug = c.Debug
	c.frozen.Store(true)
}

// VerifyAndFreeze runs full CGU.Verify() once, computes and records c.Hash, and
// permanently seals c on success. On failure c remains mutable and the error is
// returned. Calling VerifyAndFreeze again on a frozen CGU passing the O(1)
// structural header/length/Debug-pointer tamper check is an O(1) no-op; if that
// check fails, an error is returned.
func (c *CGU) VerifyAndFreeze() error {
	if c == nil {
		return fmt.Errorf("lir: nil CGU")
	}
	if c.frozen.Load() {
		if c.isFrozenIntact() {
			return nil
		}
		return fmt.Errorf("lir: frozen CGU %q was mutated after freeze", c.ID)
	}
	if VerifyEnabled() {
		if err := c.Verify(); err != nil {
			return err
		}
	}
	c.freezeVerified(c.ComputeHash())
	return nil
}

// Freeze runs VerifyAndFreeze and panics (leaving c mutable) if verification fails.
func (c *CGU) Freeze() {
	if err := c.VerifyAndFreeze(); err != nil {
		panic("lir: cannot freeze CGU: " + err.Error())
	}
}

// IsFrozen reports whether c has been verified and frozen via VerifyAndFreeze
// and passes the O(1) structural header/length/Debug-pointer tamper check.
func (c *CGU) IsFrozen() bool { return c.isFrozenIntact() }

// FrozenView returns an immutable read-only view of an already-frozen CGU.
// Returns an error if c is nil or not frozen.
func (c *CGU) FrozenView() (FrozenCGU, error) {
	if c == nil {
		return FrozenCGU{}, fmt.Errorf("lir: nil CGU")
	}
	if !c.IsFrozen() {
		return FrozenCGU{}, fmt.Errorf("lir: CGU %q is not frozen", c.ID)
	}
	return FrozenCGU{cgu: c}, nil
}

// VerifyForRead validates c for read-only downstream consumption (sharder,
// codegen backends) and returns a read-only FrozenCGU view. When c.IsFrozen()
// holds (passing the O(1) structural header/length/Debug-pointer check), it
// takes an O(1) fast path without repeating CGU.Verify(); unfrozen CGUs or CGUs
// failing that structural check are strictly verified via CGU.Verify() without
// altering c's frozen state. In-place mutation of exported backing elements
// violates the post-freeze ownership contract and is not detected in O(1).
func (c *CGU) VerifyForRead() (FrozenCGU, error) {
	if c == nil {
		return FrozenCGU{}, fmt.Errorf("lir: nil CGU")
	}
	if c.IsFrozen() {
		return FrozenCGU{cgu: c}, nil
	}
	if c.frozen.Load() {
		if VerifyEnabled() {
			if err := c.Verify(); err != nil {
				return FrozenCGU{}, err
			}
		}
		return FrozenCGU{}, fmt.Errorf("lir: frozen CGU %q was mutated after freeze", c.ID)
	}
	if VerifyEnabled() {
		if err := c.Verify(); err != nil {
			return FrozenCGU{}, err
		}
	}
	return FrozenCGU{cgu: c}, nil
}

// FrozenCGU is a lightweight, read-only handle over a verified CGU that exposes
// no mutating methods and never leaks mutable backing slices or *Func/*Value pointers.
type FrozenCGU struct {
	cgu *CGU
}

func (fc FrozenCGU) Valid() bool                { return fc.cgu != nil }
func (fc FrozenCGU) ID() string                 { return fc.cgu.ID }
func (fc FrozenCGU) AddrSize() int64            { return fc.cgu.AddrSize }
func (fc FrozenCGU) LLVMI64Align() int64        { return fc.cgu.LLVMI64Align }
func (fc FrozenCGU) Hash() [32]byte             { return fc.cgu.Hash }
func (fc FrozenCGU) IsFrozen() bool             { return fc.cgu.IsFrozen() }
func (fc FrozenCGU) NumTypes() int              { return len(fc.cgu.types) }
func (fc FrozenCGU) ValidTypeID(id TypeID) bool { return fc.cgu.ValidTypeID(id) }
func (fc FrozenCGU) Type(id TypeID) PhysType    { return fc.cgu.Type(id) }
func (fc FrozenCGU) NumGlobals() int            { return len(fc.cgu.Globals) }
func (fc FrozenCGU) Global(i int) FrozenGlobal  { return FrozenGlobal{cgu: fc.cgu, idx: i} }
func (fc FrozenCGU) NumFuncs() int              { return len(fc.cgu.Funcs) }
func (fc FrozenCGU) FuncAt(i int) FrozenFunc    { return FrozenFunc{fn: fc.cgu.Funcs[i]} }
func (fc FrozenCGU) HasDebug() bool             { return fc.cgu.Debug != nil }
func (fc FrozenCGU) NumSrcFiles() int           { return len(fc.cgu.SrcFiles) }
func (fc FrozenCGU) SrcFile(idx uint32) string  { return fc.cgu.SrcFile(idx) }
func (fc FrozenCGU) NumDebugTypes() int         { return len(fc.cgu.DebugTypes) }

// DebugType returns an isolated copy of the 1-based DebugType entry.
func (fc FrozenCGU) DebugType(id DebugTypeID) (DebugType, bool) {
	if fc.cgu == nil || id == 0 || uint64(id) > uint64(len(fc.cgu.DebugTypes)) {
		return DebugType{}, false
	}
	dt := fc.cgu.DebugTypes[id-1]
	dt.Fields = slices.Clone(dt.Fields)
	return dt, true
}

// Func looks up a function by symbol and returns its read-only FrozenFunc handle.
func (fc FrozenCGU) Func(sym string) (FrozenFunc, bool) {
	if fc.cgu == nil {
		return FrozenFunc{}, false
	}
	if fn := fc.cgu.Func(sym); fn != nil {
		return FrozenFunc{fn: fn}, true
	}
	return FrozenFunc{}, false
}

// Globals iterates over all globals as read-only FrozenGlobal handles.
func (fc FrozenCGU) Globals() iter.Seq2[int, FrozenGlobal] {
	return func(yield func(int, FrozenGlobal) bool) {
		if fc.cgu == nil {
			return
		}
		for i := range fc.cgu.Globals {
			if !yield(i, FrozenGlobal{cgu: fc.cgu, idx: i}) {
				return
			}
		}
	}
}

// Funcs iterates over all functions as read-only FrozenFunc handles.
func (fc FrozenCGU) Funcs() iter.Seq2[int, FrozenFunc] {
	return func(yield func(int, FrozenFunc) bool) {
		if fc.cgu == nil {
			return
		}
		for i, fn := range fc.cgu.Funcs {
			if !yield(i, FrozenFunc{fn: fn}) {
				return
			}
		}
	}
}

// FrozenGlobal is an immutable, zero-allocation handle to one Global in a CGU.
type FrozenGlobal struct {
	cgu *CGU
	idx int
}

func (g FrozenGlobal) raw() *Global        { return &g.cgu.Globals[g.idx] }
func (g FrozenGlobal) Valid() bool         { return g.cgu != nil && g.idx >= 0 && g.idx < len(g.cgu.Globals) }
func (g FrozenGlobal) Sym() string         { return g.raw().Sym }
func (g FrozenGlobal) TypeID() TypeID      { return g.raw().TypeID }
func (g FrozenGlobal) Type() PhysType      { return g.cgu.Type(g.raw().TypeID) }
func (g FrozenGlobal) Linkage() Linkage    { return g.raw().Linkage }
func (g FrozenGlobal) Vis() Visibility     { return g.raw().Vis }
func (g FrozenGlobal) TLSModel() TLSModel  { return g.raw().TLSModel }
func (g FrozenGlobal) IsTLS() bool         { return g.raw().IsTLS() }
func (g FrozenGlobal) ExternDecl() bool    { return g.raw().ExternDecl }
func (g FrozenGlobal) Const() bool         { return g.raw().Const }
func (g FrozenGlobal) UnnamedAddr() bool   { return g.raw().UnnamedAddr }
func (g FrozenGlobal) Align() int32        { return g.raw().Align }
func (g FrozenGlobal) Section() string     { return g.raw().Section }
func (g FrozenGlobal) DataLen() int        { return len(g.raw().Data) }
func (g FrozenGlobal) DataByte(i int) byte { return g.raw().Data[i] }
func (g FrozenGlobal) DataCopy() []byte    { return slices.Clone(g.raw().Data) }
func (g FrozenGlobal) NumRelocs() int      { return len(g.raw().Relocs) }
func (g FrozenGlobal) Reloc(i int) Reloc   { return g.raw().Relocs[i] }

func (g FrozenGlobal) Relocs() iter.Seq2[int, Reloc] {
	return func(yield func(int, Reloc) bool) {
		relocs := g.raw().Relocs
		for i, rel := range relocs {
			if !yield(i, rel) {
				return
			}
		}
	}
}

// Clone returns an isolated deep copy of the underlying Global.
func (g FrozenGlobal) Clone() Global {
	cp := *g.raw()
	cp.Data = slices.Clone(cp.Data)
	cp.Relocs = slices.Clone(cp.Relocs)
	return cp
}

// FrozenFunc is an immutable, zero-allocation handle to one Func in a CGU.
type FrozenFunc struct {
	fn *Func
}

func (f FrozenFunc) Valid() bool                      { return f.fn != nil }
func (f FrozenFunc) Sym() string                      { return f.fn.Spec.Sym }
func (f FrozenFunc) OwnerSym() string                 { return f.fn.Spec.OwnerSym }
func (f FrozenFunc) Linkage() Linkage                 { return f.fn.Spec.Linkage }
func (f FrozenFunc) Vis() Visibility                  { return f.fn.Spec.Vis }
func (f FrozenFunc) Attr() FuncAttr                   { return f.fn.Spec.Attr }
func (f FrozenFunc) Section() SectionAttr             { return f.fn.Spec.Section }
func (f FrozenFunc) Platform() PlatformAttr           { return f.fn.Spec.Platform }
func (f FrozenFunc) IsDecl() bool                     { return f.fn == nil || f.fn.NumBlocks() == 0 }
func (f FrozenFunc) NumBlocks() int                   { return len(f.fn.blocks) }
func (f FrozenFunc) NumValues() int                   { return len(f.fn.values) }
func (f FrozenFunc) NumCallSigs() int                 { return len(f.fn.callSigRefs) }
func (f FrozenFunc) Weight() int                      { return FuncWeight(f.fn) }
func (f FrozenFunc) Block(id ssa.BlockID) FrozenBlock { return FrozenBlock{fn: f.fn, id: id} }
func (f FrozenFunc) BlockAt(i int) FrozenBlock        { return FrozenBlock{fn: f.fn, id: ssa.BlockID(i)} }
func (f FrozenFunc) Value(id ssa.ValueID) FrozenValue { return FrozenValue{fn: f.fn, id: id} }

// SpecCopy returns a deep copy of the function's FuncSpec.
func (f FrozenFunc) SpecCopy() FuncSpec {
	sp := f.fn.Spec
	sp.Sig.Params = slices.Clone(sp.Sig.Params)
	sp.Sig.Results = slices.Clone(sp.Sig.Results)
	sp.Sig.ResultSpecs = slices.Clone(sp.Sig.ResultSpecs)
	return sp
}

// CallSig returns a deep copy of any call-site signature attached to id.
func (f FrozenFunc) CallSig(id ssa.ValueID) (FuncSig, bool) {
	sig, ok := f.fn.CallSig(id)
	if !ok {
		return FuncSig{}, false
	}
	sig.Params = slices.Clone(sig.Params)
	sig.Results = slices.Clone(sig.Results)
	sig.ResultSpecs = slices.Clone(sig.ResultSpecs)
	return sig, true
}

func (f FrozenFunc) Blocks() iter.Seq2[ssa.BlockID, FrozenBlock] {
	return func(yield func(ssa.BlockID, FrozenBlock) bool) {
		if f.fn == nil {
			return
		}
		for i := range f.fn.blocks {
			bid := ssa.BlockID(i)
			if !yield(bid, FrozenBlock{fn: f.fn, id: bid}) {
				return
			}
		}
	}
}

// FrozenBlock is an immutable handle to one basic block in a Func.
type FrozenBlock struct {
	fn *Func
	id ssa.BlockID
}

func (b FrozenBlock) raw() *blockData           { return &b.fn.blocks[b.id] }
func (b FrozenBlock) ID() ssa.BlockID           { return b.id }
func (b FrozenBlock) Kind() BlockKind           { return b.raw().kind }
func (b FrozenBlock) NumPreds() int             { return int(b.raw().predLen) }
func (b FrozenBlock) Pred(i int) ssa.BlockID    { return b.fn.BlockPred(b.id, i) }
func (b FrozenBlock) NumSuccs() int             { return int(b.raw().succLen) }
func (b FrozenBlock) Succ(i int) ssa.BlockID    { return b.fn.BlockSucc(b.id, i) }
func (b FrozenBlock) NumValues() int            { return int(b.raw().valLen) }
func (b FrozenBlock) ValueID(i int) ssa.ValueID { return b.fn.BlockValueID(b.id, i) }
func (b FrozenBlock) Value(i int) FrozenValue {
	return FrozenValue{fn: b.fn, id: b.fn.BlockValueID(b.id, i)}
}
func (b FrozenBlock) NumControls() int          { return int(b.raw().ctrlLen) }
func (b FrozenBlock) Control(i int) ssa.ValueID { return b.fn.BlockControl(b.id, i) }
func (b FrozenBlock) NumSwitchCases() int       { return int(b.raw().caseLen) }
func (b FrozenBlock) SwitchCase(i int) int64    { return b.fn.BlockSwitchCase(b.id, i) }
func (b FrozenBlock) TermLoc() SrcLoc           { return b.raw().termLoc }
func (b FrozenBlock) TermInlSite() int32        { return b.raw().termInl }
func (b FrozenBlock) TermScope() int32          { return b.raw().termScope }

// FrozenValue is an immutable handle to one SSA instruction in a Func.
type FrozenValue struct {
	fn *Func
	id ssa.ValueID
}

func (v FrozenValue) raw() *valueData          { return &v.fn.values[v.id] }
func (v FrozenValue) ID() ssa.ValueID          { return v.id }
func (v FrozenValue) BlockID() ssa.BlockID     { return v.raw().blockID }
func (v FrozenValue) Op() Op                   { return v.raw().op }
func (v FrozenValue) TypeID() TypeID           { return v.raw().typeID }
func (v FrozenValue) Type() PhysType           { return v.fn.cgu.Type(v.raw().typeID) }
func (v FrozenValue) AuxInt() int64            { return v.raw().auxInt }
func (v FrozenValue) AuxSym() string           { return v.fn.symName(v.raw().auxSymID) }
func (v FrozenValue) Flags() uint32            { return v.raw().flags }
func (v FrozenValue) HasFlag(flag uint32) bool { return v.raw().flags&flag != 0 }
func (v FrozenValue) Loc() SrcLoc              { return v.raw().loc }
func (v FrozenValue) InlSite() int32           { return v.raw().inlSite }
func (v FrozenValue) Scope() int32             { return v.raw().scope }
func (v FrozenValue) NumArgs() int             { return int(v.raw().argLen) }
func (v FrozenValue) ArgID(i int) ssa.ValueID {
	r := v.raw()
	return v.fn.args[r.argOff : r.argOff+uint32(r.argLen)][i]
}
func (v FrozenValue) Arg(i int) FrozenValue { return FrozenValue{fn: v.fn, id: v.ArgID(i)} }
