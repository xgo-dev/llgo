package opt

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	symReflectFuncLayout          = "reflect.funcLayout"
	symReflectMakeFunc            = "reflect.MakeFunc"
	symReflectMakeMethodValue     = "reflect.makeMethodValue"
	symReflectCallReflect         = "reflect.callReflect"
	symReflectCallMethod          = "reflect.callMethod"
	symRuntimeRecordReflectLayout = "runtime.rtRecordReflectFuncLayout"
	symRuntimeWasmRegisterLayout  = "runtime.rtWasmRegisterFuncLayout"
	symRuntimeWasmPatchMakeFunc   = "runtime.rtWasmPatchMakeFunc"
	symRuntimeWasmPatchMethodVal  = "runtime.rtWasmPatchMethodValue"
)

// runReflectHooks injects runtime reflect return hooks into unmodified GOROOT
// reflect functions in GoIR strictly before coro.LowerInto:
//   - Hosted targets: runtime.rtRecordReflectFuncLayout(frameType, t, rcvr)
//     before every normal return of reflect.funcLayout.
//   - WebAssembly targets: runtime.rtWasmRegisterFuncLayout(frameType, t, rcvr)
//     before every normal return of reflect.funcLayout, plus
//     runtime.rtWasmPatchMakeFunc / runtime.rtWasmPatchMethodValue before every
//     normal return of reflect.MakeFunc and reflect.makeMethodValue (gated on
//     reflect.callReflect / reflect.callMethod IPA reachability).
//   - Bare-metal freestanding targets: omitted.
//
// Running pre-coroutine ensures coro.LowerInto sees hooked parameters and
// return values as live across suspend points (such as layoutCache.LoadOrStore
// and funcLayout), spills them into the coroutine frame with exact GC pointer
// bitmap bits, and invokes the hooks on both fast-path and resumed returns in
// both dual-body ($resume) and single-body ($sb$resume) modes while never
// firing on coroutine suspend exits (OpCoroSuspend + OpUndef).
func runReflectHooks(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if work.PkgPath() != "reflect" {
		return nil
	}
	if opts.Target != nil && opts.Target.IsWasm() {
		injectFuncLayoutHook(work, symRuntimeWasmRegisterLayout)
		injectWasmClosurePatchHook(work, facts, symReflectMakeFunc, symRuntimeWasmPatchMakeFunc, symReflectCallReflect)
		injectWasmClosurePatchHook(work, facts, symReflectMakeMethodValue, symRuntimeWasmPatchMethodVal, symReflectCallMethod)
		return nil
	}
	if opts.Target != nil && opts.Target.IsFreestanding() {
		return nil
	}
	injectFuncLayoutHook(work, symRuntimeRecordReflectLayout)
	return nil
}

func injectFuncLayoutHook(work *goir.Package, hookSym string) {
	fn := work.Func(symReflectFuncLayout)
	if !fn.Valid() || !fn.IsDefined() {
		return
	}
	sig := fn.Sig()
	if sig.NumParams() < 2 || sig.NumResults() < 1 {
		return
	}
	if !isReflectPtrType(sig.Param(0)) || !isReflectPtrType(sig.Param(1)) || !isReflectPtrType(sig.Result(0)) {
		return
	}

	rpo := fn.DomTree().RPO()
	if len(rpo) == 0 {
		return
	}
	hasRet := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == hookSym {
				return // Already instrumented (idempotent).
			}
		}
		if b.Kind() == goir.BlockRet && b.NumControls() >= 1 {
			if ctrl := b.Control(0); ctrl != ssa.NoValue && fn.Value(ctrl).Op() != goir.OpUndef {
				hasRet = true
			}
		}
	}
	if !hasRet {
		return
	}

	rw := goir.NewCFGRewriter(work, fn, rpo)
	rw.EnableLiveMem()
	fb := rw.Builder()
	ftParam := fb.Param(0)
	rcvrParam := fb.Param(1)
	recordSym := work.InternSymbol(hookSym)

	for _, oldBid := range rpo {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid).BlockID()
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			rw.CloneValue(curBlk, v)
		}
		if ob.Kind() == goir.BlockRet && ob.NumControls() >= 1 {
			frameType := rw.Lookup(ob.Control(0))
			if frameType != ssa.NoValue && fb.Value(frameType).Op() != goir.OpUndef {
				curMem := rw.CurMem()
				if curMem == ssa.NoValue {
					curMem = fb.InitMem()
				}
				_, nextMem := fb.AddCall(curBlk, curMem, recordSym, nil, frameType, ftParam, rcvrParam)
				rw.SetCurMem(nextMem)
			}
		}
		rw.WireTerminator(oldBid, curBlk)
	}

	rw.Finish(work, nil, "reflect-hooks")
}

