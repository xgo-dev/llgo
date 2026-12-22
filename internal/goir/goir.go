// Package goir defines Layer 1 (Go-semantic SSA IR) consumed across Stages 2-5.
// All types, blocks, values, and operands live in flat arenas for cache locality
// and low GC pointer density, while exposing object-oriented handles and methods.
package goir

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"go/token"
	"maps"
	"math"
	"slices"
	"sync/atomic"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/types"
)

type TypeID uint32
type SymID uint32

// TypeKind enumerates Go-semantic types preserved through Stages 2-5.
type TypeKind uint8

const (
	TypeVoid  TypeKind = iota
	TypeMem            // Abstract SSA memory-state token (never valid as a Go data value)
	TypeTuple          // SSA-only multi-value result tuple (e.g. (T, TypeMem) from value-returning OpCall)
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
	PkgPath  string // Declaring package path for unexported fields (defaults to Package.PkgPath())
	TypeID   TypeID
	Offset   int64 // Target-accurate byte offset (honors Go ABI and structs.HostLayout)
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
	incomplete bool               // True between DeclareNamedType and Complete*Type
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
	tupleElems []TypeID
}

// Type is an immutable, read-only value handle to one Go-semantic type entry
// inside a goir.Package, addressed by (pkg, TypeID) so saved handles never go
// stale when the package's type arena reallocates (for example between
// DeclareNamedType and CompleteFuncType). Because callers receive a value handle
// rather than a writable pointer into the type arena, neither field writes nor
// whole-struct assignment (*t = *other) can ever mutate a package's type table.
type Type struct {
	pkg *Package
	id  TypeID
}

func (t Type) rec() *typeRecord             { return &t.pkg.types[t.id] }
func (t Type) Valid() bool                  { return t.pkg != nil && t.pkg.validTypeID(t.id) }
func (t Type) ID() TypeID                   { return t.id }
func (t Type) Kind() TypeKind               { return t.rec().kind }
func (t Type) Name() string                 { return t.rec().name }
func (t Type) Size() int64                  { return t.rec().size }
func (t Type) Align() int64                 { return t.rec().align }
func (t Type) ArrayLen() int64              { return t.rec().arrayLen }
func (t Type) ChanDir() uint8               { return t.rec().chanDir }
func (t Type) HasHostLayout() bool          { return t.rec().hostLayout }
func (t Type) CallConv() directive.CallConv { return t.rec().callConv }
func (t Type) IsNativeFunc() bool           { return t.rec().kind == TypeFunc && t.rec().callConv.IsNative() }
func (t Type) IsVariadic() bool             { return t.rec().variadic }
func (t Type) HasPointers() bool            { return t.rec().hasPtrs }
func (t Type) IsEmptyInterface() bool {
	return t.rec().kind == TypeInterface && len(t.rec().methods) == 0
}
func (t Type) IsMem() bool             { return t.Valid() && t.rec().kind == TypeMem }
func (t Type) IsTuple() bool           { return t.Valid() && t.rec().kind == TypeTuple }
func (t Type) IsComplete() bool        { return t.Valid() && !t.rec().incomplete }
func (t Type) Equal(other Type) bool   { return typesMatch(t, other) }
func (t Type) Elem() Type              { return t.pkg.Type(t.rec().elemID) }
func (t Type) Key() Type               { return t.pkg.Type(t.rec().keyID) }
func (t Type) NumFields() int          { return len(t.rec().fields) }
func (t Type) Field(i int) FieldDesc   { return t.rec().fields[i] }
func (t Type) FieldType(i int) Type    { return t.pkg.Type(t.rec().fields[i].TypeID) }
func (t Type) NumMethods() int         { return len(t.rec().methods) }
func (t Type) Method(i int) MethodDesc { return t.rec().methods[i] }
func (t Type) MethodSig(i int) Type    { return t.pkg.Type(t.rec().methods[i].SigID) }
func (t Type) NumParams() int          { return len(t.rec().params) }
func (t Type) ParamID(i int) TypeID    { return t.rec().params[i] }
func (t Type) Param(i int) Type        { return t.pkg.Type(t.rec().params[i]) }
func (t Type) NumResults() int         { return len(t.rec().results) }
func (t Type) ResultID(i int) TypeID   { return t.rec().results[i] }
func (t Type) Result(i int) Type       { return t.pkg.Type(t.rec().results[i]) }
func (t Type) NumTupleElems() int      { return len(t.rec().tupleElems) }
func (t Type) TupleElemID(i int) TypeID {
	return t.rec().tupleElems[i]
}
func (t Type) TupleElem(i int) Type { return t.pkg.Type(t.rec().tupleElems[i]) }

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

type valueData struct {
	id      ssa.ValueID
	blockID ssa.BlockID
	op      Op
	typeID  TypeID
	mem     ssa.ValueID // Explicit incoming memory token (NoValue for pure ops)
	argOff  uint32
	argLen  uint16
	flags   ValueFlags
	auxInt  int64
	auxSym  SymID
	auxType TypeID
	pos     token.Pos
}

// Value is an immutable, read-only value handle to one arena-allocated SSA
// instruction inside a Func. Because callers receive a value handle wrapping an
// unexported arena record rather than a writable pointer into the value arena,
// neither field writes nor whole-struct assignment can mutate registered IR.
type Value struct {
	rec *valueData
	fn  *funcData
}

func (v Value) Valid() bool          { return v.rec != nil && v.fn != nil }
func (v Value) ID() ssa.ValueID      { return v.rec.id }
func (v Value) BlockID() ssa.BlockID { return v.rec.blockID }
func (v Value) Op() Op               { return v.rec.op }
func (v Value) TypeID() TypeID       { return v.rec.typeID }
func (v Value) Type() Type           { return v.fn.pkg.Type(v.rec.typeID) }
func (v Value) Mem() ssa.ValueID     { return v.rec.mem }
func (v Value) NumArgs() int         { return int(v.rec.argLen) }
func (v Value) ArgID(i int) ssa.ValueID {
	return v.fn.args[v.rec.argOff : v.rec.argOff+uint32(v.rec.argLen)][i]
}
func (v Value) Arg(i int) Value           { return Value{rec: &v.fn.values[v.ArgID(i)], fn: v.fn} }
func (v Value) HasFlag(f ValueFlags) bool { return v.rec.flags&f != 0 }
func (v Value) AuxInt() int64             { return v.rec.auxInt }
func (v Value) AuxSym() SymID             { return v.rec.auxSym }
func (v Value) AuxType() TypeID           { return v.rec.auxType }
func (v Value) Pos() token.Pos            { return v.rec.pos }
func (v Value) IsPure() bool              { return v.rec.mem == ssa.NoValue }
func (v Value) IsMemToken() bool          { return v.Valid() && v.Type().IsMem() }
func (v Value) IsNoScan() bool            { return v.HasFlag(FlagNoScan) }
func (v Value) IsInBounds() bool          { return v.HasFlag(FlagInBounds) }
func (v Value) IsNonNil() bool            { return v.HasFlag(FlagNonNil) }
func (v Value) UsesDStack() bool          { return v.HasFlag(FlagDStack) }
func (v Value) SymName() string           { return v.fn.pkg.Symbol(v.rec.auxSym) }

type edgeKey struct {
	from ssa.BlockID
	slot uint32
}

type blockData struct {
	id        ssa.BlockID
	preds     []ssa.BlockID
	predEdges []edgeKey // Parallel to preds: distinguishes multiple switch/condbr edges from same predecessor
	succs     []ssa.BlockID
	values    []ssa.ValueID
	term      TermKind
	termArgs  []ssa.ValueID
	targets   []ssa.BlockID
	swCases   []int64
}

// Block is an immutable, read-only value handle to one basic block in a Func.
type Block struct {
	rec *blockData
}

var _ ssa.BlockView = Block{}

func (b Block) Valid() bool               { return b.rec != nil }
func (b Block) BlockID() ssa.BlockID      { return b.rec.id }
func (b Block) NumPreds() int             { return len(b.rec.preds) }
func (b Block) Pred(i int) ssa.BlockID    { return b.rec.preds[i] }
func (b Block) NumSuccs() int             { return len(b.rec.succs) }
func (b Block) Succ(i int) ssa.BlockID    { return b.rec.succs[i] }
func (b Block) NumValues() int            { return len(b.rec.values) }
func (b Block) ValueID(i int) ssa.ValueID { return b.rec.values[i] }
func (b Block) Term() TermKind            { return b.rec.term }
func (b Block) NumTermArgs() int          { return len(b.rec.termArgs) }
func (b Block) TermArg(i int) ssa.ValueID { return b.rec.termArgs[i] }
func (b Block) NumTargets() int           { return len(b.rec.targets) }
func (b Block) Target(i int) ssa.BlockID  { return b.rec.targets[i] }
func (b Block) NumSwitchCases() int       { return len(b.rec.swCases) }
func (b Block) SwitchCase(i int) int64    { return b.rec.swCases[i] }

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

type funcData struct {
	sym            string
	sigID          TypeID
	policy         FuncPolicy
	targetFeatures string // Non-empty for Stage 4 FMV clones (e.g. "+avx2")
	blocks         []blockData
	values         []valueData
	args           []ssa.ValueID // Flat operand arena shared across all Values
	pkg            *Package
	committed      bool   // Stored on shared record so copying FuncBuilder (alias := *fb) cannot bypass commit sealing
	cfgGen         uint64 // Incremented on ResetCFG so stale FuncView/BlockView handles cannot silently read new blocks
}

// Func is an immutable, read-only value handle to one Go-semantic SSA function
// registered in a Package.
//
// Immutability & Snapshot Invariants:
//   - Returning a value handle over an unexported funcData record prevents both
//     field edits and whole-struct overwrite (*fn = *other) from mutating a
//     Package's registered function table or symbol index.
//   - Registered function symbols are strictly immutable (in-place renaming is
//     disallowed so existing OpCall / SymID references never go stale or rebind
//     to a recycled symbol).
//   - Unmodified functions retained across Package.Derive() resolve their own
//     Sig() and Value.Type() against their frozen origin package's identical
//     prefix; Func intentionally omits Pkg() so cross-function symbol lookups
//     always go through the active snapshot *Package (e.g., dst.Func(sym)).
//   - Passes that transform a function obtain a single-owner *FuncBuilder via
//     fn.CloneInto(dst) or fn.CloneVariantInto(dst, newSym, opts) and commit it
//     via dst.ReplaceFunc(fb) or dst.AddFunc(fb).
type Func struct {
	rec *funcData
}

var _ ssa.FuncView = Func{}

func (fn Func) Valid() bool                            { return fn.rec != nil }
func (fn Func) IsDecl() bool                           { return fn.rec != nil && len(fn.rec.blocks) == 0 }
func (fn Func) IsDefined() bool                        { return fn.rec != nil && len(fn.rec.blocks) > 0 }
func (fn Func) Sym() string                            { return fn.rec.sym }
func (fn Func) SigID() TypeID                          { return fn.rec.sigID }
func (fn Func) Sig() Type                              { return fn.rec.pkg.Type(fn.rec.sigID) }
func (fn Func) Policy() FuncPolicy                     { return fn.rec.policy }
func (fn Func) TargetFeatures() string                 { return fn.rec.targetFeatures }
func (fn Func) NumBlocks() int                         { return len(fn.rec.blocks) }
func (fn Func) NumValues() int                         { return len(fn.rec.values) }
func (fn Func) EntryBlock() ssa.BlockID                { return 0 }
func (fn Func) BlockView(id ssa.BlockID) ssa.BlockView { return Block{rec: &fn.rec.blocks[id]} }
func (fn Func) ValueBlock(v ssa.ValueID) ssa.BlockID   { return fn.rec.values[v].blockID }
func (fn Func) NumValueArgs(v ssa.ValueID) int         { return int(fn.rec.values[v].argLen) }
func (fn Func) ValueArg(v ssa.ValueID, i int) ssa.ValueID {
	val := &fn.rec.values[v]
	return fn.rec.args[val.argOff : val.argOff+uint32(val.argLen)][i]
}
func (fn Func) ValueMem(v ssa.ValueID) ssa.ValueID { return fn.rec.values[v].mem }
func (fn Func) IsPhi(v ssa.ValueID) bool           { return fn.rec.values[v].op == OpPhi }

func (fn Func) Entry() Block               { return Block{rec: &fn.rec.blocks[0]} }
func (fn Func) Block(id ssa.BlockID) Block { return Block{rec: &fn.rec.blocks[id]} }
func (fn Func) Value(id ssa.ValueID) Value { return Value{rec: &fn.rec.values[id], fn: fn.rec} }
func (fn Func) IsNoInline() bool           { return fn.rec.policy&PolicyNoInline != 0 }
func (fn Func) SuppressLoopPreempt() bool  { return fn.rec.policy&PolicyNoLoopPreempt != 0 }
func (fn Func) SkipCrossPkgInline() bool   { return fn.rec.policy&PolicySkipCrossInl != 0 }
func (fn Func) IsExported() bool           { return fn.rec.policy&PolicyExported != 0 }

