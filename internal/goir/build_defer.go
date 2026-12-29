package goir

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"

	"github.com/xgo-dev/llgo/types"
)

func (fl *funcLowerer) lowerDeferStmt(s *ast.DeferStmt) {
	if fl.deferChainHead != 0 {
		fl.lowerDeferToChain(s.Call)
		return
	}
	fl.lowerAsyncCall(s.Call, OpDeferPush)
}

func (fl *funcLowerer) lowerGoStmt(s *ast.GoStmt) {
	fl.lowerAsyncCall(s.Call, OpGoSpawn)
}

// lowerAsyncCall lowers both `defer call(...)` and `go call(...)` preserving
// Go's exact argument evaluation, eager nil-interface checks, and deferred
// pointer-receiver nil checks at the defer/go statement site.
func (fl *funcLowerer) lowerAsyncCall(call *ast.CallExpr, op Op) {
	funExpr := ast.Unparen(call.Fun)
	baseExpr := funExpr
	switch f := funExpr.(type) {
	case *ast.IndexExpr:
		baseExpr = ast.Unparen(f.X)
	case *ast.IndexListExpr:
		baseExpr = ast.Unparen(f.X)
	}

	// 1. Direct Go function call: emit OpDeferPush / OpGoSpawn [calleeSym] args...
	if id, ok := baseExpr.(*ast.Ident); ok {
		if fn, ok := fl.b.info.Uses[id].(*gotypes.Func); ok && fn != nil {
			if obj := fl.b.lookupObject(fn); obj == nil || !hasSpecialLink(obj) {
				sym, sig := fl.resolveFuncRef(id, fn)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				fl.emitAsyncDirectCall(op, fn, sym, fl.sigResultTIDs(sig), args, call.Pos())
				return
			}
		}
		if bi, ok := fl.b.info.Uses[id].(*gotypes.Builtin); ok && bi != nil {
			fl.emitBuiltinAsyncThunk(op, bi.Name(), call)
			return
		}
	}

	// 2. Selector calls: pkg.Fn, concrete x.Method, interface x.Method, or T.Method.
	if selExpr, ok := baseExpr.(*ast.SelectorExpr); ok {
		if sel, hasSel := fl.b.info.Selections[selExpr]; hasSel {
			switch sel.Kind() {
			case gotypes.MethodVal:
				fn, indices, isIface := fl.resolveSelectionMethod(sel)
				if isIface {
					sig := fl.substType(fn.Type()).(*gotypes.Signature)
					var recv int
					var args []int
					if len(indices) > 1 {
						prep := fl.prepareMethodReceiver(selExpr.X, sel, selExpr.Pos())
						args = fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
						recv, _ = fl.resolveMethodReceiver(prep)
					} else {
						recv = fl.lowerExpr(selExpr.X)
						args = fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
					}
					// Per Go spec (issue 15975), evaluating x.M on a nil interface
					// panics immediately at the defer/go statement site.
					fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, call.Pos(), recv)
					slotKey := canonicalIfaceSlotKey(fn, fl.b.localNamedScope)
					thunkSym := fl.synthesizeIfaceAsyncThunk(sig, fl.vals[recv].typeID, slotKey, op)
					allArgs := append([]int{recv}, args...)
					fl.emitMemTuple(op, 0, fl.b.internSym(thunkSym), 0, 0, nil, call.Pos(), allArgs...)
					return
				}
				prep := fl.prepareMethodReceiver(selExpr.X, sel, selExpr.Pos())
				sym, sig := fl.resolveMethodInst(fn, prep.wantRecvT, selExpr.Sel)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				recvVal, _ := fl.resolveMethodReceiver(prep)
				allArgs := append([]int{recvVal}, args...)
				fl.emitAsyncDirectCall(op, fn, sym, fl.sigResultTIDs(sig), allArgs, call.Pos())
				return

			case gotypes.MethodExpr:
				fn, _, _ := fl.resolveSelectionMethod(sel)
				fnVal := fl.lowerMethodExprForExpr(selExpr, sel, funExpr)
				sig := fl.substType(fl.exprConcreteType(funExpr)).(*gotypes.Signature)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				if fl.vals[fnVal].op == OpFuncAddr {
					fnSym := fl.b.pkg.Symbol(fl.vals[fnVal].auxSym)
					fl.vals[fnVal].dead = true
					fl.emitAsyncDirectCall(op, fn, fnSym, fl.sigResultTIDs(sig), args, call.Pos())
					return
				}
				fl.emitAsyncIndirectCall(op, fnVal, fl.sigResultTIDs(sig), args, call.Pos())
				return
			}
		}
		if fn, ok := fl.b.info.Uses[selExpr.Sel].(*gotypes.Func); ok && fn != nil {
			if obj := fl.b.lookupObject(fn); obj == nil || !hasSpecialLink(obj) {
				sym, sig := fl.resolveFuncRef(selExpr.Sel, fn)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				fl.emitAsyncDirectCall(op, fn, sym, fl.sigResultTIDs(sig), args, call.Pos())
				return
			}
		}
	}

	// 3. Function literal: statically known target symbol (direct or capturing closure).
	if lit, ok := funExpr.(*ast.FuncLit); ok {
		litVal := fl.lowerFuncLit(lit)
		litSym := fl.vals[litVal].auxSym
		if litSym == 0 && fl.vals[litVal].op == OpSelectN && len(fl.vals[litVal].args) > 0 {
			litSym = fl.vals[fl.vals[litVal].args[0]].auxSym
		}
		litSig := fl.substType(fl.exprConcreteType(lit)).(*gotypes.Signature)
		resTIDs := fl.sigResultTIDs(litSig)
		args := fl.lowerCallArgs(litSig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
		if fl.vals[litVal].op == OpFuncAddr {
			fl.vals[litVal].dead = true
			if op == OpGoSpawn && len(resTIDs) > 0 {
				fl.emitGoVoidDirectThunk(fl.b.pkg.Symbol(litSym), resTIDs, args, call.Pos())
				return
			}
			var auxType TypeID
			if op == OpDeferPush && len(resTIDs) > 0 {
				auxType = fl.b.pkg.AddFuncType(nil, resTIDs, 0, false)
			}
			fl.emitMemTuple(op, 0, litSym, auxType, 0, nil, call.Pos(), args...)
		} else {
			// Capturing closure: pass closure funcval as arg 0 alongside its known body symbol.
			if op == OpGoSpawn && len(resTIDs) > 0 {
				fl.emitAsyncIndirectCall(op, litVal, resTIDs, args, call.Pos())
				return
			}
			var auxType TypeID
			if op == OpDeferPush && len(resTIDs) > 0 {
				auxType = fl.b.pkg.AddFuncType(nil, resTIDs, 0, false)
			}
			allArgs := append([]int{litVal}, args...)
			fl.emitMemTuple(op, 0, litSym, auxType, 0, nil, call.Pos(), allArgs...)
		}
		return
	}

	// 4. Indirect / closure / funcval defer or go: auxSym="" with calleeVal as arg 0.
	calleeGoT := fl.exprConcreteType(funExpr)
	sig := gotypes.Unalias(calleeGoT).Underlying().(*gotypes.Signature)
	calleeVal := fl.lowerExpr(funExpr)
	args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
	fl.emitAsyncIndirectCall(op, calleeVal, fl.sigResultTIDs(sig), args, call.Pos())
}

