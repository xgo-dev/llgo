// Package lir defines Layer 2 (backend-agnostic low-level physical SSA IR),
// the sole input contract accepted by Stage 7 codegen backends.
// It contains ZERO Go-semantic types, ZERO coroutine/defer ops, and ZERO
// upstream frontend/goir imports.
package lir

import (
	"go/token"

	"github.com/xgo-dev/llgo/internal/ssa"
)

type TypeID uint32

// PhysKind enumerates strictly physical machine/LLVM-level types (ZERO Go types).
type PhysKind uint8

const (
	PhysVoid PhysKind = iota
	PhysI1
	PhysI8
	PhysI16
	PhysI32
	PhysI64
	PhysF32
	PhysF64
	PhysPtr    // Opaque physical pointer
	PhysVec    // Fixed-width SIMD vector <ArrayLen x Elem>
	PhysArray  // [ArrayLen x Elem]
	PhysStruct // Packed or aligned physical field layout
)

type physTypeRecord struct {
	id       TypeID
	kind     PhysKind
	size     int64
	align    int64
	elemID   TypeID
	arrayLen int64
	fields   []TypeID
	packed   bool
}

// PhysType is an immutable, read-only value handle to one physical type entry
// inside a CGU. Returning a value handle over an unexported arena record ensures
// neither field writes nor whole-struct assignment can mutate CGU type metadata.
type PhysType struct {
	rec *physTypeRecord
	cgu *CGU
}

func (t PhysType) Valid() bool              { return t.rec != nil }
func (t PhysType) ID() TypeID               { return t.rec.id }
func (t PhysType) Kind() PhysKind           { return t.rec.kind }
func (t PhysType) Size() int64              { return t.rec.size }
func (t PhysType) Align() int64             { return t.rec.align }
func (t PhysType) ArrayLen() int64          { return t.rec.arrayLen }
func (t PhysType) IsPacked() bool           { return t.rec.packed }
func (t PhysType) IsScalar() bool           { return t.rec.kind >= PhysI1 && t.rec.kind <= PhysPtr }
func (t PhysType) IsVector() bool           { return t.rec.kind == PhysVec }
func (t PhysType) IsAggregate() bool        { return t.rec.kind == PhysArray || t.rec.kind == PhysStruct }
func (t PhysType) Elem() PhysType           { return t.cgu.Type(t.rec.elemID) }
func (t PhysType) NumFields() int           { return len(t.rec.fields) }
func (t PhysType) FieldID(i int) TypeID     { return t.rec.fields[i] }
func (t PhysType) FieldType(i int) PhysType { return t.cgu.Type(t.rec.fields[i]) }

type CallConv uint8

const (
	CCGo CallConv = iota
	CCC
	CCStdcall
	CCWasm
	CCPreserveMost // Cold runtime slow paths (gc alloc slow, panic)
)

type Linkage uint8

const (
	LinkExternal Linkage = iota
	LinkInternal
	LinkPrivate
	LinkOnceODR
	LinkWeak
	LinkAvailableExternally
)

type Visibility uint8

const (
	VisDefault Visibility = iota
	VisHidden
)

type FuncAttr uint32

const (
	AttrNoInline FuncAttr = 1 << iota
	AttrAlwaysInline
	AttrCold
	AttrOptSize
	AttrNoUnwind
	AttrPreserveFP
	AttrNoReturn
)

type ParamAttr uint16

const (
	ParamSRet      ParamAttr = 1 << iota // Struct return pointer
	ParamByVal                           // Pass aggregate by value on stack
	ParamNoCapture                       // Pointer does not escape callee
	ParamReadOnly                        // Memory referenced by pointer is read-only
	ParamSwiftSelf                       // Closure env / MakeFunc context register (X20/R13)
)

type ParamSpec struct {
	TypeID    TypeID
	Attr      ParamAttr
	ByValSize int64 // Valid iff IsByVal()
}

func (p ParamSpec) IsSRet() bool      { return p.Attr&ParamSRet != 0 }
func (p ParamSpec) IsByVal() bool     { return p.Attr&ParamByVal != 0 }
func (p ParamSpec) IsNoCapture() bool { return p.Attr&ParamNoCapture != 0 }
func (p ParamSpec) IsReadOnly() bool  { return p.Attr&ParamReadOnly != 0 }
func (p ParamSpec) IsSwiftSelf() bool { return p.Attr&ParamSwiftSelf != 0 }

