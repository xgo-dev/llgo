// Package goir defines Layer 1 (Go-semantic SSA IR) consumed across Stages 2-5.
// All types, blocks, values, and operands live in flat arenas for cache locality
// and low GC pointer density, while exposing object-oriented handles and methods.
package goir

import (
	"crypto/sha256"
	"go/token"
	"maps"
	"slices"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/types"
)

type TypeID uint32
type SymID uint32

// TypeKind enumerates Go-semantic types preserved through Stages 2-5.
type TypeKind uint8

const (
	TypeVoid TypeKind = iota
	TypeBool
	TypeInt8
	TypeInt16
	TypeInt32
	TypeInt64
	TypeInt
	TypeUint8
	TypeUint16
	TypeUint32
	TypeUint64
	TypeUint
	TypeUintptr
	TypeFloat32
	TypeFloat64
	TypeComplex64
	TypeComplex128
	TypeUnsafePtr
	TypeString
	TypePointer
	TypeArray
	TypeSlice
	TypeStruct
	TypeMap
	TypeChan
	TypeInterface // Empty or non-empty (len(Methods) == 0 -> any)
	TypeFunc      // Go funcval OR native cdecl/stdcall fn ptr (via CallConv)
	TypeVector    // Hardware SIMD fixed vector (simd/archsimd)
)

type FieldDesc struct {
	Name     string
	TypeID   TypeID
	Offset   int64 // Target-accurate byte offset (honors structs.HostLayout)
	Embedded bool
	Tag      string
}

type MethodDesc struct {
	Name    string
	SigID   TypeID
	PkgPath string
}

// typeRecord is the unexported arena entry backing a Go-semantic Type inside a Package.
type typeRecord struct {
	id         TypeID
	kind       TypeKind
	name       string // Canonical named type identity (for RTTI / devirt)
	size       int64  // Target byte size
	align      int64  // Target byte alignment
	hostLayout bool
	callConv   directive.CallConv // Valid for TypeFunc (Go | Cdecl | Stdcall)
	variadic   bool
	hasPtrs    bool
	elemID     TypeID // Pointer / Array / Slice / Map value / Chan / Vector
	keyID      TypeID // Map key type
	arrayLen   int64  // Array or Vector lane count
	chanDir    uint8  // 1=Recv, 2=Send, 3=Both
	fields     []FieldDesc
	methods    []MethodDesc
	params     []TypeID
	results    []TypeID
}

// Type is an immutable, read-only value handle to one Go-semantic type entry
// inside a goir.Package. Because callers receive a value handle wrapping an
// unexported arena record rather than a writable pointer into the type table,
// neither field writes nor whole-struct assignment (*t = *other) can ever
// mutate a package's type table. Passes that alter a function's signature
// derive a target Package (src.Derive()), allocate a new TypeID on dst, and
// bind the cloned function with fn.CloneInto(dst).
type Type struct {
	rec *typeRecord
	pkg *Package
}

func (t Type) Valid() bool                  { return t.rec != nil }
func (t Type) ID() TypeID                   { return t.rec.id }
func (t Type) Kind() TypeKind               { return t.rec.kind }
func (t Type) Name() string                 { return t.rec.name }
func (t Type) Size() int64                  { return t.rec.size }
func (t Type) Align() int64                 { return t.rec.align }
func (t Type) ArrayLen() int64              { return t.rec.arrayLen }
func (t Type) ChanDir() uint8               { return t.rec.chanDir }
func (t Type) HasHostLayout() bool          { return t.rec.hostLayout }
func (t Type) CallConv() directive.CallConv { return t.rec.callConv }
func (t Type) IsNativeFunc() bool           { return t.rec.kind == TypeFunc && t.rec.callConv.IsNative() }
func (t Type) IsVariadic() bool             { return t.rec.variadic }
func (t Type) HasPointers() bool            { return t.rec.hasPtrs }
func (t Type) IsEmptyInterface() bool       { return t.rec.kind == TypeInterface && len(t.rec.methods) == 0 }
func (t Type) Elem() Type                   { return t.pkg.Type(t.rec.elemID) }
func (t Type) Key() Type                    { return t.pkg.Type(t.rec.keyID) }
func (t Type) NumFields() int               { return len(t.rec.fields) }
func (t Type) Field(i int) FieldDesc        { return t.rec.fields[i] }
func (t Type) FieldType(i int) Type         { return t.pkg.Type(t.rec.fields[i].TypeID) }
func (t Type) NumMethods() int              { return len(t.rec.methods) }
func (t Type) Method(i int) MethodDesc      { return t.rec.methods[i] }
func (t Type) NumParams() int               { return len(t.rec.params) }
func (t Type) ParamID(i int) TypeID         { return t.rec.params[i] }
func (t Type) Param(i int) Type             { return t.pkg.Type(t.rec.params[i]) }
func (t Type) NumResults() int              { return len(t.rec.results) }
func (t Type) ResultID(i int) TypeID        { return t.rec.results[i] }
func (t Type) Result(i int) Type            { return t.pkg.Type(t.rec.results[i]) }