// emitGoVoidDirectThunk wraps a non-void direct `go` call in a tiny void thunk
// so runtime.newproc and $gowrap always invoke a matching void signature (required
// by WebAssembly strict call signatures and native sret return conventions).
func (fl *funcLowerer) emitGoVoidDirectThunk(targetSym string, resTIDs []TypeID, args []int, pos token.Pos) {
	fl.nextDeferIdx++
	thunkSym := fmt.Sprintf("%s$go%d", fl.sym, fl.nextDeferIdx)
	paramTIDs := make([]TypeID, len(args))
	for i, a := range args {
		paramTIDs[i] = fl.vals[a].typeID
	}
	thunkSigID := fl.b.pkg.AddFuncType(paramTIDs, nil, 0, false)
	pol := fl.b.basePkgPolicy() | (fl.policy & PolicyLinkOnce)
	sub := newFuncLowerer(fl.b, thunkSym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), thunkSigID, pol, nil, nil)
	pVals := make([]int, len(paramTIDs))
	for i, pt := range paramTIDs {
		pVals[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: pt, auxInt: int64(i), slotID: -1})
	}
	sub.emitDirectCall(targetSym, resTIDs, pVals, pos)
	sub.termRet()
	fl.setErr(sub.finish())
	fl.emitMemTuple(OpGoSpawn, 0, fl.b.internSym(thunkSym), 0, 0, nil, pos, args...)
}

