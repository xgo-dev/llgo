package goir

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
)

// preparedMethodRecv holds pre-argument evaluated method-receiver base operands and
// deferred pointer-dereference / embedded-field checks. For direct method calls
// (`x.M(args...)`, `defer x.M(args...)`, `go x.M(args...)`), Go evaluates the
// receiver base expression before call arguments and performs pointer-receiver
// dereference/embedded-field nil checks after call arguments have run.
type recvFieldStep struct {
	pos          token.Pos
	needNilCheck bool
	loadPtrAfter bool
	fieldIdx     int
	fieldTID     TypeID
	fieldPtrTID  TypeID
}

type preparedMethodRecv struct {
	ready         bool
	val           int
	recvGoT       gotypes.Type
	baseVal       int
	steps         []addrStep
	recvSteps     []recvFieldStep
	finalNilCheck bool
	finalPtr      bool
	curGoT        gotypes.Type
	wantRecvT     gotypes.Type
	pos           token.Pos
}

func (fl *funcLowerer) prepareMethodReceiver(baseExpr ast.Expr, sel *gotypes.Selection, pos token.Pos) preparedMethodRecv {
	fn, indices, _ := fl.resolveSelectionMethod(sel)
	sig := fl.substType(fn.Type()).(*gotypes.Signature)
	wantRecvT := sig.Recv().Type()
	baseGoT := fl.exprConcreteType(baseExpr)

	_, wantPtr := gotypes.Unalias(wantRecvT).(*gotypes.Pointer)
	if len(indices) > 1 && !wantPtr && !sel.Indirect() {
		if val, fieldGoT, ok := fl.tryExtractSmallStructField(baseExpr, indices[:len(indices)-1], pos); ok {
			if _, curIsIface := gotypes.Unalias(fieldGoT).Underlying().(*gotypes.Interface); curIsIface {
				return preparedMethodRecv{ready: true, val: val, recvGoT: fieldGoT, wantRecvT: wantRecvT, pos: pos}
			}
			return preparedMethodRecv{
				ready:     true,
				val:       fl.emitAssignConvert(val, fieldGoT, wantRecvT, pos),
				recvGoT:   wantRecvT,
				wantRecvT: wantRecvT,
				pos:       pos,
			}
		}
	}

	// Walk embedded promotion chain (all indices except the final method index),
	// deferring nil checks until resolveMethodReceiver runs after call arguments.
	if len(indices) > 1 {
		var baseVal int
		var steps []addrStep
		var recvSteps []recvFieldStep
		curGoT := baseGoT
		needNil := false
		if pt, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Pointer); ok {
			baseVal = fl.lowerExpr(baseExpr)
			curGoT = pt.Elem()
			needNil = true
		} else {
			baseVal, steps = fl.prepareAddrTarget(baseExpr)
		}
		for _, fieldIdx := range indices[:len(indices)-1] {
			st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
			fGoT := fl.substType(st.Field(fieldIdx).Type())
			fTID := fl.b.types.lower(fGoT)
			fPtrTID := fl.b.types.ptrTo(fTID)
			loadAfter := false
			nextGoT := fGoT
			if pt, ok := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); ok {
				loadAfter = true
				nextGoT = pt.Elem()
			}
			recvSteps = append(recvSteps, recvFieldStep{
				pos:          pos,
				needNilCheck: needNil,
				loadPtrAfter: loadAfter,
				fieldIdx:     fieldIdx,
				fieldTID:     fTID,
				fieldPtrTID:  fPtrTID,
			})
			needNil = loadAfter
			curGoT = nextGoT
		}
		return preparedMethodRecv{
			baseVal:       baseVal,
			steps:         steps,
			recvSteps:     recvSteps,
			finalNilCheck: !wantPtr && needNil,
			finalPtr:      wantPtr,
			curGoT:        curGoT,
			wantRecvT:     wantRecvT,
			pos:           pos,
		}
	}

	_, havePtr := gotypes.Unalias(baseGoT).(*gotypes.Pointer)
	switch {
	case wantPtr && havePtr:
		val := fl.lowerExpr(baseExpr)
		return preparedMethodRecv{
			ready:     true,
			val:       fl.emitAssignConvert(val, baseGoT, wantRecvT, pos),
			recvGoT:   wantRecvT,
			wantRecvT: wantRecvT,
			pos:       pos,
		}
	case wantPtr && !havePtr:
		baseVal, steps := fl.prepareAddrTarget(baseExpr)
		return preparedMethodRecv{
			baseVal:   baseVal,
			steps:     steps,
			finalPtr:  true,
			curGoT:    baseGoT,
			wantRecvT: wantRecvT,
			pos:       pos,
		}
	case !wantPtr && havePtr:
		p := fl.lowerExpr(baseExpr)
		return preparedMethodRecv{
			baseVal:   p,
			steps:     []addrStep{{kind: addrStepDeref, pos: pos}},
			finalPtr:  false,
			curGoT:    wantRecvT,
			wantRecvT: wantRecvT,
			pos:       pos,
		}
	default:
		val := fl.lowerExpr(baseExpr)
		return preparedMethodRecv{
			ready:     true,
			val:       fl.emitAssignConvert(val, baseGoT, wantRecvT, pos),
			recvGoT:   wantRecvT,
			wantRecvT: wantRecvT,
			pos:       pos,
		}
	}
}

func (fl *funcLowerer) resolveMethodReceiver(prep preparedMethodRecv) (int, gotypes.Type) {
	if prep.ready {
		return prep.val, prep.recvGoT
	}
	curPtr := fl.resolveLHSTarget(lhsTarget{addrVal: prep.baseVal, steps: prep.steps})
	for _, st := range prep.recvSteps {
		if st.needNilCheck {
			fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, st.pos, curPtr)
		}
		curPtr = fl.emit(irVal{
			op:     OpFieldAddr,
			typeID: st.fieldPtrTID,
			args:   []int{curPtr},
			auxInt: int64(st.fieldIdx),
			pos:    st.pos,
			slotID: -1,
		})
		if st.loadPtrAfter {
			curPtr = fl.emitLoad(st.fieldTID, curPtr, st.pos)
		}
	}
	if prep.finalNilCheck {
		fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, prep.pos, curPtr)
	}
	if prep.finalPtr {
		return fl.emitAssignConvert(curPtr, gotypes.NewPointer(prep.curGoT), prep.wantRecvT, prep.pos), prep.wantRecvT
	}
	val := fl.emitLoad(fl.b.types.lower(prep.curGoT), curPtr, prep.pos)
	if _, curIsIface := gotypes.Unalias(prep.curGoT).Underlying().(*gotypes.Interface); curIsIface {
		return val, prep.curGoT
	}
	return fl.emitAssignConvert(val, prep.curGoT, prep.wantRecvT, prep.pos), prep.wantRecvT
}

func (fl *funcLowerer) lowerMethodReceiver(baseExpr ast.Expr, sel *gotypes.Selection, pos token.Pos) (recvVal int, recvGoT gotypes.Type) {
	return fl.resolveMethodReceiver(fl.prepareMethodReceiver(baseExpr, sel, pos))
}