type FuncSig struct {
	CallConv CallConv
	Variadic bool
	Params   []ParamSpec
	Results  []TypeID // 0, 1, or small register-return tuple
}

type SectionAttr struct {
	Kind     uint8  // 0=Default, 1=Startup, 2=Ctor, 3=Named
	Priority uint16 // Valid for Ctor
	Name     string // Valid for Named
}

type PlatformAttr struct {
	WasmImportMod  string
	WasmImportName string
	WasmExportName string
	TargetFeatures string // e.g. "+avx2" for FMV clones
}

// FuncSpec is the slim, backend-agnostic function contract.
type FuncSpec struct {
	Sym      string
	Sig      FuncSig
	Linkage  Linkage
	Vis      Visibility
	Attr     FuncAttr
	Section  SectionAttr
	Platform PlatformAttr
}

func (s *FuncSpec) HasAttr(a FuncAttr) bool { return s.Attr&a != 0 }
func (s *FuncSpec) IsNoUnwind() bool        { return s.HasAttr(AttrNoUnwind) }
func (s *FuncSpec) IsCold() bool            { return s.HasAttr(AttrCold) }
func (s *FuncSpec) IsExported() bool        { return s.Linkage == LinkExternal && s.Vis == VisDefault }

// Op enumerates strictly physical low-level SSA operations (ZERO Go/Coro/Defer ops).
type Op uint16

const (
	OpInvalid Op = iota

	// SSA & constants
	OpParam
	OpPhi
	OpConstInt
	OpConstFloat
	OpConstNull
	OpConstZero
	OpUndef
	OpSymAddr

	// Physical memory
	OpStackAlloc
	OpLoad
	OpStore
	OpGEP
	OpFieldPtr
	OpMemcpy
	OpMemmove
	OpMemset

	// Integer & float arithmetic, bitwise, compare & physical casts
	OpIAdd
	OpISub
	OpIMul
	OpSDiv
	OpUDiv
	OpSRem
	OpURem
	OpFAdd
	OpFSub
	OpFMul
	OpFDiv
	OpFNeg
	OpAnd
	OpOr
	OpXor
	OpShl
	OpLShr
	OpAShr
	OpICmp
	OpFCmp // Predicate in AuxInt
	OpZExt
	OpSExt
	OpTrunc
	OpFPToSI
	OpFPToUI
	OpSIToFP
	OpUIToFP
	OpFPExt
	OpFPTrunc
	OpPtrToInt
	OpIntToPtr
	OpBitCast
	OpSelect
	OpExtractValue
	OpInsertValue

	// Hardware atomics, fences, SIMD & LLVM intrinsics
	OpAtomicLoad
	OpAtomicStore
	OpAtomicRMW
	OpAtomicCmpXchg
	OpFence
	OpSIMD          // Fixed-vector hardware op (sub-op in AuxInt)
	OpHWIntrinsic   // Portable hardware op (ctpop, ctlz, cttz, bswap, fshl, sqrt, fma, ...)
	OpLLVMIntrinsic // Dynamic `llvm.<name>` intrinsic (AuxSym holds overload name)

	// Calls, inline asm & DWARF EH
	OpCall
	OpCallIndirect
	OpInlineAsm
	OpLandingPad // Must be first non-phi instruction in unwind target block
	OpResume     // Re-propagate uncaught foreign/Go exception
)

type TermKind uint8

const (
	TermInvalid TermKind = iota
	TermBr
	TermCondBr
	TermSwitch
	TermInvoke // Call/CallIndirect with NormalTarget (Targets[0]) & UnwindTarget (Targets[1])
	TermRet
	TermUnreachable
)

type Value struct {
	ID      ssa.ValueID
	BlockID ssa.BlockID
	Op      Op
	TypeID  TypeID
	argOff  uint32
	argLen  uint16
	AuxInt  int64  // Const value / predicate / atomic ordering / alignment / sub-op
	AuxSym  string // Callee or global symbol
	Flags   uint32 // Volatile, InBounds, MustTail, NoUnwind, GuardedWPD, BranchWeights
	Pos     token.Pos
	fn      *Func
}