func (fl *funcLowerer) emitAsyncIndirectCall(op Op, calleeVal int, resTIDs []TypeID, args []int, pos token.Pos) {
	allArgs := append([]int{calleeVal}, args...)
	if op == OpGoSpawn && len(resTIDs) > 0 {
		fl.nextDeferIdx++
		thunkSym := fmt.Sprintf("%s$go%d", fl.sym, fl.nextDeferIdx)
		paramTIDs := make([]TypeID, len(allArgs))
		for i, a := range allArgs {
			paramTIDs[i] = fl.vals[a].typeID
		}
		thunkSigID := fl.b.pkg.AddFuncType(paramTIDs, nil, 0, false)
		pol := fl.b.basePkgPolicy() | (fl.policy & PolicyLinkOnce)
		sub := newFuncLowerer(fl.b, thunkSym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), thunkSigID, pol, nil, nil)
		pVals := make([]int, len(paramTIDs))
		for i, pt := range paramTIDs {
			pVals[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: pt, auxInt: int64(i), slotID: -1})
		}
		sub.emitMemTuple(OpCallIndirect, 0, 0, 0, 0, resTIDs, pos, pVals...)
		sub.termRet()
		fl.setErr(sub.finish())
		fl.emitMemTuple(OpGoSpawn, 0, fl.b.internSym(thunkSym), 0, 0, nil, pos, allArgs...)
		return
	}
	var auxType TypeID
	if op == OpDeferPush && len(resTIDs) > 0 {
		auxType = fl.b.pkg.AddFuncType(nil, resTIDs, 0, false)
	}
	fl.emitMemTuple(op, 0, fl.b.internSym(""), auxType, 0, nil, pos, allArgs...)
}

func (fl *funcLowerer) emitAsyncDirectCall(op Op, fn *gotypes.Func, targetSym string, resTIDs []TypeID, args []int, pos token.Pos) {
	if fl.isUintptrEscapesFunc(fn) {
		if keepPtrs := fl.collectUintptrKeepAlives(args); len(keepPtrs) > 0 {
			fl.nextDeferIdx++
			kind := "defer"
			if op == OpGoSpawn {
				kind = "go"
			}
			thunkSym := fmt.Sprintf("%s$%s%d", fl.sym, kind, fl.nextDeferIdx)
			allArgs := make([]int, 0, len(args)+len(keepPtrs))
			allArgs = append(allArgs, args...)
			allArgs = append(allArgs, keepPtrs...)
			paramTIDs := make([]TypeID, len(allArgs))
			for i, a := range allArgs {
				paramTIDs[i] = fl.vals[a].typeID
			}
			thunkSigID := fl.b.pkg.AddFuncType(paramTIDs, nil, 0, false)
			pol := fl.b.basePkgPolicy() | (fl.policy & PolicyLinkOnce)
			if op == OpDeferPush {
				pol |= PolicyWrapper
			}
			sub := newFuncLowerer(fl.b, thunkSym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), thunkSigID, pol, nil, nil)
			pVals := make([]int, len(paramTIDs))
			for i, pt := range paramTIDs {
				pVals[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: pt, auxInt: int64(i), slotID: -1})
			}
			sub.emitDirectCall(targetSym, resTIDs, pVals[:len(args)], pos)
			for _, kp := range pVals[len(args):] {
				sub.emitMemTuple(OpKeepAlive, 0, 0, 0, 0, nil, pos, kp)
			}
			sub.termRet()
			fl.setErr(sub.finish())
			fl.emitMemTuple(op, 0, fl.b.internSym(thunkSym), 0, 0, nil, pos, allArgs...)
			return
		}
	}
	if op == OpGoSpawn && len(resTIDs) > 0 {
		fl.emitGoVoidDirectThunk(targetSym, resTIDs, args, pos)
		return
	}
	var auxType TypeID
	if op == OpDeferPush && len(resTIDs) > 0 {
		auxType = fl.b.pkg.AddFuncType(nil, resTIDs, 0, false)
	}
	fl.emitMemTuple(op, 0, fl.b.internSym(targetSym), auxType, 0, nil, pos, args...)
}

func hasSpecialLink(obj *types.Object) bool {
	if obj == nil {
		return false
	}
	ls, ok := obj.LinkSpec()
	return ok && (ls.IsForeign() || ls.IsLLVMIntrinsic() || ls.Builtin != 0)
}

func (fl *funcLowerer) lowerAsyncBuiltinArgs(name string, call *ast.CallExpr) []int {
	if len(call.Args) == 1 {
		if tup, ok := fl.exprGoType(call.Args[0]).(*gotypes.Tuple); ok && tup.Len() > 1 {
			vals := fl.lowerMultiExpr(call.Args[0], tup.Len())
			if name == "delete" && len(vals) >= 2 {
				mGoT := gotypes.Unalias(fl.substType(tup.At(0).Type())).Underlying().(*gotypes.Map)
				vals[1] = fl.emitAssignConvert(vals[1], fl.substType(tup.At(1).Type()), fl.substType(mGoT.Key()), call.Pos())
			}
			return vals
		}
	}
	argVals := make([]int, len(call.Args))
	for i, a := range call.Args {
		switch {
		case name == "panic" && i == 0:
			argVals[i] = fl.lowerExprAs(a, gotypes.NewInterfaceType(nil, nil))
		case name == "delete" && i == 1:
			mGoT := gotypes.Unalias(fl.exprConcreteType(call.Args[0])).Underlying().(*gotypes.Map)
			argVals[i] = fl.lowerExprAs(a, fl.substType(mGoT.Key()))
		default:
			argVals[i] = fl.lowerExpr(a)
		}
	}
	return argVals
}

