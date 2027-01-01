package goir

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
)

type tpShapeRole uint8

const (
	tpRoleNone tpShapeRole = iota
	tpRoleOpaque
	tpRoleSliceOf
)

type tpShapeCaps struct {
	role        tpShapeRole
	elemTPIdx   int  // for tpRoleSliceOf: index of element type param
	usesEq      bool // body compares values with ==, !=, or switch (disallows I->any, []X->[]uint8)
	usesOrdered bool // body uses <, <=, >, >=, min, max, arithmetic (only allows namedBasic->basic)
}

type genericShapeInfo struct {
	valid  bool
	params []tpShapeCaps
}

// lowerDirectFuncCall lowers a direct package-level function call (normal or
// generic), applying dictionary-free pointer/interface/slice/named-basic shape
// stenciling at direct generic call sites when the callee AST is proven safe.
func (fl *funcLowerer) lowerDirectFuncCall(id *ast.Ident, fn *gotypes.Func, call *ast.CallExpr, checkRawC bool) []int {
	if res, ok := fl.tryLowerShapedGenericCall(id, fn, call); ok {
		return res
	}
	sym, sig := fl.resolveFuncRef(id, fn)
	if checkRawC {
		if res, handled := fl.tryLowerRawCFuncPtrCall(fn, sig, call); handled {
			return res
		}
	}
	cVar := checkRawC && fl.isCVariadicFunc(fn)
	args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), cVar, call.Pos())
	return fl.emitCallToFuncObj(fn, sym, sig, args, call.Pos())
}