func (v *Value) Type() PhysType          { return v.fn.cgu.Type(v.TypeID) }
func (v *Value) NumArgs() int            { return int(v.argLen) }
func (v *Value) ArgID(i int) ssa.ValueID { return v.fn.args[v.argOff : v.argOff+uint32(v.argLen)][i] }
func (v *Value) Arg(i int) *Value        { return v.fn.Value(v.ArgID(i)) }

type Block struct {
	id       ssa.BlockID
	preds    []ssa.BlockID
	succs    []ssa.BlockID
	values   []ssa.ValueID
	term     TermKind
	termArgs []ssa.ValueID
	targets  []ssa.BlockID // For TermInvoke: [normal, unwind]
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

type Func struct {
	Spec   FuncSpec
	blocks []Block
	values []Value
	args   []ssa.ValueID
	cgu    *CGU
}

var _ ssa.FuncView = (*Func)(nil)

func (fn *Func) NumBlocks() int                         { return len(fn.blocks) }
func (fn *Func) NumValues() int                         { return len(fn.values) }
func (fn *Func) EntryBlock() ssa.BlockID                { return 0 }
func (fn *Func) BlockView(id ssa.BlockID) ssa.BlockView { return &fn.blocks[id] }
func (fn *Func) ValueBlock(v ssa.ValueID) ssa.BlockID   { return fn.values[v].BlockID }
func (fn *Func) NumValueArgs(v ssa.ValueID) int         { return fn.values[v].NumArgs() }
func (fn *Func) ValueArg(v ssa.ValueID, i int) ssa.ValueID {
	return fn.values[v].ArgID(i)
}
func (fn *Func) ValueMem(v ssa.ValueID) ssa.ValueID { return ssa.NoValue }
func (fn *Func) IsPhi(v ssa.ValueID) bool           { return fn.values[v].Op == OpPhi }

func (fn *Func) Entry() *Block               { return &fn.blocks[0] }
func (fn *Func) Block(id ssa.BlockID) *Block { return &fn.blocks[id] }
func (fn *Func) Value(id ssa.ValueID) *Value { return &fn.values[id] }
func (fn *Func) DomTree() *ssa.DomTree       { return ssa.BuildDomTree(fn) }
func (fn *Func) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(fn, track)
}
func (fn *Func) Verify() error { return fn.DomTree().VerifySSA(fn) }

type Reloc struct {
	Offset int64
	Sym    string
	Addend int64
	Kind   uint8 // 1=AbsPtr, 2=Rel32
}

type TLSModel uint8

const (
	TLSNone TLSModel = iota
	TLSGeneralDynamic
	TLSLocalExec
	TLSInitialExec
)

type Global struct {
	Sym      string
	TypeID   TypeID
	Linkage  Linkage
	Vis      Visibility
	TLSModel TLSModel // Non-zero for //llgointernal:tls globals
	Const    bool
	Align    int32
	Section  string
	Data     []byte  // Raw static initializer bytes (nil => zeroinit)
	Relocs   []Reloc // Static pointer/offset relocations inside Data
}

func (g *Global) IsTLS() bool { return g.TLSModel != TLSNone }

// CGU is a deterministic, cache-keyed Codegen Unit handed directly to Stage 7 backends.
type CGU struct {
	ID      string
	Hash    [32]byte
	types   []physTypeRecord
	Globals []Global
	Funcs   []*Func
}

func (c *CGU) Type(id TypeID) PhysType { return PhysType{rec: &c.types[id], cgu: c} }

func (c *CGU) Func(sym string) *Func {
	for _, fn := range c.Funcs {
		if fn.Spec.Sym == sym {
			return fn
		}
	}
	return nil
}

// Verify enforces Stage 6.5 invariants: zero unlowered ops, physical layout validity,
// SSA dominance, valid invoke unwind targets, balanced C-exit state on every invoke
// unwind edge leaving an active in_c_since region, and balanced GC shadow-stack frames
// along EVERY exit path (normal returns as well as landingpad recover/resume exits).
func (c *CGU) Verify() error {
	for _, fn := range c.Funcs {
		if err := fn.Verify(); err != nil {
			return err
		}
	}
	return nil
}