func (fl *funcLowerer) synthesizeIfaceAsyncThunk(sig *gotypes.Signature, recvTID TypeID, slotKey string, op Op) string {
	fl.nextDeferIdx++
	kind := "defer"
	if op == OpGoSpawn {
		kind = "go"
	}
	sym := fmt.Sprintf("%s$%s%d", fl.sym, kind, fl.nextDeferIdx)

	params := []TypeID{recvTID}
	if sp := sig.Params(); sp != nil {
		for i := range sp.Len() {
			params = append(params, fl.b.types.lower(fl.substType(sp.At(i).Type())))
		}
	}
	thunkSigID := fl.b.pkg.AddFuncType(params, nil, 0, false)
	pol := fl.b.basePkgPolicy() | (fl.policy & PolicyLinkOnce)
	if op == OpDeferPush {
		pol |= PolicyWrapper
	}
	sub := newFuncLowerer(fl.b, sym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), thunkSigID, pol, nil, nil)
	pVals := make([]int, len(params))
	for i, pt := range params {
		pVals[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: pt, auxInt: int64(i), slotID: -1})
	}
	resTIDs := fl.sigResultTIDs(sig)
	sub.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, resTIDs, token.NoPos, pVals...)
	sub.termRet()
	fl.setErr(sub.finish())
	return sym
}

func (fl *funcLowerer) emitBuiltinAsyncThunk(op Op, name string, call *ast.CallExpr) {
	fl.nextDeferIdx++
	kind := "defer"
	if op == OpGoSpawn {
		kind = "go"
	}
	sym := fmt.Sprintf("%s$%s%d", fl.sym, kind, fl.nextDeferIdx)

	argVals := fl.lowerAsyncBuiltinArgs(name, call)
	paramTIDs := make([]TypeID, len(argVals))
	for i, v := range argVals {
		paramTIDs[i] = fl.vals[v].typeID
	}

	thunkSigID := fl.b.pkg.AddFuncType(paramTIDs, nil, 0, false)
	pol := fl.b.basePkgPolicy() | (fl.policy & PolicyLinkOnce)
	if op == OpDeferPush {
		pol |= PolicyWrapper
	}
	sub := newFuncLowerer(fl.b, sym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), thunkSigID, pol, nil, nil)
	pVals := make([]int, len(paramTIDs))
	for i, pt := range paramTIDs {
		pVals[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: pt, auxInt: int64(i), slotID: -1})
	}
	fl.emitBuiltinThunkBody(sub, name, paramTIDs, pVals, call.Pos())
	fl.setErr(sub.finish())
	fl.emitMemTuple(op, 0, fl.b.internSym(sym), 0, 0, nil, call.Pos(), argVals...)
}

func (fl *funcLowerer) emitBuiltinThunkBody(sub *funcLowerer, name string, paramTIDs []TypeID, pVals []int, pos token.Pos) {
	switch name {
	case "close":
		sub.emitMemTuple(OpChanClose, 0, 0, 0, 0, nil, pos, pVals[0])
		sub.termRet()
	case "delete":
		sub.emitMemTuple(OpMapDelete, 0, 0, 0, 0, nil, pos, pVals[0], pVals[1])
		sub.termRet()
	case "copy":
		sub.emitMemTuple(OpSliceCopy, 0, 0, 0, 0, []TypeID{fl.b.types.basic(TypeInt)}, pos, pVals[0], pVals[1])
		sub.termRet()
	case "clear":
		if fl.b.pkg.Type(paramTIDs[0]).Kind() == TypeMap {
			sub.emitMemTuple(OpMapClear, 0, 0, 0, 0, nil, pos, pVals[0])
		} else {
			sub.emitMemTuple(OpMemZero, 0, 0, 0, 0, nil, pos, pVals[0])
		}
		sub.termRet()
	case "panic":
		sub.emitMemTuple(OpPanic, 0, 0, 0, 0, nil, pos, pVals[0])
		sub.termExit(pVals[0])
	case "recover":
		anyTID := fl.b.types.lower(gotypes.NewInterfaceType(nil, nil))
		sub.emitMemTuple(OpRecover, 0, 0, 0, 0, []TypeID{anyTID}, pos)
		sub.termRet()
	case "print", "println":
		sub.emitMemTuple(OpIntrinsic, 0, fl.b.internSym(name), 0, 0, nil, pos, pVals...)
		sub.termRet()
	default:
		sub.termRet()
	}
}

// ---------------------------------------------------------------------------
// Dynamic Defer Chain for Functions Containing `defer` Inside Range-Over-Func
// ---------------------------------------------------------------------------