// Op enumerates Layer-1 Go-semantic SSA operations (strictly shrunk by Stage 5 & 6).
type Op uint16

const (
	OpInvalid Op = iota

	// SSA plumbing & constants
	OpInitMem
	OpParam
	OpPhi
	OpConstInt
	OpConstFloat
	OpConstString
	OpConstNil
	OpConstZero
	OpGlobalAddr
	OpFuncAddr
	OpUndef

	// Memory & addressing
	OpAlloc
	OpHeapAlloc
	OpLoad
	OpStore
	OpFieldAddr
	OpIndexAddr
	OpPtrAdd
	OpMemCopy
	OpMemZero

	// Scalar arithmetic, bitwise, compare & conversions
	OpAdd
	OpSub
	OpMul
	OpDiv
	OpRem
	OpNeg
	OpAnd
	OpOr
	OpXor
	OpShl
	OpShr
	OpAndNot
	OpNot
	OpCmpEQ
	OpCmpNE
	OpCmpLT
	OpCmpLE
	OpCmpGT
	OpCmpGE
	OpConvert // Int/Float/Complex/Ptr/String/Slice/Rune conversions

	// Safety checks (eliminated by Stage 4 Prove)
	OpBoundsCheck
	OpSliceBoundsCheck
	OpNilCheck

	// Go aggregates, slices & strings
	OpSliceMake
	OpSliceSub
	OpSliceLen
	OpSliceCap
	OpSlicePtr
	OpSliceAppend
	OpSliceCopy
	OpStringLen
	OpStringPtr
	OpStringConcat
	OpStringIndex
	OpMakeTuple
	OpExtractTuple

	// Go maps (lowered to SwissMap fast/slow paths in Stage 6.1)
	OpMapMake
	OpMapLookup
	OpMapAssign
	OpMapDelete
	OpMapLen
	OpMapClear
	OpMapIterInit
	OpMapIterNext

	// Go concurrency & channels (lowered in Stage 5 coro + Stage 6.1)
	OpChanMake
	OpChanSend
	OpChanRecv
	OpChanClose
	OpChanLen
	OpChanCap
	OpChanSelect
	OpGoSpawn
	OpPreemptCheck

	// Go interfaces & closures (devirtualized in Stage 4; lowered in Stage 6.1)
	OpMakeIface
	OpIfaceData
	OpIfaceType
	OpTypeAssert
	OpIfaceCall
	OpMakeClosure
	OpClosureEnv

	// Go defer, panic & recover (lowered in Stage 6.3)
	OpDeferPush
	OpDeferRun
	OpPanic
	OpRecover

	// Calls, C/C++/Python interop, atomics, SIMD & intrinsics
	OpCall
	OpCallIndirect
	OpForeignCall
	OpPyCall
	OpAtomic
	OpSIMD
	OpIntrinsic
	OpLLVMIntrinsic
	OpKeepAlive

	// Stage 5 stackless-only ops (emitted ONLY by internal/coro, lowered in Stage 6.1)
	OpCoroAllocFrame
	OpCoroSuspend
)

type ValueFlags uint32

const (
	FlagNoScan     ValueFlags = 1 << iota // Proven pointer-free allocation
	FlagInBounds                          // Proven in-bounds by Stage 4 Prove
	FlagNonNil                            // Proven non-nil by Stage 4 Prove
	FlagDStack                            // Routed to Per-G LIFO data side-stack
	FlagStackMap                          // Non-escaping small map allocated on stack/dstack
	FlagCWrapSafe                         // Requires lazy detach-M / per-site CFence check
	FlagNonBlock                          // //llgo:nonblocking or IsAllowlistedNonBlockingC
	FlagNoCFence                          // #cgo nocallback or IsNoCFenceC
	FlagNoEnterC                          // Coalesced by Stage 4 CWrapCoalesce
	FlagNoExitC                           // Coalesced by Stage 4 CWrapCoalesce
	FlagGuardedWPD                        // Carries 1-2 target guarded WPD hint
)