func (fl *funcLowerer) tryLowerShapedGenericCall(id *ast.Ident, fn *gotypes.Func, call *ast.CallExpr) ([]int, bool) {
	inst, ok := fl.b.info.Instances[id]
	if !ok || inst.TypeArgs.Len() == 0 {
		return nil, false
	}
	orig := fn.Origin()
	origSig, ok := orig.Type().(*gotypes.Signature)
	if !ok || origSig.Recv() != nil || origSig.TypeParams().Len() != inst.TypeArgs.Len() {
		return nil, false
	}
	if !fl.b.isPlainGoTemplateFunc(orig) || fl.isCVariadicFunc(orig) {
		return nil, false
	}

	targs := make([]gotypes.Type, inst.TypeArgs.Len())
	for i := range inst.TypeArgs.Len() {
		ta := fl.substType(inst.TypeArgs.At(i))
		if ta == nil || containsUninstantiatedTypeParam(ta, nil) {
			return nil, false
		}
		targs[i] = ta
	}

	shapeInfo := fl.b.getGenericShapeInfo(orig)
	if shapeInfo == nil || !shapeInfo.valid || len(shapeInfo.params) != len(targs) {
		return nil, false
	}

	shapedTargs := make([]gotypes.Type, len(targs))
	anyChanged := false
	// First pass: shape opaque type parameters.
	for i, ta := range targs {
		c := shapeInfo.params[i]
		if c.role == tpRoleOpaque {
			st, ch := fl.b.shapeOpaqueTypeArg(ta, c)
			shapedTargs[i] = st
			if ch {
				anyChanged = true
			}
		} else {
			shapedTargs[i] = ta
		}
	}
	// Second pass: shape slice-of-E type parameters (~[]E -> []shaped(E)).
	for i, ta := range targs {
		c := shapeInfo.params[i]
		if c.role != tpRoleSliceOf || c.elemTPIdx < 0 || c.elemTPIdx >= len(shapedTargs) {
			continue
		}
		if _, isSl := gotypes.Unalias(ta).Underlying().(*gotypes.Slice); !isSl {
			continue
		}
		st := gotypes.NewSlice(shapedTargs[c.elemTPIdx])
		shapedTargs[i] = st
		if !gotypes.Identical(ta, st) {
			anyChanged = true
		}
	}
	if !anyChanged {
		return nil, false
	}

	// Verify shaped type arguments satisfy every Go constraint via go/types.
	instT, err := gotypes.Instantiate(nil, orig.Type(), shapedTargs, true)
	if err != nil {
		return nil, false
	}
	shapedSig, ok := instT.(*gotypes.Signature)
	if !ok {
		return nil, false
	}
	callSig, ok := fl.substType(inst.Type).(*gotypes.Signature)
	if !ok || callSig.Params().Len() != shapedSig.Params().Len() || callSig.Results().Len() != shapedSig.Results().Len() {
		return nil, false
	}
	// Verify every changed parameter and result has an identical physical GoIR/LIR
	// representation and calling convention (0-instruction OpConvert).
	for i := range callSig.Params().Len() {
		if !fl.b.isSamePhysShapeType(callSig.Params().At(i).Type(), shapedSig.Params().At(i).Type()) {
			return nil, false
		}
	}
	for i := range callSig.Results().Len() {
		if !fl.b.isSamePhysShapeType(callSig.Results().At(i).Type(), shapedSig.Results().At(i).Type()) {
			return nil, false
		}
	}

	shapedSym, ok := fl.b.enqueueGenericFuncOrExternal(orig, shapedTargs, shapedSig)
	if !ok {
		return nil, false
	}
	if !fl.b.inExternalGeneric && len(fl.subst) == 0 {
		if fl.b.staticIface.shapedCallIdents == nil {
			fl.b.staticIface.shapedCallIdents = make(map[*ast.Ident]bool)
		}
		fl.b.staticIface.shapedCallIdents[id] = true
	}

	args := fl.lowerCallArgs(callSig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
	for i := range args {
		origTID := fl.b.types.lower(callSig.Params().At(i).Type())
		shapedTID := fl.b.types.lower(shapedSig.Params().At(i).Type())
		if origTID != shapedTID {
			args[i] = fl.emit(irVal{
				op:      OpConvert,
				typeID:  shapedTID,
				auxType: shapedTID,
				args:    []int{args[i]},
				pos:     call.Pos(),
				slotID:  -1,
			})
		}
	}
	res := fl.emitCallToFuncObj(fn, shapedSym, shapedSig, args, call.Pos())
	for i := range res {
		origTID := fl.b.types.lower(callSig.Results().At(i).Type())
		shapedTID := fl.b.types.lower(shapedSig.Results().At(i).Type())
		if origTID != shapedTID {
			res[i] = fl.emit(irVal{
				op:      OpConvert,
				typeID:  origTID,
				auxType: origTID,
				args:    []int{res[i]},
				pos:     call.Pos(),
				slotID:  -1,
			})
		}
	}
	return res, true
}

var (
	shapePtrUint8  = gotypes.NewPointer(gotypes.Typ[gotypes.Uint8])
	shapeAnyIface  = gotypes.NewInterfaceType(nil, nil).Complete()
	shapeSliceByte = gotypes.NewSlice(gotypes.Typ[gotypes.Uint8])
)

func (b *pkgBuilder) shapeOpaqueTypeArg(ta gotypes.Type, caps tpShapeCaps) (gotypes.Type, bool) {
	u := gotypes.Unalias(ta)
	switch x := u.Underlying().(type) {
	case *gotypes.Pointer:
		if caps.usesOrdered {
			return ta, false
		}
		if b.pkg.Type(b.types.lower(x.Elem())).IsNotInHeap() {
			return ta, false
		}
		if gotypes.Identical(ta, shapePtrUint8) {
			return ta, false
		}
		return shapePtrUint8, true

	case *gotypes.Interface:
		if caps.usesOrdered || caps.usesEq || x.Empty() {
			return ta, false
		}
		return shapeAnyIface, true

	case *gotypes.Slice:
		if caps.usesOrdered || caps.usesEq {
			return ta, false
		}
		if gotypes.Identical(ta, shapeSliceByte) {
			return ta, false
		}
		return shapeSliceByte, true

	case *gotypes.Basic:
		if x.Info()&gotypes.IsUntyped != 0 || x.Kind() == gotypes.UnsafePointer {
			return ta, false
		}
		if !gotypes.Identical(ta, x) {
			return x, true
		}
		return ta, false
	}
	return ta, false
}

func (b *pkgBuilder) isSamePhysShapeType(a, c gotypes.Type) bool {
	if gotypes.Identical(a, c) {
		return true
	}
	ua := gotypes.Unalias(a).Underlying()
	uc := gotypes.Unalias(c).Underlying()
	switch x := ua.(type) {
	case *gotypes.Pointer:
		y, ok := uc.(*gotypes.Pointer)
		if !ok {
			return false
		}
		if b.pkg.Type(b.types.lower(x.Elem())).IsNotInHeap() || b.pkg.Type(b.types.lower(y.Elem())).IsNotInHeap() {
			return false
		}
		return true
	case *gotypes.Slice:
		_, ok := uc.(*gotypes.Slice)
		return ok
	case *gotypes.Interface:
		_, ok := uc.(*gotypes.Interface)
		return ok
	case *gotypes.Basic:
		y, ok := uc.(*gotypes.Basic)
		return ok && x.Kind() == y.Kind()
	case *gotypes.Signature:
		y, ok := uc.(*gotypes.Signature)
		if !ok || x.Recv() != nil || y.Recv() != nil || x.Variadic() != y.Variadic() {
			return false
		}
		if b.tpkg.Type(a).IsNativeFunc() || b.tpkg.Type(c).IsNativeFunc() {
			return false
		}
		if x.Params().Len() != y.Params().Len() || x.Results().Len() != y.Results().Len() {
			return false
		}
		for i := range x.Params().Len() {
			if !b.isSamePhysShapeType(x.Params().At(i).Type(), y.Params().At(i).Type()) {
				return false
			}
		}
		for i := range x.Results().Len() {
			if !b.isSamePhysShapeType(x.Results().At(i).Type(), y.Results().At(i).Type()) {
				return false
			}
		}
		return true
	}
	return false
}

func (b *pkgBuilder) getGenericShapeInfo(orig *gotypes.Func) *genericShapeInfo {
	key := canonicalFuncSym(orig)
	if cached, ok := b.staticIface.genericShapeCache[key]; ok {
		return cached
	}
	if b.staticIface.genericShapeCache == nil {
		b.staticIface.genericShapeCache = make(map[string]*genericShapeInfo)
	}
	visiting := make(map[string]bool)
	res, _ := b.computeGenericShapeInfo(orig, visiting)
	return res
}

func (b *pkgBuilder) resolveGenericBodyForShape(orig *gotypes.Func) (*gotypes.Func, *ast.FuncDecl, *gotypes.Info, bool) {
	if decl := b.genericDecls[orig]; decl != nil && decl.Body != nil {
		return orig, decl, b.info, true
	}
	if extFn, extDecl, unit, ok := b.resolveExternalGenericDecl(orig); ok && extDecl != nil && extDecl.Body != nil {
		return extFn, extDecl, unit.info, true
	}
	return nil, nil, nil, false
}

func (b *pkgBuilder) computeGenericShapeInfo(orig *gotypes.Func, visiting map[string]bool) (*genericShapeInfo, bool) {
	key := canonicalFuncSym(orig)
	if cached, ok := b.staticIface.genericShapeCache[key]; ok {
		return cached, false
	}
	fail := &genericShapeInfo{valid: false}
	if visiting[key] {
		return fail, true
	}
	bodyFn, decl, info, ok := b.resolveGenericBodyForShape(orig)
	if !ok || bodyFn == nil || decl == nil || decl.Body == nil || info == nil {
		b.staticIface.genericShapeCache[key] = fail
		return fail, false
	}
	sig, ok := bodyFn.Type().(*gotypes.Signature)
	if !ok || sig.Recv() != nil || sig.TypeParams().Len() == 0 {
		b.staticIface.genericShapeCache[key] = fail
		return fail, false
	}
	nTP := sig.TypeParams().Len()
	tpIdx := make(map[*gotypes.TypeParam]int, nTP)
	caps := make([]tpShapeCaps, nTP)
	for i := range nTP {
		tp := sig.TypeParams().At(i)
		tpIdx[tp] = i
		caps[i] = classifyTypeParamConstraint(tp, tpIdx, nTP)
	}
	// Resolve tpRoleSliceOf indices now that all type params are registered.
	for i := range nTP {
		tp := sig.TypeParams().At(i)
		if elemIdx, ok := matchSliceOfTypeParamConstraint(tp, tpIdx); ok {
			caps[i] = tpShapeCaps{role: tpRoleSliceOf, elemTPIdx: elemIdx}
		}
	}

	res := &genericShapeInfo{valid: true, params: caps}
	visiting[key] = true
	defer delete(visiting, key)

	typeMentions := func(t gotypes.Type) uint64 {
		return typeParamMask(t, tpIdx, nil)
	}
	forbidMask := func(mask uint64) {
		for i := range nTP {
			if mask&(uint64(1)<<uint(i)) != 0 {
				caps[i].role = tpRoleNone
			}
		}
	}
	markEqMask := func(mask uint64) {
		for i := range nTP {
			if mask&(uint64(1)<<uint(i)) != 0 {
				caps[i].usesEq = true
			}
		}
	}
	markOrdMask := func(mask uint64) {
		for i := range nTP {
			if mask&(uint64(1)<<uint(i)) != 0 {
				caps[i].usesOrdered = true
			}
		}
	}
	exprType := func(e ast.Expr) gotypes.Type {
		if e == nil {
			return nil
		}
		if tv, ok := info.Types[e]; ok {
			return tv.Type
		}
		return nil
	}
	checkAssign := func(srcT, dstT gotypes.Type) {
		sm := typeMentions(srcT)
		if sm == 0 || dstT == nil {
			return
		}
		if _, isIface := gotypes.Unalias(dstT).Underlying().(*gotypes.Interface); isIface {
			// Boxing a type parameter into an interface (e.g. `any(x)` or `fmt.Println(x)`)
			// exposes its runtime type descriptor and must never be shaped.
			if _, srcIsTP := gotypes.Unalias(srcT).(*gotypes.TypeParam); !srcIsTP || !gotypes.Identical(srcT, dstT) {
				forbidMask(sm)
			}
		}
	}

	hasLocalType := false
	type deferredCalleeCheck struct {
		callee *gotypes.Func
		targs  []gotypes.Type
	}
	var calleeChecks []deferredCalleeCheck
	sigStack := []*gotypes.Signature{sig}
	var pushedSig []bool

	visitNode := func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.TypeSpec:
			hasLocalType = true
			return false
		case *ast.TypeAssertExpr:
			forbidMask(typeMentions(exprType(x.X)))
			forbidMask(typeMentions(exprType(x.Type)))
		case *ast.TypeSwitchStmt:
			if x.Assign != nil {
				ast.Inspect(x.Assign, func(sub ast.Node) bool {
					if e, ok := sub.(ast.Expr); ok {
						forbidMask(typeMentions(exprType(e)))
					}
					return true
				})
			}
			if x.Body != nil {
				for _, stmt := range x.Body.List {
					if cc, ok := stmt.(*ast.CaseClause); ok {
						for _, ce := range cc.List {
							forbidMask(typeMentions(exprType(ce)))
						}
					}
				}
			}
		case *ast.StarExpr:
			// Pointer dereference *p (not a pointer type expression *T).
			if tv, ok := info.Types[x]; ok && !tv.IsType() {
				forbidMask(typeMentions(exprType(x.X)))
			}
		case *ast.SelectorExpr:
			if sel, ok := info.Selections[x]; ok && sel != nil {
				// Any field or method access on a value mentioning a type param.
				forbidMask(typeMentions(exprType(x.X)))
			}
		case *ast.CompositeLit:
			forbidMask(typeMentions(exprType(x)))
			checkCompositeLitShapeAssign(x, info, exprType, checkAssign, func(e ast.Expr) {
				forbidMask(typeMentions(exprType(e)))
			})
		case *ast.UnaryExpr:
			m := typeMentions(exprType(x.X))
			if m != 0 {
				switch x.Op {
				case token.AND, token.ARROW:
					forbidMask(m)
				default:
					markOrdMask(m)
				}
			}
		case *ast.BinaryExpr:
			lt, rt := exprType(x.X), exprType(x.Y)
			m := typeMentions(lt) | typeMentions(rt)
			if m != 0 {
				switch x.Op {
				case token.EQL, token.NEQ:
					markEqMask(m)
					checkAssign(lt, rt)
					checkAssign(rt, lt)
				default:
					markOrdMask(m)
				}
			}
		case *ast.SwitchStmt:
			if x.Tag != nil {
				tagT := exprType(x.Tag)
				markEqMask(typeMentions(tagT))
				if x.Body != nil {
					for _, stmt := range x.Body.List {
						cc, ok := stmt.(*ast.CaseClause)
						if !ok {
							continue
						}
						for _, ce := range cc.List {
							ceT := exprType(ce)
							markEqMask(typeMentions(ceT))
							checkAssign(ceT, tagT)
							checkAssign(tagT, ceT)
						}
					}
				}
			}
		case *ast.IndexExpr:
			if tv, ok := info.Types[x]; ok && !tv.IsType() {
				if tp, isTP := gotypes.Unalias(exprType(x.X)).(*gotypes.TypeParam); isTP {
					if idx, ok := tpIdx[tp]; ok && caps[idx].role != tpRoleSliceOf {
						caps[idx].role = tpRoleNone
					}
				}
			}
		case *ast.SliceExpr:
			if tp, isTP := gotypes.Unalias(exprType(x.X)).(*gotypes.TypeParam); isTP {
				if idx, ok := tpIdx[tp]; ok && caps[idx].role != tpRoleSliceOf {
					caps[idx].role = tpRoleNone
				}
			}
		case *ast.RangeStmt:
			xT := exprType(x.X)
			if tp, isTP := gotypes.Unalias(xT).(*gotypes.TypeParam); isTP {
				if idx, ok := tpIdx[tp]; ok && caps[idx].role != tpRoleSliceOf {
					caps[idx].role = tpRoleNone
				}
			}
			keyT, valT := rangeKeyValTypes(xT, sig, tpIdx, caps)
			if x.Key != nil && keyT != nil {
				checkAssign(keyT, exprType(x.Key))
			}
			if x.Value != nil && valT != nil {
				checkAssign(valT, exprType(x.Value))
			}
		case *ast.AssignStmt:
			rhs := unpackShapeExprTypes(x.Rhs, exprType)
			if len(x.Lhs) == len(rhs) {
				for i := range x.Lhs {
					checkAssign(rhs[i], exprType(x.Lhs[i]))
				}
			}
		case *ast.ValueSpec:
			dstT := exprType(x.Type)
			for _, rt := range unpackShapeExprTypes(x.Values, exprType) {
				checkAssign(rt, dstT)
			}
		case *ast.ReturnStmt:
			curSig := sigStack[len(sigStack)-1]
			if curSig != nil && curSig.Results() != nil && len(x.Results) > 0 {
				rhs := unpackShapeExprTypes(x.Results, exprType)
				if len(rhs) == curSig.Results().Len() {
					for i, rt := range rhs {
						checkAssign(rt, curSig.Results().At(i).Type())
					}
				}
			}
		case *ast.SendStmt:
			forbidMask(typeMentions(exprType(x.Chan)) | typeMentions(exprType(x.Value)))
		case *ast.MapType:
			forbidMask(typeMentions(exprType(x.Key)) | typeMentions(exprType(x.Value)))
		case *ast.ChanType:
			forbidMask(typeMentions(exprType(x.Value)))
		case *ast.CallExpr:
			funExpr := ast.Unparen(x.Fun)
			// Type conversion T(arg): allow only S <-> []E when S is tpRoleSliceOf(E).
			if ftv, ok := info.Types[funExpr]; ok && ftv.IsType() {
				if len(x.Args) == 1 {
					am := typeMentions(exprType(x.Args[0]))
					dm := typeMentions(ftv.Type)
					if (am | dm) != 0 {
						checkAssign(exprType(x.Args[0]), ftv.Type)
						if !isSafeSliceTPConvert(exprType(x.Args[0]), ftv.Type, tpIdx, caps) {
							forbidMask(am | dm)
						}
					}
				}
				return true
			}
			// Builtins and unsafe.* calls.
			var biIdent *ast.Ident
			switch f := funExpr.(type) {
			case *ast.Ident:
				biIdent = f
			case *ast.SelectorExpr:
				biIdent = f.Sel
			}
			if biIdent != nil {
				if bi, ok := info.Uses[biIdent].(*gotypes.Builtin); ok && bi != nil {
					var argMask uint64
					for _, a := range x.Args {
						argMask |= typeMentions(exprType(a))
					}
					if bi.Pkg() == gotypes.Unsafe {
						forbidMask(argMask)
						return true
					}
					switch bi.Name() {
					case "len", "cap", "clear", "copy":
						// Safe on slices of shaped elements; forbid if applied to opaque tp directly.
						for _, a := range x.Args {
							if tp, isTP := gotypes.Unalias(exprType(a)).(*gotypes.TypeParam); isTP {
								if idx, ok := tpIdx[tp]; ok && caps[idx].role != tpRoleSliceOf {
									caps[idx].role = tpRoleNone
								}
							}
						}
					case "min", "max":
						markOrdMask(argMask)
					default:
						// make, new, append, delete, close, panic, recover, complex, real, imag.
						forbidMask(argMask)
					}
					return true
				}
			}
			// Check interface boxing on call arguments (unpacking multi-value call tuples).
			if calleeSig, ok := gotypes.Unalias(exprType(funExpr)).Underlying().(*gotypes.Signature); ok && calleeSig != nil {
				nP := calleeSig.Params().Len()
				argTs := unpackShapeExprTypes(x.Args, exprType)
				for i, at := range argTs {
					var pT gotypes.Type
					if calleeSig.Variadic() && !x.Ellipsis.IsValid() && i >= nP-1 {
						if sl, ok := gotypes.Unalias(calleeSig.Params().At(nP - 1).Type()).Underlying().(*gotypes.Slice); ok {
							pT = sl.Elem()
						}
					} else if i < nP {
						pT = calleeSig.Params().At(i).Type()
					}
					checkAssign(at, pT)
				}
			}
		case *ast.Ident:
			// Check any generic instantiation reference inside the body!
			if inst, ok := info.Instances[x]; ok && inst.TypeArgs.Len() > 0 {
				var anyMask uint64
				subArgs := make([]gotypes.Type, inst.TypeArgs.Len())
				for i := range inst.TypeArgs.Len() {
					ta := inst.TypeArgs.At(i)
					subArgs[i] = ta
					anyMask |= typeMentions(ta)
				}
				if anyMask != 0 {
					fn, okFn := info.Uses[x].(*gotypes.Func)
					if !okFn || fn == nil {
						forbidMask(anyMask)
						return true
					}
					calleeChecks = append(calleeChecks, deferredCalleeCheck{
						callee: fn.Origin(),
						targs:  subArgs,
					})
				}
			}
		}
		return true
	}

	ast.Inspect(decl.Body, func(n ast.Node) bool {
		if n == nil {
			if len(pushedSig) > 0 {
				if pushedSig[len(pushedSig)-1] {
					sigStack = sigStack[:len(sigStack)-1]
				}
				pushedSig = pushedSig[:len(pushedSig)-1]
			}
			return false
		}
		if hasLocalType {
			return false
		}
		pushed := false
		if flit, ok := n.(*ast.FuncLit); ok {
			if fsig, ok := gotypes.Unalias(exprType(flit)).Underlying().(*gotypes.Signature); ok && fsig != nil {
				sigStack = append(sigStack, fsig)
				pushed = true
			}
		}
		cont := visitNode(n)
		if cont {
			pushedSig = append(pushedSig, pushed)
		} else if pushed {
			sigStack = sigStack[:len(sigStack)-1]
		}
		return cont
	})

	if hasLocalType {
		res.valid = false
		b.staticIface.genericShapeCache[key] = res
		return res, false
	}
	// Interprocedurally verify every generic callee instantiated with our type params!
	sawCycle := false
	for _, cc := range calleeChecks {
		var mask uint64
		for _, ta := range cc.targs {
			mask |= typeMentions(ta)
		}
		calleeKey := canonicalFuncSym(cc.callee)
		if calleeKey == key {
			// Direct self-recursion: safe only when each type param maps identically to itself.
			for ci, ta := range cc.targs {
				if tp, isTP := gotypes.Unalias(ta).(*gotypes.TypeParam); !isTP || tpIdx[tp] != ci {
					forbidMask(typeMentions(ta))
				}
			}
			continue
		}
		subInfo, subCycle := b.computeGenericShapeInfo(cc.callee, visiting)
		if subCycle {
			sawCycle = true
		}
		if subInfo == nil || !subInfo.valid || len(subInfo.params) != len(cc.targs) {
			forbidMask(mask)
			continue
		}
		for ci, ta := range cc.targs {
			taMask := typeMentions(ta)
			if taMask == 0 {
				continue
			}
			subC := subInfo.params[ci]
			if subC.role == tpRoleNone {
				forbidMask(taMask)
				continue
			}
			if tp, isTP := gotypes.Unalias(ta).(*gotypes.TypeParam); isTP {
				if oi, ok := tpIdx[tp]; ok {
					if subC.role == tpRoleSliceOf && caps[oi].role != tpRoleSliceOf {
						caps[oi].role = tpRoleNone
						continue
					}
					if subC.usesEq {
						caps[oi].usesEq = true
					}
					if subC.usesOrdered {
						caps[oi].usesOrdered = true
					}
					continue
				}
			}
			// Also allow []E passed to a callee's tpRoleSliceOf parameter.
			if sl, isSl := gotypes.Unalias(ta).(*gotypes.Slice); isSl && subC.role == tpRoleSliceOf {
				if tp, isTP := gotypes.Unalias(sl.Elem()).(*gotypes.TypeParam); isTP {
					if _, ok := tpIdx[tp]; ok {
						continue
					}
				}
			}
			forbidMask(taMask)
		}
	}

	// If an element TP became tpRoleNone, any tpRoleSliceOf referencing it cannot
	// shape its element (though it can still strip named slice type -> []E).
	anyShapeable := false
	for i := range nTP {
		if caps[i].role != tpRoleNone {
			anyShapeable = true
		}
	}
	res.valid = anyShapeable
	if !sawCycle {
		b.staticIface.genericShapeCache[key] = res
	}
	return res, sawCycle
}
