package goir

import "fmt"

// Op enumerates Layer-1 Go-semantic SSA operations.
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

	// Safety checks (eliminated by opt/prove)
	OpBoundsCheck
	OpSliceBoundsCheck
	OpNilCheck

	// Go aggregates, slices, strings & tuple projections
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
	OpSelectN // Project element AuxInt from a TypeTuple (matching cmd/compile/internal/ssa.OpSelectN)

	// Go maps (lowered to SwissMap fast/slow paths during LIR lowering)
	OpMapMake
	OpMapLookup
	OpMapAssign
	OpMapDelete
	OpMapLen
	OpMapClear
	OpMapIterInit
	OpMapIterNext

	// Go concurrency & channels (lowered by coro and LIR lowering)
	OpChanMake
	OpChanSend
	OpChanRecv
	OpChanClose
	OpChanLen
	OpChanCap
	OpChanSelect
	OpGoSpawn
	OpPreemptCheck

	// Go interfaces & closures (devirtualized in opt; lowered to LIR)
	OpMakeIface
	OpIfaceData
	OpIfaceType
	OpTypeAssert
	OpIfaceCall
	OpMakeClosure
	OpClosureEnv

	// Go defer, panic & recover (lowered to LIR)
	OpDeferPush
	OpDeferRun
	OpPanic
	OpRecover

	// Calls, C/C++ interop, atomics, SIMD & intrinsics
	OpCall
	OpCallIndirect
	OpForeignCall
	OpAtomic
	OpSIMD
	OpIntrinsic
	OpLLVMIntrinsic
	OpKeepAlive

	// Stackless coroutine ops (emitted ONLY by internal/coro, lowered to LIR)
	OpCoroAllocFrame
	OpCoroSuspend
)

var opNames = [...]string{
	OpInvalid:          "Invalid",
	OpInitMem:          "InitMem",
	OpParam:            "Param",
	OpPhi:              "Phi",
	OpConstInt:         "ConstInt",
	OpConstFloat:       "ConstFloat",
	OpConstString:      "ConstString",
	OpConstNil:         "ConstNil",
	OpConstZero:        "ConstZero",
	OpGlobalAddr:       "GlobalAddr",
	OpFuncAddr:         "FuncAddr",
	OpUndef:            "Undef",
	OpAlloc:            "Alloc",
	OpHeapAlloc:        "HeapAlloc",
	OpLoad:             "Load",
	OpStore:            "Store",
	OpFieldAddr:        "FieldAddr",
	OpIndexAddr:        "IndexAddr",
	OpPtrAdd:           "PtrAdd",
	OpMemCopy:          "MemCopy",
	OpMemZero:          "MemZero",
	OpAdd:              "Add",
	OpSub:              "Sub",
	OpMul:              "Mul",
	OpDiv:              "Div",
	OpRem:              "Rem",
	OpNeg:              "Neg",
	OpAnd:              "And",
	OpOr:               "Or",
	OpXor:              "Xor",
	OpShl:              "Shl",
	OpShr:              "Shr",
	OpAndNot:           "AndNot",
	OpNot:              "Not",
	OpCmpEQ:            "CmpEQ",
	OpCmpNE:            "CmpNE",
	OpCmpLT:            "CmpLT",
	OpCmpLE:            "CmpLE",
	OpCmpGT:            "CmpGT",
	OpCmpGE:            "CmpGE",
	OpConvert:          "Convert",
	OpBoundsCheck:      "BoundsCheck",
	OpSliceBoundsCheck: "SliceBoundsCheck",
	OpNilCheck:         "NilCheck",
	OpSliceMake:        "SliceMake",
	OpSliceSub:         "SliceSub",
	OpSliceLen:         "SliceLen",
	OpSliceCap:         "SliceCap",
	OpSlicePtr:         "SlicePtr",
	OpSliceAppend:      "SliceAppend",
	OpSliceCopy:        "SliceCopy",
	OpStringLen:        "StringLen",
	OpStringPtr:        "StringPtr",
	OpStringConcat:     "StringConcat",
	OpStringIndex:      "StringIndex",
	OpMakeTuple:        "MakeTuple",
	OpSelectN:          "SelectN",
	OpMapMake:          "MapMake",
	OpMapLookup:        "MapLookup",
	OpMapAssign:        "MapAssign",
	OpMapDelete:        "MapDelete",
	OpMapLen:           "MapLen",
	OpMapClear:         "MapClear",
	OpMapIterInit:      "MapIterInit",
	OpMapIterNext:      "MapIterNext",
	OpChanMake:         "ChanMake",
	OpChanSend:         "ChanSend",
	OpChanRecv:         "ChanRecv",
	OpChanClose:        "ChanClose",
	OpChanLen:          "ChanLen",
	OpChanCap:          "ChanCap",
	OpChanSelect:       "ChanSelect",
	OpGoSpawn:          "GoSpawn",
	OpPreemptCheck:     "PreemptCheck",
	OpMakeIface:        "MakeIface",
	OpIfaceData:        "IfaceData",
	OpIfaceType:        "IfaceType",
	OpTypeAssert:       "TypeAssert",
	OpIfaceCall:        "IfaceCall",
	OpMakeClosure:      "MakeClosure",
	OpClosureEnv:       "ClosureEnv",
	OpDeferPush:        "DeferPush",
	OpDeferRun:         "DeferRun",
	OpPanic:            "Panic",
	OpRecover:          "Recover",
	OpCall:             "Call",
	OpCallIndirect:     "CallIndirect",
	OpForeignCall:      "ForeignCall",
	OpAtomic:           "Atomic",
	OpSIMD:             "SIMD",
	OpIntrinsic:        "Intrinsic",
	OpLLVMIntrinsic:    "LLVMIntrinsic",
	OpKeepAlive:        "KeepAlive",
	OpCoroAllocFrame:   "CoroAllocFrame",
	OpCoroSuspend:      "CoroSuspend",
}

