// Package llvm implements a pure-Go, zero-CGo backend.Backend that
// mechanically translates verified lir.CGU units into LLVM 22 textual IR and
// optionally invokes clang to produce native object files (.o) or bitcode (.bc).
package llvm

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/lir"
)

// Relocation kinds matching internal/lir/op.go.
const (
	RelocAbsPtr        uint8 = lir.RelocAbsPtr
	RelocRel32         uint8 = lir.RelocRel32
	RelocAbsFuncPtr    uint8 = lir.RelocAbsFuncPtr
	RelocBaseRel32     uint8 = lir.RelocBaseRel32
	RelocBaseRel32Func uint8 = lir.RelocBaseRel32Func
)

// Instruction flags carried in lir.Value.Flags (re-exported from internal/lir).
const (
	FlagVolatile     uint32 = lir.FlagVolatile
	FlagInBounds     uint32 = lir.FlagInBounds
	FlagMustTail     uint32 = lir.FlagMustTail
	FlagNoUnwind     uint32 = lir.FlagNoUnwind
	FlagLikely       uint32 = lir.FlagLikely
	FlagUnlikely     uint32 = lir.FlagUnlikely
	FlagTail         uint32 = lir.FlagTail
	FlagSideEffect   uint32 = lir.FlagSideEffect
	FlagAlignStack   uint32 = lir.FlagAlignStack
	FlagIntelDialect uint32 = lir.FlagIntelDialect
	FlagWeakCmpXchg  uint32 = lir.FlagWeakCmpXchg
	FlagCleanup      uint32 = lir.FlagCleanup
	FlagTypedGEP     uint32 = lir.FlagTypedGEP
	FlagContract     uint32 = lir.FlagContract
	FlagNoInline     uint32 = lir.FlagNoInline
	FlagCold         uint32 = lir.FlagCold
)

// EncodeAlignFlag encodes a power-of-two alignment into lir.Value.Flags.
func EncodeAlignFlag(align int64) uint32 { return lir.EncodeAlignFlag(align) }

// DecodeAlignFlag extracts an explicit alignment encoded via EncodeAlignFlag.
func DecodeAlignFlag(flags uint32) int64 { return lir.DecodeAlignFlag(flags) }

// ICmpPred encodes integer comparison predicates in OpICmp.AuxInt.
type ICmpPred = lir.ICmpPred

const (
	ICmpEQ  ICmpPred = lir.ICmpEQ
	ICmpNE  ICmpPred = lir.ICmpNE
	ICmpSLT ICmpPred = lir.ICmpSLT
	ICmpSLE ICmpPred = lir.ICmpSLE
	ICmpSGT ICmpPred = lir.ICmpSGT
	ICmpSGE ICmpPred = lir.ICmpSGE
	ICmpULT ICmpPred = lir.ICmpULT
	ICmpULE ICmpPred = lir.ICmpULE
	ICmpUGT ICmpPred = lir.ICmpUGT
	ICmpUGE ICmpPred = lir.ICmpUGE
)

