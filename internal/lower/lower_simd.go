package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	simdlower "github.com/xgo-dev/llgo/internal/lower/simd"
	targetlower "github.com/xgo-dev/llgo/internal/lower/target"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) targetEmitter() targetlower.Emitter {
	return targetlower.Emitter{
		Target:         fl.pl.opts.Target,
		PkgPath:        fl.pl.pkg.PkgPath(),
		WordSize:       fl.tl.wordSize,
		AddrSize:       fl.tl.addrSize,
		GoFnSym:        fl.goFn.Sym(),
		CGU:            fl.pl.cgu,
		SeenFuncs:      fl.pl.seenFuncs,
		LIRFn:          fl.lirFn,
		CurBlk:         fl.curBlk,
		VoidT:          fl.tl.voidT,
		I1T:            fl.tl.i1T,
		I8T:            fl.tl.i8T,
		I16T:           fl.tl.i16T,
		I32T:           fl.tl.i32T,
		I64T:           fl.tl.i64T,
		WordT:          fl.tl.wordT,
		PtrT:           fl.tl.ptrT,
		F32T:           fl.tl.f32T,
		F64T:           fl.tl.f64T,
		GetVal:         fl.getVal,
		Bind:           fl.bindSingleOrTuple,
		BindTuple:      func(v goir.Value, vals []ssa.ValueID) { fl.tupleResults[v.ID()] = vals },
		CoerceToWord:   fl.coerceToWord,
		DataResultType: fl.dataResultTypes,
		LowerSSAType:   fl.tl.lowerSSAType,
		V16I8:          fl.tl.v16i8,
		V8I16:          fl.tl.v8i16,
		V4I32:          fl.tl.v4i32,
		V2I64:          fl.tl.v2i64,
		U64Pair:        fl.tl.u64Pair,
		RegisterGCRoot: fl.registerGCRoot,
		EmitPanicGuard: func(curBlk ssa.BlockID, cond ssa.ValueID, sym string, src goir.Value) ssa.BlockID {
			fl.curBlk = curBlk
			fl.emitPanicGuard(cond, sym, src)
			return fl.curBlk
		},
	}
}

func (fl *funcLowerer) simdEmitter(srcVal goir.Value) *simdlower.Emitter {
	se := &simdlower.Emitter{
		Target:          fl.pl.opts.Target,
		PkgPath:         fl.pl.pkg.PkgPath(),
		WordSize:        fl.tl.wordSize,
		AddrSize:        fl.tl.addrSize,
		GoFnSym:         fl.goFn.Sym(),
		CGU:             fl.pl.cgu,
		SeenFuncs:       fl.pl.seenFuncs,
		LIRFn:           fl.lirFn,
		CurBlk:          fl.curBlk,
		VoidT:           fl.tl.voidT,
		I1T:             fl.tl.i1T,
		I8T:             fl.tl.i8T,
		I16T:            fl.tl.i16T,
		I32T:            fl.tl.i32T,
		I64T:            fl.tl.i64T,
		WordT:           fl.tl.wordT,
		PtrT:            fl.tl.ptrT,
		F32T:            fl.tl.f32T,
		F64T:            fl.tl.f64T,
		GetVal:          fl.getVal,
		Bind:            fl.bindSingleOrTuple,
		DataResultTypes: fl.dataResultTypes,
		LowerSSAType:    fl.tl.lowerSSAType,
	}
	se.EmitNilCheckPtr = func(ptr ssa.ValueID) {
		fl.curBlk = se.CurBlk
		fl.emitNilCheckPtr(ptr, srcVal)
		se.CurBlk = fl.curBlk
	}
	se.FinishPanicBlock = func(bPanic ssa.BlockID, pCall ssa.ValueID) {
		fl.finishPanicBlock(bPanic, pCall, srcVal)
	}
	return se
}

func (pl *pkgLowerer) synthesizeArchSIMDDecl(lirFn *lir.Func, goFn goir.Func, lsig loweredSig) {
	if pl.pkg.PkgPath() != "simd/archsimd" || !simdlower.IsArchSIMDSym(goFn.Sym()) {
		return
	}
	if lsig.hasSRet || lsig.hasByVal() {
		return
	}
	se := &simdlower.Emitter{
		Target:       pl.opts.Target,
		PkgPath:      pl.pkg.PkgPath(),
		WordSize:     pl.tl.wordSize,
		AddrSize:     pl.tl.addrSize,
		GoFnSym:      goFn.Sym(),
		CGU:          pl.cgu,
		SeenFuncs:    pl.seenFuncs,
		LIRFn:        lirFn,
		VoidT:        pl.tl.voidT,
		I1T:          pl.tl.i1T,
		I8T:          pl.tl.i8T,
		I16T:         pl.tl.i16T,
		I32T:         pl.tl.i32T,
		I64T:         pl.tl.i64T,
		WordT:        pl.tl.wordT,
		PtrT:         pl.tl.ptrT,
		F32T:         pl.tl.f32T,
		F64T:         pl.tl.f64T,
		LowerSSAType: pl.tl.lowerSSAType,
	}
	se.EmitNilCheckPtr = func(ptr ssa.ValueID) {
		nilPtr := lirFn.AddValue(se.CurBlk, lir.OpConstNull, pl.tl.ptrT, 0, "")
		isNil := lirFn.AddValue(se.CurBlk, lir.OpICmp, pl.tl.i1T, lir.ICmpEQ, "", ptr, nilPtr)
		lirFn.Value(isNil).AddFlags(lir.FlagUnlikely)
		bTrap := lirFn.AddBlock()
		bOK := lirFn.AddBlock()
		lirFn.SetBlock(se.CurBlk, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bTrap, bOK})
		pCall := lirFn.AddValue(bTrap, lir.OpCall, pl.tl.voidT, int64(lir.CCGo), "runtime.checkNil", nilPtr)
		lirFn.Value(pCall).AddFlags(lir.FlagCold)
		lirFn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)
		se.CurBlk = bOK
	}
	se.SynthesizeDeclBody(goFn)
}