// CloneVariantOpts configures policy and CPU-feature attributes when creating an
// internal sibling variant via Func.CloneVariantInto (such as an FMV CPU-feature
// specialization or a stackless coroutine resume helper).
// By default KeepExported is false so internal variants strip PolicyExported
// even when cloned from an exported entry point.
type CloneVariantOpts struct {
	SetPolicy      FuncPolicy // Policy flags to enable (e.g., PolicyNoInline for FMV variants)
	ClearPolicy    FuncPolicy // Additional policy flags to clear
	TargetFeatures string     // CPU target features (e.g., "+avx2", "+avx512")
	KeepExported   bool       // Retain PolicyExported from source (default false for internal variants)
}

// SwitchCase pairs one integer switch key with its target block.
type SwitchCase struct {
	Value  int64
	Target ssa.BlockID
}

// PhiIncoming supplies the incoming SSA value for one existing Phi in a target
// block when a terminator update introduces a NEW incoming edge into that block.
type PhiIncoming struct {
	Phi   ssa.ValueID
	Value ssa.ValueID
}

// TermSpec describes a complete, atomic block terminator replacement (kind,
// operands, targets, switch cases, and Phi inputs for any newly added incoming
// edges into blocks that already contain Phis).
type TermSpec struct {
	Kind        TermKind
	Args        []ssa.ValueID
	Targets     []ssa.BlockID
	Cases       []int64
	NewEdgePhis map[int][]PhiIncoming
}

// Br constructs an unconditional branch terminator to target.
func Br(target ssa.BlockID, newPhis ...PhiIncoming) TermSpec {
	ts := TermSpec{Kind: TermBr, Targets: []ssa.BlockID{target}}
	if len(newPhis) > 0 {
		ts.NewEdgePhis = map[int][]PhiIncoming{0: slices.Clone(newPhis)}
	}
	return ts
}

// CondBr constructs a conditional branch terminator testing bool cond.
func CondBr(cond ssa.ValueID, trueTarget, falseTarget ssa.BlockID) TermSpec {
	return TermSpec{
		Kind:    TermCondBr,
		Args:    []ssa.ValueID{cond},
		Targets: []ssa.BlockID{trueTarget, falseTarget},
	}
}

// Switch constructs an integer multi-way switch terminator with defaultTarget
// at outgoing edge 0 and each SwitchCase at outgoing edge 1..len(cases).
func Switch(tag ssa.ValueID, defaultTarget ssa.BlockID, cases ...SwitchCase) TermSpec {
	targets := make([]ssa.BlockID, 1+len(cases))
	vals := make([]int64, len(cases))
	targets[0] = defaultTarget
	for i, c := range cases {
		vals[i] = c.Value
		targets[i+1] = c.Target
	}
	return TermSpec{
		Kind:    TermSwitch,
		Args:    []ssa.ValueID{tag},
		Targets: targets,
		Cases:   vals,
	}
}

// Ret constructs a return terminator carrying the function's return values.
func Ret(results ...ssa.ValueID) TermSpec {
	return TermSpec{Kind: TermRet, Args: slices.Clone(results)}
}

// PanicTerm constructs a panic terminator carrying the panic payload value.
func PanicTerm(val ssa.ValueID) TermSpec {
	return TermSpec{Kind: TermPanic, Args: []ssa.ValueID{val}}
}

// UnreachableTerm constructs an unreachable terminator.
func UnreachableTerm() TermSpec {
	return TermSpec{Kind: TermUnreachable}
}

// WithEdgePhis attaches incoming Phi values for newly added outgoing edge edgeIdx.
func (ts TermSpec) WithEdgePhis(edgeIdx int, phis ...PhiIncoming) TermSpec {
	cp := ts
	if ts.NewEdgePhis != nil {
		cp.NewEdgePhis = maps.Clone(ts.NewEdgePhis)
	} else {
		cp.NewEdgePhis = make(map[int][]PhiIncoming)
	}
	cp.NewEdgePhis[edgeIdx] = slices.Clone(phis)
	return cp
}

// FuncBuilder is a single-owner mutable function builder used during Stage 2
// construction or Stage 4/5 transformation passes prior to committing into a
// mutable Package via AddFunc or ReplaceFunc. Commit state lives inside the
// shared funcData record so even copying the struct (alias := *fb) cannot
// mutate or re-commit a function after AddFunc or ReplaceFunc seals it.
type FuncBuilder struct {
	rec *funcData
}

func requireOpenRecord(rec *funcData) {
	if rec == nil {
		panic("goir: nil FuncBuilder")
	}
	if rec.committed {
		panic("goir: FuncBuilder already committed to Package")
	}
	rec.pkg.requireMutable()
}

func (fb *FuncBuilder) requireOpen() {
	if fb == nil {
		panic("goir: nil FuncBuilder")
	}
	requireOpenRecord(fb.rec)
}

func (fb *FuncBuilder) validValueID(id ssa.ValueID) bool {
	return id != ssa.NoValue && uint64(id) < uint64(len(fb.rec.values))
}

func (fb *FuncBuilder) valueType(id ssa.ValueID) Type {
	return fb.rec.pkg.Type(fb.rec.values[id].typeID)
}

func (fb *FuncBuilder) isMemValue(id ssa.ValueID) bool {
	return fb.validValueID(id) && fb.valueType(id).IsMem()
}

func (fb *FuncBuilder) ensureValueZero() {
	if len(fb.rec.values) == 0 {
		// Reserve ValueID 0 as ssa.NoValue / OpInvalid.
		fb.rec.values = append(fb.rec.values, valueData{id: ssa.NoValue, op: OpInvalid})
	}
}

func (fb *FuncBuilder) Sym() string            { return fb.rec.sym }
func (fb *FuncBuilder) SigID() TypeID          { return fb.rec.sigID }
func (fb *FuncBuilder) Sig() Type              { return fb.rec.pkg.Type(fb.rec.sigID) }
func (fb *FuncBuilder) Policy() FuncPolicy     { return fb.rec.policy }
func (fb *FuncBuilder) TargetFeatures() string { return fb.rec.targetFeatures }
func (fb *FuncBuilder) NumBlocks() int         { return len(fb.rec.blocks) }
func (fb *FuncBuilder) NumValues() int         { return len(fb.rec.values) }

func (fb *FuncBuilder) SetSigID(id TypeID) {
	fb.requireOpen()
	if !fb.rec.pkg.validTypeID(id) || fb.rec.pkg.types[id].kind != TypeFunc || fb.rec.pkg.types[id].incomplete {
		panic("goir: FuncBuilder.SetSigID requires a valid complete TypeFunc TypeID in target Package")
	}
	fb.rec.sigID = id
}

func (fb *FuncBuilder) SetPolicy(policy FuncPolicy) {
	fb.requireOpen()
	fb.rec.policy = policy
}

func (fb *FuncBuilder) AddPolicy(flags FuncPolicy) {
	fb.requireOpen()
	fb.rec.policy |= flags
}

func (fb *FuncBuilder) ClearPolicy(flags FuncPolicy) {
	fb.requireOpen()
	fb.rec.policy &^= flags
}

func (fb *FuncBuilder) SetTargetFeatures(features string) {
	fb.requireOpen()
	fb.rec.targetFeatures = features
}

// ResetCFG clears all blocks, values, and operand arenas on an open builder and
// increments cfgGen so all previously captured FuncView/BlockView handles are
// invalidated rather than silently reading newly allocated blocks.
func (fb *FuncBuilder) ResetCFG() {
	fb.requireOpen()
	fb.rec.cfgGen++
	fb.rec.blocks = nil
	fb.rec.values = nil
	fb.rec.args = nil
}

// AddBlock appends a new basic block to fb and returns its BlockID.
func (fb *FuncBuilder) AddBlock() ssa.BlockID {
	fb.requireOpen()
	id := ssa.BlockID(len(fb.rec.blocks))
	fb.rec.blocks = append(fb.rec.blocks, blockData{id: id})
	return id
}

// InitMem returns (creating if needed) the unique OpInitMem memory-state token
// at the start of entry block 0 with dedicated kind TypeMem.
func (fb *FuncBuilder) InitMem() ssa.ValueID {
	fb.requireOpen()
	if len(fb.rec.blocks) == 0 {
		panic("goir: FuncBuilder.InitMem requires entry block 0 (call AddBlock first)")
	}
	for _, vid := range fb.rec.blocks[0].values {
		if fb.rec.values[vid].op == OpInitMem {
			return vid
		}
	}
	fb.ensureValueZero()
	memTID := fb.rec.pkg.MemType()
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: 0,
		op:      OpInitMem,
		typeID:  memTID,
		mem:     ssa.NoValue,
	})
	// Place OpInitMem at index 0 of entry block so it dominates all instructions.
	fb.rec.blocks[0].values = slices.Insert(fb.rec.blocks[0].values, 0, vid)
	return vid
}

// Param returns (creating if needed) the unique OpParam SSA value for signature
// parameter position idx in entry block 0, deriving its exact TypeID from
// fb.Sig(). Panics if entry block 0 does not exist or idx is out of range of
// fb.Sig().NumParams().
func (fb *FuncBuilder) Param(idx int) ssa.ValueID {
	fb.requireOpen()
	if len(fb.rec.blocks) == 0 {
		panic("goir: FuncBuilder.Param requires entry block 0 (call AddBlock first)")
	}
	sig := fb.Sig()
	if idx < 0 || idx >= sig.NumParams() {
		panic("goir: FuncBuilder.Param index out of range of function signature")
	}
	wantTID := sig.ParamID(idx)
	for _, vid := range fb.rec.blocks[0].values {
		vd := &fb.rec.values[vid]
		if vd.op == OpParam && vd.auxInt == int64(idx) {
			if vd.typeID != wantTID {
				panic("goir: existing OpParam type mismatches updated signature (call ResetCFG first)")
			}
			return vid
		}
	}
	fb.ensureValueZero()
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: 0,
		op:      OpParam,
		typeID:  wantTID,
		mem:     ssa.NoValue,
		auxInt:  int64(idx),
	})
	// Insert right after OpInitMem and existing OpParam values in entry block 0
	// so Param(idx) dominates every non-param instruction in entry block 0.
	insertAt := 0
	for insertAt < len(fb.rec.blocks[0].values) {
		op := fb.rec.values[fb.rec.blocks[0].values[insertAt]].op
		if op == OpInitMem || op == OpParam {
			insertAt++
		} else {
			break
		}
	}
	fb.rec.blocks[0].values = slices.Insert(fb.rec.blocks[0].values, insertAt, vid)
	return vid
}

func isIntKind(k TypeKind) bool {
	switch k {
	case TypeInt8, TypeInt16, TypeInt32, TypeInt64, TypeInt,
		TypeUint8, TypeUint16, TypeUint32, TypeUint64, TypeUint, TypeUintptr:
		return true
	}
	return false
}

func isNillableKind(k TypeKind) bool {
	switch k {
	case TypeUnsafePtr, TypePointer, TypeSlice, TypeMap, TypeChan, TypeInterface, TypeFunc:
		return true
	}
	return false
}

// AddConstInt appends an OpConstInt value of integer/bool typeID in block blk.
func (fb *FuncBuilder) AddConstInt(blk ssa.BlockID, typeID TypeID, val int64) ssa.ValueID {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.AddConstInt BlockID out of range")
	}
	if !fb.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddConstInt TypeID out of range")
	}
	k := fb.rec.pkg.types[typeID].kind
	if k != TypeBool && !isIntKind(k) {
		panic("goir: FuncBuilder.AddConstInt requires bool or integer TypeKind")
	}
	fb.ensureValueZero()
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpConstInt,
		typeID:  typeID,
		mem:     ssa.NoValue,
		auxInt:  val,
	})
	fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, vid)
	return vid
}

// AddConstNil appends a typed OpConstNil value of nillable typeID in block blk.
func (fb *FuncBuilder) AddConstNil(blk ssa.BlockID, typeID TypeID) ssa.ValueID {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.AddConstNil BlockID out of range")
	}
	if !fb.rec.pkg.validTypeID(typeID) || !isNillableKind(fb.rec.pkg.types[typeID].kind) {
		panic("goir: FuncBuilder.AddConstNil requires a nillable TypeID")
	}
	fb.ensureValueZero()
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpConstNil,
		typeID:  typeID,
		mem:     ssa.NoValue,
	})
	fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, vid)
	return vid
}

