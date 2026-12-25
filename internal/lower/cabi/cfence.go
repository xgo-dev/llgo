package cabi

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// CFenceSpec describes an out-of-line cold `$cfence` wrapper to emit into CGU.
type CFenceSpec struct {
	CGU         *lir.CGU
	WordSize    int64
	AddrSize    int64
	VoidT       lir.TypeID
	I1T         lir.TypeID
	I32T        lir.TypeID
	PtrT        lir.TypeID
	CFenceSym   string
	CSym        string
	SiteSym     string
	CallSig     lir.FuncSig
	CallRetType lir.TypeID
	NeedEnter   bool
	NeedExit    bool
}

// EmitCFenceWrapper emits the out-of-line cold `$cfence` helper called when a
// blocking C call site has not yet matched `__llgo_cfence_safe_token`. It
// performs balanced inCSince entry/exit (including unwind cleanup) using the
// canonical gc.TLSLayoutForTarget offsets and caches the current safe epoch
// token into SiteSym so subsequent calls take the zero-setjmp fast path.
func EmitCFenceWrapper(s CFenceSpec) {
	tlsLayout := gc.TLSLayoutForTarget(s.WordSize, s.AddrSize)

	var wrapResults []lir.TypeID
	if s.CallRetType != s.VoidT {
		wrapResults = []lir.TypeID{s.CallRetType}
	}
	wrapSig := lir.FuncSig{
		CallConv: s.CallSig.CallConv,
		Params:   append([]lir.ParamSpec(nil), s.CallSig.Params...),
		Results:  wrapResults,
		Variadic: s.CallSig.Variadic,
	}
	fn := s.CGU.AddFunc(lir.FuncSpec{
		Sym:     s.CFenceSym,
		Sig:     wrapSig,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrCold | lir.AttrNoInline | lir.AttrPreserveFP,
	})

	b0 := fn.AddBlock()
	paramVals := make([]ssa.ValueID, len(wrapSig.Params))
	for i, ps := range wrapSig.Params {
		paramVals[i] = fn.AddValue(b0, lir.OpParam, ps.TypeID, int64(i), "")
	}

	tlsVal := fn.AddValue(b0, lir.OpCall, s.PtrT, 0, "runtime.tlsPtr")
	fn.Value(tlsVal).AddFlags(lir.FlagNoUnwind)
	mFieldPtr := fn.AddValue(b0, lir.OpFieldPtr, s.PtrT, tlsLayout.CurMOffset, "tls.m", tlsVal)
	mPtr := fn.AddValue(b0, lir.OpLoad, s.PtrT, s.AddrSize, "", mFieldPtr)
	cStatePtr := fn.AddValue(b0, lir.OpFieldPtr, s.PtrT, tlsLayout.MCStateOffset, "m.cState", mPtr)
	cGoVal := fn.AddValue(b0, lir.OpConstInt, s.I32T, int64(gc.CStateGo), "")
	cInCVal := fn.AddValue(b0, lir.OpConstInt, s.I32T, int64(gc.CStateInC), "")

	if s.NeedEnter {
		_ = fn.AddValue(b0, lir.OpAtomicStore, s.VoidT, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal)
	}
	callID := fn.AddValue(b0, lir.OpCall, s.CallRetType, int64(s.CallSig.CallConv), s.CSym, paramVals...)
	if s.CallSig.CallConv != lir.CCGo || len(s.CallSig.Params) > 0 {
		for _, p := range s.CallSig.Params {
			if p.IsSRet() || p.IsByVal() {
				fn.SetCallSig(callID, s.CallSig)
				break
			}
		}
		if s.CallSig.CallConv != lir.CCGo {
			fn.SetCallSig(callID, s.CallSig)
		}
	}

	bNorm := fn.AddBlock()
	bUnw := fn.AddBlock()
	fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bUnw})

	bAfterExit := fn.AddBlock()
	if s.NeedExit {
		bExitSlow := fn.AddBlock()
		okExit := fn.AddValue(bNorm, lir.OpAtomicCmpXchg, s.I1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
		fn.Value(okExit).AddFlags(lir.FlagLikely)
		fn.SetBlock(bNorm, lir.BlockIf, []ssa.ValueID{okExit}, []ssa.BlockID{bAfterExit, bExitSlow})

		exitCall := fn.AddValue(bExitSlow, lir.OpCall, s.VoidT, 0, "runtime.exitsyscall", tlsVal, mPtr)
		fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bExitSlow, lir.BlockPlain, nil, []ssa.BlockID{bAfterExit})
	} else {
		fn.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bAfterExit})
	}

	// Promote this call site's epoch to the current safe token unless saturated.
	tokAddr := fn.AddValue(bAfterExit, lir.OpSymAddr, s.PtrT, 0, "__llgo_cfence_safe_token")
	tokVal := fn.AddValue(bAfterExit, lir.OpAtomicLoad, s.I32T, lir.AtomicSeqCst, "", tokAddr)
	satVal := fn.AddValue(bAfterExit, lir.OpConstInt, s.I32T, -1, "")
	unsat := fn.AddValue(bAfterExit, lir.OpICmp, s.I1T, lir.ICmpNE, "", tokVal, satVal)
	bStoreSite := fn.AddBlock()
	bRet := fn.AddBlock()
	fn.SetBlock(bAfterExit, lir.BlockIf, []ssa.ValueID{unsat}, []ssa.BlockID{bStoreSite, bRet})

	siteAddr := fn.AddValue(bStoreSite, lir.OpSymAddr, s.PtrT, 0, s.SiteSym)
	_ = fn.AddValue(bStoreSite, lir.OpAtomicStore, s.VoidT, lir.AtomicSeqCst, "", siteAddr, tokVal)
	fn.SetBlock(bStoreSite, lir.BlockPlain, nil, []ssa.BlockID{bRet})

	if s.CallRetType != s.VoidT {
		fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{callID}, nil)
	} else {
		fn.SetBlock(bRet, lir.BlockRet, nil, nil)
	}

	ex := fn.AddValue(bUnw, lir.OpLandingPad, s.PtrT, 0, "__llgo_eh_personality")
	bUnwDone := fn.AddBlock()
	if s.NeedExit {
		bUnwSlow := fn.AddBlock()
		okUnw := fn.AddValue(bUnw, lir.OpAtomicCmpXchg, s.I1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
		fn.Value(okUnw).AddFlags(lir.FlagLikely)
		fn.SetBlock(bUnw, lir.BlockIf, []ssa.ValueID{okUnw}, []ssa.BlockID{bUnwDone, bUnwSlow})

		exitCall := fn.AddValue(bUnwSlow, lir.OpCall, s.VoidT, 0, "runtime.exitsyscall", tlsVal, mPtr)
		fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bUnwSlow, lir.BlockPlain, nil, []ssa.BlockID{bUnwDone})
	} else {
		fn.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bUnwDone})
	}

	suspPtr := fn.AddValue(bUnwDone, lir.OpFieldPtr, s.PtrT, tlsLayout.SuspFrameOffset, "tls.suspFrame", tlsVal)
	nullPtr := fn.AddValue(bUnwDone, lir.OpConstNull, s.PtrT, 0, "")
	_ = fn.AddValue(bUnwDone, lir.OpStore, s.VoidT, s.AddrSize, "", suspPtr, nullPtr)
	_ = fn.AddValue(bUnwDone, lir.OpResume, s.VoidT, 0, "", ex)
	fn.SetBlock(bUnwDone, lir.BlockUnreachable, nil, nil)
}
