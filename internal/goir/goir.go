// Package goir defines Layer 1 (Go-semantic SSA IR) consumed across Stages 2-5.
// All types, blocks, values, and operands live in flat arenas for cache locality
// and low GC pointer density, while exposing object-oriented handles and methods.
package goir

import (
	"crypto/sha256"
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
func (v Value) IsNoScan() bool            { return v.HasFlag(FlagNoScan) }
func (v Value) IsInBounds() bool          { return v.HasFlag(FlagInBounds) }
func (v Value) IsNonNil() bool            { return v.HasFlag(FlagNonNil) }
func (v Value) UsesDStack() bool          { return v.HasFlag(FlagDStack) }
func (v Value) SymName() string           { return v.fn.pkg.Symbol(v.rec.auxSym) }

type blockData struct {
	id       ssa.BlockID
	preds    []ssa.BlockID
	succs    []ssa.BlockID
	values   []ssa.ValueID
	term     TermKind
	termArgs []ssa.ValueID
	targets  []ssa.BlockID
	swCases  []int64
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
	committed      bool // Stored on shared record so copying FuncBuilder (alias := *fb) cannot bypass commit sealing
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

// FuncBuilder is a single-owner mutable function builder used during Stage 2
// construction or Stage 4/5 transformation passes prior to committing into a
// mutable Package via AddFunc or ReplaceFunc. Commit state lives inside the
// shared funcData record so even copying the struct (alias := *fb) cannot
// mutate or re-commit a function after AddFunc or ReplaceFunc seals it.
type FuncBuilder struct {
	rec *funcData
}

func (fb *FuncBuilder) requireOpen() {
	if fb == nil || fb.rec == nil {
		panic("goir: nil FuncBuilder")
	}
	if fb.rec.committed {
		panic("goir: FuncBuilder already committed to Package")
	}
	fb.rec.pkg.requireMutable()
}

func (fb *FuncBuilder) validValueID(id ssa.ValueID) bool {
	return id != ssa.NoValue && uint64(id) < uint64(len(fb.rec.values))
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
	if !fb.rec.pkg.validTypeID(id) || fb.rec.pkg.types[id].kind != TypeFunc {
		panic("goir: FuncBuilder.SetSigID requires a valid TypeFunc TypeID in target Package")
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

// ResetCFG clears all blocks, values, and operand arenas on an open builder so
// a transformation pass can reconstruct a function's CFG from scratch (for
// example, rewriting callers after a callee's signature changes).
func (fb *FuncBuilder) ResetCFG() {
	fb.requireOpen()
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

// SetBlockTerm sets block blk's terminator and successor edges, maintaining
// predecessor/successor lists for intra-stage SSA analyses via View().
func (fb *FuncBuilder) SetBlockTerm(blk ssa.BlockID, term TermKind, targets ...ssa.BlockID) {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.SetBlockTerm BlockID out of range")
	}
	for _, tgt := range targets {
		if uint64(tgt) >= uint64(len(fb.rec.blocks)) {
			panic("goir: FuncBuilder.SetBlockTerm target BlockID out of range")
		}
	}
	// Detach previous outgoing edges from blk.
	for _, oldTgt := range fb.rec.blocks[blk].succs {
		preds := fb.rec.blocks[oldTgt].preds
		for i := range preds {
			if preds[i] == blk {
				fb.rec.blocks[oldTgt].preds = append(preds[:i], preds[i+1:]...)
				break
			}
		}
	}
	fb.rec.blocks[blk].term = term
	fb.rec.blocks[blk].targets = slices.Clone(targets)
	fb.rec.blocks[blk].succs = slices.Clone(targets)
	for _, tgt := range targets {
		fb.rec.blocks[tgt].preds = append(fb.rec.blocks[tgt].preds, blk)
	}
}

// AddInitMem appends an OpInitMem value in block blk and returns its ValueID.
func (fb *FuncBuilder) AddInitMem(blk ssa.BlockID) ssa.ValueID {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.AddInitMem BlockID out of range")
	}
	fb.ensureValueZero()
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpInitMem,
		mem:     ssa.NoValue,
	})
	fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, vid)
	return vid
}