func (fl *funcLowerer) blockContainsRangeFuncDefer(body *ast.BlockStmt) bool {
	var walk func(n ast.Node, inRangeFunc bool) bool
	walk = func(n ast.Node, inRangeFunc bool) bool {
		if n == nil {
			return false
		}
		found := false
		ast.Inspect(n, func(cur ast.Node) bool {
			if found || cur == nil {
				return false
			}
			if _, isLit := cur.(*ast.FuncLit); isLit {
				return false
			}
			if rs, ok := cur.(*ast.RangeStmt); ok && rs != n {
				rf := inRangeFunc
				if !rf {
					if rt := fl.exprConcreteType(rs.X); rt != nil {
						_, rf = gotypes.Unalias(rt).Underlying().(*gotypes.Signature)
					}
				}
				if walk(rs.Body, rf) {
					found = true
				}
				return false
			}
			if _, isDefer := cur.(*ast.DeferStmt); isDefer && inRangeFunc {
				found = true
				return false
			}
			return true
		})
		return found
	}
	return walk(body, false)
}

func (fl *funcLowerer) deferChainTypes() (fn0TID, nodeTID, uptrTID TypeID) {
	uptrTID = fl.b.types.basic(TypeUnsafePtr)
	fn0TID = fl.b.pkg.AddFuncType(nil, nil, 0, false)
	nodeTID = fl.b.pkg.AddStructType("", []FieldDesc{
		{Name: "fn", TypeID: fn0TID},
		{Name: "next", TypeID: uptrTID},
	})
	return fn0TID, nodeTID, uptrTID
}

// initDeferChain allocates a heap-resident linked-list head (*unsafe.Pointer)
// in b0 and registers a single `$deferChain` drain defer for functions that
// execute `defer` inside a range-over-func yield callback.
func (fl *funcLowerer) initDeferChain() {
	fn0TID, nodeTID, uptrTID := fl.deferChainTypes()
	headPtrTID := fl.b.types.ptrTo(uptrTID)
	fl.deferChainHead = fl.emitHeapAlloc(uptrTID, fl.funcPos)

	drainSym := fl.b.pkg.PkgPath() + ".$deferChain"
	if !fl.b.thunkEmitted[drainSym] {
		fl.b.thunkEmitted[drainSym] = true
		drainSigID := fl.b.pkg.AddFuncType([]TypeID{headPtrTID}, nil, 0, false)
		sub := newFuncLowerer(fl.b, drainSym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), drainSigID, fl.b.basePkgPolicy()|PolicyLinkOnce|PolicyNoLoopPreempt|PolicyWrapper, nil, nil)
		headParam := sub.emitInBlock(0, irVal{op: OpParam, typeID: headPtrTID, auxInt: 0, slotID: -1})
		boolTID := fl.b.types.basic(TypeBool)
		nodePtrTID := fl.b.types.ptrTo(nodeTID)

		bLoop := sub.newBlock()
		bStep := sub.newBlock()
		bDone := sub.newBlock()
		// Self-reentrant unwind defer ensures remaining nodes in *headParam still
		// drain LIFO if a deferred closure panics (synchronously or after resume).
		sub.emitMemTuple(OpDeferPush, 0, fl.b.internSym(drainSym), 0, 0, nil, fl.funcPos, headParam)
		sub.termPlain(bLoop)

		sub.curBlk = bLoop
		raw := sub.emitLoad(uptrTID, headParam, fl.funcPos)
		nilUptr := sub.emitConstNil(uptrTID)
		isNil := sub.emit(irVal{op: OpCmpEQ, typeID: boolTID, args: []int{raw, nilUptr}, pos: fl.funcPos, slotID: -1})
		sub.termIf(isNil, bDone, bStep)

		sub.curBlk = bStep
		node := sub.emit(irVal{op: OpConvert, typeID: nodePtrTID, auxType: nodePtrTID, args: []int{raw}, pos: fl.funcPos, slotID: -1})
		nextField := sub.emit(irVal{op: OpFieldAddr, typeID: headPtrTID, args: []int{node}, auxInt: 1, pos: fl.funcPos, slotID: -1})
		nextVal := sub.emitLoad(uptrTID, nextField, fl.funcPos)
		sub.emitStore(headParam, nextVal, fl.funcPos)
		fnField := sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(fn0TID), args: []int{node}, auxInt: 0, pos: fl.funcPos, slotID: -1})
		fnVal := sub.emitLoad(fn0TID, fnField, fl.funcPos)
		sub.emitMemTuple(OpCallIndirect, 0, 0, 0, 0, nil, fl.funcPos, fnVal)
		sub.termPlain(bLoop)

		sub.curBlk = bDone
		sub.termRet()
		fl.setErr(sub.finish())
	}

	fl.emitMemTuple(OpDeferPush, 0, fl.b.internSym(drainSym), 0, 0, nil, fl.funcPos, fl.deferChainHead)
}