// AddConstString appends an OpConstString value of TypeString in block blk.
func (fb *FuncBuilder) AddConstString(blk ssa.BlockID, strType TypeID, s string) ssa.ValueID {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.AddConstString BlockID out of range")
	}
	if !fb.rec.pkg.validTypeID(strType) || fb.rec.pkg.types[strType].kind != TypeString {
		panic("goir: FuncBuilder.AddConstString requires TypeString")
	}
	symID := fb.rec.pkg.AddSymbol(s)
	fb.ensureValueZero()
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpConstString,
		typeID:  strType,
		mem:     ssa.NoValue,
		auxSym:  symID,
	})
	fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, vid)
	return vid
}

func isNonDataKind(k TypeKind) bool {
	return k == TypeVoid || k == TypeMem || k == TypeTuple
}

// AddUndef appends an OpUndef value of any complete Go data typeID in block blk.
func (fb *FuncBuilder) AddUndef(blk ssa.BlockID, typeID TypeID) ssa.ValueID {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.AddUndef BlockID out of range")
	}
	if !fb.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddUndef TypeID out of range")
	}
	rec := &fb.rec.pkg.types[typeID]
	if rec.incomplete || isNonDataKind(rec.kind) {
		panic("goir: FuncBuilder.AddUndef requires a complete Go data TypeID")
	}
	fb.ensureValueZero()
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpUndef,
		typeID:  typeID,
		mem:     ssa.NoValue,
	})
	fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, vid)
	return vid
}

// AddPhi inserts an OpPhi node into block blk's Phi prefix with one incoming
// operand per current predecessor edge of blk (in blk.preds order).
func (fb *FuncBuilder) AddPhi(blk ssa.BlockID, typeID TypeID, args ...ssa.ValueID) ssa.ValueID {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.AddPhi BlockID out of range")
	}
	if !fb.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddPhi TypeID out of range")
	}
	if fb.rec.pkg.types[typeID].incomplete || fb.rec.pkg.types[typeID].kind == TypeVoid || fb.rec.pkg.types[typeID].kind == TypeTuple {
		panic("goir: FuncBuilder.AddPhi requires a complete non-void, non-tuple TypeID (Go data type or TypeMem)")
	}
	nPreds := len(fb.rec.blocks[blk].preds)
	if nPreds == 0 {
		panic("goir: FuncBuilder.AddPhi requires a block with at least one predecessor")
	}
	if len(args) != nPreds {
		panic("goir: FuncBuilder.AddPhi arg count must equal block predecessor count")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: FuncBuilder.AddPhi operand count exceeds uint16 limit (65535)")
	}
	if uint64(len(fb.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: FuncBuilder.AddPhi operand arena exceeds uint32 capacity")
	}
	wantT := fb.rec.pkg.Type(typeID)
	for _, arg := range args {
		if !fb.validValueID(arg) {
			panic("goir: FuncBuilder.AddPhi argument ValueID out of range")
		}
		if !typesMatch(fb.valueType(arg), wantT) {
			panic("goir: FuncBuilder.AddPhi argument type mismatch")
		}
	}
	fb.ensureValueZero()
	argOff := uint32(len(fb.rec.args))
	fb.rec.args = append(fb.rec.args, args...)
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpPhi,
		typeID:  typeID,
		mem:     ssa.NoValue,
		argOff:  argOff,
		argLen:  uint16(len(args)),
	})
	// Insert at end of Phi prefix in blk so Phis always precede non-Phis.
	insertAt := 0
	for insertAt < len(fb.rec.blocks[blk].values) && fb.rec.values[fb.rec.blocks[blk].values[insertAt]].op == OpPhi {
		insertAt++
	}
	fb.rec.blocks[blk].values = slices.Insert(fb.rec.blocks[blk].values, insertAt, vid)
	return vid
}

// SetTerm atomically replaces block blk's terminator, operands, targets, switch
// cases, and outgoing CFG edges while preserving unchanged incoming edges and
// their Phi slots in place, deleting Phi operands on removed edges, and
// appending caller-supplied NewEdgePhis on newly added edges.
// Performs full validation before mutating any state; panics leave the CFG untouched.
func (fb *FuncBuilder) SetTerm(blk ssa.BlockID, spec TermSpec) {
	fb.requireOpen()
	nBlocks := len(fb.rec.blocks)
	if uint64(blk) >= uint64(nBlocks) {
		panic("goir: FuncBuilder.SetTerm BlockID out of range")
	}

	// Phase 1: Validate terminator structure, operand types, targets, and Phi updates.
	for _, arg := range spec.Args {
		if !fb.validValueID(arg) || isNonDataKind(fb.valueType(arg).Kind()) {
			panic("goir: FuncBuilder.SetTerm argument must be a valid Go data ValueID (not void, mem, or tuple)")
		}
	}
	for _, tgt := range spec.Targets {
		if uint64(tgt) >= uint64(nBlocks) {
			panic("goir: FuncBuilder.SetTerm target BlockID out of range")
		}
		if tgt == 0 {
			panic("goir: FuncBuilder.SetTerm cannot target entry block 0 (entry block must have 0 predecessors)")
		}
	}
	switch spec.Kind {
	case TermBr:
		if len(spec.Args) != 0 || len(spec.Targets) != 1 || len(spec.Cases) != 0 {
			panic("goir: TermBr requires 0 args, 1 target, and 0 switch cases")
		}
	case TermCondBr:
		if len(spec.Args) != 1 || len(spec.Targets) != 2 || len(spec.Cases) != 0 {
			panic("goir: TermCondBr requires 1 bool arg, 2 targets, and 0 switch cases")
		}
		if fb.valueType(spec.Args[0]).Kind() != TypeBool {
			panic("goir: TermCondBr condition must have TypeBool")
		}
	case TermSwitch:
		if len(spec.Args) != 1 || len(spec.Targets) != 1+len(spec.Cases) {
			panic("goir: TermSwitch requires 1 integer arg and len(Targets) == 1+len(Cases)")
		}
		if !isIntKind(fb.valueType(spec.Args[0]).Kind()) {
			panic("goir: TermSwitch tag must have an integer TypeKind")
		}
		seenCases := make(map[int64]struct{}, len(spec.Cases))
		for _, cv := range spec.Cases {
			if _, dup := seenCases[cv]; dup {
				panic("goir: TermSwitch duplicate case value")
			}
			seenCases[cv] = struct{}{}
		}
	case TermRet:
		if len(spec.Targets) != 0 || len(spec.Cases) != 0 {
			panic("goir: TermRet must have 0 targets and 0 switch cases")
		}
		sig := fb.Sig()
		if len(spec.Args) != sig.NumResults() {
			panic("goir: TermRet return count mismatches function signature")
		}
		for i, arg := range spec.Args {
			if !typesMatch(fb.valueType(arg), sig.Result(i)) {
				panic("goir: TermRet return value type mismatches function signature")
			}
		}
	case TermPanic:
		if len(spec.Args) != 1 || len(spec.Targets) != 0 || len(spec.Cases) != 0 {
			panic("goir: TermPanic requires 1 payload arg, 0 targets, and 0 switch cases")
		}
	case TermUnreachable:
		if len(spec.Args) != 0 || len(spec.Targets) != 0 || len(spec.Cases) != 0 {
			panic("goir: TermUnreachable requires 0 args, 0 targets, and 0 switch cases")
		}
	default:
		panic("goir: invalid TermKind in SetTerm")
	}

	for edgeIdx := range spec.NewEdgePhis {
		if edgeIdx < 0 || edgeIdx >= len(spec.Targets) {
			panic("goir: SetTerm NewEdgePhis edge index out of range")
		}
	}

	oldSuccs := fb.rec.blocks[blk].succs
	var removed []edgeDelta
	var added []edgeDelta

	for i, oldTgt := range oldSuccs {
		if i < len(spec.Targets) && spec.Targets[i] == oldTgt {
			if len(spec.NewEdgePhis[i]) > 0 {
				panic("goir: SetTerm NewEdgePhis must not be supplied for an unchanged retained edge")
			}
			continue
		}
		removed = append(removed, edgeDelta{slot: uint32(i), tgt: oldTgt})
	}

	// Pre-validate Phi inputs for every newly added incoming edge.
	addedPhiMaps := make([]map[ssa.ValueID]ssa.ValueID, 0, len(spec.Targets))
	for i, newTgt := range spec.Targets {
		if i < len(oldSuccs) && oldSuccs[i] == newTgt {
			continue
		}
		added = append(added, edgeDelta{slot: uint32(i), tgt: newTgt})
		tgtPhis := fb.blockPhis(newTgt)
		supplied := spec.NewEdgePhis[i]
		phiMap := make(map[ssa.ValueID]ssa.ValueID, len(supplied))
		for _, item := range supplied {
			if _, dup := phiMap[item.Phi]; dup {
				panic("goir: SetTerm duplicate PhiIncoming entry for same Phi")
			}
			if !fb.validValueID(item.Phi) || fb.rec.values[item.Phi].op != OpPhi || fb.rec.values[item.Phi].blockID != newTgt {
				panic("goir: SetTerm PhiIncoming references unknown or non-target Phi")
			}
			if !fb.validValueID(item.Value) {
				panic("goir: SetTerm PhiIncoming value out of range")
			}
			if !typesMatch(fb.valueType(item.Value), fb.valueType(item.Phi)) {
				panic("goir: SetTerm PhiIncoming value type mismatches Phi type")
			}
			phiMap[item.Phi] = item.Value
		}
		if len(phiMap) != len(tgtPhis) {
			panic("goir: SetTerm must provide a PhiIncoming entry for every existing Phi in new target block")
		}
		for _, pid := range tgtPhis {
			if _, ok := phiMap[pid]; !ok {
				panic("goir: SetTerm missing PhiIncoming entry for existing Phi in target block")
			}
		}
		addedPhiMaps = append(addedPhiMaps, phiMap)
	}

	// Phase 2: Atomic commit (cannot fail).
	// 2a. Remove deleted outgoing edges and compact their Phi operand slots in a
	//     single pass per affected target block (O(E), zero quadratic arena bloat).
	fb.removeIncomingEdges(blk, removed)

	// 2b. Append newly added outgoing edges and their validated Phi operands,
	//     batched per target block so multi-edge switches stay O(E).
	fb.addIncomingEdges(blk, added, addedPhiMaps)

	// 2c. Replace terminator fields completely (clearing stale termArgs / swCases).
	b := &fb.rec.blocks[blk]
	b.term = spec.Kind
	b.termArgs = slices.Clone(spec.Args)
	b.targets = slices.Clone(spec.Targets)
	b.succs = slices.Clone(spec.Targets)
	b.swCases = slices.Clone(spec.Cases)
}

type edgeDelta struct {
	slot uint32
	tgt  ssa.BlockID
}

// removeIncomingEdges deletes all specified outgoing edges from block `from`
// in a single linear pass per affected target block, compacting both
// predecessor lists and every Phi's operand slice in place so folding a
// high-fan-in switch never creates quadratic dead copies in fb.rec.args.
func (fb *FuncBuilder) removeIncomingEdges(from ssa.BlockID, removed []edgeDelta) {
	if len(removed) == 0 {
		return
	}
	byTarget := make(map[ssa.BlockID]map[uint32]struct{}, len(removed))
	affected := make([]ssa.BlockID, 0, len(removed))
	for _, rem := range removed {
		slots := byTarget[rem.tgt]
		if slots == nil {
			slots = make(map[uint32]struct{})
			byTarget[rem.tgt] = slots
			affected = append(affected, rem.tgt)
		}
		slots[rem.slot] = struct{}{}
	}

	for _, tgt := range affected {
		tb := &fb.rec.blocks[tgt]
		slots := byTarget[tgt]
		nPreds := len(tb.preds)
		keptIdx := make([]int, 0, nPreds)
		if len(tb.predEdges) == nPreds {
			for j, ek := range tb.predEdges {
				if ek.from == from {
					if _, drop := slots[ek.slot]; drop {
						continue
					}
				}
				keptIdx = append(keptIdx, j)
			}
		} else {
			// Fallback if block was constructed without predEdges (internal tests).
			dropBudget := len(slots)
			for j, p := range tb.preds {
				if p == from && dropBudget > 0 {
					dropBudget--
					continue
				}
				keptIdx = append(keptIdx, j)
			}
		}
		if len(keptIdx) == nPreds {
			continue
		}
		newPreds := make([]ssa.BlockID, len(keptIdx))
		for w, j := range keptIdx {
			newPreds[w] = tb.preds[j]
		}
		tb.preds = newPreds
		if len(tb.predEdges) == nPreds {
			newEdges := make([]edgeKey, len(keptIdx))
			for w, j := range keptIdx {
				newEdges[w] = tb.predEdges[j]
			}
			tb.predEdges = newEdges
		}
		for _, pid := range fb.blockPhis(tgt) {
			vd := &fb.rec.values[pid]
			oldArgs := fb.rec.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			for w, j := range keptIdx {
				oldArgs[w] = oldArgs[j]
			}
			vd.argLen = uint16(len(keptIdx))
		}
	}
}