type TermKind uint8

const (
	TermInvalid TermKind = iota
	TermBr
	TermCondBr
	TermSwitch
	TermRet
	TermPanic
	TermUnreachable
)

// Value is an arena-allocated SSA instruction with object-oriented accessors.
type Value struct {
	ID      ssa.ValueID
	BlockID ssa.BlockID
	Op      Op
	TypeID  TypeID
	Mem     ssa.ValueID // Explicit incoming memory token (NoValue for pure ops)
	argOff  uint32
	argLen  uint16
	flags   ValueFlags
	AuxInt  int64
	AuxSym  SymID
	AuxType TypeID
	Pos     token.Pos
	fn      *Func
}

func (v *Value) Type() Type                { return v.fn.pkg.Type(v.TypeID) }
func (v *Value) NumArgs() int              { return int(v.argLen) }
func (v *Value) ArgID(i int) ssa.ValueID   { return v.fn.args[v.argOff : v.argOff+uint32(v.argLen)][i] }
func (v *Value) Arg(i int) *Value          { return v.fn.Value(v.ArgID(i)) }
func (v *Value) HasFlag(f ValueFlags) bool { return v.flags&f != 0 }
func (v *Value) IsPure() bool              { return v.Mem == ssa.NoValue }
func (v *Value) IsNoScan() bool            { return v.HasFlag(FlagNoScan) }
func (v *Value) IsInBounds() bool          { return v.HasFlag(FlagInBounds) }
func (v *Value) IsNonNil() bool            { return v.HasFlag(FlagNonNil) }
func (v *Value) UsesDStack() bool          { return v.HasFlag(FlagDStack) }
func (v *Value) SymName() string           { return v.fn.pkg.Symbol(v.AuxSym) }

type Block struct {
	id       ssa.BlockID
	preds    []ssa.BlockID
	succs    []ssa.BlockID
	values   []ssa.ValueID
	term     TermKind
	termArgs []ssa.ValueID
	targets  []ssa.BlockID
	swCases  []int64
}

var _ ssa.BlockView = (*Block)(nil)

func (b *Block) BlockID() ssa.BlockID      { return b.id }
func (b *Block) NumPreds() int             { return len(b.preds) }
func (b *Block) Pred(i int) ssa.BlockID    { return b.preds[i] }
func (b *Block) NumSuccs() int             { return len(b.succs) }
func (b *Block) Succ(i int) ssa.BlockID    { return b.succs[i] }
func (b *Block) NumValues() int            { return len(b.values) }
func (b *Block) ValueID(i int) ssa.ValueID { return b.values[i] }
func (b *Block) Term() TermKind            { return b.term }
func (b *Block) NumTermArgs() int          { return len(b.termArgs) }
func (b *Block) TermArg(i int) ssa.ValueID { return b.termArgs[i] }
func (b *Block) NumTargets() int           { return len(b.targets) }
func (b *Block) Target(i int) ssa.BlockID  { return b.targets[i] }
func (b *Block) NumSwitchCases() int       { return len(b.swCases) }
func (b *Block) SwitchCase(i int) int64    { return b.swCases[i] }

type FuncPolicy uint16

const (
	PolicyNoInline FuncPolicy = 1 << iota
	PolicyNoSplit
	PolicyNoEscape
	PolicyUintptrEscapes
	PolicyNoLoopPreempt // runtime, internal/runtime/maps, internal/runtime/atomic
	PolicySkipCrossInl  // runtime
	PolicyExported      // //export, //go:wasmexport, or C./stdcall. body
	PolicyNonBlocking
)

// Func represents one Go-semantic SSA function.
// Unmodified functions retained across Package.Derive() resolve their own Sig()
// and Value.Type() against their immutable origin package's compatible prefix.
// Func intentionally does NOT expose a Pkg() accessor so passes operating on a
// derived snapshot cannot accidentally navigate back to a stale parent snapshot
// when looking up sibling functions; always resolve callees via the active
// *Package (e.g., dst.Func(sym)).
type Func struct {
	sym            string
	SigID          TypeID
	policy         FuncPolicy
	TargetFeatures string // Non-empty for Stage 4 FMV clones (e.g. "+avx2")
	blocks         []Block
	values         []Value
	args           []ssa.ValueID // Flat operand arena shared across all Values
	pkg            *Package
}

