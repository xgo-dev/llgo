package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// emitReflectEntryHook injects target-ABI guards into unmodified GOROOT
// reflect functions so native //llgo:cdecl / //llgo:stdcall function pointer
// descriptors (PtrBytes == 0) cannot be treated as identical/assignable to Go
// closure funcvals (PtrBytes > 0) by reflect.Type.AssignableTo / Value.Set.
func (fl *funcLowerer) emitReflectEntryHook(bi int, gb goir.Block) {
	if bi != 0 || fl.pl.pkg.PkgPath() != "reflect" {
		return
	}
	if fl.goFn.Sym() == "(*reflect.abiSeq).regAssign" &&
		fl.pl.opts.Target != nil && fl.pl.opts.Target.IsWasm() &&
		fl.pl.opts.Target.PtrSize() < fl.pl.opts.Target.WordSize() &&
		!fl.lsig.hasSRet && len(fl.lsig.sig.Results) == 1 && fl.lsig.sig.Results[0] == fl.tl.i1T {
		// On Wasm32 (PtrSize=4, WordSize=8, intArgRegs=0), unmodified GOROOT
		// reflect.(*abiSeq).regAssign passes 4-byte //llgo:cdecl func types to
		// assignIntN(..., size=4, ptrMap=1), which panics before checking
		// intArgRegs == 0. Because Wasm has zero argument registers, any
		// non-zero-sized type cannot be register-assigned and must return false.
		if tParam, ok := fl.findGoParamLIR(gb, 1); ok {
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordAlign, "", tParam)
			zero := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
			nonZero := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", sz, zero)
			bFail := fl.lirFn.AddBlock()
			bCont := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{nonZero}, []ssa.BlockID{bFail, bCont})
			falseV := fl.lirFn.AddValue(bFail, lir.OpConstInt, fl.tl.i1T, 0, "")
			fl.lirFn.SetBlock(bFail, lir.BlockRet, []ssa.ValueID{falseV}, nil)
			fl.curBlk = bCont
		}
		return
	}
	if fl.goFn.Sym() != "reflect.haveIdenticalUnderlyingType" {
		return
	}
	if fl.pl.opts.Target != nil && (fl.pl.opts.Target.IsFreestanding() || fl.pl.opts.Target.IsWasm()) {
		return
	}
	if fl.lsig.hasSRet || len(fl.lsig.sig.Results) != 1 || fl.lsig.sig.Results[0] != fl.tl.i1T {
		return
	}
	lhs, rhs, ok := fl.findTwoGoParamLIRs(gb)
	if !ok {
		return
	}
	mismatch := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i1T, 0, "runtime.rtReflectFuncConvMismatch", lhs, rhs)
	fl.lirFn.Value(mismatch).AddFlags(lir.FlagNoUnwind)
	bReject := fl.lirFn.AddBlock()
	bCont := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{mismatch}, []ssa.BlockID{bReject, bCont})
	falseV := fl.lirFn.AddValue(bReject, lir.OpConstInt, fl.tl.i1T, 0, "")
	fl.lirFn.SetBlock(bReject, lir.BlockRet, []ssa.ValueID{falseV}, nil)
	fl.curBlk = bCont
}

// emitReflectRetHook records the exact (frametype -> {ftyp, isMethod}) mapping
// at every return of unmodified GOROOT reflect.funcLayout so runtime.reflectcall
// resolves the callee's exact descriptor identity and receiver presence rather
// than matching display names across packages.
func (fl *funcLowerer) emitReflectRetHook(gb goir.Block) {
	if fl.pl.pkg.PkgPath() != "reflect" || fl.goFn.Sym() != "reflect.funcLayout" {
		return
	}
	if fl.pl.opts.Target != nil && (fl.pl.opts.Target.IsFreestanding() || fl.pl.opts.Target.IsWasm()) {
		return
	}
	if gb.NumControls() < 1 {
		return
	}
	// Never fire on coroutine suspend exits (OpCoroSuspend + OpUndef return):
	// the function is suspending, not returning a frametype, and passing an
	// undef/coroFrame register to rtRecordReflectFuncLayout dereferences garbage.
	for vi := range gb.NumValues() {
		if gb.Value(vi).Op() == goir.OpCoroSuspend {
			return
		}
	}
	if ctrl := gb.Control(0); ctrl == ssa.NoValue || fl.goFn.Value(ctrl).Op() == goir.OpUndef {
		return
	}
	ftParam, rcvrParam, ok := fl.findTwoGoParamLIRs(fl.goFn.BlockAt(0))
	if !ok {
		return
	}
	frameType := fl.getVal(gb.Control(0))
	if frameType == ssa.NoValue {
		return
	}
	cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.rtRecordReflectFuncLayout", frameType, ftParam, rcvrParam)
	keepAlives := make([]ssa.ValueID, 0, gb.NumControls()+2)
	keepAlives = append(keepAlives, ftParam, rcvrParam)
	for i := range gb.NumControls() {
		if rv := fl.getVal(gb.Control(i)); rv != ssa.NoValue {
			keepAlives = append(keepAlives, rv)
		}
	}
	fl.markSafepoint(cid, keepAlives)
	fl.wrapDeferInvokeIfNeeded(cid)
}

func (fl *funcLowerer) findGoParamLIR(gb0 goir.Block, idx int) (ssa.ValueID, bool) {
	for vi := range gb0.NumValues() {
		v := gb0.Value(vi)
		if v.Op() == goir.OpParam && int(v.AuxInt()) == idx {
			if lid, ok := fl.valMap[v.ID()]; ok && lid != ssa.NoValue {
				return lid, true
			}
		}
	}
	return ssa.NoValue, false
}

func (fl *funcLowerer) findTwoGoParamLIRs(gb0 goir.Block) (ssa.ValueID, ssa.ValueID, bool) {
	lhs, ok0 := fl.findGoParamLIR(gb0, 0)
	rhs, ok1 := fl.findGoParamLIR(gb0, 1)
	return lhs, rhs, ok0 && ok1
}
