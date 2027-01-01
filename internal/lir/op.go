package lir

import "fmt"

type Linkage uint8

const (
	LinkExternal Linkage = iota
	LinkInternal
	LinkPrivate
	LinkOnceODR
	LinkWeak
	LinkAvailableExternally
	LinkWeakODR
	LinkExternWeak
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
	AttrInlineHint // Soft inline hint (e.g. LinkAvailableExternally helpers; stripped on blocking extern calls)
	AttrCold
	AttrOptSize
	AttrNoUnwind
	AttrPreserveFP
	AttrNoReturn
	AttrReadOnly
	AttrMinSize
	AttrOptNone
	AttrNoTailCalls       // Emit LLVM "disable-tail-calls"="true" to preserve Go call frames
	AttrWrapper           // Compiler-synthesized transparent trampoline (sets objpcln FlagWrapper)
	AttrStackRealign      // Emit LLVM "stackrealign" for signal-redirected entrypoints (e.g. x86_64 rtPanicFault)
	AttrUWTableAsync      // Emit LLVM uwtable(async) for arbitrary-instruction fault unwinding (SetPanicOnFault)
	AttrUWTableSync       // Emit LLVM uwtable(sync) for call-boundary/no-shrink-wrap fault unwinding (Darwin ARM64 SetPanicOnFault)
	AttrPreserveFPNonLeaf // Emit LLVM "frame-pointer"="non-leaf" (omit FP setup on leaf Go functions)
	AttrNoRace            // //go:norace: omit LLVM sanitize_thread instrumentation
	AttrRetNonNull        // Single pointer return value is guaranteed non-null (LLVM `nonnull` return attr)
	AttrUsed              // Retain symbol via @llvm.used across linker --gc-sections / -dead_strip
)

type ParamAttr uint16

const (
	ParamSRet      ParamAttr = 1 << iota // Struct return pointer
	ParamByVal                           // Pass aggregate by value on stack
	ParamNoCapture                       // Pointer does not escape callee
	ParamReadOnly                        // Memory referenced by pointer is read-only
	ParamSwiftSelf                       // Register-pinned TLS / context register (X20/R13)
	ParamNonNull                         // Pointer parameter is guaranteed non-null
)

// IntSign records backend-agnostic integer signedness semantics so backends
// target C ABI lowering can derive target-specific extension attributes
// (e.g., signext vs zeroext) without baking LLVM attributes into LIR.
type IntSign uint8

const (
	SignUnknown IntSign = iota
	SignSigned
	SignUnsigned
)

type ParamSpec struct {
	TypeID      TypeID
	LogicalType TypeID // Optional full logical aggregate TypeID when TypeID is PhysPtr (>64B by-address)
	Attr        ParamAttr
	Sign        IntSign
	ByValSize   int64 // Byte size of aggregate when IsByVal() or IsSRet()
	DerefBytes  int64 // Optional guaranteed dereferenceable byte count on PhysPtr
}

func (p ParamSpec) IsSRet() bool      { return p.Attr&ParamSRet != 0 }
func (p ParamSpec) IsByVal() bool     { return p.Attr&ParamByVal != 0 }
func (p ParamSpec) IsNoCapture() bool { return p.Attr&ParamNoCapture != 0 }
func (p ParamSpec) IsReadOnly() bool  { return p.Attr&ParamReadOnly != 0 }
func (p ParamSpec) IsSwiftSelf() bool { return p.Attr&ParamSwiftSelf != 0 }
func (p ParamSpec) IsNonNull() bool   { return p.Attr&ParamNonNull != 0 }
func (p ParamSpec) EffectiveType() TypeID {
	if p.LogicalType != 0 {
		return p.LogicalType
	}
	return p.TypeID
}

// ResultSpec carries symmetric backend-agnostic metadata for a return value.
type ResultSpec struct {
	TypeID      TypeID
	LogicalType TypeID // Optional full logical aggregate TypeID
	Sign        IntSign
}

func (r ResultSpec) EffectiveType() TypeID {
	if r.LogicalType != 0 {
		return r.LogicalType
	}
	return r.TypeID
}

type FuncSig struct {
	CallConv    CallConv
	Variadic    bool
	Params      []ParamSpec  // When Variadic == true, holds ONLY the fixed prefix (len(Params) == fixed count)
	Results     []TypeID     // 0, 1, or small register-return tuple
	ResultSpecs []ResultSpec // Optional symmetric result metadata; when non-empty, len == len(Results)
}

