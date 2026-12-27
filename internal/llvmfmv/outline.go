package llvmfmv

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type outlineKey struct {
	op       lir.Op
	auxInt   int64
	auxSym   string
	features string
	sigKey   string
}

type outlineCache struct {
	cgu    *lir.CGU
	leaves map[outlineKey]string
	nextID int
}

func newOutlineCache(cgu *lir.CGU) *outlineCache {
	return &outlineCache{
		cgu:    cgu,
		leaves: make(map[outlineKey]string),
	}
}

func (oc *outlineCache) sigKey(retT lir.TypeID, paramTs []lir.TypeID) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d:", retT)
	for i, pt := range paramTs {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d", pt)
	}
	return sb.String()
}

// outlineIntrinsic isolates a feature-requiring LIR instruction (OpLLVMIntrinsic,
// OpHWIntrinsic, or OpSIMD) into a deduplicated noinline internal leaf tagged
// with target-features, returning the replacement OpCall ValueID in dst.
func (oc *outlineCache) outlineIntrinsic(
	dst *lir.Func,
	b ssa.BlockID,
	orig *lir.Value,
	valMap []ssa.ValueID,
	features string,
) ssa.ValueID {
	callArgs := make([]ssa.ValueID, orig.NumArgs())
	paramTs := make([]lir.TypeID, orig.NumArgs())
	for i := range orig.NumArgs() {
		callArgs[i] = valMap[orig.ArgID(i)]
		paramTs[i] = orig.Arg(i).TypeID
	}
	key := outlineKey{
		op:       orig.Op,
		auxInt:   orig.AuxInt,
		auxSym:   orig.AuxSym,
		features: features,
		sigKey:   oc.sigKey(orig.TypeID, paramTs),
	}
	leafSym, ok := oc.leaves[key]
	if !ok {
		oc.nextID++
		clean := sanitizeSym(orig.AuxSym)
		if clean == "" {
			clean = fmt.Sprintf("op%d_%d", orig.Op, orig.AuxInt)
		}
		leafSym = fmt.Sprintf("%s%sop_%s_%d", oc.cgu.ID, symbolPrefix, clean, oc.nextID)
		oc.leaves[key] = leafSym

		params := make([]lir.ParamSpec, len(paramTs))
		for i, pt := range paramTs {
			params[i] = lir.ParamSpec{TypeID: pt}
		}
		var results []lir.TypeID
		if oc.cgu.Type(orig.TypeID).Kind() != lir.PhysVoid {
			results = []lir.TypeID{orig.TypeID}
		}
		leaf := oc.cgu.AddFunc(lir.FuncSpec{
			Sym:      leafSym,
			Linkage:  lir.LinkOnceODR,
			Vis:      lir.VisHidden,
			Attr:     lir.AttrNoInline | lir.AttrNoUnwind,
			Platform: lir.PlatformAttr{TargetFeatures: features},
			Sig:      lir.FuncSig{CallConv: lir.CCGo, Params: params, Results: results},
		})
		lb := leaf.AddBlock()
		pVals := make([]ssa.ValueID, len(paramTs))
		for i, pt := range paramTs {
			pVals[i] = leaf.AddValue(lb, lir.OpParam, pt, int64(i), "")
		}
		var res ssa.ValueID
		if orig.Op == lir.OpSIMD && lir.SIMDOp(orig.AuxInt) == lir.SIMDClmul && hasFeatureToken(features, "+vpclmulqdq") {
			res = emitX86VPCLMULBody(oc.cgu, leaf, lb, orig.TypeID, pVals[0], pVals[1], pVals[2])
		} else {
			res = leaf.AddValue(lb, orig.Op, orig.TypeID, orig.AuxInt, orig.AuxSym, pVals...)
			leaf.Value(res).SetFlags(orig.Flags)
		}
		if len(results) == 0 {
			leaf.SetBlock(lb, lir.BlockRet, nil, nil)
		} else if leaf.Block(lb).Kind() == lir.BlockInvalid {
			leaf.SetBlock(lb, lir.BlockRet, []ssa.ValueID{res}, nil)
		}
	}
	call := dst.AddValue(b, lir.OpCall, orig.TypeID, int64(lir.CCGo), leafSym, callArgs...)
	dst.Value(call).AddFlags(lir.FlagNoUnwind)
	dst.Value(call).SetLoc(orig.Loc)
	return call
}