// addIncomingEdges appends newly introduced outgoing edges from block `from`
// batched per target block so adding many switch edges into a block with Phis
// stays O(E) in operand-arena growth.
func (fb *FuncBuilder) addIncomingEdges(from ssa.BlockID, added []edgeDelta, phiMaps []map[ssa.ValueID]ssa.ValueID) {
	if len(added) == 0 {
		return
	}
	type pendingAdd struct {
		slot   uint32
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
		tb := &fb.rec.blocks[tgt]
		items := byTarget[tgt]
		for _, item := range items {
			tb.preds = append(tb.preds, from)
			tb.predEdges = append(tb.predEdges, edgeKey{from: from, slot: item.slot})
		}
		for _, pid := range fb.blockPhis(tgt) {
			vd := &fb.rec.values[pid]
			oldArgs := fb.rec.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			newLen := len(oldArgs) + len(items)
			if newLen > math.MaxUint16 {
				panic("goir: SetTerm Phi operand count exceeds uint16 limit (65535)")
			}
			if uint64(len(fb.rec.args))+uint64(newLen) > uint64(math.MaxUint32) {
				panic("goir: SetTerm operand arena exceeds uint32 capacity")
			}
			newOff := uint32(len(fb.rec.args))
			fb.rec.args = append(fb.rec.args, oldArgs...)
			for _, item := range items {
				fb.rec.args = append(fb.rec.args, item.phiMap[pid])
			}
			vd.argOff = newOff
			vd.argLen = uint16(newLen)
		}
	}
}

// KeepSucc folds a multi-way branch or switch on blk (e.g. CondBr(false, join, join)
// or Switch on a known constant) into an unconditional TermBr keeping ONLY the
// exact outgoing edge at index succIdx (0-based into blk.Succs). All other
// outgoing edges from blk and their exact corresponding Phi operand slots in
// target blocks are compacted in a single linear pass per target block (O(E),
// zero arena bloat), while the kept edge retains its exact predecessor slot
// and Phi input in place and stale termArgs/swCases are cleared.
func (fb *FuncBuilder) KeepSucc(blk ssa.BlockID, succIdx int) {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.KeepSucc BlockID out of range")
	}
	oldSuccs := fb.rec.blocks[blk].succs
	if succIdx < 0 || succIdx >= len(oldSuccs) {
		panic("goir: FuncBuilder.KeepSucc successor index out of range")
	}
	keptTarget := oldSuccs[succIdx]
	keptKey := edgeKey{from: blk, slot: uint32(succIdx)}

	removed := make([]edgeDelta, 0, len(oldSuccs)-1)
	for i, oldTgt := range oldSuccs {
		if i == succIdx {
			continue
		}
		removed = append(removed, edgeDelta{slot: uint32(i), tgt: oldTgt})
	}
	fb.removeIncomingEdges(blk, removed)

	// Re-key the surviving edge in-place to slot 0 (matching TermBr) without
	// changing its predecessor index or Phi operand slot.
	tb := &fb.rec.blocks[keptTarget]
	for j, ek := range tb.predEdges {
		if ek == keptKey {
			tb.predEdges[j] = edgeKey{from: blk, slot: 0}
			break
		}
	}

	b := &fb.rec.blocks[blk]
	b.term = TermBr
	b.termArgs = nil
	b.swCases = nil
	b.targets = []ssa.BlockID{keptTarget}
	b.succs = []ssa.BlockID{keptTarget}
}

func (fb *FuncBuilder) blockPhis(blk ssa.BlockID) []ssa.ValueID {
	vals := fb.rec.blocks[blk].values
	n := 0
	for n < len(vals) && fb.rec.values[vals[n]].op == OpPhi {
		n++
	}
	return vals[:n]
}

// AddCall appends a memory-threading OpCall instruction to block blk invoking
// targetSym (following Go SSA calling conventions):
//   - Consumes a mandatory valid TypeMem memory token `mem` (never ssa.NoValue,
//     so side-effecting calls always report IsPure() == false).
//   - For 0-result (void) calls (len(resultTypes) == 0): emits one OpCall
//     producing the post-call TypeMem token directly and returns (nil, callMemID).
//   - For N-result calls (len(resultTypes) == N >= 1): emits OpCall producing
//     TypeTuple(resultTypes[0], ..., resultTypes[N-1], TypeMem), followed by
//     N+1 OpExtractTuple projections (0..N-1 = individual signature results,
//     N = post-call TypeMem), and returns (results, nextMem). This naturally
//     distinguishes a single-struct return `(Pair, mem)` from a multi-result
//     return `(int32, bool, mem)`.
//
// Validates block, symbol, result types, operand count (<= 65535), mem token,
// and every data argument BEFORE mutating fb's arenas.
func (fb *FuncBuilder) AddCall(blk ssa.BlockID, mem ssa.ValueID, targetSym SymID, resultTypes []TypeID, args ...ssa.ValueID) (results []ssa.ValueID, nextMem ssa.ValueID) {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.AddCall BlockID out of range")
	}
	if !fb.rec.pkg.validSymID(targetSym) {
		panic("goir: FuncBuilder.AddCall SymID out of range")
	}
	for _, rt := range resultTypes {
		fb.rec.pkg.validateDataTypeID(rt, false, "AddCall result")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: FuncBuilder.AddCall operand count exceeds uint16 limit (65535)")
	}
	extraArgs := uint64(len(resultTypes) + 1)
	if len(resultTypes) == 0 {
		extraArgs = 0
	}
	if uint64(len(fb.rec.args))+uint64(len(args))+extraArgs > uint64(math.MaxUint32) {
		panic("goir: FuncBuilder.AddCall operand arena exceeds uint32 capacity")
	}
	if !fb.validValueID(mem) || !fb.isMemValue(mem) {
		panic("goir: FuncBuilder.AddCall requires a valid TypeMem memory token (never ssa.NoValue)")
	}
	for _, arg := range args {
		if !fb.validValueID(arg) || isNonDataKind(fb.valueType(arg).Kind()) {
			panic("goir: FuncBuilder.AddCall argument must be a valid Go data ValueID (not void, mem, or tuple)")
		}
	}

	fb.ensureValueZero()
	memTID := fb.rec.pkg.MemType()
	argOff := uint32(len(fb.rec.args))
	fb.rec.args = append(fb.rec.args, args...)
	callID := ssa.ValueID(len(fb.rec.values))

	if len(resultTypes) == 0 {
		// Void call directly produces the post-call TypeMem token.
		fb.rec.values = append(fb.rec.values, valueData{
			id:      callID,
			blockID: blk,
			op:      OpCall,
			typeID:  memTID,
			mem:     mem,
			argOff:  argOff,
			argLen:  uint16(len(args)),
			auxSym:  targetSym,
		})
		fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, callID)
		return nil, callID
	}

	// N-result call produces TypeTuple(r0, ..., r_{N-1}, TypeMem), projected via
	// OpExtractTuple(call, 0..N-1) and OpExtractTuple(call, N) -> TypeMem.
	callTupleTID := fb.rec.pkg.internCallResultTuple(resultTypes)
	fb.rec.values = append(fb.rec.values, valueData{
		id:      callID,
		blockID: blk,
		op:      OpCall,
		typeID:  callTupleTID,
		mem:     mem,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxSym:  targetSym,
	})
	fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, callID)

	results = make([]ssa.ValueID, len(resultTypes))
	for i, rt := range resultTypes {
		rArgOff := uint32(len(fb.rec.args))
		fb.rec.args = append(fb.rec.args, callID)
		rid := ssa.ValueID(len(fb.rec.values))
		fb.rec.values = append(fb.rec.values, valueData{
			id:      rid,
			blockID: blk,
			op:      OpExtractTuple,
			typeID:  rt,
			mem:     ssa.NoValue,
			argOff:  rArgOff,
			argLen:  1,
			auxInt:  int64(i),
		})
		fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, rid)
		results[i] = rid
	}

	memArgOff := uint32(len(fb.rec.args))
	fb.rec.args = append(fb.rec.args, callID)
	memOutID := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      memOutID,
		blockID: blk,
		op:      OpExtractTuple,
		typeID:  memTID,
		mem:     ssa.NoValue,
		argOff:  memArgOff,
		argLen:  1,
		auxInt:  int64(len(resultTypes)), // Final tuple element is post-call TypeMem
	})
	fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, memOutID)
	return results, memOutID
}

// View returns a live, strictly read-only ssa.FuncView bound directly to fb's
// underlying *funcData record and current cfgGen so intra-stage passes (opt,
// coro) can recompute dominator trees and SSA checks on in-progress CFG edits.
// Capturing *funcData directly guarantees that committing fb (even if the caller
// subsequently reassigns *fb = *otherBuilder) or calling ResetCFG() immediately
// invalidates the view and any BlockView obtained from it.
func (fb *FuncBuilder) View() ssa.FuncView {
	fb.requireOpen()
	return builderFuncView{rec: fb.rec, cfgGen: fb.rec.cfgGen}
}

func (fb *FuncBuilder) DomTree() *ssa.DomTree { return ssa.BuildDomTree(fb.View()) }
func (fb *FuncBuilder) Loops() []*ssa.Loop    { return fb.DomTree().Loops(fb.View()) }
func (fb *FuncBuilder) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(fb.View(), track)
}
func (fb *FuncBuilder) Verify() error {
	fb.requireOpen()
	return verifyFuncGoIR(Func{rec: fb.rec})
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
	return b.rec.blocks[b.id].preds[i]
}

func (b builderBlockView) NumSuccs() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].succs)
}

func (b builderBlockView) Succ(i int) ssa.BlockID {
	b.requireLive()
	return b.rec.blocks[b.id].succs[i]
}

func (b builderBlockView) NumValues() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].values)
}

func (b builderBlockView) ValueID(i int) ssa.ValueID {
	b.requireLive()
	return b.rec.blocks[b.id].values[i]
}

func (b builderBlockView) NumTermArgs() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].termArgs)
}

func (b builderBlockView) TermArg(i int) ssa.ValueID {
	b.requireLive()
	return b.rec.blocks[b.id].termArgs[i]
}

// CloneInto returns an isolated single-owner *FuncBuilder deep-copying fn's
// CFG/SSA arenas bound explicitly to mutable target package dst (preserving
// fn.Sym() for subsequent dst.ReplaceFunc(fb)). Panics if !fn.Valid(), dst is
// nil or frozen, or dst is not an un-diverged descendant of fn's origin Package.
func (fn Func) CloneInto(dst *Package) *FuncBuilder {
	if !fn.Valid() {
		panic("goir: cannot CloneInto an invalid Func")
	}
	return fn.cloneInto(dst, fn.rec.sym, fn.rec.policy, fn.rec.targetFeatures)
}

// CloneVariantInto returns an isolated single-owner *FuncBuilder deep-copying fn
// under a new symbol name newSym bound to mutable target package dst (for
// subsequent dst.AddFunc(fb)), applying opts to configure internal variant
// policies (stripping PolicyExported by default, setting PolicyNoInline and
// TargetFeatures for FMV clones) without affecting the original function.
func (fn Func) CloneVariantInto(dst *Package, newSym string, opts CloneVariantOpts) *FuncBuilder {
	if !fn.Valid() {
		panic("goir: cannot CloneVariantInto an invalid Func")
	}
	if newSym == "" {
		panic("goir: Func.CloneVariantInto requires a non-empty symbol name")
	}
	pol := fn.rec.policy
	if !opts.KeepExported {
		pol &^= PolicyExported
	}
	pol &^= opts.ClearPolicy
	pol |= opts.SetPolicy
	tf := fn.rec.targetFeatures
	if opts.TargetFeatures != "" {
		tf = opts.TargetFeatures
	}
	return fn.cloneInto(dst, newSym, pol, tf)
}

func (fn Func) cloneInto(dst *Package, sym string, policy FuncPolicy, targetFeatures string) *FuncBuilder {
	if dst == nil {
		panic("goir: Func.CloneInto requires a non-nil target Package")
	}
	dst.requireMutable()
	if !dst.isCompatibleDescendantOf(fn.rec.pkg) {
		panic("goir: Func.CloneInto target Package is not an un-diverged derivative of source Package")
	}
	// Pack only live operands so cloned functions never inherit dead arena entries
	// left behind by prior CFG/Phi edits.
	totalArgs := 0
	for i := range fn.rec.values {
		totalArgs += int(fn.rec.values[i].argLen)
	}
	cpValues := slices.Clone(fn.rec.values)
	cpArgs := make([]ssa.ValueID, 0, totalArgs)
	for i := range cpValues {
		v := &cpValues[i]
		if v.argLen == 0 {
			v.argOff = 0
			continue
		}
		off := uint32(len(cpArgs))
		cpArgs = append(cpArgs, fn.rec.args[v.argOff:v.argOff+uint32(v.argLen)]...)
		v.argOff = off
	}
	cp := &funcData{
		sym:            sym,
		sigID:          fn.rec.sigID,
		policy:         policy,
		targetFeatures: targetFeatures,
		blocks:         make([]blockData, len(fn.rec.blocks)),
		values:         cpValues,
		args:           cpArgs,
		pkg:            dst,
	}
	for i := range fn.rec.blocks {
		b := &fn.rec.blocks[i]
		cp.blocks[i] = blockData{
			id:        b.id,
			preds:     slices.Clone(b.preds),
			predEdges: slices.Clone(b.predEdges),
			succs:     slices.Clone(b.succs),
			values:    slices.Clone(b.values),
			term:      b.term,
			termArgs:  slices.Clone(b.termArgs),
			targets:   slices.Clone(b.targets),
			swCases:   slices.Clone(b.swCases),
		}
	}
	return &FuncBuilder{rec: cp}
}

