// Package llvm implements a pure-Go, zero-CGo Stage 7 backend.Backend that
// mechanically translates verified lir.CGU units into LLVM 22 textual IR and
// optionally invokes clang to produce native object files (.o) or bitcode (.bc).
package llvm

import (
	"fmt"
	"strings"
)

// Relocation kinds matching internal/lir/cgu.go and internal/lir/check.go.
const (
	RelocAbsPtr uint8 = 1 // Target-width absolute address relocation (AddrSize bytes)
	RelocRel32  uint8 = 2 // 32-bit self-relative (PC-relative) signed displacement
)

// Instruction flags carried in lir.Value.Flags.
const (
	FlagVolatile     uint32 = 1 << iota // Volatile memory/atomic/bulk-mem access
	FlagInBounds                        // getelementptr inbounds
	FlagMustTail                        // musttail call
	FlagNoUnwind                        // Call/invoke cannot unwind
	FlagTail                            // tail call hint
	FlagSideEffect                      // Inline asm has observable side effects
	FlagAlignStack                      // Inline asm requires aligned stack
	FlagIntelDialect                    // Inline asm uses Intel syntax dialect
	FlagWeakCmpXchg                     // Weak atomic cmpxchg
	FlagCleanup                         // Landingpad cleanup clause only (no catch-all)
	FlagTypedGEP                        // OpGEP AuxInt encodes aggregate TypeID for multi-index GEP
)

const (
	alignFlagShift = 16
	alignFlagMask  = uint32(0xFF) << alignFlagShift
)

// EncodeAlignFlag encodes a power-of-two alignment into lir.Value.Flags bits [16..23].
// Passing 0 leaves the default alignment (0 in the flag field).
func EncodeAlignFlag(align int64) uint32 {
	if align <= 0 || align&(align-1) != 0 {
		return 0
	}
	var log2 uint32 = 1
	for v := align; v > 1; v >>= 1 {
		log2++
	}
	if log2 > 0xFF {
		return 0
	}
	return (log2 << alignFlagShift) & alignFlagMask
}

// DecodeAlignFlag extracts an explicit alignment encoded via EncodeAlignFlag,
// returning 0 when no explicit alignment override is set.
func DecodeAlignFlag(flags uint32) int64 {
	enc := (flags & alignFlagMask) >> alignFlagShift
	if enc == 0 || enc > 62 {
		return 0
	}
	return int64(1) << (enc - 1)
}

// ICmpPred encodes integer comparison predicates in OpICmp.AuxInt.
type ICmpPred int64

const (
	ICmpEQ  ICmpPred = iota // eq
	ICmpNE                  // ne
	ICmpUGT                 // ugt
	ICmpUGE                 // uge
	ICmpULT                 // ult
	ICmpULE                 // ule
	ICmpSGT                 // sgt
	ICmpSGE                 // sge
	ICmpSLT                 // slt
	ICmpSLE                 // sle
)

func (p ICmpPred) llvmName() (string, error) {
	switch p {
	case ICmpEQ:
		return "eq", nil
	case ICmpNE:
		return "ne", nil
	case ICmpUGT:
		return "ugt", nil
	case ICmpUGE:
		return "uge", nil
	case ICmpULT:
		return "ult", nil
	case ICmpULE:
		return "ule", nil
	case ICmpSGT:
		return "sgt", nil
	case ICmpSGE:
		return "sge", nil
	case ICmpSLT:
		return "slt", nil
	case ICmpSLE:
		return "sle", nil
	default:
		return "", fmt.Errorf("llvm: unknown ICmp predicate %d", p)
	}
}

func parseICmpSym(sym string) (string, bool) {
	switch sym {
	case "eq", "ne", "ugt", "uge", "ult", "ule", "sgt", "sge", "slt", "sle":
		return sym, true
	default:
		return "", false
	}
}

// FCmpPred encodes floating-point comparison predicates in OpFCmp.AuxInt.
type FCmpPred int64

const (
	FCmpOEQ   FCmpPred = iota // oeq
	FCmpOGT                   // ogt
	FCmpOGE                   // oge
	FCmpOLT                   // olt
	FCmpOLE                   // ole
	FCmpONE                   // one
	FCmpORD                   // ord
	FCmpUNO                   // uno
	FCmpUEQ                   // ueq
	FCmpUGT                   // ugt
	FCmpUGE                   // uge
	FCmpULT                   // ult
	FCmpULE                   // ule
	FCmpUNE                   // une
	FCmpFalse                 // false
	FCmpTrue                  // true
)