// AddParam appends an OpParam value of typeID in block blk and returns its ValueID.
func (fb *FuncBuilder) AddParam(blk ssa.BlockID, typeID TypeID) ssa.ValueID {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.AddParam BlockID out of range")
	}
	if !fb.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddParam TypeID out of range")
	}
	fb.ensureValueZero()
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpParam,
		typeID:  typeID,
		mem:     ssa.NoValue,
	})
	fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, vid)
	return vid
}

// AddCall appends an OpCall instruction to block blk invoking targetSym.
// Validates block, symbol, result type, operand count (<= 65535), and every
// memory/argument ValueID BEFORE mutating fb's arenas.
func (fb *FuncBuilder) AddCall(blk ssa.BlockID, mem ssa.ValueID, targetSym SymID, resultType TypeID, args ...ssa.ValueID) ssa.ValueID {
	fb.requireOpen()
	if uint64(blk) >= uint64(len(fb.rec.blocks)) {
		panic("goir: FuncBuilder.AddCall BlockID out of range")
	}
	if !fb.rec.pkg.validSymID(targetSym) {
		panic("goir: FuncBuilder.AddCall SymID out of range")
	}
	if !fb.rec.pkg.validTypeID(resultType) {
		panic("goir: FuncBuilder.AddCall result TypeID out of range")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: FuncBuilder.AddCall operand count exceeds uint16 limit (65535)")
	}
	if uint64(len(fb.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: FuncBuilder.AddCall operand arena exceeds uint32 capacity")
	}
	if mem != ssa.NoValue && !fb.validValueID(mem) {
		panic("goir: FuncBuilder.AddCall memory token ValueID out of range")
	}
	for _, arg := range args {
		if !fb.validValueID(arg) {
			panic("goir: FuncBuilder.AddCall argument ValueID out of range")
		}
	}
	fb.ensureValueZero()
	argOff := uint32(len(fb.rec.args))
	fb.rec.args = append(fb.rec.args, args...)
	vid := ssa.ValueID(len(fb.rec.values))
	fb.rec.values = append(fb.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpCall,
		typeID:  resultType,
		mem:     mem,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxSym:  targetSym,
	})
	fb.rec.blocks[blk].values = append(fb.rec.blocks[blk].values, vid)
	return vid
}

// View returns a live, strictly read-only ssa.FuncView over fb's in-progress CFG
// so intra-stage passes (opt, coro) can recompute dominator trees, loops, and
// liveness after modifying blocks/values prior to committing fb. The returned
// view (and any BlockView obtained from it) is valid ONLY while fb remains open
// and panics if queried after fb is committed or its Package is frozen.
func (fb *FuncBuilder) View() ssa.FuncView {
	fb.requireOpen()
	return builderFuncView{fb: fb}
}

func (fb *FuncBuilder) DomTree() *ssa.DomTree { return ssa.BuildDomTree(fb.View()) }
func (fb *FuncBuilder) Loops() []*ssa.Loop    { return fb.DomTree().Loops(fb.View()) }
func (fb *FuncBuilder) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(fb.View(), track)
}
func (fb *FuncBuilder) Verify() error { return fb.DomTree().VerifySSA(fb.View()) }

type builderFuncView struct {
	fb *FuncBuilder
}

var _ ssa.FuncView = builderFuncView{}

func (v builderFuncView) NumBlocks() int {
	v.fb.requireOpen()
	return len(v.fb.rec.blocks)
}

func (v builderFuncView) NumValues() int {
	v.fb.requireOpen()
	return len(v.fb.rec.values)
}

func (v builderFuncView) EntryBlock() ssa.BlockID {
	v.fb.requireOpen()
	return 0
}

func (v builderFuncView) BlockView(id ssa.BlockID) ssa.BlockView {
	v.fb.requireOpen()
	if uint64(id) >= uint64(len(v.fb.rec.blocks)) {
		panic("goir: builderFuncView.BlockView BlockID out of range")
	}
	return builderBlockView{fb: v.fb, id: id}
}