// DomTree, Loops, and Liveness return caller-owned snapshots; callers within a
// single stage must recompute them after mutating a cloned Func's CFG.
func (fn Func) DomTree() *ssa.DomTree { return ssa.BuildDomTree(fn) }
func (fn Func) Loops() []*ssa.Loop    { return fn.DomTree().Loops(fn) }
func (fn Func) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(fn, track)
}
func (fn Func) Verify() error { return verifyFuncGoIR(fn) }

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

func (g Global) IsTLS() bool         { return g.Storage == types.StorageTLS }
func (g Global) IsGLS() bool         { return g.Storage == types.StorageGLS }
func (g Global) DataLen() int        { return len(g.data) }
func (g Global) DataByte(i int) byte { return g.data[i] }
func (g Global) DataCopy() []byte    { return slices.Clone(g.data) }
func (g *Global) SetData(b []byte)   { g.data = slices.Clone(b) }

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

func (e EmbedBlob) DataLen() int        { return len(e.data) }
func (e EmbedBlob) DataByte(i int) byte { return e.data[i] }
func (e EmbedBlob) DataCopy() []byte    { return slices.Clone(e.data) }
func (e EmbedBlob) SHA256() [32]byte {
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

func cloneFuncSummary(fs FuncSummary) FuncSummary {
	fs.DirectCalls = slices.Clone(fs.DirectCalls)
	fs.IfaceCallSlots = slices.Clone(fs.IfaceCallSlots)
	return fs
}

func cloneRawSummary(s *RawSummary) *RawSummary {
	if s == nil {
		return nil
	}
	cp := &RawSummary{
		PkgPath:      s.PkgPath,
		Hash:         s.Hash,
		Funcs:        make([]FuncSummary, len(s.Funcs)),
		BoxedImpls:   slices.Clone(s.BoxedImpls),
		HasCCallback: s.HasCCallback,
	}
	for i := range s.Funcs {
		cp.Funcs[i] = cloneFuncSummary(s.Funcs[i])
	}
	return cp
}

func (s *RawSummary) Func(sym string) (FuncSummary, bool) {
	if s == nil {
		return FuncSummary{}, false
	}
	for i := range s.Funcs {
		if s.Funcs[i].Sym == sym {
			return cloneFuncSummary(s.Funcs[i]), true
		}
	}
	return FuncSummary{}, false
}

// Package holds one stage's Go-semantic SSA IR snapshot.
// Functions are stored in deterministic insertion order alongside an O(1)
// symbol-to-index map so NewFunc, AddFunc, ReplaceFunc, and Func stay O(1).
// Calling Freeze() or Derive() validates same-package call signatures and
// permanently freezes the Package (thread-safely via atomic.Bool) so subsequent
// mutations panic and concurrent readers/derived stages can safely share
// immutable functions, types, globals, embeds, and deep-isolated summaries.
type Package struct {
	pkgPath    string
	wordSize   int64 // Target Go pointer/word storage width (4 or 8; defaults to 8)
	addrSize   int64 // Target physical C address width (4 or 8, <= wordSize; defaults to wordSize)
	frozen     atomic.Bool
	parent     *Package
	baseTypes  int
	baseSyms   int
	types      []typeRecord
	tupleCache map[string]TypeID
	symbols    []string
	globals    []Global
	funcs      []*funcData
	funcIndex  map[string]int
	initSyms   []SymID
	embeds     []EmbedBlob
	summary    *RawSummary // Private deep-cloned L2 IPA metadata
}

// NewPackage creates a mutable root Package configured with the target's Go word
// width (goWordSize: 4 or 8) and physical C address width (physAddrSize: 4 or 8,
// <= goWordSize). TypeID(0) is reserved exclusively for TypeMem so memory tokens
// can never collide with any Go data type.
func NewPackage(pkgPath string, goWordSize, physAddrSize int64) *Package {
	if goWordSize != 4 && goWordSize != 8 {
		panic("goir: unsupported Go word size (expected 4 or 8)")
	}
	if physAddrSize != 4 && physAddrSize != 8 || physAddrSize > goWordSize {
		panic("goir: unsupported physical address size")
	}
	return &Package{
		pkgPath:  pkgPath,
		wordSize: goWordSize,
		addrSize: physAddrSize,
		types:    []typeRecord{{id: 0, kind: TypeMem, size: 0, align: 1}},
	}
}

// MemType returns the reserved TypeMem TypeID (0) for SSA memory-state tokens.
func (p *Package) MemType() TypeID {
	if len(p.types) == 0 || p.types[0].kind != TypeMem {
		panic("goir: Package must be constructed via NewPackage so TypeMem is reserved at TypeID 0")
	}
	return 0
}

// Freeze runs full Package.Verify() (type completeness, terminators, OpParam,
// OpPhi, same-package OpCall signatures, and ssa.BuildDomTree().VerifySSA()) and
// permanently seals p against further mutation ONLY if all checks succeed.
// Panics (leaving p unfrozen and editable) if any invariant is violated.
func (p *Package) Freeze() {
	if p == nil || p.frozen.Load() {
		return
	}
	if err := p.Verify(); err != nil {
		panic("goir: cannot freeze Package: " + err.Error())
	}
	p.frozen.Store(true)
}

func (p *Package) IsFrozen() bool { return p != nil && p.frozen.Load() }

func (p *Package) requireMutable() {
	if p == nil {
		panic("goir: nil Package")
	}
	if p.frozen.Load() {
		panic("goir: cannot mutate frozen Package")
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

func (p *Package) PkgPath() string            { return p.pkgPath }
func (p *Package) NumTypes() int              { return len(p.types) }
func (p *Package) validTypeID(id TypeID) bool { return uint64(id) < uint64(len(p.types)) }
func (p *Package) Type(id TypeID) Type {
	if !p.validTypeID(id) {
		panic("goir: Package.Type TypeID out of range")
	}
	return Type{pkg: p, id: id}
}
func (p *Package) NumSymbols() int          { return len(p.symbols) }
func (p *Package) validSymID(id SymID) bool { return uint64(id) < uint64(len(p.symbols)) }
func (p *Package) Symbol(id SymID) string   { return p.symbols[id] }
func (p *Package) Policy() PkgPolicy        { return PkgPolicy{pkgPath: p.pkgPath} }
func (p *Package) NumFuncs() int            { return len(p.funcs) }
func (p *Package) FuncAt(i int) Func        { return Func{rec: p.funcs[i]} }
func (p *Package) OwnsFunc(fn Func) bool    { return p != nil && fn.rec != nil && fn.rec.pkg == p }
func (p *Package) NumGlobals() int          { return len(p.globals) }
func (p *Package) Global(i int) Global      { return p.globals[i] }
func (p *Package) NumEmbeds() int           { return len(p.embeds) }
func (p *Package) Embed(i int) EmbedBlob    { return p.embeds[i] }
func (p *Package) NumInitSyms() int         { return len(p.initSyms) }
func (p *Package) InitSym(i int) SymID      { return p.initSyms[i] }
func (p *Package) Summary() *RawSummary     { return cloneRawSummary(p.summary) }

// AddSymbol interns/appends a symbol string in p's symbol table and returns its SymID.
func (p *Package) AddSymbol(sym string) SymID {
	p.requireMutable()
	id := SymID(len(p.symbols))
	p.symbols = append(p.symbols, sym)
	return id
}

func (p *Package) AddGlobal(g Global) int {
	p.requireMutable()
	p.globals = append(p.globals, g)
	return len(p.globals) - 1
}

func (p *Package) SetGlobal(i int, g Global) {
	p.requireMutable()
	p.globals[i] = g
}

func (p *Package) AddEmbed(e EmbedBlob) int {
	p.requireMutable()
	p.embeds = append(p.embeds, e)
	return len(p.embeds) - 1
}

func (p *Package) SetEmbed(i int, e EmbedBlob) {
	p.requireMutable()
	p.embeds[i] = e
}

func (p *Package) AddInitSym(id SymID) {
	p.requireMutable()
	if !p.validSymID(id) {
		panic("goir: AddInitSym SymID out of range")
	}
	p.initSyms = append(p.initSyms, id)
}

func (p *Package) SetSummary(s *RawSummary) {
	p.requireMutable()
	p.summary = cloneRawSummary(s)
}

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

// Derive freezes p (atomically) and creates a new mutable output Package for
// Stage 4/5 transformations preserving all unmodified functions from p
// (zero-clone retention) alongside isolated copies of p's type, symbol,
// function-index, global, and embed tables so appending new types or replacing
// individual functions via ReplaceFunc never mutates p.
func (p *Package) Derive() *Package {
	if p == nil {
		return &Package{}
	}
	p.Freeze()
	ws, as := p.layoutWidths()
	return &Package{
		pkgPath:    p.pkgPath,
		wordSize:   ws,
		addrSize:   as,
		parent:     p,
		baseTypes:  len(p.types),
		baseSyms:   len(p.symbols),
		types:      slices.Clone(p.types),
		tupleCache: maps.Clone(p.tupleCache),
		symbols:    slices.Clone(p.symbols),
		globals:    slices.Clone(p.globals),
		funcs:      slices.Clone(p.funcs),
		funcIndex:  maps.Clone(p.funcIndex),
		initSyms:   slices.Clone(p.initSyms),
		embeds:     slices.Clone(p.embeds),
		summary:    cloneRawSummary(p.summary),
	}
}

// sharesPrefixAt reports whether p and other lie on the same Derive() lineage
// and id falls within their shared immutable ancestor prefix.
func (p *Package) sharesPrefixAt(other *Package, id TypeID) bool {
	if p == nil || other == nil {
		return false
	}
	if p == other {
		return true
	}
	check := func(desc, anc *Package) bool {
		minTypes := len(desc.types)
		for cur := desc; cur != nil; cur = cur.parent {
			if cur == anc {
				return uint64(id) < uint64(minTypes) && uint64(id) < uint64(len(anc.types))
			}
			if cur.baseTypes < minTypes {
				minTypes = cur.baseTypes
			}
		}
		return false
	}
	return check(p, other) || check(other, p)
}

// AddBasicType appends a primitive Go-semantic type entry to p, populating exact
// target Size, Align, and GC HasPointers metadata from kind and p's target layout.
func (p *Package) AddBasicType(kind TypeKind) TypeID {
	p.requireMutable()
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
		panic("goir: AddBasicType accepts only basic primitive TypeKinds (not TypeMem or composites)")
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

func (p *Package) validateDataTypeID(id TypeID, allowIncomplete bool, ctx string) {
	if !p.validTypeID(id) {
		panic("goir: " + ctx + " TypeID out of range")
	}
	rec := &p.types[id]
	if rec.incomplete {
		if !allowIncomplete {
			panic("goir: " + ctx + " references incomplete forward-declared TypeID")
		}
		return
	}
	if rec.kind == TypeVoid || rec.kind == TypeMem || rec.kind == TypeTuple {
		panic("goir: " + ctx + " cannot use TypeVoid, TypeMem, or TypeTuple")
	}
}

func (p *Package) internCallResultTuple(resultTypes []TypeID) TypeID {
	p.requireMutable()
	memTID := p.MemType()
	var stackKey [32]byte
	keyLen := 4 * (len(resultTypes) + 1)
	var keyBuf []byte
	if keyLen <= len(stackKey) {
		keyBuf = stackKey[:keyLen]
	} else {
		keyBuf = make([]byte, keyLen)
	}
	for i, rt := range resultTypes {
		binary.LittleEndian.PutUint32(keyBuf[4*i:], uint32(rt))
	}
	binary.LittleEndian.PutUint32(keyBuf[4*len(resultTypes):], uint32(memTID))
	if id, ok := p.tupleCache[string(keyBuf)]; ok {
		return id
	}
	elems := make([]TypeID, len(resultTypes)+1)
	copy(elems, resultTypes)
	elems[len(resultTypes)] = memTID
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:         id,
		kind:       TypeTuple,
		tupleElems: elems,
	})
	if p.tupleCache == nil {
		p.tupleCache = make(map[string]TypeID)
	}
	p.tupleCache[string(keyBuf)] = id
	return id
}

// AddArrayType appends [length]elem to p following Go/LLGo array layout rules.
func (p *Package) AddArrayType(elem TypeID, length int64) TypeID {
	p.requireMutable()
	if length < 0 {
		panic("goir: AddArrayType length must be non-negative")
	}
	p.validateDataTypeID(elem, false, "AddArrayType elem")
	et := &p.types[elem]
	align := et.align
	if align < 1 {
		align = 1
	}
	var size int64
	if length > 0 && et.size > 0 {
		if length > math.MaxInt64/et.size {
			panic("goir: array layout size overflow")
		}
		size = et.size * length
	}
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:       id,
		kind:     TypeArray,
		size:     size,
		align:    align,
		arrayLen: length,
		hasPtrs:  length > 0 && et.hasPtrs,
		elemID:   elem,
	})
	return id
}

