package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

func pmPushSymFor(sym string) (string, bool) {
	switch sym {
	case "runtime.gcPush", "runtime.gcPushN":
		return "__llgo.pm.gcPushN", true
	case "runtime.gcPush1":
		return "__llgo.pm.gcPush1", true
	case "runtime.gcPush2":
		return "__llgo.pm.gcPush2", true
	case "runtime.gcPush3":
		return "__llgo.pm.gcPush3", true
	case "runtime.gcPush4":
		return "__llgo.pm.gcPush4", true
	default:
		return "", false
	}
}

func emitPMShadowHelper(
	getOrAddHookFunc func(lir.FuncSpec) *lir.Func,
	pmSym string,
	sfLayout gc.ShadowFrameLayout,
	wordSize, ptrAlign int64,
	voidT, ptrT, i32T, wordT lir.TypeID,
) {
	if pmSym == "__llgo.pm.gcPop" {
		fn := getOrAddHookFunc(lir.FuncSpec{
			Sym:     pmSym,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Attr:    lir.AttrNoInline | lir.AttrNoUnwind,
			Sig:     lir.FuncSig{CallConv: lir.CCGo},
		})
		b0 := fn.AddBlock()
		tls := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
		top := fn.AddValue(b0, lir.OpLoad, ptrT, ptrAlign, "", tls)
		prev := fn.AddValue(b0, lir.OpLoad, ptrT, ptrAlign, "", top)
		_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", tls, prev)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
		return
	}
	fn := getOrAddHookFunc(lir.FuncSpec{
		Sym:     pmSym,
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrNoInline | lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}},
		},
	})
	b0 := fn.AddBlock()
	frame := fn.AddValue(b0, lir.OpParam, ptrT, 0, "frame")
	if last := pmSym[len(pmSym)-1]; last >= '1' && last <= '4' {
		nslots := int64(last - '0')
		nsPtr := fn.AddValue(b0, lir.OpFieldPtr, ptrT, sfLayout.NSlotsOffset, "", frame)
		if wordSize == 8 && sfLayout.NRangesOffset == sfLayout.NSlotsOffset+4 {
			hdrVal := fn.AddValue(b0, lir.OpConstInt, wordT, nslots, "")
			_ = fn.AddValue(b0, lir.OpStore, voidT, 8, "", nsPtr, hdrVal)
		} else {
			nsVal := fn.AddValue(b0, lir.OpConstInt, i32T, nslots, "")
			_ = fn.AddValue(b0, lir.OpStore, voidT, 4, "", nsPtr, nsVal)
			nrPtr := fn.AddValue(b0, lir.OpFieldPtr, ptrT, sfLayout.NRangesOffset, "", frame)
			z32 := fn.AddValue(b0, lir.OpConstInt, i32T, 0, "")
			_ = fn.AddValue(b0, lir.OpStore, voidT, 4, "", nrPtr, z32)
		}
	}
	tls := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
	prev := fn.AddValue(b0, lir.OpLoad, ptrT, ptrAlign, "", tls)
	_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", frame, prev)
	_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", tls, frame)
	fn.SetBlock(b0, lir.BlockRet, nil, nil)
}

func blockStartsWithLandingPad(fn *lir.Func, b *lir.Block) bool {
	for vi := range b.NumValues() {
		op := fn.ValOp(b.ValueID(vi))
		if op == lir.OpPhi {
			continue
		}
		return op == lir.OpLandingPad
	}
	return false
}
