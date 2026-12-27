package simd

import (
	"fmt"
	"strconv"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *Emitter) tryLowerCryptoSpecialOp(cs callSpec) (ssa.ValueID, bool) {
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	switch cs.name {
	case "carrylessMultiplyWidenLo":
		return e.lowerARM64PMULL(cs, sh)
	case "carrylessMultiply":
		return e.lowerCarrylessMultiply(cs, sh)
	case "AESEncryptOneRound", "AESEncryptLastRound", "AESDecryptOneRound", "AESDecryptLastRound",
		"AESInvMixColumns", "AESRoundKeyGenAssist",
		"SHA1FourRounds", "SHA1Message1", "SHA1Message2", "SHA1NextE",
		"SHA256Message1", "SHA256Message2", "SHA256TwoRounds",
		"GaloisFieldMul", "GaloisFieldAffineTransform", "GaloisFieldAffineTransformInverse",
		"Reciprocal", "ReciprocalSqrt", "Scale",
		"RoundScaled", "FloorScaled", "CeilScaled", "TruncScaled",
		"RoundScaledResidue", "FloorScaledResidue", "CeilScaledResidue", "TruncScaledResidue":
		if e.isAMD64() {
			return e.lowerX86Special(cs, sh)
		}
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerARM64PMULL(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 || !e.isARM64() || sh.lanes != 2 || sh.elemBits != 64 {
		return ssa.NoValue, false
	}
	x, y := cs.argVals[0], cs.argVals[1]
	vecT := e.LIRFn.Value(x).TypeID
	if e.targetAlwaysHasAES() {
		e.addTargetFeature("+aes")
		return e.emitARM64PMULLInline(e.LIRFn, e.CurBlk, vecT, x, y), true
	}
	// On baseline linux/arm64 or windows/arm64, keep PMULL isolated inside a
	// noinline +aes helper (or allow FMV to specialize guarded callers directly!).
	const helperSym = "__llgo_simd_arm64_pmull64"
	if !e.SeenFuncs[helperSym] {
		e.SeenFuncs[helperSym] = true
		hFn := e.CGU.AddFunc(lir.FuncSpec{
			Sym:     helperSym,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Attr:    lir.AttrNoInline | lir.AttrNoUnwind,
			Platform: lir.PlatformAttr{
				TargetFeatures: "+aes",
			},
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   []lir.ParamSpec{{TypeID: vecT}, {TypeID: vecT}},
				Results:  []lir.TypeID{vecT},
			},
		})
		b0 := hFn.AddBlock()
		px := hFn.AddValue(b0, lir.OpParam, vecT, 0, "x")
		py := hFn.AddValue(b0, lir.OpParam, vecT, 1, "y")
		res := e.emitARM64PMULLInline(hFn, b0, vecT, px, py)
		hFn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{res}, nil)
	}
	call := e.LIRFn.AddValue(e.CurBlk, lir.OpCall, vecT, int64(lir.CCGo), helperSym, x, y)
	e.LIRFn.Value(call).AddFlags(lir.FlagNoUnwind)
	return call, true
}

func (e *Emitter) emitARM64PMULLInline(fn *lir.Func, b ssa.BlockID, vecT lir.TypeID, x, y ssa.ValueID) ssa.ValueID {
	v16i8 := e.intVecType(8, 16)
	c0 := fn.AddValue(b, lir.OpConstInt, e.I32T, 0, "")
	lx := fn.AddValue(b, lir.OpSIMD, e.I64T, int64(lir.SIMDExtract), "", x, c0)
	ly := fn.AddValue(b, lir.OpSIMD, e.I64T, int64(lir.SIMDExtract), "", y, c0)
	prod := fn.AddValue(b, lir.OpLLVMIntrinsic, v16i8, 0, "llvm.aarch64.neon.pmull64", lx, ly)
	return fn.AddValue(b, lir.OpBitCast, vecT, 0, "", prod)
}

func (e *Emitter) lowerCarrylessMultiply(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 3 || sh.elemBits != 64 || sh.lanes%2 != 0 {
		return ssa.NoValue, false
	}
	x, sel, y := cs.argVals[0], cs.argVals[1], cs.argVals[2]
	vecT := e.LIRFn.Value(x).TypeID
	// Emit portable SIMDClmul; FMV upgrades it to llvm.x86.pclmulqdq[.256/.512]
	// inside AVX512VPCLMULQDQ / PCLMULQDQ authorized clones or leaves.
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDClmul), "", x, y, sel), true
}