// AddPointerType appends *elem to p.
func (p *Package) AddPointerType(elem TypeID) TypeID {
	p.requireMutable()
	p.validateDataTypeID(elem, true, "AddPointerType")
	ws, _ := p.layoutWidths()
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:      id,
		kind:    TypePointer,
		size:    ws,
		align:   ws,
		hasPtrs: true,
		elemID:  elem,
	})
	return id
}

// AddSliceType appends []elem to p.
func (p *Package) AddSliceType(elem TypeID) TypeID {
	p.requireMutable()
	p.validateDataTypeID(elem, true, "AddSliceType")
	ws, _ := p.layoutWidths()
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:      id,
		kind:    TypeSlice,
		size:    3 * ws,
		align:   ws,
		hasPtrs: true,
		elemID:  elem,
	})
	return id
}

// AddMapType appends map[key]elem to p.
func (p *Package) AddMapType(key, elem TypeID) TypeID {
	p.requireMutable()
	p.validateDataTypeID(key, true, "AddMapType key")
	p.validateDataTypeID(elem, true, "AddMapType elem")
	ws, _ := p.layoutWidths()
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:      id,
		kind:    TypeMap,
		size:    ws,
		align:   ws,
		hasPtrs: true,
		keyID:   key,
		elemID:  elem,
	})
	return id
}

// normalizeIdentPkg applies Go's identifier package-identity rule:
// exported names have package-independent identity (""), while unexported names
// carry their declaring package path (defaulting to defaultPkg when empty).
func normalizeIdentPkg(name, pkgPath, defaultPkg string) string {
	if token.IsExported(name) {
		return ""
	}
	if pkgPath != "" {
		return pkgPath
	}
	return defaultPkg
}

// sameGoIdent compares two Go identifiers (struct fields or interface methods)
// matching go/types.Identical: exported names compare by name alone; unexported
// names require equal name AND equal declaring package path.
func sameGoIdent(nameA, pkgA, nameB, pkgB string) bool {
	if nameA != nameB {
		return false
	}
	if token.IsExported(nameA) {
		return true
	}
	return pkgA == pkgB
}

func alignUpChecked(offset, align int64) int64 {
	if offset < 0 || align < 1 || offset > math.MaxInt64-(align-1) {
		panic("goir: struct layout size overflow")
	}
	return (offset + align - 1) &^ (align - 1)
}

func (p *Package) buildStructRecord(id TypeID, name string, fields []FieldDesc) typeRecord {
	cloned := slices.Clone(fields)
	var offset, maxAlign int64 = 0, 1
	hasPtrs := false
	for i := range cloned {
		f := &cloned[i]
		p.validateDataTypeID(f.TypeID, false, "AddStructType field")
		if f.Name != "" {
			f.PkgPath = normalizeIdentPkg(f.Name, f.PkgPath, p.pkgPath)
		}
		ft := &p.types[f.TypeID]
		fa := ft.align
		if fa < 1 {
			fa = 1
		}
		if fa > maxAlign {
			maxAlign = fa
		}
		offset = alignUpChecked(offset, fa)
		f.Offset = offset
		if ft.size > math.MaxInt64-offset {
			panic("goir: struct layout size overflow")
		}
		offset += ft.size
		if i == len(cloned)-1 && ft.size == 0 && offset > 0 {
			if offset == math.MaxInt64 {
				panic("goir: struct layout trailing zero-sized field overflow")
			}
			offset++ // Keep a final zero-sized Go field inside the object (Go ABI / LLGo layout rule).
		}
		if ft.hasPtrs {
			hasPtrs = true
		}
	}
	size := alignUpChecked(offset, maxAlign)
	return typeRecord{
		id:         id,
		kind:       TypeStruct,
		name:       name,
		size:       size,
		align:      maxAlign,
		hostLayout: false,
		hasPtrs:    hasPtrs,
		fields:     cloned,
	}
}

func (p *Package) buildHostStructRecord(id TypeID, name string, size, align int64, fields []FieldDesc) typeRecord {
	if size < 0 {
		panic("goir: AddHostStructType size must be non-negative")
	}
	if align < 1 || align&(align-1) != 0 {
		panic("goir: AddHostStructType align must be a positive power of two")
	}
	if size%align != 0 {
		panic("goir: AddHostStructType size must be a multiple of align")
	}
	cloned := slices.Clone(fields)
	var prevEnd int64
	hasPtrs := false
	for i := range cloned {
		f := &cloned[i]
		p.validateDataTypeID(f.TypeID, false, "AddHostStructType field")
		if f.Name != "" {
			f.PkgPath = normalizeIdentPkg(f.Name, f.PkgPath, p.pkgPath)
		}
		ft := &p.types[f.TypeID]
		if f.Offset < 0 {
			panic("goir: AddHostStructType field offset must be non-negative")
		}
		if i > 0 && f.Offset < prevEnd {
			panic("goir: AddHostStructType field overlaps previous field")
		}
		if ft.size > math.MaxInt64-f.Offset || f.Offset+ft.size > size {
			panic("goir: AddHostStructType field exceeds struct size")
		}
		prevEnd = f.Offset + ft.size
		if ft.hasPtrs {
			hasPtrs = true
		}
	}
	return typeRecord{
		id:         id,
		kind:       TypeStruct,
		name:       name,
		size:       size,
		align:      align,
		hostLayout: true,
		hasPtrs:    hasPtrs,
		fields:     cloned,
	}
}

// AddStructType appends an ordinary Go struct type to p (computing Go-ABI
// field offsets, trailing zero-sized field padding, size, align, field package
// identity, and GC HasPointers). For structs carrying `structs.HostLayout`,
// use AddHostStructType to preserve the frontend-computed target C ABI layout.
func (p *Package) AddStructType(name string, fields []FieldDesc) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildStructRecord(id, name, fields))
	return id
}

// AddHostStructType appends a `structs.HostLayout` struct type to p consuming
// the frontend-computed target Size, Align, and per-field FieldDesc.Offset
// verbatim (after checking power-of-two alignment, size divisibility, and
// non-overlapping field bounds) rather than recomputing ordinary Go ABI layout.
func (p *Package) AddHostStructType(name string, size, align int64, fields []FieldDesc) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildHostStructRecord(id, name, size, align, fields))
	return id
}

func (p *Package) buildInterfaceRecord(id TypeID, name string, methods []MethodDesc) typeRecord {
	ws, _ := p.layoutWidths()
	cloned := slices.Clone(methods)
	for i := range cloned {
		m := &cloned[i]
		if m.Name == "" {
			panic("goir: interface method requires non-empty Name")
		}
		if !p.validTypeID(m.SigID) || p.types[m.SigID].kind != TypeFunc || p.types[m.SigID].incomplete {
			panic("goir: interface method SigID must be a valid complete TypeFunc")
		}
		m.PkgPath = normalizeIdentPkg(m.Name, m.PkgPath, p.pkgPath)
	}
	slices.SortFunc(cloned, func(a, b MethodDesc) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.PkgPath, b.PkgPath)
	})
	for i := 1; i < len(cloned); i++ {
		if sameGoIdent(cloned[i].Name, cloned[i].PkgPath, cloned[i-1].Name, cloned[i-1].PkgPath) {
			panic("goir: duplicate method in interface type")
		}
	}
	return typeRecord{
		id:      id,
		kind:    TypeInterface,
		name:    name,
		size:    2 * ws,
		align:   ws,
		hasPtrs: true,
		methods: cloned,
	}
}

// AddInterfaceType appends an interface type to p with canonically sorted methods.
func (p *Package) AddInterfaceType(name string, methods []MethodDesc) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildInterfaceRecord(id, name, methods))
	return id
}

func (p *Package) buildFuncRecord(id TypeID, name string, params, results []TypeID, cc directive.CallConv, variadic bool) typeRecord {
	for _, pid := range params {
		p.validateDataTypeID(pid, true, "AddFuncType param")
	}
	for _, rid := range results {
		p.validateDataTypeID(rid, true, "AddFuncType result")
	}
	ws, as := p.layoutWidths()
	var size, align int64
	var hasPtrs bool
	switch cc {
	case directive.CallConvGo:
		if variadic {
			if len(params) == 0 || p.types[params[len(params)-1]].kind != TypeSlice {
				panic("goir: Go variadic TypeFunc requires final parameter to be a TypeSlice ([]T)")
			}
		}
		size, align, hasPtrs = 2*ws, ws, true
	case directive.CallConvCdecl:
		size, align, hasPtrs = as, as, false
	case directive.CallConvStdcall:
		if variadic {
			panic("goir: stdcall TypeFunc cannot be variadic")
		}
		size, align, hasPtrs = as, as, false
	default:
		panic("goir: unsupported CallConv in AddFuncType")
	}
	return typeRecord{
		id:       id,
		kind:     TypeFunc,
		name:     name,
		size:     size,
		align:    align,
		callConv: cc,
		variadic: variadic,
		hasPtrs:  hasPtrs,
		params:   slices.Clone(params),
		results:  slices.Clone(results),
	}
}

// AddFuncType appends a new TypeFunc signature entry exclusively to p.
// Go variadic functions (CallConvGo + variadic=true) MUST declare their final
// parameter as TypeSlice ([]T); GoIR packs variadic arguments into that slice
// prior to OpCall so every Go call argument is type-checked element-by-element.
func (p *Package) AddFuncType(params, results []TypeID, cc directive.CallConv, variadic bool) TypeID {
	p.requireMutable()
	id := TypeID(len(p.types))
	p.types = append(p.types, p.buildFuncRecord(id, "", params, results, cc, variadic))
	return id
}

// DeclareNamedType reserves an incomplete named TypeID so recursive types
// (such as `type Recur func(Recur)` or self-referential structs/interfaces)
// can be constructed via CompleteFuncType / CompleteStructType / CompleteInterfaceType.
func (p *Package) DeclareNamedType(name string) TypeID {
	p.requireMutable()
	if name == "" {
		panic("goir: DeclareNamedType requires a non-empty canonical type name")
	}
	id := TypeID(len(p.types))
	p.types = append(p.types, typeRecord{
		id:         id,
		name:       name,
		incomplete: true,
	})
	return id
}

func (p *Package) requireIncompleteNamed(id TypeID) string {
	p.requireMutable()
	if !p.validTypeID(id) || !p.types[id].incomplete {
		panic("goir: Complete*Type requires an incomplete TypeID created by DeclareNamedType")
	}
	return p.types[id].name
}

// CompleteFuncType completes a forward-declared recursive named function type
// (e.g., `type Recur func(Recur)`).
func (p *Package) CompleteFuncType(id TypeID, params, results []TypeID, cc directive.CallConv, variadic bool) {
	name := p.requireIncompleteNamed(id)
	p.types[id] = p.buildFuncRecord(id, name, params, results, cc, variadic)
}

// CompleteStructType completes a forward-declared ordinary named struct type.
func (p *Package) CompleteStructType(id TypeID, fields []FieldDesc) {
	name := p.requireIncompleteNamed(id)
	p.types[id] = p.buildStructRecord(id, name, fields)
}

// CompleteHostStructType completes a forward-declared named `structs.HostLayout`
// struct type using the frontend-computed target Size, Align, and FieldDesc.Offset values.
func (p *Package) CompleteHostStructType(id TypeID, size, align int64, fields []FieldDesc) {
	name := p.requireIncompleteNamed(id)
	p.types[id] = p.buildHostStructRecord(id, name, size, align, fields)
}

// CompleteInterfaceType completes a forward-declared named interface type.
func (p *Package) CompleteInterfaceType(id TypeID, methods []MethodDesc) {
	name := p.requireIncompleteNamed(id)
	p.types[id] = p.buildInterfaceRecord(id, name, methods)
}

// NewFuncBuilder creates a single-owner mutable *FuncBuilder bound to p (to be
// populated and registered via p.AddFunc(fb)).
func (p *Package) NewFuncBuilder(sym string, sigID TypeID) *FuncBuilder {
	p.requireMutable()
	if sym == "" {
		panic("goir: NewFuncBuilder requires a non-empty symbol name")
	}
	if !p.validTypeID(sigID) || p.types[sigID].kind != TypeFunc {
		panic("goir: NewFuncBuilder requires a valid TypeFunc SigID in target Package")
	}
	return &FuncBuilder{
		rec: &funcData{
			sym:   sym,
			sigID: sigID,
			pkg:   p,
		},
	}
}