func (p FCmpPred) llvmName() (string, error) {
	switch p {
	case FCmpOEQ:
		return "oeq", nil
	case FCmpOGT:
		return "ogt", nil
	case FCmpOGE:
		return "oge", nil
	case FCmpOLT:
		return "olt", nil
	case FCmpOLE:
		return "ole", nil
	case FCmpONE:
		return "one", nil
	case FCmpORD:
		return "ord", nil
	case FCmpUNO:
		return "uno", nil
	case FCmpUEQ:
		return "ueq", nil
	case FCmpUGT:
		return "ugt", nil
	case FCmpUGE:
		return "uge", nil
	case FCmpULT:
		return "ult", nil
	case FCmpULE:
		return "ule", nil
	case FCmpUNE:
		return "une", nil
	case FCmpFalse:
		return "false", nil
	case FCmpTrue:
		return "true", nil
	default:
		return "", fmt.Errorf("llvm: unknown FCmp predicate %d", p)
	}
}

func parseFCmpSym(sym string) (string, bool) {
	switch sym {
	case "oeq", "ogt", "oge", "olt", "ole", "one", "ord", "uno",
		"ueq", "ugt", "uge", "ult", "ule", "une", "false", "true":
		return sym, true
	default:
		return "", false
	}
}

// AtomicOrdering encodes LLVM atomic memory orderings.
// Zero (OrderSeqCst) defaults to sequential consistency matching Go's sync/atomic.
type AtomicOrdering int64

const (
	OrderSeqCst    AtomicOrdering = iota // seq_cst (default)
	OrderMonotonic                       // monotonic
	OrderAcquire                         // acquire
	OrderRelease                         // release
	OrderAcqRel                          // acq_rel
	OrderUnordered                       // unordered
)

func (o AtomicOrdering) llvmName() (string, error) {
	switch o {
	case OrderSeqCst:
		return "seq_cst", nil
	case OrderMonotonic:
		return "monotonic", nil
	case OrderAcquire:
		return "acquire", nil
	case OrderRelease:
		return "release", nil
	case OrderAcqRel:
		return "acq_rel", nil
	case OrderUnordered:
		return "unordered", nil
	default:
		return "", fmt.Errorf("llvm: unknown atomic ordering %d", o)
	}
}

// AtomicRMWOp encodes atomic read-modify-write operations in OpAtomicRMW.
type AtomicRMWOp int64

const (
	RMWXchg AtomicRMWOp = iota // xchg
	RMWAdd                     // add
	RMWSub                     // sub
	RMWAnd                     // and
	RMWNand                    // nand
	RMWOr                      // or
	RMWXor                     // xor
	RMWMax                     // max
	RMWMin                     // min
	RMWUMax                    // umax
	RMWUMin                    // umin
	RMWFAdd                    // fadd
	RMWFSub                    // fsub
)

func (op AtomicRMWOp) llvmName() (string, error) {
	switch op {
	case RMWXchg:
		return "xchg", nil
	case RMWAdd:
		return "add", nil
	case RMWSub:
		return "sub", nil
	case RMWAnd:
		return "and", nil
	case RMWNand:
		return "nand", nil
	case RMWOr:
		return "or", nil
	case RMWXor:
		return "xor", nil
	case RMWMax:
		return "max", nil
	case RMWMin:
		return "min", nil
	case RMWUMax:
		return "umax", nil
	case RMWUMin:
		return "umin", nil
	case RMWFAdd:
		return "fadd", nil
	case RMWFSub:
		return "fsub", nil
	default:
		return "", fmt.Errorf("llvm: unknown AtomicRMW op %d", op)
	}
}

func parseAtomicRMWSym(sym string) (string, bool) {
	switch sym {
	case "xchg", "add", "sub", "and", "nand", "or", "xor", "max", "min", "umax", "umin", "fadd", "fsub":
		return sym, true
	default:
		return "", false
	}
}

// PackAtomicRMW packs an AtomicRMWOp and AtomicOrdering into OpAtomicRMW.AuxInt.
func PackAtomicRMW(op AtomicRMWOp, ord AtomicOrdering) int64 {
	return (int64(op) & 0xFF) | ((int64(ord) & 0xFF) << 8)
}

// UnpackAtomicRMW decodes OpAtomicRMW.AuxInt into (op, ordering).
func UnpackAtomicRMW(auxInt int64) (AtomicRMWOp, AtomicOrdering) {
	return AtomicRMWOp(auxInt & 0xFF), AtomicOrdering((auxInt >> 8) & 0xFF)
}

const cmpxchgHasExplicitFail int64 = 1 << 16

// PackCmpXchgOrder packs success and failure orderings into OpAtomicCmpXchg.AuxInt.
func PackCmpXchgOrder(success, failure AtomicOrdering) int64 {
	return cmpxchgHasExplicitFail | (int64(success) & 0xFF) | ((int64(failure) & 0xFF) << 8)
}