func (e *Emitter) lowerClearAVXUpperBits() (ssa.ValueID, bool) {
	if !e.isAMD64() {
		return ssa.NoValue, true
	}
	const leafSym = "__llgo_simd_vzeroupper"
	if !e.SeenFuncs[leafSym] {
		e.SeenFuncs[leafSym] = true
		hFn := e.CGU.AddFunc(lir.FuncSpec{
			Sym:     leafSym,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Attr:    lir.AttrNoInline | lir.AttrNoUnwind,
			Platform: lir.PlatformAttr{
				TargetFeatures: "+avx",
			},
			Sig: lir.FuncSig{CallConv: lir.CCGo},
		})
		b0 := hFn.AddBlock()
		_ = hFn.AddValue(b0, lir.OpLLVMIntrinsic, e.VoidT, 0, "llvm.x86.avx.vzeroupper")
		hFn.SetBlock(b0, lir.BlockRet, nil, nil)
	}
	call := e.LIRFn.AddValue(e.CurBlk, lir.OpCall, e.VoidT, int64(lir.CCGo), leafSym)
	e.LIRFn.Value(call).AddFlags(lir.FlagNoUnwind)
	return ssa.NoValue, true
}

type x86SpecDesc struct {
	intr     string
	features string
	retT     lir.TypeID
	vecArgT  lir.TypeID
	hasImm   bool
	immCases int
	roundMod int
	isMasked bool // AVX512 mask intrinsic with (src, passthru, mask [, sae])
	isGF     bool
	isKeyGen bool
}

func (e *Emitter) describeX86Special(name string, sh vecShape) (x86SpecDesc, bool) {
	w := sh.totalBits
	suf := "." + strconv.Itoa(w)
	v2i64 := e.intVecType(64, w/64)
	v4i32 := e.intVecType(32, w/32)
	v16i8 := e.intVecType(8, w/8)
	fpT := e.vecType(e.F32T, sh.lanes)
	prec := "ps"
	if sh.elemBits == 64 {
		fpT = e.vecType(e.F64T, sh.lanes)
		prec = "pd"
	}

	aesFeat := "+aes,+avx"
	aesSuf := ""
	if w == 256 {
		aesFeat, aesSuf = "+avx,+vaes", ".256"
	} else if w == 512 {
		aesFeat, aesSuf = "+avx512f,+vaes", ".512"
	}
	gfFeat := "+avx,+gfni"
	if w == 512 {
		gfFeat = "+avx512f,+gfni"
	} else if w == 256 {
		gfFeat = "+avx2,+gfni"
	}
	avx512Feat := "+avx512f"
	if w < 512 {
		avx512Feat = "+avx512f,+avx512vl"
	}

	switch name {
	case "AESEncryptOneRound":
		return x86SpecDesc{intr: "llvm.x86.aesni.aesenc" + aesSuf, features: aesFeat, retT: v2i64, vecArgT: v2i64}, true
	case "AESEncryptLastRound":
		return x86SpecDesc{intr: "llvm.x86.aesni.aesenclast" + aesSuf, features: aesFeat, retT: v2i64, vecArgT: v2i64}, true
	case "AESDecryptOneRound":
		return x86SpecDesc{intr: "llvm.x86.aesni.aesdec" + aesSuf, features: aesFeat, retT: v2i64, vecArgT: v2i64}, true
	case "AESDecryptLastRound":
		return x86SpecDesc{intr: "llvm.x86.aesni.aesdeclast" + aesSuf, features: aesFeat, retT: v2i64, vecArgT: v2i64}, true
	case "AESInvMixColumns":
		return x86SpecDesc{intr: "llvm.x86.aesni.aesimc", features: "+aes,+avx", retT: v2i64, vecArgT: v2i64}, true
	case "AESRoundKeyGenAssist":
		return x86SpecDesc{intr: "llvm.x86.aesni.aeskeygenassist", features: "+aes,+avx", retT: v2i64, vecArgT: v2i64, hasImm: true, isKeyGen: true}, true
	case "SHA1FourRounds":
		return x86SpecDesc{intr: "llvm.x86.sha1rnds4", features: "+sha", retT: v4i32, vecArgT: v4i32, hasImm: true, immCases: 4}, true
	case "SHA1NextE":
		return x86SpecDesc{intr: "llvm.x86.sha1nexte", features: "+sha", retT: v4i32, vecArgT: v4i32}, true
	case "SHA1Message1":
		return x86SpecDesc{intr: "llvm.x86.sha1msg1", features: "+sha", retT: v4i32, vecArgT: v4i32}, true
	case "SHA1Message2":
		return x86SpecDesc{intr: "llvm.x86.sha1msg2", features: "+sha", retT: v4i32, vecArgT: v4i32}, true
	case "SHA256TwoRounds":
		return x86SpecDesc{intr: "llvm.x86.sha256rnds2", features: "+sha", retT: v4i32, vecArgT: v4i32}, true
	case "SHA256Message1":
		return x86SpecDesc{intr: "llvm.x86.sha256msg1", features: "+sha", retT: v4i32, vecArgT: v4i32}, true
	case "SHA256Message2":
		return x86SpecDesc{intr: "llvm.x86.sha256msg2", features: "+sha", retT: v4i32, vecArgT: v4i32}, true
	case "GaloisFieldMul":
		return x86SpecDesc{intr: "llvm.x86.vgf2p8mulb" + suf, features: gfFeat, retT: v16i8, vecArgT: v16i8}, true
	case "GaloisFieldAffineTransform":
		return x86SpecDesc{intr: "llvm.x86.vgf2p8affineqb" + suf, features: gfFeat, retT: v16i8, vecArgT: v16i8, hasImm: true, isGF: true}, true
	case "GaloisFieldAffineTransformInverse":
		return x86SpecDesc{intr: "llvm.x86.vgf2p8affineinvqb" + suf, features: gfFeat, retT: v16i8, vecArgT: v16i8, hasImm: true, isGF: true}, true
	case "Reciprocal":
		return x86SpecDesc{intr: "llvm.x86.avx512.rcp14." + prec + suf, features: avx512Feat, retT: fpT, vecArgT: fpT, isMasked: true}, true
	case "ReciprocalSqrt":
		return x86SpecDesc{intr: "llvm.x86.avx512.rsqrt14." + prec + suf, features: avx512Feat, retT: fpT, vecArgT: fpT, isMasked: true}, true
	case "Scale":
		return x86SpecDesc{intr: "llvm.x86.avx512.mask.scalef." + prec + suf, features: avx512Feat, retT: fpT, vecArgT: fpT, isMasked: true}, true
	case "RoundScaled", "FloorScaled", "CeilScaled", "TruncScaled":
		m := map[string]int{"RoundScaled": 0, "FloorScaled": 1, "CeilScaled": 2, "TruncScaled": 3}[name]
		return x86SpecDesc{intr: "llvm.x86.avx512.mask.rndscale." + prec + suf, features: avx512Feat, retT: fpT, vecArgT: fpT, hasImm: true, immCases: 16, roundMod: m, isMasked: true}, true
	case "RoundScaledResidue", "FloorScaledResidue", "CeilScaledResidue", "TruncScaledResidue":
		m := map[string]int{"RoundScaledResidue": 0, "FloorScaledResidue": 1, "CeilScaledResidue": 2, "TruncScaledResidue": 3}[name]
		return x86SpecDesc{intr: "llvm.x86.avx512.mask.reduce." + prec + suf, features: avx512Feat + ",+avx512dq", retT: fpT, vecArgT: fpT, hasImm: true, immCases: 16, roundMod: m, isMasked: true}, true
	}
	return x86SpecDesc{}, false
}