func (v builderFuncView) ValueBlock(id ssa.ValueID) ssa.BlockID {
	v.fb.requireOpen()
	return v.fb.rec.values[id].blockID
}

func (v builderFuncView) NumValueArgs(id ssa.ValueID) int {
	v.fb.requireOpen()
	return int(v.fb.rec.values[id].argLen)
}

func (v builderFuncView) ValueArg(id ssa.ValueID, i int) ssa.ValueID {
	v.fb.requireOpen()
	val := &v.fb.rec.values[id]
	return v.fb.rec.args[val.argOff : val.argOff+uint32(val.argLen)][i]
}

func (v builderFuncView) ValueMem(id ssa.ValueID) ssa.ValueID {
	v.fb.requireOpen()
	return v.fb.rec.values[id].mem
}

func (v builderFuncView) IsPhi(id ssa.ValueID) bool {
	v.fb.requireOpen()
	return v.fb.rec.values[id].op == OpPhi
}

type builderBlockView struct {
	fb *FuncBuilder
	id ssa.BlockID
}

var _ ssa.BlockView = builderBlockView{}

func (b builderBlockView) BlockID() ssa.BlockID {
	b.fb.requireOpen()
	return b.fb.rec.blocks[b.id].id
}

func (b builderBlockView) NumPreds() int {
	b.fb.requireOpen()
	return len(b.fb.rec.blocks[b.id].preds)
}

func (b builderBlockView) Pred(i int) ssa.BlockID {
	b.fb.requireOpen()
	return b.fb.rec.blocks[b.id].preds[i]
}

func (b builderBlockView) NumSuccs() int {
	b.fb.requireOpen()
	return len(b.fb.rec.blocks[b.id].succs)
}

func (b builderBlockView) Succ(i int) ssa.BlockID {
	b.fb.requireOpen()
	return b.fb.rec.blocks[b.id].succs[i]
}

func (b builderBlockView) NumValues() int {
	b.fb.requireOpen()
	return len(b.fb.rec.blocks[b.id].values)
}

func (b builderBlockView) ValueID(i int) ssa.ValueID {
	b.fb.requireOpen()
	return b.fb.rec.blocks[b.id].values[i]
}

func (b builderBlockView) NumTermArgs() int {
	b.fb.requireOpen()
	return len(b.fb.rec.blocks[b.id].termArgs)
}

func (b builderBlockView) TermArg(i int) ssa.ValueID {
	b.fb.requireOpen()
	return b.fb.rec.blocks[b.id].termArgs[i]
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
	cp := &funcData{
		sym:            sym,
		sigID:          fn.rec.sigID,
		policy:         policy,
		targetFeatures: targetFeatures,
		blocks:         make([]blockData, len(fn.rec.blocks)),
		values:         slices.Clone(fn.rec.values),
		args:           slices.Clone(fn.rec.args),
		pkg:            dst,
	}
	for i := range fn.rec.blocks {
		b := &fn.rec.blocks[i]
		cp.blocks[i] = blockData{
			id:       b.id,
			preds:    slices.Clone(b.preds),
			succs:    slices.Clone(b.succs),
			values:   slices.Clone(b.values),
			term:     b.term,
			termArgs: slices.Clone(b.termArgs),
			targets:  slices.Clone(b.targets),
			swCases:  slices.Clone(b.swCases),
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
func (fn Func) Verify() error { return fn.DomTree().VerifySSA(fn) }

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
	pkgPath   string
	wordSize  int64 // Target Go pointer/word storage width (4 or 8; defaults to 8)
	addrSize  int64 // Target physical C address width (4 or 8, <= wordSize; defaults to wordSize)
	frozen    atomic.Bool
	parent    *Package
	baseTypes int
	baseSyms  int
	types     []typeRecord
	symbols   []string
	globals   []Global
	funcs     []*funcData
	funcIndex map[string]int
	initSyms  []SymID
	embeds    []EmbedBlob
	summary   *RawSummary // Private deep-cloned L2 IPA metadata
}

// NewPackage creates a mutable root Package configured with the target's Go word
// width (goWordSize: 4 or 8) and physical C address width (physAddrSize: 4 or 8,
// <= goWordSize).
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
	}
}

