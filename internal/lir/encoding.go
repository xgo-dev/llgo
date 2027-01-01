package lir

import (
	"fmt"
	"strings"
)

// Extended instruction flags occupying bits [8..15] (strictly above FlagVolatile..FlagInlined
// in bits [0..7] and strictly below the [16..23] explicit alignment field).
// Shared between lowering (internal/lower) and backends (internal/backend/llvm).
const (
	FlagTail         uint32 = 1 << (8 + iota) // tail call hint (bit 8)
	FlagSideEffect                            // Inline asm has observable side effects (bit 9)
	FlagAlignStack                            // Inline asm requires aligned stack (bit 10)
	FlagIntelDialect                          // Inline asm uses Intel syntax dialect (bit 11)
	FlagWeakCmpXchg                           // Weak atomic cmpxchg (bit 12)
	FlagCleanup                               // Landingpad cleanup clause only (no catch-all) (bit 13)
	FlagTypedGEP                              // OpGEP AuxInt encodes aggregate TypeID for multi-index GEP (bit 14)
	FlagContract                              // Allow IEEE-754 FP contraction (FMA) per Go 1.20+ spec (bit 15)
)

const (
	alignFlagShift = 16
	alignFlagMask  = uint32(0xFF) << alignFlagShift
)

// High instruction flags occupying bits [24..31] (strictly above the [16..23]
// explicit alignment field).
const (
	FlagNoInline     uint32 = 1 << (24 + iota) // Prevent LLVM inlining at this call/invoke site (bit 24)
	FlagCold                                   // Mark call/invoke site cold (bit 25)
	FlagSingleThread                           // OpFence syncscope("singlethread") compiler barrier (bit 26)
	FlagFuncSym                                // OpSymAddr targets a function code symbol, not a data global (bit 27)
	FlagNativeEH                               // Preserve native Tier-3 BlockInvoke/OpLandingPad across Return-Flag lowering (bit 28)
)

// EncodeAlignFlag encodes a power-of-two alignment (1 .. 1<<62) into
// lir.Value.Flags bits [16..23]. Passing 0 or an out-of-range/non-power-of-two
// alignment returns 0 (no explicit alignment override).
func EncodeAlignFlag(align int64) uint32 {
	if align <= 0 || align&(align-1) != 0 {
		return 0
	}
	var log2 uint32 = 1
	for v := align; v > 1; v >>= 1 {
		log2++
	}
	if log2 > 63 {
		return 0
	}
	return (log2 << alignFlagShift) & alignFlagMask
}

// DecodeAlignFlag extracts an explicit alignment encoded via EncodeAlignFlag,
// returning 0 when no explicit alignment override is set.
func DecodeAlignFlag(flags uint32) int64 {
	enc := (flags & alignFlagMask) >> alignFlagShift
	if enc == 0 || enc > 63 {
		return 0
	}
	return int64(1) << (enc - 1)
}

// ICmpPred encodes integer comparison predicates in OpICmp.AuxInt.
type ICmpPred = int64

// FCmpPred encodes floating-point comparison predicates in OpFCmp.AuxInt.
type FCmpPred = int64

// Full IEEE-754 floating-point comparison predicates extending FCmpOEQ..FCmpOGE in op.go.
const (
	FCmpORD   int64 = 6  // ord (neither operand is NaN)
	FCmpUNO   int64 = 7  // uno (either operand is NaN)
	FCmpUEQ   int64 = 8  // ueq
	FCmpUGT   int64 = 9  // ugt
	FCmpUGE   int64 = 10 // uge
	FCmpULT   int64 = 11 // ult
	FCmpULE   int64 = 12 // ule
	FCmpUNE   int64 = 13 // une (Go float !=: true when either operand is NaN)
	FCmpFalse int64 = 14 // false
	FCmpTrue  int64 = 15 // true
)

// AtomicOrdering encodes memory orderings for OpAtomic*/OpFence.AuxInt,
// matching AtomicUnordered..AtomicSeqCst in op.go.
type AtomicOrdering int64

const (
	OrderUnordered AtomicOrdering = AtomicOrdering(AtomicUnordered)
	OrderMonotonic AtomicOrdering = AtomicOrdering(AtomicMonotonic)
	OrderAcquire   AtomicOrdering = AtomicOrdering(AtomicAcquire)
	OrderRelease   AtomicOrdering = AtomicOrdering(AtomicRelease)
	OrderAcqRel    AtomicOrdering = AtomicOrdering(AtomicAcqRel)
	OrderSeqCst    AtomicOrdering = AtomicOrdering(AtomicSeqCst)
)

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

const atomicRMWPacked int64 = 1 << 16

// PackAtomicRMW packs an AtomicRMWOp and AtomicOrdering into OpAtomicRMW.AuxInt
// with an explicit discriminator bit so packed values never collide with bare
// AtomicUnordered..AtomicSeqCst orderings (including OrderUnordered).
func PackAtomicRMW(op AtomicRMWOp, ord AtomicOrdering) int64 {
	return atomicRMWPacked | (int64(op) & 0xFF) | ((int64(ord) & 0xFF) << 8)
}

