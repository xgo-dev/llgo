package opt

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	symReflectFuncLayout          = "reflect.funcLayout"
	symRuntimeRecordReflectLayout = "runtime.rtRecordReflectFuncLayout"
)

// runReflectHooks injects runtime.rtRecordReflectFuncLayout(frameType, t, rcvr)
// before every normal return of unmodified GOROOT reflect.funcLayout in Stage 4
// GoIR (strictly before Stage 5 coro.LowerInto).
//
// Running pre-coroutine ensures Stage 5 automatically sees t and rcvr as live
// across layoutCache.LoadOrStore (and any other suspend point), spills them
// into reflect.funcLayout$frame with exact GC pointer bitmap bits, and invokes
// the registration hook on BOTH fast-path and resumed returns in both dual-body
// ($resume) and single-body ($sb$resume) modes, while never firing on suspend
// exits (OpCoroSuspend + OpUndef).
func runReflectHooks(work *goir.Package, opts Options) error {
	if work.PkgPath() != "reflect" {
		return nil
	}
	if opts.Target != nil && (opts.Target.IsFreestanding() || opts.Target.IsWasm()) {
		return nil
	}
	fn := work.Func(symReflectFuncLayout)
	if !fn.Valid() || !fn.IsDefined() {
		return nil
	}
	sig := fn.Sig()
	if sig.NumParams() < 2 || sig.NumResults() < 1 {
		return nil
	}
	if !isReflectPtrType(sig.Param(0)) || !isReflectPtrType(sig.Param(1)) || !isReflectPtrType(sig.Result(0)) {
		return nil
	}

	rpo := fn.DomTree().RPO()
	if len(rpo) == 0 {
		return nil
	}
	hasRet := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == symRuntimeRecordReflectLayout {
				return nil // Already instrumented (idempotent).
			}
		}
		if b.Kind() == goir.BlockRet && b.NumControls() >= 1 {
			if ctrl := b.Control(0); ctrl != ssa.NoValue && fn.Value(ctrl).Op() != goir.OpUndef {
				hasRet = true
			}
		}
	}
	if !hasRet {
		return nil
	}

	rw := goir.NewCFGRewriter(work, fn, rpo)
	rw.EnableLiveMem()
	fb := rw.Builder()
	ftParam := fb.Param(0)
	rcvrParam := fb.Param(1)
	recordSym := work.InternSymbol(symRuntimeRecordReflectLayout)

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
	return nil
}

func isReflectPtrType(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	k := t.Kind()
	return k == goir.TypePointer || k == goir.TypeUnsafePtr
}
