// Package simd lowers Go 1.26+ simd/archsimd hardware vector operations into
// pure-Go Layer-2 LIR fixed-vector operations and target-safe LLVM intrinsics.
package simd

import (
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// Emitter carries Stage 6 lowering state for emitting LIR vector instructions.
type Emitter struct {
	Target           *target.Spec
	PkgPath          string
	WordSize         int64
	AddrSize         int64
	GoFnSym          string
	CGU              *lir.CGU
	SeenFuncs        map[string]bool
	LIRFn            *lir.Func
	CurBlk           ssa.BlockID
	VoidT            lir.TypeID
	I1T              lir.TypeID
	I8T              lir.TypeID
	I16T             lir.TypeID
	I32T             lir.TypeID
	I64T             lir.TypeID
	WordT            lir.TypeID
	PtrT             lir.TypeID
	F32T             lir.TypeID
	F64T             lir.TypeID
	GetVal           func(ssa.ValueID) ssa.ValueID
	Bind             func(goir.Value, ssa.ValueID)
	BindTuple        func(goir.Value, []ssa.ValueID)
	DataResultTypes  func(goir.Value) []goir.Type
	LowerSSAType     func(goir.TypeID) (lir.TypeID, error)
	EmitNilCheckPtr  func(ptr ssa.ValueID)
	FinishPanicBlock func(bPanic ssa.BlockID, pCall ssa.ValueID)

	vecCache map[vecKey]lir.TypeID
}

type vecKey struct {
	elem lir.TypeID
	n    int64
}

type vecShape struct {
	elemKind   goir.TypeKind
	elemBits   int
	lanes      int
	totalBits  int
	isFloat    bool
	isUnsigned bool
	isMask     bool
}

func shapeOf(t goir.Type) (vecShape, bool) {
	if !t.Valid() || t.Kind() != goir.TypeVector || t.ArrayLen() <= 0 {
		return vecShape{}, false
	}
	elem := t.Elem()
	if !elem.Valid() {
		return vecShape{}, false
	}
	var bits int
	var isFloat, isUnsigned bool
	switch elem.Kind() {
	case goir.TypeInt8:
		bits = 8
	case goir.TypeUint8:
		bits, isUnsigned = 8, true
	case goir.TypeInt16:
		bits = 16
	case goir.TypeUint16:
		bits, isUnsigned = 16, true
	case goir.TypeInt32:
		bits = 32
	case goir.TypeUint32:
		bits, isUnsigned = 32, true
	case goir.TypeInt64:
		bits = 64
	case goir.TypeUint64:
		bits, isUnsigned = 64, true
	case goir.TypeFloat32:
		bits, isFloat = 32, true
	case goir.TypeFloat64:
		bits, isFloat = 64, true
	default:
		return vecShape{}, false
	}
	lanes := int(t.ArrayLen())
	name := t.Name()
	isMask := strings.HasPrefix(name, "simd/archsimd.Mask")
	return vecShape{
		elemKind:   elem.Kind(),
		elemBits:   bits,
		lanes:      lanes,
		totalBits:  bits * lanes,
		isFloat:    isFloat,
		isUnsigned: isUnsigned,
		isMask:     isMask,
	}, true
}

func (e *Emitter) vecType(elem lir.TypeID, lanes int) lir.TypeID {
	if e.vecCache == nil {
		e.vecCache = make(map[vecKey]lir.TypeID, 16)
	}
	k := vecKey{elem: elem, n: int64(lanes)}
	if id, ok := e.vecCache[k]; ok {
		return id
	}
	for i := range e.CGU.NumTypes() {
		t := e.CGU.Type(lir.TypeID(i))
		if t.Kind() == lir.PhysVec && t.Elem().ID() == elem && t.ArrayLen() == int64(lanes) {
			e.vecCache[k] = t.ID()
			return t.ID()
		}
	}
	id := e.CGU.AddVecType(elem, int64(lanes))
	e.vecCache[k] = id
	return id
}

func (e *Emitter) intScalarType(bits int) lir.TypeID {
	switch bits {
	case 1:
		return e.I1T
	case 8:
		return e.I8T
	case 16:
		return e.I16T
	case 32:
		return e.I32T
	case 64:
		return e.I64T
	default:
		return e.I32T
	}
}

func (e *Emitter) intVecType(elemBits, lanes int) lir.TypeID {
	return e.vecType(e.intScalarType(elemBits), lanes)
}

func (e *Emitter) i1VecType(lanes int) lir.TypeID {
	return e.vecType(e.I1T, lanes)
}

func (e *Emitter) goarch() string {
	if e.Target != nil {
		return e.Target.GOARCH
	}
	return ""
}

func (e *Emitter) isAMD64() bool { return e.goarch() == "amd64" }
func (e *Emitter) isARM64() bool { return e.goarch() == "arm64" }

func (e *Emitter) targetAlwaysHasAES() bool {
	if e.Target == nil {
		return false
	}
	if e.Target.GOOS == "darwin" && e.Target.GOARCH == "arm64" {
		return true
	}
	for _, tok := range strings.Split(e.Target.Features, ",") {
		t := strings.TrimSpace(tok)
		if t == "+aes" || t == "+crypto" {
			return true
		}
	}
	return false
}

func (e *Emitter) targetHasFeature(feat string) bool {
	if e.Target == nil {
		return false
	}
	for _, tok := range strings.Split(e.Target.Features, ",") {
		if strings.TrimSpace(tok) == feat {
			return true
		}
	}
	return false
}

func (e *Emitter) addTargetFeature(feat string) {
	cur := strings.TrimSpace(e.LIRFn.Spec.Platform.TargetFeatures)
	if cur == "" {
		e.LIRFn.Spec.Platform.TargetFeatures = feat
		return
	}
	for _, tok := range strings.Split(cur, ",") {
		if strings.TrimSpace(tok) == feat {
			return
		}
	}
	e.LIRFn.Spec.Platform.TargetFeatures = cur + "," + feat
}

func (e *Emitter) splatInt(vecT lir.TypeID, elemBits int, val int64) ssa.ValueID {
	c := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.intScalarType(elemBits), val, "")
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDSplat), "", c)
}