var _ ssa.FuncView = (*Func)(nil)

func (fn *Func) Sym() string                            { return fn.sym }
func (fn *Func) NumBlocks() int                         { return len(fn.blocks) }
func (fn *Func) NumValues() int                         { return len(fn.values) }
func (fn *Func) EntryBlock() ssa.BlockID                { return 0 }
func (fn *Func) BlockView(id ssa.BlockID) ssa.BlockView { return &fn.blocks[id] }
func (fn *Func) ValueBlock(v ssa.ValueID) ssa.BlockID   { return fn.values[v].BlockID }
func (fn *Func) NumValueArgs(v ssa.ValueID) int         { return fn.values[v].NumArgs() }
func (fn *Func) ValueArg(v ssa.ValueID, i int) ssa.ValueID {
	return fn.values[v].ArgID(i)
}
func (fn *Func) ValueMem(v ssa.ValueID) ssa.ValueID { return fn.values[v].Mem }
func (fn *Func) IsPhi(v ssa.ValueID) bool           { return fn.values[v].Op == OpPhi }

func (fn *Func) Sig() Type                   { return fn.pkg.Type(fn.SigID) }
func (fn *Func) Entry() *Block               { return &fn.blocks[0] }
func (fn *Func) Block(id ssa.BlockID) *Block { return &fn.blocks[id] }
func (fn *Func) Value(id ssa.ValueID) *Value { return &fn.values[id] }
func (fn *Func) SuppressLoopPreempt() bool   { return fn.policy&PolicyNoLoopPreempt != 0 }
func (fn *Func) SkipCrossPkgInline() bool    { return fn.policy&PolicySkipCrossInl != 0 }
func (fn *Func) IsExported() bool            { return fn.policy&PolicyExported != 0 }

// CloneInto returns an isolated deep copy of fn's CFG/SSA arenas bound explicitly
// to target package dst (typically created via src.Derive()) so intra-stage
// transformation passes (opt, coro) can rebind SigID to types that exist only in
// dst and mutate private CFG/operand arenas without ever touching frozen upstream IR.
// Panics if dst is nil or if dst is not an un-diverged descendant of fn's source Package
// (preventing silent TypeID/SymID reinterpretation across sibling branches).
func (fn *Func) CloneInto(dst *Package) *Func {
	if fn == nil {
		return nil
	}
	return fn.cloneInto(dst, fn.sym)
}

// CloneIntoAs returns an isolated deep copy of fn bound explicitly to dst under
// a new symbol name newSym (for example, an FMV clone or coroutine resume helper
// to be registered with dst.AddFunc). Panics if dst is nil, newSym is empty, or
// dst is not an un-diverged descendant of fn's source Package.
func (fn *Func) CloneIntoAs(dst *Package, newSym string) *Func {
	if fn == nil {
		return nil
	}
	if newSym == "" {
		panic("goir: Func.CloneIntoAs requires a non-empty symbol name")
	}
	return fn.cloneInto(dst, newSym)
}

func (fn *Func) cloneInto(dst *Package, sym string) *Func {
	if dst == nil {
		panic("goir: Func.CloneInto requires a non-nil target Package")
	}
	if !dst.isCompatibleDescendantOf(fn.pkg) {
		panic("goir: Func.CloneInto target Package is not an un-diverged derivative of source Package")
	}
	cp := &Func{
		sym:            sym,
		SigID:          fn.SigID,
		policy:         fn.policy,
		TargetFeatures: fn.TargetFeatures,
		blocks:         make([]Block, len(fn.blocks)),
		values:         make([]Value, len(fn.values)),
		args:           append([]ssa.ValueID(nil), fn.args...),
		pkg:            dst,
	}
	for i := range fn.blocks {
		b := &fn.blocks[i]
		cp.blocks[i] = Block{
			id:       b.id,
			preds:    append([]ssa.BlockID(nil), b.preds...),
			succs:    append([]ssa.BlockID(nil), b.succs...),
			values:   append([]ssa.ValueID(nil), b.values...),
			term:     b.term,
			termArgs: append([]ssa.ValueID(nil), b.termArgs...),
			targets:  append([]ssa.BlockID(nil), b.targets...),
			swCases:  append([]int64(nil), b.swCases...),
		}
	}
	copy(cp.values, fn.values)
	for i := range cp.values {
		cp.values[i].fn = cp
	}
	return cp
}