// IsPackedAtomicRMW reports whether auxInt carries the PackAtomicRMW discriminator bit.
func IsPackedAtomicRMW(auxInt int64) bool {
	return auxInt&atomicRMWPacked != 0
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

// UnpackCmpXchgOrder decodes OpAtomicCmpXchg.AuxInt into (success, failure)
// orderings. When only a single ordering was supplied without PackCmpXchgOrder,
// a valid LLVM failure ordering (<= success and never release/acq_rel) is
// derived from success.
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
	case OrderRelease, OrderMonotonic:
		return succ, OrderMonotonic
	case OrderUnordered:
		return OrderUnordered, OrderUnordered
	default:
		return succ, succ
	}
}

// ValidateCmpXchgOrder verifies LLVM's cmpxchg ordering rules: both orderings
// must be valid, neither may be unordered, failure may not be release or
// acq_rel, and failure may not be stronger than success.
func ValidateCmpXchgOrder(succ, fail AtomicOrdering) error {
	if succ < OrderUnordered || succ > OrderSeqCst {
		return fmt.Errorf("lir: unknown atomic ordering %d", succ)
	}
	if fail < OrderUnordered || fail > OrderSeqCst {
		return fmt.Errorf("lir: unknown atomic ordering %d", fail)
	}
	if succ == OrderUnordered || fail == OrderUnordered {
		return fmt.Errorf("lir: cmpxchg does not permit unordered ordering (success=%v failure=%v)", succ, fail)
	}
	if fail == OrderRelease || fail == OrderAcqRel {
		return fmt.Errorf("lir: cmpxchg failure ordering cannot be release or acq_rel (got %v)", fail)
	}
	switch fail {
	case OrderMonotonic:
		return nil
	case OrderAcquire:
		if succ == OrderAcquire || succ == OrderAcqRel || succ == OrderSeqCst {
			return nil
		}
	case OrderSeqCst:
		if succ == OrderSeqCst {
			return nil
		}
	}
	return fmt.Errorf("lir: cmpxchg failure ordering (%v) cannot be stronger than success ordering (%v)", fail, succ)
}

// HWIntrinsic encodes portable hardware operations lowered via OpHWIntrinsic.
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
	HWUMulFull
	HWSAddSat
	HWUAddSat
	HWSSubSat
	HWUSubSat
	HWUDivRemFull
)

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
	SIMDShuffle          // shufflevector <M x T> a, <M x T> b, <N x i32> mask (AuxSym: comma-separated indices or "poison")
	SIMDConstIntVec      // Constant integer vector <N x iW> (AuxSym: comma-separated int64 values)
	SIMDMaskToBits       // Sign-bit mask <N x iW> -> scalar integer bitmask (i8/i16/i32/i64)
	SIMDMaskFromBits     // Scalar integer bitmask -> canonical 0/-1 mask vector <N x iW>
	SIMDMaskedLoad       // llvm.masked.load (ptr, <N x i1> mask, <N x T> passthru); align in Flags
	SIMDMaskedStore      // llvm.masked.store (<N x T> val, ptr, <N x i1> mask); align in Flags
	SIMDMaskedExpandLoad // llvm.masked.expandload (ptr, <N x i1> mask, <N x T> passthru)
	SIMDCompress         // llvm.experimental.vector.compress (<N x T> val, <N x i1> mask, <N x T> passthru)
	SIMDReduceAdd        // llvm.vector.reduce.add
	SIMDReduceSMin       // llvm.vector.reduce.smin
	SIMDReduceSMax       // llvm.vector.reduce.smax
	SIMDReduceUMin       // llvm.vector.reduce.umin
	SIMDReduceUMax       // llvm.vector.reduce.umax
	SIMDReduceFMin       // llvm.vector.reduce.fminimum
	SIMDReduceFMax       // llvm.vector.reduce.fmaximum
	SIMDReduceOr         // llvm.vector.reduce.or
	SIMDReduceAnd        // llvm.vector.reduce.and
	SIMDClmul            // Portable 64x64->128 carryless multiply per 128-bit lane (x, y, selector i8)
	SIMDExtractSubvec    // llvm.vector.extract (srcVec, const i64 index)
	SIMDInsertSubvec     // llvm.vector.insert (dstVec, subVec, const i64 index)
)

// EncodeInlineAsm encodes an assembly template and LLVM constraint string into
// OpInlineAsm.AuxSym using a NUL byte separator.
func EncodeInlineAsm(template, constraints string) string {
	if constraints == "" {
		return template
	}
	return template + "\x00" + constraints
}

// DecodeInlineAsm splits OpInlineAsm.AuxSym produced by EncodeInlineAsm.
func DecodeInlineAsm(auxSym string) (template, constraints string, hasConstraints bool) {
	if i := strings.IndexByte(auxSym, 0); i >= 0 {
		return auxSym[:i], auxSym[i+1:], true
	}
	return auxSym, "", false
}