// lowerDeferToChain evaluates a defer statement eagerly and pushes a 0-arg
// `func()` closure onto `*fl.deferChainHead` in LIFO order.
func (fl *funcLowerer) lowerDeferToChain(call *ast.CallExpr) {
	fn0TID, nodeTID, uptrTID := fl.deferChainTypes()
	fnVal := fl.buildDeferChainClosure(call, fn0TID)
	if fl.vals[fnVal].typeID != fn0TID {
		fnVal = fl.emit(irVal{op: OpConvert, typeID: fn0TID, auxType: fn0TID, args: []int{fnVal}, pos: call.Pos(), slotID: -1})
	}
	nodePtr := fl.emitHeapAlloc(nodeTID, call.Pos())
	oldHead := fl.emitLoad(uptrTID, fl.deferChainHead, call.Pos())
	fnField := fl.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(fn0TID), args: []int{nodePtr}, auxInt: 0, pos: call.Pos(), slotID: -1})
	fl.emitStore(fnField, fnVal, call.Pos())
	nextField := fl.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(uptrTID), args: []int{nodePtr}, auxInt: 1, pos: call.Pos(), slotID: -1})
	fl.emitStore(nextField, oldHead, call.Pos())
	nodeUptr := fl.emit(irVal{op: OpConvert, typeID: uptrTID, auxType: uptrTID, args: []int{nodePtr}, pos: call.Pos(), slotID: -1})
	fl.emitStore(fl.deferChainHead, nodeUptr, call.Pos())
}