// DomTree, Loops, and Liveness return caller-owned snapshots; callers within a
// single stage must recompute them after mutating a cloned Func's CFG.
func (fn *Func) DomTree() *ssa.DomTree { return ssa.BuildDomTree(fn) }
func (fn *Func) Loops() []*ssa.Loop    { return fn.DomTree().Loops(fn) }
func (fn *Func) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(fn, track)
}
func (fn *Func) Verify() error { return fn.DomTree().VerifySSA(fn) }

// PkgPolicy encapsulates compiling-runtime rules (centralized in goir).
type PkgPolicy struct {
	pkgPath string
}

func (p PkgPolicy) SuppressLoopPreempt() bool {
	return p.pkgPath == "runtime" || p.pkgPath == "internal/runtime/maps" || p.pkgPath == "internal/runtime/atomic"
}

func (p PkgPolicy) SkipCrossPkgInline() bool  { return p.pkgPath == "runtime" }
func (p PkgPolicy) SeedAllFuncsInReach() bool { return p.pkgPath == "runtime" }

// Global describes a package-level variable in Layer-1 GoIR.
// Static initializer bytes are stored unexported so Derive() can share immutable
// payloads without copying while SetData allocates a fresh backing slice.
type Global struct {
	Sym     string
	TypeID  TypeID
	Storage types.StorageClass // StorageDefault | StorageTLS (//llgointernal:tls) | StorageGLS (//llgointernal:gls)
	Const   bool
	Align   int32
	data    []byte
}

func (g *Global) IsTLS() bool         { return g.Storage == types.StorageTLS }
func (g *Global) IsGLS() bool         { return g.Storage == types.StorageGLS }
func (g *Global) DataLen() int        { return len(g.data) }
func (g *Global) DataByte(i int) byte { return g.data[i] }
func (g *Global) DataCopy() []byte    { return slices.Clone(g.data) }
func (g *Global) SetData(b []byte)    { g.data = slices.Clone(b) }

// EmbedBlob represents a static //go:embed file payload.
// Payload bytes and SHA-256 digest are unexported and updated together by
// SetData during single-owner package construction or derivation (callers must
// not call SetData concurrently with readers). Once the owning Package is frozen,
// DataLen, DataByte, DataCopy, and SHA256 are strictly read-only and safe for
// concurrent reads across workers and derived packages.
type EmbedBlob struct {
	Sym       string
	Name      string
	data      []byte
	digest    [32]byte
	hasDigest bool
}

func (e *EmbedBlob) DataLen() int        { return len(e.data) }
func (e *EmbedBlob) DataByte(i int) byte { return e.data[i] }
func (e *EmbedBlob) DataCopy() []byte    { return slices.Clone(e.data) }
func (e *EmbedBlob) SHA256() [32]byte {
	if !e.hasDigest {
		return sha256.Sum256(e.data)
	}
	return e.digest
}
func (e *EmbedBlob) SetData(b []byte) {
	e.data = slices.Clone(b)
	e.digest = sha256.Sum256(e.data)
	e.hasDigest = true
}

// LocalEscape records intra-procedural parameter and closure-environment escape masks
// extracted in Stage 2 and propagated to a whole-program fixed point by Stage 3 IPA.
type LocalEscape struct {
	NoEscapeParamMask    uint64 // Bit k: param k does not locally escape
	RetAliasParamMask    uint64 // Bit k: param k only aliases into return values
	EnvFieldNoEscapeMask uint64 // Bit f: closure .env field f does not locally escape
}

// FuncSummary captures all local per-function facts needed by Stage 3 pure-metadata IPA
// (reachability, suspension, safepoints, pure-leaf classification, escape, devirt, inlining).
type FuncSummary struct {
	Sym               string
	DirectCalls       []string    // Direct static call targets
	IfaceCallSlots    []string    // Canonical interface slot keys invoked dynamically
	HasIndirectCall   bool        // Invokes an unknown function value or fn ptr (OpCallIndirect); conservatively forces MaySafepoint & MaySuspend
	LocalSuspend      bool        // Contains direct suspend site (chan/select/park/yield)
	LocalSafepoint    bool        // Contains direct GC safepoint (heap alloc, blocking C call, safepoint poll)
	HasLoop           bool        // Contains a CFG cycle (disqualifies acyclic pure-leaf elision unless preempt-free)
	IsRoot            bool        // Program entrypoint / init / exported symbol / runtime bridge
	Escape            LocalEscape // Local parameter & closure-env escape masks
	FactoryReturnType string      // Concrete type returned via interface (e.g. "*sha256.digest")
	InlineCost        int32       // Estimated instruction cost for Stage 4 cross-package inline decisions
	InlineCandidate   bool        // Small body eligible for cross-package inlining
	InlineBodyHash    [32]byte    // Canonical digest of inline candidate body (invalidates callers when edited)
}