func (e *Emitter) lowerX86Special(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	desc, ok := e.describeX86Special(cs.name, sh)
	if !ok || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}

	var vecArgs []ssa.ValueID
	var immArg ssa.ValueID
	fixedImm := -1
	for _, a := range cs.argVals {
		if e.LIRFn.Value(a).Type().Kind() == lir.PhysVec {
			vecArgs = append(vecArgs, e.bitcast(a, desc.vecArgT))
		} else {
			immArg = a
			if desc.immCases > 0 {
				if c, ok := e.constIntVal(a); ok {
					fixedImm = int(uint64(c) & uint64(desc.immCases-1))
				}
			}
		}
	}

	kindCh := 'i'
	if sh.isFloat {
		kindCh = 'f'
	} else if sh.isUnsigned {
		kindCh = 'u'
	}
	leafSym := fmt.Sprintf("__llgo_simd_%s_%c%dx%d_%d", cs.name, kindCh, sh.elemBits, sh.lanes, desc.roundMod)
	if fixedImm >= 0 {
		leafSym += "_imm" + strconv.Itoa(fixedImm)
	}
	var callArgs []ssa.ValueID
	callArgs = append(callArgs, vecArgs...)
	params := make([]lir.ParamSpec, len(vecArgs))
	for i := range vecArgs {
		params[i] = lir.ParamSpec{TypeID: desc.vecArgT}
	}
	if desc.hasImm && fixedImm < 0 && immArg != ssa.NoValue {
		callArgs = append(callArgs, immArg)
		params = append(params, lir.ParamSpec{TypeID: e.LIRFn.Value(immArg).TypeID})
	}

	if !e.SeenFuncs[leafSym] {
		e.SeenFuncs[leafSym] = true
		hFn := e.CGU.AddFunc(lir.FuncSpec{
			Sym:      leafSym,
			Linkage:  lir.LinkOnceODR,
			Vis:      lir.VisHidden,
			Attr:     lir.AttrNoInline | lir.AttrNoUnwind,
			Platform: lir.PlatformAttr{TargetFeatures: desc.features},
			Sig:      lir.FuncSig{CallConv: lir.CCGo, Params: params, Results: []lir.TypeID{desc.retT}},
		})
		b0 := hFn.AddBlock()
		pVecs := make([]ssa.ValueID, len(vecArgs))
		for i := range vecArgs {
			pVecs[i] = hFn.AddValue(b0, lir.OpParam, desc.vecArgT, int64(i), "")
		}
		var pImm ssa.ValueID
		if len(params) > len(vecArgs) {
			pImm = hFn.AddValue(b0, lir.OpParam, params[len(vecArgs)].TypeID, int64(len(vecArgs)), "")
		}
		emitCase := func(blk ssa.BlockID, k int) {
			iArgs := append([]ssa.ValueID(nil), pVecs...)
			if desc.hasImm {
				immVal := k
				if desc.immCases == 16 {
					immVal = (k << 4) | desc.roundMod
				}
				immT := e.I8T
				if desc.immCases == 16 {
					immT = e.I32T
				}
				iArgs = append(iArgs, hFn.AddValue(blk, lir.OpConstInt, immT, int64(immVal), ""))
			}
			if desc.isMasked {
				iArgs = append(iArgs, hFn.AddValue(blk, lir.OpConstZero, desc.retT, 0, ""))
				maskT := e.I8T
				if sh.lanes > 8 {
					maskT = e.I16T
				}
				iArgs = append(iArgs, hFn.AddValue(blk, lir.OpConstInt, maskT, -1, ""))
				if sh.totalBits == 512 && (desc.immCases == 16 || cs.name == "Scale") {
					iArgs = append(iArgs, hFn.AddValue(blk, lir.OpConstInt, e.I32T, 4, ""))
				}
			}
			v := hFn.AddValue(blk, lir.OpLLVMIntrinsic, desc.retT, 0, desc.intr, iArgs...)
			if pImm != ssa.NoValue && desc.isGF {
				splat := hFn.AddValue(blk, lir.OpSIMD, desc.retT, int64(lir.SIMDSplat), "", pImm)
				v = hFn.AddValue(blk, lir.OpXor, desc.retT, 0, "", v, splat)
			}
			if pImm != ssa.NoValue && desc.isKeyGen {
				w4 := e.intVecType(32, 4)
				rcon := hFn.AddValue(blk, lir.OpZExt, e.I32T, 0, "", pImm)
				pat := hFn.AddValue(blk, lir.OpConstZero, w4, 0, "")
				c1 := hFn.AddValue(blk, lir.OpConstInt, e.I32T, 1, "")
				c3 := hFn.AddValue(blk, lir.OpConstInt, e.I32T, 3, "")
				pat = hFn.AddValue(blk, lir.OpSIMD, w4, int64(lir.SIMDInsert), "", pat, rcon, c1)
				pat = hFn.AddValue(blk, lir.OpSIMD, w4, int64(lir.SIMDInsert), "", pat, rcon, c3)
				patCast := hFn.AddValue(blk, lir.OpBitCast, desc.retT, 0, "", pat)
				v = hFn.AddValue(blk, lir.OpXor, desc.retT, 0, "", v, patCast)
			}
			hFn.SetBlock(blk, lir.BlockRet, []ssa.ValueID{v}, nil)
		}
		if pImm == ssa.NoValue || desc.immCases == 0 {
			emitCase(b0, max(fixedImm, 0))
		} else {
			immT := hFn.Value(pImm).TypeID
			maskC := hFn.AddValue(b0, lir.OpConstInt, immT, int64(desc.immCases-1), "")
			idx := hFn.AddValue(b0, lir.OpAnd, immT, 0, "", pImm, maskC)
			defBlk := hFn.AddBlock()
			succs := []ssa.BlockID{defBlk}
			cases := make([]int64, 0, desc.immCases-1)
			emitCase(defBlk, 0)
			for k := 1; k < desc.immCases; k++ {
				cb := hFn.AddBlock()
				succs = append(succs, cb)
				cases = append(cases, int64(k))
				emitCase(cb, k)
			}
			hFn.SetBlock(b0, lir.BlockSwitch, []ssa.ValueID{idx}, succs, cases...)
		}
	}

	call := e.LIRFn.AddValue(e.CurBlk, lir.OpCall, desc.retT, int64(lir.CCGo), leafSym, callArgs...)
	e.LIRFn.Value(call).AddFlags(lir.FlagNoUnwind)
	return e.bitcast(call, dstT), true
}