// NewFunc creates and registers a new empty Func in p in O(1), returning its
// immutable Func handle.
func (p *Package) NewFunc(sym string, sigID TypeID) Func {
	return p.AddFunc(p.NewFuncBuilder(sym, sigID))
}

// AddFunc commits a brand-new single-owner *FuncBuilder into p in O(1) and seals
// its shared funcData record against further mutation (including through struct
// copies such as alias := *fb), returning the immutable Func handle. To
// substitute an existing function cloned from a parent package, use ReplaceFunc
// instead. Panics if p is frozen, fb is nil/already committed/unbound, or Sym
// duplicates an existing function in p.
func (p *Package) AddFunc(fb *FuncBuilder) Func {
	p.requireMutable()
	if fb == nil || fb.rec == nil {
		panic("goir: AddFunc requires a non-nil FuncBuilder")
	}
	if fb.rec.committed {
		panic("goir: FuncBuilder already committed")
	}
	if fb.rec.sym == "" {
		panic("goir: AddFunc requires a non-empty Func symbol")
	}
	if fb.rec.pkg != p {
		panic("goir: FuncBuilder must be bound to target Package via NewFuncBuilder/CloneVariantInto before AddFunc")
	}
	if p.funcIndex == nil {
		p.funcIndex = make(map[string]int)
	}
	if _, exists := p.funcIndex[fb.rec.sym]; exists {
		panic("goir: duplicate Func symbol in AddFunc (use ReplaceFunc to substitute an existing function)")
	}
	fb.rec.committed = true
	p.funcIndex[fb.rec.sym] = len(p.funcs)
	p.funcs = append(p.funcs, fb.rec)
	return Func{rec: fb.rec}
}

// ReplaceFunc commits a single-owner *FuncBuilder replacing the existing function
// with matching Sym in p in O(1) while preserving deterministic FuncAt order and
// sealing its shared funcData record against further mutation (including through
// struct copies such as alias := *fb), returning the new immutable Func handle.
// Callers changing a function's signature must update affected same-package
// OpCall sites prior to VerifyCalls()/Freeze().
func (p *Package) ReplaceFunc(fb *FuncBuilder) Func {
	p.requireMutable()
	if fb == nil || fb.rec == nil {
		panic("goir: ReplaceFunc requires a non-nil FuncBuilder")
	}
	if fb.rec.committed {
		panic("goir: FuncBuilder already committed")
	}
	if fb.rec.pkg != p {
		panic("goir: FuncBuilder must be bound to target Package via CloneInto before ReplaceFunc")
	}
	idx, ok := p.funcIndex[fb.rec.sym]
	if !ok {
		panic("goir: ReplaceFunc symbol not found in Package")
	}
	fb.rec.committed = true
	p.funcs[idx] = fb.rec
	return Func{rec: fb.rec}
}

// Func looks up a registered function by symbol in O(1). Returns a zero Func
// (Valid() == false) when sym is not present in p.
func (p *Package) Func(sym string) Func {
	if p == nil || p.funcIndex == nil {
		return Func{}
	}
	idx, ok := p.funcIndex[sym]
	if !ok {
		return Func{}
	}
	return Func{rec: p.funcs[idx]}
}

type typePairKey struct {
	aPkg *Package
	aID  TypeID
	bPkg *Package
	bID  TypeID
}

func typesMatch(a, b Type) bool {
	return typesMatchSeen(a, b, nil)
}

func typesMatchSeen(a, b Type, seen map[typePairKey]bool) bool {
	if !a.Valid() || !b.Valid() {
		return !a.Valid() && !b.Valid()
	}
	// Fast path: identical TypeID within the same Package or inherited frozen prefix.
	if a.id == b.id && (a.pkg == b.pkg || a.pkg.sharesPrefixAt(b.pkg, a.id)) {
		return true
	}
	ar, br := a.rec(), b.rec()
	if ar.incomplete || br.incomplete {
		return false
	}
	if ar.kind != br.kind || ar.size != br.size || ar.align != br.align ||
		ar.hostLayout != br.hostLayout || ar.callConv != br.callConv ||
		ar.variadic != br.variadic || ar.arrayLen != br.arrayLen ||
		ar.chanDir != br.chanDir || ar.name != br.name {
		return false
	}

	// Register visited (a, b) pair BEFORE descending into ANY composite/recursive type
	// (including TypeFunc, TypeMap, TypeInterface, TypeStruct, pointers/slices/etc.).
	markVisited := func() bool {
		pair := typePairKey{aPkg: a.pkg, aID: a.id, bPkg: b.pkg, bID: b.id}
		if seen[pair] {
			return true
		}
		if seen == nil {
			seen = make(map[typePairKey]bool)
		}
		seen[pair] = true
		return false
	}

	switch ar.kind {
	case TypePointer, TypeArray, TypeSlice, TypeChan, TypeVector:
		if markVisited() {
			return true
		}
		return typesMatchSeen(a.Elem(), b.Elem(), seen)
	case TypeMap:
		if markVisited() {
			return true
		}
		return typesMatchSeen(a.Key(), b.Key(), seen) && typesMatchSeen(a.Elem(), b.Elem(), seen)
	case TypeStruct:
		if markVisited() {
			return true
		}
		if len(ar.fields) != len(br.fields) {
			return false
		}
		for i := range ar.fields {
			af, bf := ar.fields[i], br.fields[i]
			if !sameGoIdent(af.Name, af.PkgPath, bf.Name, bf.PkgPath) ||
				af.Offset != bf.Offset || af.Embedded != bf.Embedded || af.Tag != bf.Tag ||
				!typesMatchSeen(a.FieldType(i), b.FieldType(i), seen) {
				return false
			}
		}
	case TypeInterface:
		if markVisited() {
			return true
		}
		if len(ar.methods) != len(br.methods) {
			return false
		}
		for i := range ar.methods {
			am, bm := ar.methods[i], br.methods[i]
			if !sameGoIdent(am.Name, am.PkgPath, bm.Name, bm.PkgPath) ||
				!typesMatchSeen(a.MethodSig(i), b.MethodSig(i), seen) {
				return false
			}
		}
	case TypeTuple:
		if markVisited() {
			return true
		}
		if len(ar.tupleElems) != len(br.tupleElems) {
			return false
		}
		for i := range ar.tupleElems {
			if !typesMatchSeen(a.TupleElem(i), b.TupleElem(i), seen) {
				return false
			}
		}
	case TypeFunc:
		if markVisited() {
			return true
		}
		if len(ar.params) != len(br.params) || len(ar.results) != len(br.results) {
			return false
		}
		for i := range ar.params {
			if !typesMatchSeen(a.Param(i), b.Param(i), seen) {
				return false
			}
		}
		for i := range ar.results {
			if !typesMatchSeen(a.Result(i), b.Result(i), seen) {
				return false
			}
		}
	}
	return true
}

// VerifyCalls checks that every OpCall instruction in p obeys Go SSA memory
// threading and matches its resolved same-package callee's current signature:
//   - Every OpCall MUST consume a valid TypeMem memory token (never ssa.NoValue).
//   - Void calls (NumResults == 0) MUST produce TypeMem directly; value-returning
//     calls produce resultType (extracted with OpExtractTuple 0/1 alongside TypeMem).
//   - CallConvGo (including Go variadic functions whose final parameter is []T):
//     exact argument count and element-by-element parameter & result type match.
//   - CallConvCdecl variadic: at least len(params) arguments, exact fixed-prefix
//     type checks, and non-void/non-mem trailing arguments.
func (p *Package) VerifyCalls() error {
	if p == nil {
		return nil
	}
	for _, fnRec := range p.funcs {
		fn := Func{rec: fnRec}
		for vi := range fnRec.values {
			vd := &fnRec.values[vi]
			if vd.op != OpCall {
				continue
			}
			val := Value{rec: vd, fn: fnRec}
			if vd.mem == ssa.NoValue {
				return fmt.Errorf("goir: call in %s (v%d) missing required TypeMem input", fn.Sym(), vd.id)
			}
			memVal := fn.Value(vd.mem)
			if !memVal.IsMemToken() {
				return fmt.Errorf("goir: call in %s (v%d) mem operand v%d has kind=%v, want TypeMem",
					fn.Sym(), vd.id, vd.mem, memVal.Type().Kind())
			}
			for i := range val.NumArgs() {
				argVal := val.Arg(i)
				if isNonDataKind(argVal.Type().Kind()) {
					return fmt.Errorf("goir: call in %s (v%d) arg %d has disallowed kind=%v",
						fn.Sym(), vd.id, i, argVal.Type().Kind())
				}
			}

			calleeSym := val.SymName()
			callee := p.Func(calleeSym)
			if !callee.Valid() {
				continue // Cross-package or external symbol; verified against IPA/import metadata.
			}
			sig := callee.Sig()
			nParams := sig.NumParams()
			gotArgs := val.NumArgs()
			isNativeVariadic := sig.IsNativeFunc() && sig.IsVariadic()
			if isNativeVariadic {
				if gotArgs < nParams {
					return fmt.Errorf("goir: call in %s (v%d) to variadic native %s passes %d args, want at least %d",
						fn.Sym(), vd.id, calleeSym, gotArgs, nParams)
				}
			} else if gotArgs != nParams {
				return fmt.Errorf("goir: call in %s (v%d) to %s passes %d args, want %d",
					fn.Sym(), vd.id, calleeSym, gotArgs, nParams)
			}
			for i := range nParams {
				argVal := val.Arg(i)
				if !typesMatch(argVal.Type(), sig.Param(i)) {
					return fmt.Errorf("goir: call in %s (v%d) to %s arg %d type kind=%v size=%d, want kind=%v size=%d",
						fn.Sym(), vd.id, calleeSym, i, argVal.Type().Kind(), argVal.Type().Size(), sig.Param(i).Kind(), sig.Param(i).Size())
				}
			}
			nResults := sig.NumResults()
			if nResults == 0 {
				if !val.IsMemToken() {
					return fmt.Errorf("goir: void call in %s (v%d) to %s has kind=%v, want TypeMem",
						fn.Sym(), vd.id, calleeSym, val.Type().Kind())
				}
			} else {
				resTuple := val.Type()
				if !resTuple.IsTuple() || resTuple.NumTupleElems() != nResults+1 || !resTuple.TupleElem(nResults).IsMem() {
					return fmt.Errorf("goir: call in %s (v%d) to %s has kind=%v elems=%d, want TypeTuple(%d results + TypeMem)",
						fn.Sym(), vd.id, calleeSym, resTuple.Kind(), resTuple.NumTupleElems(), nResults)
				}
				for i := range nResults {
					if !typesMatch(resTuple.TupleElem(i), sig.Result(i)) {
						return fmt.Errorf("goir: call in %s (v%d) to %s result %d kind=%v name=%q, want kind=%v name=%q",
							fn.Sym(), vd.id, calleeSym, i,
							resTuple.TupleElem(i).Kind(), resTuple.TupleElem(i).Name(),
							sig.Result(i).Kind(), sig.Result(i).Name())
					}
				}
			}
		}
	}
	return nil
}