// UnpackCmpXchgOrder decodes OpAtomicCmpXchg.AuxInt into valid LLVM
// (success, failure) orderings. When only a single ordering was supplied without
// PackCmpXchgOrder, a valid failure ordering is derived from success.
func UnpackCmpXchgOrder(auxInt int64) (AtomicOrdering, AtomicOrdering) {
	succ := AtomicOrdering(auxInt & 0xFF)
	if auxInt&cmpxchgHasExplicitFail != 0 {
		fail := AtomicOrdering((auxInt >> 8) & 0xFF)
		return succ, fail
	}
	switch succ {
	case OrderSeqCst:
		return succ, OrderSeqCst
	case OrderAcqRel, OrderAcquire:
		return succ, OrderAcquire
	case OrderRelease, OrderMonotonic, OrderUnordered:
		return succ, OrderMonotonic
	default:
		return succ, OrderMonotonic
	}
}

// HWIntrinsic encodes portable hardware operations lowered via lir.OpHWIntrinsic.
type HWIntrinsic int64

const (
	HWNone HWIntrinsic = iota
	HWCtpop
	HWCtlz
	HWCttz
	HWBswap
	HWBitreverse
	HWFshl
	HWFshr
	HWSqrt
	HWFMA
	HWFAbs
	HWFloor
	HWCeil
	HWTrunc
	HWRound
	HWRoundEven
	HWCopysign
	HWMinNum
	HWMaxNum
	HWMinimum
	HWMaximum
	HWSMin
	HWSMax
	HWUMin
	HWUMax
	HWAbs
	HWFPToUISat
	HWFPToSISat
	HWTrap
	HWDebugTrap
	HWSAddOverflow
	HWUAddOverflow
	HWSSubOverflow
	HWUSubOverflow
	HWSMulOverflow
	HWUMulOverflow
)

func (h HWIntrinsic) baseName() (string, error) {
	switch h {
	case HWCtpop:
		return "ctpop", nil
	case HWCtlz:
		return "ctlz", nil
	case HWCttz:
		return "cttz", nil
	case HWBswap:
		return "bswap", nil
	case HWBitreverse:
		return "bitreverse", nil
	case HWFshl:
		return "fshl", nil
	case HWFshr:
		return "fshr", nil
	case HWSqrt:
		return "sqrt", nil
	case HWFMA:
		return "fma", nil
	case HWFAbs:
		return "fabs", nil
	case HWFloor:
		return "floor", nil
	case HWCeil:
		return "ceil", nil
	case HWTrunc:
		return "trunc", nil
	case HWRound:
		return "round", nil
	case HWRoundEven:
		return "roundeven", nil
	case HWCopysign:
		return "copysign", nil
	case HWMinNum:
		return "minnum", nil
	case HWMaxNum:
		return "maxnum", nil
	case HWMinimum:
		return "minimum", nil
	case HWMaximum:
		return "maximum", nil
	case HWSMin:
		return "smin", nil
	case HWSMax:
		return "smax", nil
	case HWUMin:
		return "umin", nil
	case HWUMax:
		return "umax", nil
	case HWAbs:
		return "abs", nil
	case HWFPToUISat:
		return "fptoui.sat", nil
	case HWFPToSISat:
		return "fptosi.sat", nil
	case HWTrap:
		return "trap", nil
	case HWDebugTrap:
		return "debugtrap", nil
	case HWSAddOverflow:
		return "sadd.with.overflow", nil
	case HWUAddOverflow:
		return "uadd.with.overflow", nil
	case HWSSubOverflow:
		return "ssub.with.overflow", nil
	case HWUSubOverflow:
		return "usub.with.overflow", nil
	case HWSMulOverflow:
		return "smul.with.overflow", nil
	case HWUMulOverflow:
		return "umul.with.overflow", nil
	default:
		return "", fmt.Errorf("llvm: unknown HWIntrinsic %d", h)
	}
}

// SIMDOp encodes fixed-vector operations carried in OpSIMD.AuxInt.
type SIMDOp int64

const (
	SIMDAdd SIMDOp = iota
	SIMDSub
	SIMDMul
	SIMDFAdd
	SIMDFSub
	SIMDFMul
	SIMDFDiv
	SIMDAnd
	SIMDOr
	SIMDXor
	SIMDShl
	SIMDLShr
	SIMDAShr
	SIMDExtract
	SIMDInsert
	SIMDSplat
)

// EncodeInlineAsm encodes an assembly template and LLVM constraint string into
// OpInlineAsm.AuxSym using a NUL byte separator.
func EncodeInlineAsm(template, constraints string) string {
	if constraints == "" {
		return template
	}
	return template + "\x00" + constraints
}

func decodeInlineAsm(auxSym string) (template, constraints string, hasConstraints bool) {
	if i := strings.IndexByte(auxSym, 0); i >= 0 {
		return auxSym[:i], auxSym[i+1:], true
	}
	return auxSym, "", false
}