func (f FuncSummary) IsLocallyPureLeaf() bool {
	return !f.LocalSuspend && !f.LocalSafepoint && !f.HasLoop &&
		!f.HasIndirectCall && len(f.DirectCalls) == 0 && len(f.IfaceCallSlots) == 0
}

// IfaceImpl records one concrete type boxed into an interface slot within the package
// (consumed by Stage 3 closed-world RTA and guarded WPD).
type IfaceImpl struct {
	SlotKey        string // Canonical structural interface method slot key
	ConcreteMethod string // Concrete implementing method symbol
}

// RawSummary is the frozen, cacheable L2 per-package IPA metadata produced by Stage 2.
type RawSummary struct {
	PkgPath      string
	Hash         [32]byte
	Funcs        []FuncSummary
	BoxedImpls   []IfaceImpl // Concrete types converted to interfaces in this package
	HasCCallback bool        // True if package exports C->Go callbacks (//export or cdecl/stdcall wrapper)
}

func (s *RawSummary) Func(sym string) (FuncSummary, bool) {
	for i := range s.Funcs {
		if s.Funcs[i].Sym == sym {
			return s.Funcs[i], true
		}
	}
	return FuncSummary{}, false
}

// Package is the frozen Stage 2 output (read-only during Stages 3-6).
// Functions are stored in deterministic insertion order alongside an O(1)
// symbol-to-index map so NewFunc, AddFunc, ReplaceFunc, and Func stay O(1).
type Package struct {
	PkgPath   string
	wordSize  int64 // Target Go pointer/word storage width (4 or 8; defaults to 8)
	addrSize  int64 // Target physical C address width (4 or 8, <= wordSize; defaults to wordSize)
	parent    *Package
	baseTypes int
	baseSyms  int
	types     []typeRecord
	symbols   []string
	Globals   []Global
	funcs     []*Func
	funcIndex map[string]int
	InitSyms  []SymID
	Embeds    []EmbedBlob
	Summary   *RawSummary // Frozen L2 IPA metadata (cached on disk for Early Cutoff)
}

// NewPackage creates a root Package configured with the target's Go word width
// (goWordSize: 4 or 8) and physical C address width (physAddrSize: 4 or 8, <= goWordSize).
func NewPackage(pkgPath string, goWordSize, physAddrSize int64) *Package {
	if goWordSize != 4 && goWordSize != 8 {
		panic("goir: unsupported Go word size (expected 4 or 8)")
	}
	if physAddrSize != 4 && physAddrSize != 8 || physAddrSize > goWordSize {
		panic("goir: unsupported physical address size")
	}
	return &Package{
		PkgPath:  pkgPath,
		wordSize: goWordSize,
		addrSize: physAddrSize,
	}
}

func (p *Package) layoutWidths() (wordSize, addrSize int64) {
	ws := p.wordSize
	if ws == 0 {
		ws = 8
	}
	as := p.addrSize
	if as == 0 {
		as = ws
	}
	return ws, as
}

func (p *Package) WordSize() int64 {
	ws, _ := p.layoutWidths()
	return ws
}

func (p *Package) AddrSize() int64 {
	_, as := p.layoutWidths()
	return as
}

func (p *Package) NumTypes() int              { return len(p.types) }
func (p *Package) validTypeID(id TypeID) bool { return uint64(id) < uint64(len(p.types)) }
func (p *Package) Type(id TypeID) Type        { return Type{rec: &p.types[id], pkg: p} }
func (p *Package) Symbol(id SymID) string     { return p.symbols[id] }
func (p *Package) Policy() PkgPolicy          { return PkgPolicy{pkgPath: p.PkgPath} }
func (p *Package) NumFuncs() int              { return len(p.funcs) }
func (p *Package) FuncAt(i int) *Func         { return p.funcs[i] }
func (p *Package) OwnsFunc(fn *Func) bool     { return p != nil && fn != nil && fn.pkg == p }