func injectWasmClosurePatchHook(work *goir.Package, facts *ipa.ProgramFacts, fnSym, patchSym, cbSym string) {
	if facts != nil && !facts.Func(cbSym).Reachable() {
		return
	}
	fn := work.Func(fnSym)
	if !fn.Valid() || !fn.IsDefined() {
		return
	}
	sig := fn.Sig()
	if sig.NumResults() != 1 {
		return
	}
	retT := sig.Result(0)
	if !retT.Valid() || retT.Kind() != goir.TypeStruct || retT.NumFields() < 2 {
		return
	}
	typFieldT := retT.FieldType(0)
	ptrFieldT := retT.FieldType(1)
	if !isReflectPtrType(typFieldT) || !isReflectPtrType(ptrFieldT) {
		return
	}

	rpo := fn.DomTree().RPO()
	if len(rpo) == 0 {
		return
	}
	hasRet := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == patchSym {
				return // Already instrumented (idempotent).
			}
		}
		if b.Kind() == goir.BlockRet && b.NumControls() == 1 {
			if ctrl := b.Control(0); ctrl != ssa.NoValue && fn.Value(ctrl).Op() != goir.OpUndef {
				hasRet = true
			}
		}
	}
	if !hasRet {
		return
	}

	typFieldTID := typFieldT.ID()
	ptrFieldTID := ptrFieldT.ID()
	unsafePtrTID := findOrAddUnsafePtrType(work, ptrFieldT)
	patchSymID := work.InternSymbol(patchSym)
	cbSymID := work.InternSymbol(cbSym)

	rw := goir.NewCFGRewriter(work, fn, rpo)
	rw.EnableLiveMem()
	fb := rw.Builder()

	for _, oldBid := range rpo {
		ob := fn.Block(oldBid)
		nb := rw.BeginBlock(oldBid)
		curBlk := nb.BlockID()
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			rw.CloneValue(curBlk, v)
		}
		if ob.Kind() == goir.BlockRet && ob.NumControls() == 1 {
			rv := rw.Lookup(ob.Control(0))
			if rv != ssa.NoValue && fb.Value(rv).Op() != goir.OpUndef {
				typPtr := nb.AddOp(goir.OpSelectN, typFieldTID, ssa.NoValue, 0, 0, 0, rv).ID()
				implPtr := nb.AddOp(goir.OpSelectN, ptrFieldTID, ssa.NoValue, 1, 0, 0, rv).ID()
				cbAddr := nb.AddOp(goir.OpFuncAddr, unsafePtrTID, ssa.NoValue, 0, cbSymID, 0).ID()
				curMem := rw.CurMem()
				if curMem == ssa.NoValue {
					curMem = fb.InitMem()
				}
				_, nextMem := fb.AddCall(curBlk, curMem, patchSymID, nil, typPtr, implPtr, cbAddr)
				rw.SetCurMem(nextMem)
			}
		}
		rw.WireTerminator(oldBid, curBlk)
	}

	rw.Finish(work, nil, "reflect-hooks")
}

func findOrAddUnsafePtrType(work *goir.Package, hint goir.Type) goir.TypeID {
	if hint.Valid() && hint.Kind() == goir.TypeUnsafePtr {
		return hint.ID()
	}
	for i := range work.NumTypes() {
		t := work.Type(goir.TypeID(i))
		if t.Kind() == goir.TypeUnsafePtr && t.Name() == "" {
			return t.ID()
		}
	}
	return work.AddBasicType(goir.TypeUnsafePtr)
}

func isReflectPtrType(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	k := t.Kind()
	return k == goir.TypePointer || k == goir.TypeUnsafePtr
}