// Freeze verifies same-package call-site signature consistency (via VerifyCalls)
// and permanently seals p against further mutation so it can be shared safely
// across concurrent Stage 3-6 workers and multiple derived build targets.
// Panics (leaving p unfrozen) if any same-package OpCall mismatches its callee's
// signature.
func (p *Package) Freeze() {
	if p == nil || p.frozen.Load() {
		return
	}
	if err := p.VerifyCalls(); err != nil {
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
func (p *Package) Type(id TypeID) Type        { return Type{rec: &p.types[id], pkg: p} }
func (p *Package) NumSymbols() int            { return len(p.symbols) }
func (p *Package) validSymID(id SymID) bool   { return uint64(id) < uint64(len(p.symbols)) }
func (p *Package) Symbol(id SymID) string     { return p.symbols[id] }
func (p *Package) Policy() PkgPolicy          { return PkgPolicy{pkgPath: p.pkgPath} }
func (p *Package) NumFuncs() int              { return len(p.funcs) }
func (p *Package) FuncAt(i int) Func          { return Func{rec: p.funcs[i]} }
func (p *Package) OwnsFunc(fn Func) bool      { return p != nil && fn.rec != nil && fn.rec.pkg == p }
func (p *Package) NumGlobals() int            { return len(p.globals) }
func (p *Package) Global(i int) Global        { return p.globals[i] }
func (p *Package) NumEmbeds() int             { return len(p.embeds) }
func (p *Package) Embed(i int) EmbedBlob      { return p.embeds[i] }
func (p *Package) NumInitSyms() int           { return len(p.initSyms) }
func (p *Package) InitSym(i int) SymID        { return p.initSyms[i] }
func (p *Package) Summary() *RawSummary       { return cloneRawSummary(p.summary) }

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
		pkgPath:   p.pkgPath,
		wordSize:  ws,
		addrSize:  as,
		parent:    p,
		baseTypes: len(p.types),
		baseSyms:  len(p.symbols),
		types:     slices.Clone(p.types),
		symbols:   slices.Clone(p.symbols),
		globals:   slices.Clone(p.globals),
		funcs:     slices.Clone(p.funcs),
		funcIndex: maps.Clone(p.funcIndex),
		initSyms:  slices.Clone(p.initSyms),
		embeds:    slices.Clone(p.embeds),
		summary:   cloneRawSummary(p.summary),
	}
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
	p.requireMutable()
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

func typesMatch(a, b Type) bool {
	return typesMatchSeen(a, b, nil)
}

func typesMatchSeen(a, b Type, seen map[[2]*typeRecord]bool) bool {
	if !a.Valid() || !b.Valid() {
		return !a.Valid() && !b.Valid()
	}
	if a.pkg == b.pkg && a.rec.id == b.rec.id {
		return true
	}
	if a.rec.kind != b.rec.kind || a.rec.size != b.rec.size || a.rec.align != b.rec.align ||
		a.rec.hostLayout != b.rec.hostLayout || a.rec.callConv != b.rec.callConv ||
		a.rec.variadic != b.rec.variadic || a.rec.arrayLen != b.rec.arrayLen ||
		a.rec.chanDir != b.rec.chanDir || a.rec.name != b.rec.name {
		return false
	}
	switch a.rec.kind {
	case TypePointer, TypeArray, TypeSlice, TypeChan, TypeVector:
		pair := [2]*typeRecord{a.rec, b.rec}
		if seen[pair] {
			return true
		}
		if seen == nil {
			seen = make(map[[2]*typeRecord]bool)
		}
		seen[pair] = true
		return typesMatchSeen(a.Elem(), b.Elem(), seen)
	case TypeMap:
		return typesMatchSeen(a.Key(), b.Key(), seen) && typesMatchSeen(a.Elem(), b.Elem(), seen)
	case TypeStruct:
		pair := [2]*typeRecord{a.rec, b.rec}
		if seen[pair] {
			return true
		}
		if seen == nil {
			seen = make(map[[2]*typeRecord]bool)
		}
		seen[pair] = true
		if len(a.rec.fields) != len(b.rec.fields) {
			return false
		}
		for i := range a.rec.fields {
			if a.rec.fields[i].Name != b.rec.fields[i].Name || a.rec.fields[i].Offset != b.rec.fields[i].Offset ||
				!typesMatchSeen(a.FieldType(i), b.FieldType(i), seen) {
				return false
			}
		}
	case TypeFunc:
		if len(a.rec.params) != len(b.rec.params) || len(a.rec.results) != len(b.rec.results) {
			return false
		}
		for i := range a.rec.params {
			if !typesMatchSeen(a.Param(i), b.Param(i), seen) {
				return false
			}
		}
		for i := range a.rec.results {
			if !typesMatchSeen(a.Result(i), b.Result(i), seen) {
				return false
			}
		}
	}
	return true
}

// VerifyCalls checks that every same-package OpCall instruction in p matches its
// resolved callee's current signature (argument arity, fixed-parameter types,
// and result type). Called automatically by Verify() and Freeze() so a pass
// cannot publish a derived package after changing a callee's signature without
// updating its callers.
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
			calleeSym := val.SymName()
			callee := p.Func(calleeSym)
			if !callee.Valid() {
				continue // Cross-package or external symbol; verified against IPA/import metadata.
			}
			sig := callee.Sig()
			nParams := sig.NumParams()
			gotArgs := val.NumArgs()
			if sig.IsVariadic() {
				if nParams == 0 || gotArgs < nParams-1 {
					return fmt.Errorf("goir: call in %s (v%d) to variadic %s passes %d args, want at least %d",
						fn.Sym(), vd.id, calleeSym, gotArgs, max(0, nParams-1))
				}
			} else if gotArgs != nParams {
				return fmt.Errorf("goir: call in %s (v%d) to %s passes %d args, want %d",
					fn.Sym(), vd.id, calleeSym, gotArgs, nParams)
			}
			fixedParams := nParams
			if sig.IsVariadic() {
				fixedParams = nParams - 1
			}
			for i := range fixedParams {
				argVal := val.Arg(i)
				if !typesMatch(argVal.Type(), sig.Param(i)) {
					return fmt.Errorf("goir: call in %s (v%d) to %s arg %d type kind=%v size=%d, want kind=%v size=%d",
						fn.Sym(), vd.id, calleeSym, i, argVal.Type().Kind(), argVal.Type().Size(), sig.Param(i).Kind(), sig.Param(i).Size())
				}
			}
			switch sig.NumResults() {
			case 0:
				if val.Type().Kind() != TypeVoid {
					return fmt.Errorf("goir: call in %s (v%d) to void %s has result kind=%v, want TypeVoid",
						fn.Sym(), vd.id, calleeSym, val.Type().Kind())
				}
			case 1:
				if !typesMatch(val.Type(), sig.Result(0)) {
					return fmt.Errorf("goir: call in %s (v%d) to %s has result kind=%v size=%d, want kind=%v size=%d",
						fn.Sym(), vd.id, calleeSym, val.Type().Kind(), val.Type().Size(), sig.Result(0).Kind(), sig.Result(0).Size())
				}
			default:
				resT := val.Type()
				if resT.Kind() != TypeStruct || resT.NumFields() != sig.NumResults() {
					return fmt.Errorf("goir: call in %s (v%d) to multi-result %s has result kind=%v fields=%d, want tuple of %d",
						fn.Sym(), vd.id, calleeSym, resT.Kind(), resT.NumFields(), sig.NumResults())
				}
				for i := range sig.NumResults() {
					if !typesMatch(resT.FieldType(i), sig.Result(i)) {
						return fmt.Errorf("goir: call in %s (v%d) to %s result field %d mismatch",
							fn.Sym(), vd.id, calleeSym, i)
					}
				}
			}
		}
	}
	return nil
}

func (p *Package) Verify() error {
	if err := p.VerifyCalls(); err != nil {
		return err
	}
	for _, rec := range p.funcs {
		if err := (Func{rec: rec}).Verify(); err != nil {
			return err
		}
	}
	return nil
}