func (fl *funcLowerer) buildDeferChainClosure(call *ast.CallExpr, fn0TID TypeID) int {
	funExpr := ast.Unparen(call.Fun)
	baseExpr := funExpr
	switch f := funExpr.(type) {
	case *ast.IndexExpr:
		baseExpr = ast.Unparen(f.X)
	case *ast.IndexListExpr:
		baseExpr = ast.Unparen(f.X)
	}

	// 1. Direct function or builtin.
	if id, ok := baseExpr.(*ast.Ident); ok {
		if fn, ok := fl.b.info.Uses[id].(*gotypes.Func); ok && fn != nil {
			if obj := fl.b.lookupObject(fn); obj == nil || !hasSpecialLink(obj) {
				sym, sig := fl.resolveFuncRef(id, fn)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				resTIDs := fl.sigResultTIDs(sig)
				if fl.isUintptrEscapesFunc(fn) {
					if keepPtrs := fl.collectUintptrKeepAlives(args); len(keepPtrs) > 0 {
						return fl.makeDeferChainUintptrThunk(fn0TID, sym, resTIDs, args, keepPtrs, call.Pos())
					}
				}
				if len(args) == 0 && len(resTIDs) == 0 {
					return fl.emitFuncAddr(fn, sym, sig, fn0TID, call.Pos())
				}
				return fl.makeDeferChainDirectThunk(fn0TID, sym, resTIDs, args, call.Pos())
			}
		}
		if bi, ok := fl.b.info.Uses[id].(*gotypes.Builtin); ok && bi != nil {
			name := bi.Name()
			argVals := fl.lowerAsyncBuiltinArgs(name, call)
			paramTIDs := make([]TypeID, len(argVals))
			for i, v := range argVals {
				paramTIDs[i] = fl.vals[v].typeID
			}
			return fl.makeDeferChainThunk(fn0TID, argVals, call.Pos(), func(sub *funcLowerer, caps []int) {
				fl.emitBuiltinThunkBody(sub, name, paramTIDs, caps, call.Pos())
			})
		}
	}

	// 2. Selector calls: pkg.Fn, concrete/interface MethodVal, or MethodExpr.
	if selExpr, ok := baseExpr.(*ast.SelectorExpr); ok {
		if sel, hasSel := fl.b.info.Selections[selExpr]; hasSel {
			switch sel.Kind() {
			case gotypes.MethodVal:
				fn, indices, isIface := fl.resolveSelectionMethod(sel)
				if isIface {
					sig := fl.substType(fn.Type()).(*gotypes.Signature)
					var recv int
					var args []int
					if len(indices) > 1 {
						prep := fl.prepareMethodReceiver(selExpr.X, sel, selExpr.Pos())
						args = fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
						recv, _ = fl.resolveMethodReceiver(prep)
					} else {
						recv = fl.lowerExpr(selExpr.X)
						args = fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
					}
					fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, call.Pos(), recv)
					slotKey := canonicalIfaceSlotKey(fn, fl.b.localNamedScope)
					resTIDs := fl.sigResultTIDs(sig)
					allArgs := append([]int{recv}, args...)
					return fl.makeDeferChainThunk(fn0TID, allArgs, call.Pos(), func(sub *funcLowerer, caps []int) {
						sub.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, resTIDs, call.Pos(), caps...)
						sub.termRet()
					})
				}
				prep := fl.prepareMethodReceiver(selExpr.X, sel, selExpr.Pos())
				sym, sig := fl.resolveMethodInst(fn, prep.wantRecvT, selExpr.Sel)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				recvVal, _ := fl.resolveMethodReceiver(prep)
				resTIDs := fl.sigResultTIDs(sig)
				allArgs := append([]int{recvVal}, args...)
				if fl.isUintptrEscapesFunc(fn) {
					if keepPtrs := fl.collectUintptrKeepAlives(allArgs); len(keepPtrs) > 0 {
						return fl.makeDeferChainUintptrThunk(fn0TID, sym, resTIDs, allArgs, keepPtrs, call.Pos())
					}
				}
				return fl.makeDeferChainDirectThunk(fn0TID, sym, resTIDs, allArgs, call.Pos())

			case gotypes.MethodExpr:
				fn, _, _ := fl.resolveSelectionMethod(sel)
				fnVal := fl.lowerMethodExprForExpr(selExpr, sel, funExpr)
				sig := fl.substType(fl.exprConcreteType(funExpr)).(*gotypes.Signature)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				resTIDs := fl.sigResultTIDs(sig)
				if fl.vals[fnVal].op == OpFuncAddr {
					sym := fl.b.pkg.Symbol(fl.vals[fnVal].auxSym)
					if fl.isUintptrEscapesFunc(fn) {
						if keepPtrs := fl.collectUintptrKeepAlives(args); len(keepPtrs) > 0 {
							fl.vals[fnVal].dead = true
							return fl.makeDeferChainUintptrThunk(fn0TID, sym, resTIDs, args, keepPtrs, call.Pos())
						}
					}
					if len(args) == 0 && len(resTIDs) == 0 {
						return fnVal
					}
					fl.vals[fnVal].dead = true
					return fl.makeDeferChainDirectThunk(fn0TID, sym, resTIDs, args, call.Pos())
				}
				allArgs := append([]int{fnVal}, args...)
				return fl.makeDeferChainThunk(fn0TID, allArgs, call.Pos(), func(sub *funcLowerer, caps []int) {
					sub.emitMemTuple(OpCallIndirect, 0, 0, 0, 0, resTIDs, call.Pos(), caps...)
					sub.termRet()
				})
			}
		}
		if fn, ok := fl.b.info.Uses[selExpr.Sel].(*gotypes.Func); ok && fn != nil {
			if obj := fl.b.lookupObject(fn); obj == nil || !hasSpecialLink(obj) {
				sym, sig := fl.resolveFuncRef(selExpr.Sel, fn)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				resTIDs := fl.sigResultTIDs(sig)
				if fl.isUintptrEscapesFunc(fn) {
					if keepPtrs := fl.collectUintptrKeepAlives(args); len(keepPtrs) > 0 {
						return fl.makeDeferChainUintptrThunk(fn0TID, sym, resTIDs, args, keepPtrs, call.Pos())
					}
				}
				if len(args) == 0 && len(resTIDs) == 0 {
					return fl.emitFuncAddr(fn, sym, sig, fn0TID, call.Pos())
				}
				return fl.makeDeferChainDirectThunk(fn0TID, sym, resTIDs, args, call.Pos())
			}
		}
	}

	// 3. Function literal: preserve 0-arg void closure directly so recover() runs at depth 1.
	if lit, ok := funExpr.(*ast.FuncLit); ok {
		litVal := fl.lowerFuncLit(lit)
		litSig := fl.substType(fl.exprConcreteType(lit)).(*gotypes.Signature)
		args := fl.lowerCallArgs(litSig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
		resTIDs := fl.sigResultTIDs(litSig)
		if len(args) == 0 && len(resTIDs) == 0 {
			return litVal
		}
		if fl.vals[litVal].op == OpFuncAddr {
			sym := fl.b.pkg.Symbol(fl.vals[litVal].auxSym)
			fl.vals[litVal].dead = true
			return fl.makeDeferChainThunk(fn0TID, args, call.Pos(), func(sub *funcLowerer, caps []int) {
				sub.emitDirectCall(sym, resTIDs, caps, call.Pos())
				sub.termRet()
			})
		}
		allArgs := append([]int{litVal}, args...)
		return fl.makeDeferChainThunk(fn0TID, allArgs, call.Pos(), func(sub *funcLowerer, caps []int) {
			sub.emitMemTuple(OpCallIndirect, 0, 0, 0, 0, resTIDs, call.Pos(), caps...)
			sub.termRet()
		})
	}

	// 4. Indirect function value: preserve 0-arg void funcval directly (nil-checked at drain).
	calleeGoT := fl.exprConcreteType(funExpr)
	sig := gotypes.Unalias(calleeGoT).Underlying().(*gotypes.Signature)
	calleeVal := fl.lowerExpr(funExpr)
	args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
	resTIDs := fl.sigResultTIDs(sig)
	if len(args) == 0 && len(resTIDs) == 0 {
		return calleeVal
	}
	allArgs := append([]int{calleeVal}, args...)
	return fl.makeDeferChainThunk(fn0TID, allArgs, call.Pos(), func(sub *funcLowerer, caps []int) {
		sub.emitMemTuple(OpCallIndirect, 0, 0, 0, 0, resTIDs, call.Pos(), caps...)
		sub.termRet()
	})
}