// isCompatibleDescendantOf reports whether p is anc itself or a lineage descendant
// whose TypeID [0, len(anc.types)) and SymID [0, len(anc.symbols)) prefixes are
// guaranteed identical to anc (no sibling branch divergence and no post-fork growth
// of anc).
func (p *Package) isCompatibleDescendantOf(anc *Package) bool {
	if p == nil || anc == nil {
		return false
	}
	pWS, pAS := p.layoutWidths()
	aWS, aAS := anc.layoutWidths()
	if pWS != aWS || pAS != aAS {
		return false
	}
	minTypes := len(p.types)
	minSyms := len(p.symbols)
	for cur := p; cur != nil; cur = cur.parent {
		if cur == anc {
			return len(anc.types) <= minTypes && len(anc.symbols) <= minSyms
		}
		if cur.baseTypes < minTypes {
			minTypes = cur.baseTypes
		}
		if cur.baseSyms < minSyms {
			minSyms = cur.baseSyms
		}
	}
	return false
}

// Derive creates a new mutable output Package for Stage 4/5 transformations
// preserving all unmodified functions from p (zero-clone retention) alongside
// isolated copies of p's type, symbol, function-index, global, and embed tables
// so appending new types or replacing individual functions via ReplaceFunc never
// mutates p.
func (p *Package) Derive() *Package {
	if p == nil {
		return &Package{}
	}
	ws, as := p.layoutWidths()
	return &Package{
		PkgPath:   p.PkgPath,
		wordSize:  ws,
		addrSize:  as,
		parent:    p,
		baseTypes: len(p.types),
		baseSyms:  len(p.symbols),
		types:     slices.Clone(p.types),
		symbols:   slices.Clone(p.symbols),
		Globals:   slices.Clone(p.Globals),
		funcs:     slices.Clone(p.funcs),
		funcIndex: maps.Clone(p.funcIndex),
		InitSyms:  slices.Clone(p.InitSyms),
		Embeds:    slices.Clone(p.Embeds),
		Summary:   p.Summary,
	}
}

// AddBasicType appends a primitive Go-semantic type entry to p, populating exact
// target Size, Align, and GC HasPointers metadata from kind and p's target layout.
func (p *Package) AddBasicType(kind TypeKind) TypeID {
	ws, _ := p.layoutWidths()
	var size, align int64
	var hasPtrs bool
	switch kind {
	case TypeVoid:
		size, align = 0, 1
	case TypeBool, TypeInt8, TypeUint8:
		size, align = 1, 1
	case TypeInt16, TypeUint16:
		size, align = 2, 2
	case TypeInt32, TypeUint32, TypeFloat32:
		size, align = 4, 4
	case TypeInt64, TypeUint64, TypeFloat64:
		size, align = 8, ws
	case TypeComplex64:
		size, align = 8, 4
	case TypeComplex128:
		size, align = 16, ws
	case TypeInt, TypeUint, TypeUintptr:
		size, align = ws, ws
	case TypeUnsafePtr:
		size, align, hasPtrs = ws, ws, true
	case TypeString:
		size, align, hasPtrs = 2*ws, ws, true
	default:
		panic("goir: AddBasicType accepts only basic primitive TypeKinds")
	}
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:      id,
		kind:    kind,
		size:    size,
		align:   align,
		hasPtrs: hasPtrs,
	})
	return id
}

// AddFuncType appends a new TypeFunc signature entry exclusively to p (copying
// params and results slices and filling target-accurate Size, Align, and GC
// HasPointers from CallConv and p's target layout: Go func values are {fn, env}
// pairs of size 2*WordSize with a GC-traced env pointer; native cdecl/stdcall
// callbacks are pointer-free bare physical function pointers of size AddrSize).
func (p *Package) AddFuncType(params, results []TypeID, cc directive.CallConv, variadic bool) TypeID {
	for _, pid := range params {
		if !p.validTypeID(pid) {
			panic("goir: AddFuncType parameter TypeID out of range")
		}
	}
	for _, rid := range results {
		if !p.validTypeID(rid) {
			panic("goir: AddFuncType result TypeID out of range")
		}
	}
	ws, as := p.layoutWidths()
	var size, align int64
	var hasPtrs bool
	switch cc {
	case directive.CallConvGo:
		size, align, hasPtrs = 2*ws, ws, true
	case directive.CallConvCdecl, directive.CallConvStdcall:
		size, align, hasPtrs = as, as, false
	default:
		panic("goir: unsupported CallConv in AddFuncType")
	}
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:       id,
		kind:     TypeFunc,
		size:     size,
		align:    align,
		callConv: cc,
		variadic: variadic,
		hasPtrs:  hasPtrs,
		params:   slices.Clone(params),
		results:  slices.Clone(results),
	})
	return id
}