// ResultSpecAt returns the ResultSpec for result i, falling back to Results[i]
// with SignUnknown when ResultSpecs is not populated.
func (s FuncSig) ResultSpecAt(i int) ResultSpec {
	if i < 0 {
		return ResultSpec{}
	}
	if i < len(s.ResultSpecs) {
		return s.ResultSpecs[i]
	}
	if i < len(s.Results) {
		return ResultSpec{TypeID: s.Results[i]}
	}
	return ResultSpec{}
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
	OwnerSym string // Compiler-recorded owner symbol for synthesized coroutine companions
	Sig      FuncSig
	Linkage  Linkage
	Vis      Visibility
	Attr     FuncAttr
	Section  SectionAttr
	Platform PlatformAttr
}

func (s *FuncSpec) HasAttr(a FuncAttr) bool { return s.Attr&a != 0 }
func (s *FuncSpec) IsNoUnwind() bool        { return s.HasAttr(AttrNoUnwind) }
func (s *FuncSpec) IsExported() bool        { return s.Linkage == LinkExternal && s.Vis == VisDefault }

// Op enumerates strictly physical low-level SSA operations (zero Go/Coro/Defer ops).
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
	OpSelectN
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

	numOps // Keep last.
)

// Value flags stored in Value.Flags.
const (
	FlagVolatile uint32 = 1 << iota
	FlagInBounds
	FlagMustTail
	FlagNoUnwind
	FlagGuardedWPD
	FlagLikely
	FlagUnlikely
	FlagInlined
)

// Integer comparison predicates stored in OpICmp.AuxInt.
const (
	ICmpEQ int64 = iota
	ICmpNE
	ICmpSLT
	ICmpSLE
	ICmpSGT
	ICmpSGE
	ICmpULT
	ICmpULE
	ICmpUGT
	ICmpUGE
)

// Floating-point comparison predicates stored in OpFCmp.AuxInt.
const (
	FCmpOEQ int64 = iota
	FCmpONE
	FCmpOLT
	FCmpOLE
	FCmpOGT
	FCmpOGE
)

// Atomic memory orderings stored in OpAtomic*/OpFence.AuxInt.
const (
	AtomicUnordered int64 = iota
	AtomicMonotonic
	AtomicAcquire
	AtomicRelease
	AtomicAcqRel
	AtomicSeqCst
)

// Relocation kinds stored in Reloc.Kind.
const (
	RelocAbsPtr        uint8 = 1
	RelocRel32         uint8 = 2
	RelocAbsFuncPtr    uint8 = 3 // Absolute code-address pointer to a function symbol (addrspace(1) on AVR)
	RelocBaseRel32     uint8 = 4 // Signed 32-bit offset relative to base (offset 0) of owning global
	RelocBaseRel32Func uint8 = 5 // Signed 32-bit offset to a function symbol relative to base (offset 0) of owning global
)

// BlockKind classifies physical basic-block terminators (mirroring cmd/compile/internal/ssa.BlockKind).
type BlockKind uint8

const (
	BlockInvalid BlockKind = iota
	BlockPlain
	BlockIf
	BlockSwitch
	BlockInvoke // Call/CallIndirect with NormalTarget (Succs[0]) & UnwindTarget (Succs[1])
	BlockRet
	BlockUnreachable
)

func (k BlockKind) String() string {
	switch k {
	case BlockPlain:
		return "Plain"
	case BlockIf:
		return "If"
	case BlockSwitch:
		return "Switch"
	case BlockInvoke:
		return "Invoke"
	case BlockRet:
		return "Ret"
	case BlockUnreachable:
		return "Unreachable"
	default:
		return fmt.Sprintf("BlockKind(%d)", k)
	}
}

func (l Linkage) String() string {
	switch l {
	case LinkExternal:
		return "LinkExternal"
	case LinkInternal:
		return "LinkInternal"
	case LinkPrivate:
		return "LinkPrivate"
	case LinkOnceODR:
		return "LinkOnceODR"
	case LinkWeak:
		return "LinkWeak"
	case LinkAvailableExternally:
		return "LinkAvailableExternally"
	case LinkWeakODR:
		return "LinkWeakODR"
	case LinkExternWeak:
		return "LinkExternWeak"
	default:
		return fmt.Sprintf("Linkage(%d)", l)
	}
}
