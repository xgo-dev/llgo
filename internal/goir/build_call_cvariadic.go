package goir

import (
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
)

// adaptMethodExprRecv forwards a MethodExpr receiver value (recvGoT) through
// embedded promotion steps (fieldSteps) and optional pointer dereference to
// match the callee method's receiver type (wantRecvT), preserving Go nil-check
// semantics without synthesizing a Go-ABI $expr thunk.
func (fl *funcLowerer) adaptMethodExprRecv(recvVal int, recvGoT, wantRecvT gotypes.Type, fieldSteps []int, pos token.Pos) int {
	_, wantPtr := gotypes.Unalias(wantRecvT).(*gotypes.Pointer)
	curGoT := recvGoT
	var curPtr int
	if pt, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Pointer); ok {
		curPtr = recvVal
		fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, pos, curPtr)
		curGoT = pt.Elem()
	} else {
		slot := fl.emitAllocInEntry(fl.b.types.lower(curGoT), curGoT)
		fl.emitStore(slot.ptrVal, recvVal, pos)
		curPtr = slot.ptrVal
	}
	for idxPos, fieldIdx := range fieldSteps {
		st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
		fGoT := fl.substType(st.Field(fieldIdx).Type())
		fTID := fl.b.types.lower(fGoT)
		curPtr = fl.emit(irVal{
			op:     OpFieldAddr,
			typeID: fl.b.types.ptrTo(fTID),
			args:   []int{curPtr},
			auxInt: int64(fieldIdx),
			pos:    pos,
			slotID: -1,
		})
		if fpt, ok := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); ok {
			curPtr = fl.emitLoad(fTID, curPtr, pos)
			if idxPos < len(fieldSteps)-1 || !wantPtr {
				fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, pos, curPtr)
			}
			curGoT = fpt.Elem()
		} else {
			curGoT = fGoT
		}
	}
	if wantPtr {
		return fl.emitAssignConvert(curPtr, gotypes.NewPointer(curGoT), wantRecvT, pos)
	}
	val := fl.emitLoad(fl.b.types.lower(curGoT), curPtr, pos)
	return fl.emitAssignConvert(val, curGoT, wantRecvT, pos)
}

func (fl *funcLowerer) isCVariadicFunc(fn *gotypes.Func) bool {
	if fn == nil {
		return false
	}
	obj := fl.b.lookupObject(fn)
	if obj == nil {
		return false
	}
	ls, ok := obj.LinkSpec()
	if !ok || ls.IsExport || (ls.Origin != directive.LinkOriginC && ls.Origin != directive.LinkOriginStdcall) {
		return false
	}
	cc, ok := directive.CallConvFromLinkOrigin(ls.Origin)
	if !ok || !cc.SupportsNativeVariadic() {
		return false
	}
	if ls.Variadic {
		return true
	}
	sig, _ := fn.Type().(*gotypes.Signature)
	return sig != nil && sig.Variadic() && hasVaListParam(sig)
}