func (fl *funcLowerer) makeDeferChainDirectThunk(fn0TID TypeID, targetSym string, resTIDs []TypeID, capVals []int, pos token.Pos) int {
	var key strings.Builder
	key.WriteString(targetSym)
	key.WriteString("$dwrap")
	for _, cv := range capVals {
		fmt.Fprintf(&key, "_%d", fl.vals[cv].typeID)
	}
	sym := key.String()
	if !fl.b.thunkEmitted[sym] {
		fl.b.thunkEmitted[sym] = true
		sub := newFuncLowerer(fl.b, sym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), fn0TID, fl.b.basePkgPolicy()|PolicyLinkOnce|PolicyWrapper, nil, nil)
		var caps []int
		if len(capVals) > 0 {
			fields := make([]FieldDesc, len(capVals))
			for i, cv := range capVals {
				fields[i] = FieldDesc{Name: fmt.Sprintf("a%d", i), TypeID: fl.vals[cv].typeID}
			}
			envTID := fl.b.pkg.AddStructType("", fields)
			envVal := sub.emit(irVal{op: OpClosureEnv, typeID: fl.b.types.ptrTo(envTID), slotID: -1})
			caps = make([]int, len(capVals))
			for i, f := range fields {
				fp := sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(f.TypeID), args: []int{envVal}, auxInt: int64(i), slotID: -1})
				caps[i] = sub.emitLoad(f.TypeID, fp, token.NoPos)
			}
		}
		sub.emitDirectCall(targetSym, resTIDs, caps, token.NoPos)
		sub.termRet()
		fl.setErr(sub.finish())
	}
	if len(capVals) == 0 {
		return fl.emit(irVal{op: OpFuncAddr, typeID: fn0TID, auxSym: fl.b.internSym(sym), pos: pos, slotID: -1})
	}
	res, _ := fl.emitMemTuple(OpMakeClosure, 0, fl.b.internSym(sym), 0, 0, []TypeID{fn0TID}, pos, capVals...)
	return res[0]
}

func (fl *funcLowerer) makeDeferChainUintptrThunk(fn0TID TypeID, targetSym string, resTIDs []TypeID, args, keepPtrs []int, pos token.Pos) int {
	allCaps := make([]int, 0, len(args)+len(keepPtrs))
	allCaps = append(allCaps, args...)
	allCaps = append(allCaps, keepPtrs...)
	nOrig := len(args)
	return fl.makeDeferChainThunk(fn0TID, allCaps, pos, func(sub *funcLowerer, caps []int) {
		sub.emitDirectCall(targetSym, resTIDs, caps[:nOrig], pos)
		for _, kp := range caps[nOrig:] {
			sub.emitMemTuple(OpKeepAlive, 0, 0, 0, 0, nil, pos, kp)
		}
		sub.termRet()
	})
}

func (fl *funcLowerer) makeDeferChainThunk(fn0TID TypeID, capVals []int, pos token.Pos, emitBody func(sub *funcLowerer, caps []int)) int {
	fl.nextDeferIdx++
	sym := fmt.Sprintf("%s$dwrap%d", fl.sym, fl.nextDeferIdx)
	sub := newFuncLowerer(fl.b, sym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), fn0TID, fl.b.basePkgPolicy()|(fl.policy&PolicyLinkOnce)|PolicyWrapper, nil, nil)
	var caps []int
	if len(capVals) > 0 {
		fields := make([]FieldDesc, len(capVals))
		for i, cv := range capVals {
			fields[i] = FieldDesc{Name: fmt.Sprintf("a%d", i), TypeID: fl.vals[cv].typeID}
		}
		envTID := fl.b.pkg.AddStructType("", fields)
		envVal := sub.emit(irVal{op: OpClosureEnv, typeID: fl.b.types.ptrTo(envTID), slotID: -1})
		caps = make([]int, len(capVals))
		for i, f := range fields {
			fp := sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(f.TypeID), args: []int{envVal}, auxInt: int64(i), slotID: -1})
			caps[i] = sub.emitLoad(f.TypeID, fp, pos)
		}
	}
	emitBody(sub, caps)
	fl.setErr(sub.finish())
	if len(capVals) == 0 {
		return fl.emit(irVal{op: OpFuncAddr, typeID: fn0TID, auxSym: fl.b.internSym(sym), pos: pos, slotID: -1})
	}
	res, _ := fl.emitMemTuple(OpMakeClosure, 0, fl.b.internSym(sym), 0, 0, []TypeID{fn0TID}, pos, capVals...)
	return res[0]
}