func (op Op) String() string {
	if int(op) < len(opNames) && opNames[op] != "" {
		return opNames[op]
	}
	return fmt.Sprintf("Op(%d)", op)
}

type opAuxFlags uint8

const (
	opAuxInt opAuxFlags = 1 << iota
	opAuxSym
	opAuxType
)

// opAuxTable centralizes which auxiliary fields each GoIR Op meaningfully uses
// (mirroring cmd/compile/internal/ssa/opGen.go) so semantic hashing and
// verification share one single source of truth.
var opAuxTable = [...]opAuxFlags{
	OpParam:          opAuxInt,
	OpConstInt:       opAuxInt,
	OpConstFloat:     opAuxInt,
	OpConstString:    opAuxSym,
	OpGlobalAddr:     opAuxSym,
	OpFuncAddr:       opAuxSym,
	OpAlloc:          opAuxType,
	OpHeapAlloc:      opAuxType,
	OpFieldAddr:      opAuxInt,
	OpConvert:        opAuxType,
	OpSliceMake:      opAuxType,
	OpSelectN:        opAuxInt,
	OpMapMake:        opAuxType,
	OpChanMake:       opAuxType,
	OpGoSpawn:        opAuxSym,
	OpMakeIface:      opAuxType,
	OpTypeAssert:     opAuxType,
	OpIfaceCall:      opAuxSym,
	OpMakeClosure:    opAuxSym,
	OpDeferPush:      opAuxSym | opAuxType,
	OpCall:           opAuxSym,
	OpForeignCall:    opAuxSym,
	OpAtomic:         opAuxInt,
	OpSIMD:           opAuxInt,
	OpIntrinsic:      opAuxInt | opAuxSym,
	OpLLVMIntrinsic:  opAuxSym,
	OpCoroAllocFrame: opAuxInt,
	OpCoroSuspend:    opAuxInt,
}

func (op Op) auxFlags() opAuxFlags {
	if int(op) < len(opAuxTable) {
		return opAuxTable[op]
	}
	return 0
}

func (op Op) usesAuxInt() bool  { return op.auxFlags()&opAuxInt != 0 }
func (op Op) usesAuxSym() bool  { return op.auxFlags()&opAuxSym != 0 }
func (op Op) usesAuxType() bool { return op.auxFlags()&opAuxType != 0 }

// UsesAuxInt reports whether op semantically interprets Value.AuxInt.
func (op Op) UsesAuxInt() bool { return op.usesAuxInt() }

// UsesAuxSym reports whether op semantically interprets Value.AuxSym.
func (op Op) UsesAuxSym() bool { return op.usesAuxSym() }

// UsesAuxType reports whether op semantically interprets Value.AuxType.
func (op Op) UsesAuxType() bool { return op.usesAuxType() }

type ValueFlags uint32