func pclmulIntrinsicName(lanes int64) string {
	switch lanes {
	case 2:
		return "llvm.x86.pclmulqdq"
	case 4:
		return "llvm.x86.pclmulqdq.256"
	case 8:
		return "llvm.x86.pclmulqdq.512"
	default:
		return ""
	}
}

// rewriteX86VPCLMUL upgrades SIMDClmul directly to llvm.x86.pclmulqdq[.256/.512]
// inside an authorized +vpclmulqdq function body when the selector is constant.
func rewriteX86VPCLMUL(cgu *lir.CGU, dst *lir.Func, b ssa.BlockID, orig *lir.Value, valMap []ssa.ValueID) (ssa.ValueID, bool) {
	if orig.Op != lir.OpSIMD || lir.SIMDOp(orig.AuxInt) != lir.SIMDClmul || orig.NumArgs() != 3 {
		return ssa.NoValue, false
	}
	intr := pclmulIntrinsicName(cgu.Type(orig.TypeID).ArrayLen())
	if intr == "" {
		return ssa.NoValue, false
	}
	selOrig := orig.Arg(2)
	if selOrig.Op != lir.OpConstInt {
		return ssa.NoValue, false
	}
	imm := (selOrig.AuxInt & 0x01) | (selOrig.AuxInt & 0x10)
	i8T := findOrAddType(cgu, lir.PhysI8, 1, 1)
	immVal := dst.AddValue(b, lir.OpConstInt, i8T, imm, "")
	res := dst.AddValue(b, lir.OpLLVMIntrinsic, orig.TypeID, 0, intr, valMap[orig.ArgID(0)], valMap[orig.ArgID(1)], immVal)
	dst.Value(res).SetLoc(orig.Loc)
	return res, true
}

// emitX86VPCLMULBody emits a 4-way constant-immediate switch for dynamic-selector
// VPCLMULQDQ inside an outlined +vpclmulqdq leaf.
func emitX86VPCLMULBody(cgu *lir.CGU, fn *lir.Func, b0 ssa.BlockID, vecT lir.TypeID, x, y, sel ssa.ValueID) ssa.ValueID {
	intr := pclmulIntrinsicName(cgu.Type(vecT).ArrayLen())
	if intr == "" {
		return fn.AddValue(b0, lir.OpSIMD, vecT, int64(lir.SIMDClmul), "", x, y, sel)
	}
	i8T := findOrAddType(cgu, lir.PhysI8, 1, 1)
	selT := fn.Value(sel).TypeID
	sel8 := sel
	if selT != i8T {
		sel8 = fn.AddValue(b0, lir.OpTrunc, i8T, 0, "", sel)
	}
	mask11 := fn.AddValue(b0, lir.OpConstInt, i8T, 0x11, "")
	key := fn.AddValue(b0, lir.OpAnd, i8T, 0, "", sel8, mask11)

	b00 := fn.AddBlock()
	b01 := fn.AddBlock()
	b10 := fn.AddBlock()
	b11 := fn.AddBlock()
	emitArm := func(blk ssa.BlockID, imm int64) {
		c := fn.AddValue(blk, lir.OpConstInt, i8T, imm, "")
		r := fn.AddValue(blk, lir.OpLLVMIntrinsic, vecT, 0, intr, x, y, c)
		fn.SetBlock(blk, lir.BlockRet, []ssa.ValueID{r}, nil)
	}
	emitArm(b00, 0x00)
	emitArm(b01, 0x01)
	emitArm(b10, 0x10)
	emitArm(b11, 0x11)
	fn.SetBlock(b0, lir.BlockSwitch, []ssa.ValueID{key}, []ssa.BlockID{b00, b01, b10, b11}, 0x01, 0x10, 0x11)
	return ssa.NoValue
}

func sanitizeSym(s string) string {
	s = strings.TrimPrefix(s, "llvm.")
	var sb strings.Builder
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}