func (e *Emitter) splatFloat(vecT lir.TypeID, elemT lir.TypeID, bits int64) ssa.ValueID {
	c := e.LIRFn.AddValue(e.CurBlk, lir.OpConstFloat, elemT, bits, "")
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDSplat), "", c)
}

func (e *Emitter) allOnesVec(vecT lir.TypeID, elemBits int) ssa.ValueID {
	return e.splatInt(vecT, elemBits, -1)
}

func (e *Emitter) zeroVec(vecT lir.TypeID) ssa.ValueID {
	return e.LIRFn.AddValue(e.CurBlk, lir.OpConstZero, vecT, 0, "")
}

func (e *Emitter) undefVec(vecT lir.TypeID) ssa.ValueID {
	return e.LIRFn.AddValue(e.CurBlk, lir.OpUndef, vecT, 0, "")
}

func (e *Emitter) bitcast(val ssa.ValueID, dstT lir.TypeID) ssa.ValueID {
	if e.LIRFn.Value(val).TypeID == dstT {
		return val
	}
	return e.LIRFn.AddValue(e.CurBlk, lir.OpBitCast, dstT, 0, "", val)
}

func formatShuffleMask(indices []int) string {
	var sb strings.Builder
	sb.Grow(len(indices) * 3)
	for i, idx := range indices {
		if i > 0 {
			sb.WriteByte(',')
		}
		if idx < 0 {
			sb.WriteString("poison")
		} else {
			sb.WriteString(strconv.Itoa(idx))
		}
	}
	return sb.String()
}

func formatIntVecConst(vals []int64) string {
	var sb strings.Builder
	sb.Grow(len(vals) * 4)
	for i, v := range vals {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(strconv.FormatInt(v, 10))
	}
	return sb.String()
}

func (e *Emitter) shuffle(dstT lir.TypeID, a, b ssa.ValueID, mask []int) ssa.ValueID {
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, dstT, int64(lir.SIMDShuffle), formatShuffleMask(mask), a, b)
}

func (e *Emitter) constIntVec(vecT lir.TypeID, vals []int64) ssa.ValueID {
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDConstIntVec), formatIntVecConst(vals))
}

func (e *Emitter) coerceIntScalar(val ssa.ValueID, dstT lir.TypeID, signed bool) ssa.ValueID {
	srcT := e.LIRFn.Value(val).TypeID
	if srcT == dstT {
		return val
	}
	srcSz := e.CGU.Type(srcT).Size()
	dstSz := e.CGU.Type(dstT).Size()
	if srcSz < dstSz {
		if signed {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpSExt, dstT, 0, "", val)
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, dstT, 0, "", val)
	}
	if srcSz > dstSz {
		return e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, dstT, 0, "", val)
	}
	return val
}

func (e *Emitter) signBitMaskI1(maskVal ssa.ValueID, lanes int) ssa.ValueID {
	mt := e.LIRFn.Value(maskVal).TypeID
	zero := e.zeroVec(mt)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.i1VecType(lanes), lir.ICmpSLT, "", maskVal, zero)
}

func (e *Emitter) nonZeroMaskI1(maskVal ssa.ValueID, lanes int) ssa.ValueID {
	mt := e.LIRFn.Value(maskVal).TypeID
	zero := e.zeroVec(mt)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.i1VecType(lanes), lir.ICmpNE, "", maskVal, zero)
}

func (e *Emitter) constIntVal(id ssa.ValueID) (int64, bool) {
	v := e.LIRFn.Value(id)
	if v.Op == lir.OpConstInt {
		return v.AuxInt, true
	}
	return 0, false
}

func vecTypeSuffix(elemBits, lanes int, isFloat bool) string {
	k := "i"
	if isFloat {
		k = "f"
	}
	return "v" + strconv.Itoa(lanes) + k + strconv.Itoa(elemBits)
}