const (
	FlagNoScan        ValueFlags = 1 << iota // Proven pointer-free allocation
	FlagInBounds                             // Proven in-bounds by opt/prove
	FlagNonNil                               // Proven non-nil by opt/prove
	FlagDStack                               // Routed to Per-G LIFO data side-stack
	FlagStackMap                             // Non-escaping small map allocated on stack/dstack
	FlagCWrapSafe                            // Requires lazy detach-M / per-site CFence check
	FlagNonBlock                             // //llgo:nonblocking or IsAllowlistedNonBlockingC
	FlagNoCFence                             // #cgo nocallback or IsNoCFenceC
	FlagNoEnterC                             // Coalesced by CWrapCoalesce
	FlagNoExitC                              // Coalesced by CWrapCoalesce
	FlagGuardedWPD                           // Carries 1-2 target guarded WPD hint
	FlagDirectCall                           // OpCallIndirect target is a raw code pointer (not Go *funcval); lowerCallIndirect invokes it directly without closure context setup
	FlagStackBuf                             // Non-escaping []byte/string conversion backed by stack tmpBuf
	FlagNoEscape                             // Callee carries //go:noescape or #cgo noescape (args do not escape)
	FlagUnlikely                             // Hint to LIR lowering that BlockIf branch on this bool condition is cold (llvm.expect.i1(..., false))
	FlagExternWeak                           // OpGlobalAddr / OpFuncAddr targets an extern_weak symbol that may link as NULL
	FlagRelaxedAtomic                        // OpLoad performs a provenance-gated relaxed atomic read (stdlib internal/sync.Mutex.state spin-reads)
	FlagCrossSuspend                         // Non-escaping allocation whose lifetime crosses a MaySuspend site (Per-G LIFO dstack candidate)
	FlagDStackSlot                           // Allocation rewritten by coro/dstack with an explicit Per-G LIFO dstack slot pointer operand
	FlagNoZero                               // Noscan OpSliceMake proven fully overwritten before any observable read/escape/safepoint
)

const (
	// StackTmpBufBytes is the fixed stack scratch buffer size used for
	// non-escaping dynamic []byte(s) and string(b) conversions tagged with FlagStackBuf.
	StackTmpBufBytes int64 = 64

	// MaxStackConstStringBytes is the maximum constant string length copied into
	// a stack buffer for non-escaping []byte("...") conversions tagged with FlagStackBuf.
	MaxStackConstStringBytes int64 = 256
)

// BlockKind classifies basic-block control exits (mirroring cmd/compile/internal/ssa.BlockKind).
type BlockKind uint8

const (
	BlockInvalid     BlockKind = iota
	BlockPlain                 // Unconditional jump to Succs[0]
	BlockIf                    // Conditional branch on Controls[0] (bool) to Succs[0] (yes) or Succs[1] (no)
	BlockSwitch                // Integer switch on Controls[0] to Succs[0] (default) or Succs[1+i] (Cases[i])
	BlockRet                   // Function return with Controls[0..NumResults-1]
	BlockExit                  // Non-returning panic exit carrying payload Controls[0]
	BlockUnreachable           // Unreachable terminator
)

func (k BlockKind) String() string {
	switch k {
	case BlockPlain:
		return "Plain"
	case BlockIf:
		return "If"
	case BlockSwitch:
		return "Switch"
	case BlockRet:
		return "Ret"
	case BlockExit:
		return "Exit"
	case BlockUnreachable:
		return "Unreachable"
	default:
		return fmt.Sprintf("BlockKind(%d)", k)
	}
}

type FuncPolicy uint32

const (
	PolicyNoInline FuncPolicy = 1 << iota
	PolicyNoSplit
	PolicyNoEscape
	PolicyUintptrEscapes
	PolicyNoLoopPreempt // runtime, internal/runtime/*, low-level runtime-imported pkgs, //go:nosplit, //go:nowritebarrier*, //go:systemstack
	PolicySkipCrossInl  // runtime
	PolicyExported      // //export, //go:wasmexport, or C./stdcall. body
	PolicyNonBlocking
	PolicyLinkOnce           // Deduplicated generic/cross-package instantiation (LinkOnceODR)
	PolicyWeak               // Weak symbol linkage (//llgointernal:weak)
	PolicyNoWriteBarrier     // //go:nowritebarrier or //go:nowritebarrierrec (prohibits direct write barriers)
	PolicyNoInterface        // //go:nointerface (omitted from runtime RTTI method tables and itabs)
	PolicyNoWriteBarrierRec  // //go:nowritebarrierrec (prohibits write barriers transitively across calls)
	PolicyYesWriteBarrierRec // //go:yeswritebarrierrec (explicit stop boundary for nowritebarrierrec callgraph)
	PolicyWrapper            // Compiler-synthesized transparent EH wrapper (defer/mval/expr/promoted/single-body resume)
	PolicyCoroResume         // Stage 5 synthesized coroutine $resume / $sb$resume companion
	PolicyCoroResumeUnwind   // Stage 5 synthesized coroutine $resumeUnwind companion
	PolicyNoRace             // //go:norace (omit LLVM ThreadSanitizer instrumentation)
)

// IsLinkOnce reports whether f should be emitted with LinkOnceODR linkage so
// identical instantiations across multiple packages deduplicate at link time.
func (f Func) IsLinkOnce() bool {
	return f.rec != nil && f.rec.policy&PolicyLinkOnce != 0
}