func icmpLLVMName(p ICmpPred) (string, error) {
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
type FCmpPred = lir.FCmpPred

const (
	FCmpOEQ   FCmpPred = lir.FCmpOEQ
	FCmpONE   FCmpPred = lir.FCmpONE
	FCmpOLT   FCmpPred = lir.FCmpOLT
	FCmpOLE   FCmpPred = lir.FCmpOLE
	FCmpOGT   FCmpPred = lir.FCmpOGT
	FCmpOGE   FCmpPred = lir.FCmpOGE
	FCmpORD   FCmpPred = lir.FCmpORD
	FCmpUNO   FCmpPred = lir.FCmpUNO
	FCmpUEQ   FCmpPred = lir.FCmpUEQ
	FCmpUGT   FCmpPred = lir.FCmpUGT
	FCmpUGE   FCmpPred = lir.FCmpUGE
	FCmpULT   FCmpPred = lir.FCmpULT
	FCmpULE   FCmpPred = lir.FCmpULE
	FCmpUNE   FCmpPred = lir.FCmpUNE
	FCmpFalse FCmpPred = lir.FCmpFalse
	FCmpTrue  FCmpPred = lir.FCmpTrue
)

func fcmpLLVMName(p FCmpPred) (string, error) {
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

// AtomicOrdering encodes LLVM atomic memory orderings (re-exported from internal/lir).
type AtomicOrdering = lir.AtomicOrdering

const (
	OrderUnordered AtomicOrdering = lir.OrderUnordered
	OrderMonotonic AtomicOrdering = lir.OrderMonotonic
	OrderAcquire   AtomicOrdering = lir.OrderAcquire
	OrderRelease   AtomicOrdering = lir.OrderRelease
	OrderAcqRel    AtomicOrdering = lir.OrderAcqRel
	OrderSeqCst    AtomicOrdering = lir.OrderSeqCst
)

func atomicOrderLLVMName(o AtomicOrdering) (string, error) {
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
type AtomicRMWOp = lir.AtomicRMWOp

const (
	RMWXchg AtomicRMWOp = lir.RMWXchg
	RMWAdd  AtomicRMWOp = lir.RMWAdd
	RMWSub  AtomicRMWOp = lir.RMWSub
	RMWAnd  AtomicRMWOp = lir.RMWAnd
	RMWNand AtomicRMWOp = lir.RMWNand
	RMWOr   AtomicRMWOp = lir.RMWOr
	RMWXor  AtomicRMWOp = lir.RMWXor
	RMWMax  AtomicRMWOp = lir.RMWMax
	RMWMin  AtomicRMWOp = lir.RMWMin
	RMWUMax AtomicRMWOp = lir.RMWUMax
	RMWUMin AtomicRMWOp = lir.RMWUMin
	RMWFAdd AtomicRMWOp = lir.RMWFAdd
	RMWFSub AtomicRMWOp = lir.RMWFSub
)

func atomicRMWLLVMName(op AtomicRMWOp) (string, error) {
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
func PackAtomicRMW(op AtomicRMWOp, ord AtomicOrdering) int64 { return lir.PackAtomicRMW(op, ord) }

// UnpackAtomicRMW decodes OpAtomicRMW.AuxInt into (op, ordering).
func UnpackAtomicRMW(auxInt int64) (AtomicRMWOp, AtomicOrdering) { return lir.UnpackAtomicRMW(auxInt) }

// PackCmpXchgOrder packs success and failure orderings into OpAtomicCmpXchg.AuxInt.
func PackCmpXchgOrder(success, failure AtomicOrdering) int64 {
	return lir.PackCmpXchgOrder(success, failure)
}

// UnpackCmpXchgOrder decodes OpAtomicCmpXchg.AuxInt into (success, failure).
func UnpackCmpXchgOrder(auxInt int64) (AtomicOrdering, AtomicOrdering) {
	return lir.UnpackCmpXchgOrder(auxInt)
}

// ValidateCmpXchgOrder verifies LLVM's cmpxchg ordering rules.
func ValidateCmpXchgOrder(succ, fail AtomicOrdering) error {
	return lir.ValidateCmpXchgOrder(succ, fail)
}

// HWIntrinsic encodes portable hardware operations lowered via lir.OpHWIntrinsic.
type HWIntrinsic = lir.HWIntrinsic

const (
	HWNone         HWIntrinsic = lir.HWNone
	HWCtpop        HWIntrinsic = lir.HWCtpop
	HWCtlz         HWIntrinsic = lir.HWCtlz
	HWCttz         HWIntrinsic = lir.HWCttz
	HWBswap        HWIntrinsic = lir.HWBswap
	HWBitreverse   HWIntrinsic = lir.HWBitreverse
	HWFshl         HWIntrinsic = lir.HWFshl
	HWFshr         HWIntrinsic = lir.HWFshr
	HWSqrt         HWIntrinsic = lir.HWSqrt
	HWFMA          HWIntrinsic = lir.HWFMA
	HWFAbs         HWIntrinsic = lir.HWFAbs
	HWFloor        HWIntrinsic = lir.HWFloor
	HWCeil         HWIntrinsic = lir.HWCeil
	HWTrunc        HWIntrinsic = lir.HWTrunc
	HWRound        HWIntrinsic = lir.HWRound
	HWRoundEven    HWIntrinsic = lir.HWRoundEven
	HWCopysign     HWIntrinsic = lir.HWCopysign
	HWMinNum       HWIntrinsic = lir.HWMinNum
	HWMaxNum       HWIntrinsic = lir.HWMaxNum
	HWMinimum      HWIntrinsic = lir.HWMinimum
	HWMaximum      HWIntrinsic = lir.HWMaximum
	HWSMin         HWIntrinsic = lir.HWSMin
	HWSMax         HWIntrinsic = lir.HWSMax
	HWUMin         HWIntrinsic = lir.HWUMin
	HWUMax         HWIntrinsic = lir.HWUMax
	HWAbs          HWIntrinsic = lir.HWAbs
	HWFPToUISat    HWIntrinsic = lir.HWFPToUISat
	HWFPToSISat    HWIntrinsic = lir.HWFPToSISat
	HWTrap         HWIntrinsic = lir.HWTrap
	HWDebugTrap    HWIntrinsic = lir.HWDebugTrap
	HWSAddOverflow HWIntrinsic = lir.HWSAddOverflow
	HWUAddOverflow HWIntrinsic = lir.HWUAddOverflow
	HWSSubOverflow HWIntrinsic = lir.HWSSubOverflow
	HWUSubOverflow HWIntrinsic = lir.HWUSubOverflow
	HWSMulOverflow HWIntrinsic = lir.HWSMulOverflow
	HWUMulOverflow HWIntrinsic = lir.HWUMulOverflow
	HWUMulFull     HWIntrinsic = lir.HWUMulFull
	HWUDivRemFull  HWIntrinsic = lir.HWUDivRemFull
	HWSAddSat      HWIntrinsic = lir.HWSAddSat
	HWUAddSat      HWIntrinsic = lir.HWUAddSat
	HWSSubSat      HWIntrinsic = lir.HWSSubSat
	HWUSubSat      HWIntrinsic = lir.HWUSubSat
)

func hwIntrinsicBaseName(h HWIntrinsic) (string, error) {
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
	case HWUMulFull:
		return "umul.full", nil
	case HWUDivRemFull:
		return "udivrem.full", nil
	case HWSAddSat:
		return "sadd.sat", nil
	case HWUAddSat:
		return "uadd.sat", nil
	case HWSSubSat:
		return "ssub.sat", nil
	case HWUSubSat:
		return "usub.sat", nil
	default:
		return "", fmt.Errorf("llvm: unknown HWIntrinsic %d", h)
	}
}

// SIMDOp encodes fixed-vector operations carried in OpSIMD.AuxInt.
type SIMDOp = lir.SIMDOp

const (
	SIMDAdd              SIMDOp = lir.SIMDAdd
	SIMDSub              SIMDOp = lir.SIMDSub
	SIMDMul              SIMDOp = lir.SIMDMul
	SIMDFAdd             SIMDOp = lir.SIMDFAdd
	SIMDFSub             SIMDOp = lir.SIMDFSub
	SIMDFMul             SIMDOp = lir.SIMDFMul
	SIMDFDiv             SIMDOp = lir.SIMDFDiv
	SIMDAnd              SIMDOp = lir.SIMDAnd
	SIMDOr               SIMDOp = lir.SIMDOr
	SIMDXor              SIMDOp = lir.SIMDXor
	SIMDShl              SIMDOp = lir.SIMDShl
	SIMDLShr             SIMDOp = lir.SIMDLShr
	SIMDAShr             SIMDOp = lir.SIMDAShr
	SIMDExtract          SIMDOp = lir.SIMDExtract
	SIMDInsert           SIMDOp = lir.SIMDInsert
	SIMDSplat            SIMDOp = lir.SIMDSplat
	SIMDShuffle          SIMDOp = lir.SIMDShuffle
	SIMDConstIntVec      SIMDOp = lir.SIMDConstIntVec
	SIMDMaskToBits       SIMDOp = lir.SIMDMaskToBits
	SIMDMaskFromBits     SIMDOp = lir.SIMDMaskFromBits
	SIMDMaskedLoad       SIMDOp = lir.SIMDMaskedLoad
	SIMDMaskedStore      SIMDOp = lir.SIMDMaskedStore
	SIMDMaskedExpandLoad SIMDOp = lir.SIMDMaskedExpandLoad
	SIMDCompress         SIMDOp = lir.SIMDCompress
	SIMDReduceAdd        SIMDOp = lir.SIMDReduceAdd
	SIMDReduceSMin       SIMDOp = lir.SIMDReduceSMin
	SIMDReduceSMax       SIMDOp = lir.SIMDReduceSMax
	SIMDReduceUMin       SIMDOp = lir.SIMDReduceUMin
	SIMDReduceUMax       SIMDOp = lir.SIMDReduceUMax
	SIMDReduceFMin       SIMDOp = lir.SIMDReduceFMin
	SIMDReduceFMax       SIMDOp = lir.SIMDReduceFMax
	SIMDReduceOr         SIMDOp = lir.SIMDReduceOr
	SIMDReduceAnd        SIMDOp = lir.SIMDReduceAnd
	SIMDClmul            SIMDOp = lir.SIMDClmul
	SIMDExtractSubvec    SIMDOp = lir.SIMDExtractSubvec
	SIMDInsertSubvec     SIMDOp = lir.SIMDInsertSubvec
)

// EncodeInlineAsm encodes an assembly template and LLVM constraint string into OpInlineAsm.AuxSym.
func EncodeInlineAsm(template, constraints string) string {
	return lir.EncodeInlineAsm(template, constraints)
}

func decodeInlineAsm(auxSym string) (template, constraints string, hasConstraints bool) {
	return lir.DecodeInlineAsm(auxSym)
}