// NewFunc creates a new empty Func bound to p and appends it to p in O(1).
func (p *Package) NewFunc(sym string, sigID TypeID) *Func {
	if sym == "" {
		panic("goir: NewFunc requires a non-empty symbol name")
	}
	if !p.validTypeID(sigID) || p.types[sigID].kind != TypeFunc {
		panic("goir: NewFunc requires a valid TypeFunc SigID in target Package")
	}
	fn := &Func{sym: sym, SigID: sigID, pkg: p}
	p.AddFunc(fn)
	return fn
}

// AddFunc appends a brand-new function bound to p (such as a synthesized wrapper
// or coroutine resume helper) in O(1). To substitute an existing function cloned
// from a parent package, use ReplaceFunc instead. Panics on nil/unbound fn,
// empty symbol, or duplicate Sym.
func (p *Package) AddFunc(fn *Func) {
	if fn == nil {
		panic("goir: AddFunc requires a non-nil Func")
	}
	if fn.sym == "" {
		panic("goir: AddFunc requires a non-empty Func symbol")
	}
	if fn.pkg != p {
		panic("goir: Func must be bound to target Package via CloneInto before AddFunc")
	}
	if p.funcIndex == nil {
		p.funcIndex = make(map[string]int)
	}
	if _, exists := p.funcIndex[fn.sym]; exists {
		panic("goir: duplicate Func symbol in AddFunc (use ReplaceFunc to substitute an existing function)")
	}
	p.funcIndex[fn.sym] = len(p.funcs)
	p.funcs = append(p.funcs, fn)
}

// ReplaceFunc substitutes the existing function with matching Sym in p in O(1)
// while preserving deterministic iteration order, leaving all other retained
// functions and the parent package untouched. Panics if fn is nil, not bound to
// p, or if no function with fn.Sym() exists in p.
func (p *Package) ReplaceFunc(fn *Func) {
	if fn == nil {
		panic("goir: ReplaceFunc requires a non-nil Func")
	}
	if fn.pkg != p {
		panic("goir: Func must be bound to target Package via CloneInto before ReplaceFunc")
	}
	idx, ok := p.funcIndex[fn.sym]
	if !ok {
		panic("goir: ReplaceFunc symbol not found in Package")
	}
	p.funcs[idx] = fn
}

// RenameFunc renames a registered function owned by p in O(1) while preserving
// its deterministic FuncAt slot and keeping the symbol index and uniqueness
// invariant intact. Panics if fn is nil, newSym is empty, fn is not owned by p
// (e.g., a retained unmodified parent function that has not been cloned into p),
// fn is not registered in p, or newSym already exists in p.
func (p *Package) RenameFunc(fn *Func, newSym string) {
	if fn == nil {
		panic("goir: RenameFunc requires a non-nil Func")
	}
	if newSym == "" {
		panic("goir: RenameFunc requires a non-empty symbol name")
	}
	if fn.pkg != p {
		panic("goir: Func must be owned by target Package (clone via CloneInto first) before RenameFunc")
	}
	idx, ok := p.funcIndex[fn.sym]
	if !ok || p.funcs[idx] != fn {
		panic("goir: RenameFunc target Func is not registered in Package")
	}
	if newSym == fn.sym {
		return
	}
	if _, exists := p.funcIndex[newSym]; exists {
		panic("goir: duplicate Func symbol in RenameFunc")
	}
	delete(p.funcIndex, fn.sym)
	fn.sym = newSym
	p.funcIndex[newSym] = idx
}

func (p *Package) Func(sym string) *Func {
	if p == nil || p.funcIndex == nil {
		return nil
	}
	idx, ok := p.funcIndex[sym]
	if !ok {
		return nil
	}
	return p.funcs[idx]
}

func (p *Package) Verify() error {
	for _, fn := range p.funcs {
		if err := fn.Verify(); err != nil {
			return err
		}
	}
	return nil
}