func verifyFuncGoIR(fn Func) error {
	if !fn.Valid() {
		return fmt.Errorf("goir: invalid Func")
	}
	if fn.IsDecl() {
		return nil // Function declaration (0 blocks): no CFG to validate.
	}
	rec := fn.rec
	sig := fn.Sig()
	seenParamIdx := make(map[int64]bool, sig.NumParams())

	for bi := range rec.blocks {
		b := &rec.blocks[bi]
		// Validate terminator kind, arity, and operand/return types.
		switch b.term {
		case TermBr:
			if len(b.termArgs) != 0 || len(b.targets) != 1 || len(b.swCases) != 0 {
				return fmt.Errorf("goir: %s b%d TermBr invalid shape", fn.Sym(), bi)
			}
		case TermCondBr:
			if len(b.termArgs) != 1 || len(b.targets) != 2 || len(b.swCases) != 0 {
				return fmt.Errorf("goir: %s b%d TermCondBr invalid shape", fn.Sym(), bi)
			}
			if fn.Value(b.termArgs[0]).Type().Kind() != TypeBool {
				return fmt.Errorf("goir: %s b%d TermCondBr cond must be TypeBool", fn.Sym(), bi)
			}
		case TermSwitch:
			if len(b.termArgs) != 1 || len(b.targets) != 1+len(b.swCases) {
				return fmt.Errorf("goir: %s b%d TermSwitch invalid shape", fn.Sym(), bi)
			}
			if !isIntKind(fn.Value(b.termArgs[0]).Type().Kind()) {
				return fmt.Errorf("goir: %s b%d TermSwitch tag must be integer", fn.Sym(), bi)
			}
		case TermRet:
			if len(b.targets) != 0 || len(b.swCases) != 0 || len(b.termArgs) != sig.NumResults() {
				return fmt.Errorf("goir: %s b%d TermRet invalid return count (%d vs %d)", fn.Sym(), bi, len(b.termArgs), sig.NumResults())
			}
			for i, rv := range b.termArgs {
				if !typesMatch(fn.Value(rv).Type(), sig.Result(i)) {
					return fmt.Errorf("goir: %s b%d TermRet result %d type mismatch", fn.Sym(), bi, i)
				}
			}
		case TermPanic:
			if len(b.termArgs) != 1 || len(b.targets) != 0 || len(b.swCases) != 0 {
				return fmt.Errorf("goir: %s b%d TermPanic invalid shape", fn.Sym(), bi)
			}
		case TermUnreachable:
			if len(b.termArgs) != 0 || len(b.targets) != 0 || len(b.swCases) != 0 {
				return fmt.Errorf("goir: %s b%d TermUnreachable invalid shape", fn.Sym(), bi)
			}
		default:
			return fmt.Errorf("goir: %s b%d missing or invalid terminator (%d)", fn.Sym(), bi, b.term)
		}

		for _, vid := range b.values {
			vd := &rec.values[vid]
			val := Value{rec: vd, fn: rec}
			switch vd.op {
			case OpInitMem:
				if bi != 0 {
					return fmt.Errorf("goir: %s v%d OpInitMem must reside in entry block 0", fn.Sym(), vid)
				}
				if !val.IsMemToken() {
					return fmt.Errorf("goir: %s v%d OpInitMem must have TypeMem", fn.Sym(), vid)
				}
			case OpParam:
				if bi != 0 {
					return fmt.Errorf("goir: %s v%d OpParam must reside in entry block 0", fn.Sym(), vid)
				}
				if vd.auxInt < 0 || vd.auxInt >= int64(sig.NumParams()) {
					return fmt.Errorf("goir: %s v%d OpParam index %d out of range [0, %d)", fn.Sym(), vid, vd.auxInt, sig.NumParams())
				}
				if seenParamIdx[vd.auxInt] {
					return fmt.Errorf("goir: %s duplicate OpParam index %d", fn.Sym(), vd.auxInt)
				}
				seenParamIdx[vd.auxInt] = true
				if !typesMatch(val.Type(), sig.Param(int(vd.auxInt))) {
					return fmt.Errorf("goir: %s v%d OpParam[%d] type mismatch", fn.Sym(), vid, vd.auxInt)
				}
			case OpPhi:
				if val.NumArgs() != len(b.preds) {
					return fmt.Errorf("goir: %s v%d OpPhi arg count %d != preds %d", fn.Sym(), vid, val.NumArgs(), len(b.preds))
				}
				for k := range val.NumArgs() {
					if !typesMatch(val.Arg(k).Type(), val.Type()) {
						return fmt.Errorf("goir: %s v%d OpPhi arg %d type mismatch", fn.Sym(), vid, k)
					}
				}
			case OpExtractTuple:
				if val.Mem() != ssa.NoValue || val.NumArgs() != 1 {
					return fmt.Errorf("goir: %s v%d OpExtractTuple must be pure with 1 arg", fn.Sym(), vid)
				}
				srcT := val.Arg(0).Type()
				if !srcT.IsTuple() {
					return fmt.Errorf("goir: %s v%d OpExtractTuple arg has kind=%v, want TypeTuple", fn.Sym(), vid, srcT.Kind())
				}
				if vd.auxInt < 0 || vd.auxInt >= int64(srcT.NumTupleElems()) {
					return fmt.Errorf("goir: %s v%d OpExtractTuple index %d out of range [0, %d)", fn.Sym(), vid, vd.auxInt, srcT.NumTupleElems())
				}
				if !typesMatch(val.Type(), srcT.TupleElem(int(vd.auxInt))) {
					return fmt.Errorf("goir: %s v%d OpExtractTuple[%d] type mismatch", fn.Sym(), vid, vd.auxInt)
				}
			}
		}
	}
	dt := fn.DomTree()
	if err := dt.VerifySSA(fn); err != nil {
		return err
	}
	return verifyMemChain(fn, dt)
}

type memStateKind uint8

const (
	memUnknown  memStateKind = iota // Not yet visited during dataflow
	memNone                         // No live memory state yet (before OpInitMem / pure function)
	memKnown                        // Exact single live TypeMem ValueID
	memConflict                     // Divergent predecessor memory states without a merging memory Phi
)

type memState struct {
	kind memStateKind
	val  ssa.ValueID
}

func joinMemState(a, b memState) memState {
	if a.kind == memUnknown {
		return b
	}
	if b.kind == memUnknown {
		return a
	}
	if a.kind == memConflict || b.kind == memConflict {
		return memState{kind: memConflict}
	}
	if a.kind == b.kind && a.val == b.val {
		return a
	}
	return memState{kind: memConflict}
}

func isTupleWithTrailingMem(t Type) bool {
	return t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMem()
}

// verifyMemChain verifies single-live-memory-state linearity along every
// reachable CFG path (matching Go cmd/compile/internal/ssa's memCheck):
//   - At most one OpInitMem (in entry block 0) and at most one TypeMem OpPhi
//     per basic block.
//   - Every memory-consuming instruction (OpCall, OpLoad, OpStore, etc.) MUST
//     consume the exact currently live memory state along that path (never a
//     stale pre-call token).
//   - Every reachable predecessor edge entering a TypeMem OpPhi MUST carry
//     that predecessor block's exact final outgoing memory state.
//   - Mutually exclusive branches may independently start from the same
//     dominating memory token and merge their resulting tokens via a TypeMem OpPhi.
func verifyMemChain(fn Func, dt *ssa.DomTree) error {
	rec := fn.rec
	nBlocks := len(rec.blocks)
	rpo := dt.RPO()
	reachable := make([]bool, nBlocks)
	for _, b := range rpo {
		reachable[b] = true
	}

	blockMemPhi := make([]ssa.ValueID, nBlocks)
	localLastMem := make([]ssa.ValueID, nBlocks)
	seenInitMem := false

	// Pass 1: Check structural OpInitMem / memory-OpPhi uniqueness and locate each
	// reachable block's final locally-defined TypeMem value.
	for _, b := range rpo {
		bd := &rec.blocks[b]
		for _, vid := range bd.values {
			vd := &rec.values[vid]
			val := Value{rec: vd, fn: rec}
			switch vd.op {
			case OpInitMem:
				if b != 0 {
					return fmt.Errorf("goir: %s v%d OpInitMem must reside in entry block 0", fn.Sym(), vid)
				}
				if seenInitMem {
					return fmt.Errorf("goir: %s duplicate OpInitMem v%d", fn.Sym(), vid)
				}
				seenInitMem = true
				localLastMem[b] = vid
			case OpPhi:
				if val.IsMemToken() {
					if blockMemPhi[b] != ssa.NoValue {
						return fmt.Errorf("goir: %s b%d has multiple memory OpPhi nodes (v%d and v%d)", fn.Sym(), b, blockMemPhi[b], vid)
					}
					blockMemPhi[b] = vid
					localLastMem[b] = vid
				}
			default:
				if val.IsMemToken() {
					localLastMem[b] = vid
				}
			}
		}
	}

	// Pass 2: Forward dataflow fixed point for block-entry and block-exit memory states.
	inMem := make([]memState, nBlocks)
	outMem := make([]memState, nBlocks)
	inMem[0] = memState{kind: memNone}
	if localLastMem[0] != ssa.NoValue {
		outMem[0] = memState{kind: memKnown, val: localLastMem[0]}
	} else {
		outMem[0] = memState{kind: memNone}
	}
	for _, b := range rpo[1:] {
		if blockMemPhi[b] != ssa.NoValue {
			inMem[b] = memState{kind: memKnown, val: blockMemPhi[b]}
			outMem[b] = memState{kind: memKnown, val: localLastMem[b]}
		}
	}

	changed := true
	for changed {
		changed = false
		for _, b := range rpo[1:] {
			if blockMemPhi[b] != ssa.NoValue {
				continue
			}
			bd := &rec.blocks[b]
			joined := memState{kind: memUnknown}
			for _, p := range bd.preds {
				if !reachable[p] {
					continue
				}
				joined = joinMemState(joined, outMem[p])
			}
			if joined != inMem[b] {
				inMem[b] = joined
				changed = true
			}
			nextOut := joined
			if localLastMem[b] != ssa.NoValue {
				nextOut = memState{kind: memKnown, val: localLastMem[b]}
			}
			if nextOut != outMem[b] {
				outMem[b] = nextOut
				changed = true
			}
		}
	}

	// Pass 3: Verify every memory-Phi incoming edge and every in-block memory transition.
	for _, b := range rpo {
		bd := &rec.blocks[b]
		if phiID := blockMemPhi[b]; phiID != ssa.NoValue {
			phiVal := fn.Value(phiID)
			for k, p := range bd.preds {
				if !reachable[p] {
					continue
				}
				arg := phiVal.ArgID(k)
				if outMem[p].kind != memKnown || outMem[p].val != arg {
					return fmt.Errorf("goir: %s b%d memory OpPhi v%d pred[%d]=b%d uses stale/wrong mem v%d, want predecessor final mem v%d",
						fn.Sym(), b, phiID, k, p, arg, outMem[p].val)
				}
			}
		}

		cur := inMem[b]
		pendingTupleCall := ssa.NoValue
		for _, vid := range bd.values {
			vd := &rec.values[vid]
			val := Value{rec: vd, fn: rec}

			if vd.op == OpInitMem {
				if cur.kind != memNone || pendingTupleCall != ssa.NoValue {
					return fmt.Errorf("goir: %s b%d OpInitMem v%d must precede all memory operations", fn.Sym(), b, vid)
				}
				cur = memState{kind: memKnown, val: vid}
				continue
			}
			if vd.op == OpPhi {
				continue
			}

			// Tuple-result memory projection resolves the pending memory-updating call.
			if vd.op == OpExtractTuple && val.IsMemToken() {
				srcID := val.ArgID(0)
				srcT := fn.Value(srcID).Type()
				if pendingTupleCall == ssa.NoValue || srcID != pendingTupleCall || vd.auxInt != int64(srcT.NumTupleElems()-1) {
					return fmt.Errorf("goir: %s b%d OpExtractTuple v%d extracts stale or duplicate TypeMem from v%d", fn.Sym(), b, vid, srcID)
				}
				cur = memState{kind: memKnown, val: vid}
				pendingTupleCall = ssa.NoValue
				continue
			}

			// Any instruction consuming memory must consume the exact live memory token.
			if vd.mem != ssa.NoValue {
				if pendingTupleCall != ssa.NoValue {
					return fmt.Errorf("goir: %s b%d v%d consumes memory v%d before extracting TypeMem from pending call v%d",
						fn.Sym(), b, vid, vd.mem, pendingTupleCall)
				}
				if cur.kind != memKnown || cur.val != vd.mem {
					return fmt.Errorf("goir: %s b%d v%d consumes stale memory v%d (live memory is v%d)",
						fn.Sym(), b, vid, vd.mem, cur.val)
				}
			}

			// Advance live memory state on memory-updating instructions.
			if isTupleWithTrailingMem(val.Type()) {
				if vd.mem == ssa.NoValue {
					return fmt.Errorf("goir: %s b%d tuple-mem op v%d missing incoming TypeMem", fn.Sym(), b, vid)
				}
				pendingTupleCall = vid
				cur = memState{kind: memConflict}
			} else if val.IsMemToken() {
				if vd.mem == ssa.NoValue {
					return fmt.Errorf("goir: %s b%d memory-producing op v%d missing incoming TypeMem", fn.Sym(), b, vid)
				}
				cur = memState{kind: memKnown, val: vid}
			}
		}

		if pendingTupleCall != ssa.NoValue {
			return fmt.Errorf("goir: %s b%d dropped post-call TypeMem projection of v%d", fn.Sym(), b, pendingTupleCall)
		}
	}
	return nil
}

// Verify performs complete read-only publication validation across p:
//  1. All forward-declared named types have been completed.
//  2. All same-package OpCall sites match their callee's current signature.
//  3. Every defined function (NumBlocks() > 0) has valid terminators, valid
//     OpParam/OpInitMem/OpPhi invariants, and passes ssa.BuildDomTree().VerifySSA().
func (p *Package) Verify() error {
	if p == nil {
		return nil
	}
	for i := range p.types {
		if p.types[i].incomplete {
			return fmt.Errorf("goir: incomplete forward-declared type %q (TypeID %d)", p.types[i].name, i)
		}
	}
	if err := p.VerifyCalls(); err != nil {
		return err
	}
	for _, rec := range p.funcs {
		if err := verifyFuncGoIR(Func{rec: rec}); err != nil {
			return err
		}
	}
	return nil
}
