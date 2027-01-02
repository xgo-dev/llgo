package goir

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
)

func (fl *funcLowerer) lowerCompositeLit(x *ast.CompositeLit, heapAlloc bool) int {
	return fl.lowerCompositeLitOfType(x, fl.exprConcreteType(x), heapAlloc)
}

func (fl *funcLowerer) lowerCompositeLitOfType(x *ast.CompositeLit, litGoT gotypes.Type, heapAlloc bool) int {
	litTID := fl.b.types.lower(litGoT)
	intTID := fl.b.types.basic(TypeInt)

	// Go spec elided-type pointer composite literals: inside []*T{{...}},
	// [N]*T{{...}}, or map[K]*T{k: {...}}, go/types assigns *T to the inner
	// composite literal, which allocates a heap T and yields *T. Go syntax
	// forbids taking the address of an elided literal (&{...}), so heapAlloc is
	// always false here; returning the inner *T directly matches litGoT.
	if ptrU, isPtr := gotypes.Unalias(litGoT).Underlying().(*gotypes.Pointer); isPtr {
		return fl.lowerCompositeLitOfType(x, fl.substType(ptrU.Elem()), true)
	}

	switch u := gotypes.Unalias(litGoT).Underlying().(type) {
	case *gotypes.Struct:
		if !heapAlloc && len(x.Elts) == 0 {
			return fl.emitZeroValue(litTID)
		}
		if v, ok := fl.tryLowerStaticStructOrArrayLit(x, litGoT, litTID, heapAlloc); ok {
			return v
		}
		type fieldInit struct {
			path []int
			tid  TypeID
			val  int
			pos  token.Pos
		}
		inits := make([]fieldInit, 0, len(x.Elts))
		for i, elt := range x.Elts {
			var path []int
			var fGoT gotypes.Type
			var valExpr ast.Expr
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				keyID := kv.Key.(*ast.Ident)
				valExpr = kv.Value
				for fi := range u.NumFields() {
					if u.Field(fi).Name() == keyID.Name {
						path = []int{fi}
						fGoT = fl.substType(u.Field(fi).Type())
						break
					}
				}
				if len(path) == 0 {
					if obj, idx, _ := gotypes.LookupFieldOrMethod(litGoT, false, fl.b.rawPkg, keyID.Name); obj != nil && len(idx) > 0 {
						if fv, ok := obj.(*gotypes.Var); ok {
							path = idx
							fGoT = fl.substType(fv.Type())
						}
					}
				}
			} else {
				if i < u.NumFields() {
					path = []int{i}
					fGoT = fl.substType(u.Field(i).Type())
				}
				valExpr = elt
			}
			if len(path) == 0 || fGoT == nil {
				continue
			}
			fTID := fl.b.types.lower(fGoT)
			val := fl.lowerExprAs(valExpr, fGoT)
			if len(path) == 1 && u.Field(path[0]).Name() == "_" {
				continue
			}
			inits = append(inits, fieldInit{path: path, tid: fTID, val: val, pos: elt.Pos()})
		}
		var ptr int
		skipZero := false
		if heapAlloc {
			ptr = fl.emitHeapAlloc(litTID, x.Pos())
		} else {
			ptr = fl.emitAllocInCurBlock(litTID, litGoT).ptrVal
			allNonZero := true
			for _, fi := range inits {
				if fl.isLiteralZeroVal(fi.val) {
					allNonZero = false
					break
				}
			}
			if allNonZero && isFullZeroPadStructPaths(fl.b.pkg.Type(litTID), len(inits), func(i int) []int { return inits[i].path }) {
				skipZero = true
			} else {
				fl.emitMemTuple(OpMemZero, 0, 0, 0, 0, nil, x.Pos(), ptr)
			}
		}
		for _, fi := range inits {
			if !skipZero && fl.isLiteralZeroVal(fi.val) {
				continue
			}
			curPtr := ptr
			curT := fl.b.pkg.Type(litTID)
			for _, step := range fi.path {
				ft := curT.FieldType(step)
				curPtr = fl.emit(irVal{
					op:     OpFieldAddr,
					typeID: fl.b.types.ptrTo(ft.ID()),
					args:   []int{curPtr},
					auxInt: int64(step),
					pos:    fi.pos,
					slotID: -1,
				})
				curT = ft
			}
			fl.emitStore(curPtr, fi.val, fi.pos)
		}
		if heapAlloc {
			return ptr
		}
		return fl.emitLoad(litTID, ptr, x.Pos())

	case *gotypes.Array:
		if !heapAlloc && len(x.Elts) == 0 {
			return fl.emitZeroValue(litTID)
		}
		if v, ok := fl.tryLowerStaticStructOrArrayLit(x, litGoT, litTID, heapAlloc); ok {
			return v
		}
		elemGoT := fl.substType(u.Elem())
		elemTID := fl.b.types.lower(elemGoT)
		elemPtrTID := fl.b.types.ptrTo(elemTID)
		type arrInit struct {
			idx int64
			val int
			pos token.Pos
		}
		inits := make([]arrInit, 0, len(x.Elts))
		curIdx := int64(0)
		for _, elt := range x.Elts {
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if tv, ok := fl.b.info.Types[kv.Key]; ok && tv.Value != nil {
					curIdx, _ = constant.Int64Val(constant.ToInt(tv.Value))
				}
				valExpr = kv.Value
			}
			val := fl.lowerExprAs(valExpr, elemGoT)
			inits = append(inits, arrInit{idx: curIdx, val: val, pos: elt.Pos()})
			curIdx++
		}
		var ptr int
		if heapAlloc {
			ptr = fl.emitHeapAlloc(litTID, x.Pos())
		} else {
			ptr = fl.emitAllocInCurBlock(litTID, litGoT).ptrVal
			fl.emitMemTuple(OpMemZero, 0, 0, 0, 0, nil, x.Pos(), ptr)
		}
		for _, ai := range inits {
			if fl.isLiteralZeroVal(ai.val) {
				continue
			}
			idxV := fl.emitConstInt(intTID, ai.idx)
			ePtr := fl.emit(irVal{op: OpIndexAddr, typeID: elemPtrTID, args: []int{ptr, idxV}, pos: ai.pos, slotID: -1})
			fl.emitStore(ePtr, ai.val, ai.pos)
		}
		if heapAlloc {
			return ptr
		}
		return fl.emitLoad(litTID, ptr, x.Pos())

	case *gotypes.Slice:
		elemGoT := fl.substType(u.Elem())
		elemTID := fl.b.types.lower(elemGoT)
		elemPtrTID := fl.b.types.ptrTo(elemTID)

		// Compute slice length accounting for keyed indices.
		var maxLen int64
		var curIdx int64
		indices := make([]int64, len(x.Elts))
		valExprs := make([]ast.Expr, len(x.Elts))
		for i, elt := range x.Elts {
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if tv, ok := fl.b.info.Types[kv.Key]; ok && tv.Value != nil {
					curIdx, _ = constant.Int64Val(constant.ToInt(tv.Value))
				}
				valExpr = kv.Value
			}
			indices[i] = curIdx
			valExprs[i] = valExpr
			curIdx++
			if curIdx > maxLen {
				maxLen = curIdx
			}
		}

		if v, ok := fl.tryLowerStaticSliceLit(x, litTID, elemGoT, elemTID, elemPtrTID, indices, valExprs, maxLen, heapAlloc); ok {
			return v
		}
		lenV := fl.emitConstInt(intTID, maxLen)
		res, _ := fl.emitMemTuple(OpSliceMake, 0, 0, litTID, 0, []TypeID{litTID}, x.Pos(), lenV, lenV)
		slVal := res[0]
		if len(x.Elts) > 0 {
			basePtr := fl.emit(irVal{op: OpSlicePtr, typeID: elemPtrTID, args: []int{slVal}, pos: x.Pos(), slotID: -1})
			for i, valExpr := range valExprs {
				val := fl.lowerExprAs(valExpr, elemGoT)
				if fl.isLiteralZeroVal(val) {
					continue
				}
				idxV := fl.emitConstInt(intTID, indices[i])
				ePtr := fl.emit(irVal{op: OpIndexAddr, typeID: elemPtrTID, args: []int{basePtr, idxV}, pos: valExpr.Pos(), slotID: -1})
				fl.emitStore(ePtr, val, valExpr.Pos())
			}
		}
		if heapAlloc {
			ptr := fl.emitHeapAlloc(litTID, x.Pos())
			fl.emitStore(ptr, slVal, x.Pos())
			return ptr
		}
		return slVal

	case *gotypes.Map:
		keyGoT := fl.substType(u.Key())
		valGoT := fl.substType(u.Elem())
		if v, ok := fl.tryLowerStaticMapLit(x, litGoT, keyGoT, valGoT, litTID, heapAlloc); ok {
			return v
		}
		if v, ok := fl.tryLowerTemplatedMapLit(x, litGoT, keyGoT, valGoT, litTID, heapAlloc); ok {
			return v
		}
		hintV := fl.emitConstInt(intTID, int64(len(x.Elts)))
		res, _ := fl.emitMemTuple(OpMapMake, 0, 0, litTID, 0, []TypeID{litTID}, x.Pos(), hintV)
		mVal := res[0]
		for _, elt := range x.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			k := fl.lowerExprAs(kv.Key, keyGoT)
			v := fl.lowerExprAs(kv.Value, valGoT)
			fl.emitMemTuple(OpMapAssign, 0, 0, 0, 0, nil, elt.Pos(), mVal, k, v)
		}
		if heapAlloc {
			ptr := fl.emitHeapAlloc(litTID, x.Pos())
			fl.emitStore(ptr, mVal, x.Pos())
			return ptr
		}
		return mVal
	}

	val := fl.emitZeroValue(litTID)
	if heapAlloc {
		ptr := fl.emitHeapAlloc(litTID, x.Pos())
		fl.emitStore(ptr, val, x.Pos())
		return ptr
	}
	return val
}

func (fl *funcLowerer) lowerFuncLit(lit *ast.FuncLit) int {
	fl.nextLitIdx++
	litSym := fmt.Sprintf("%s$func%d", fl.sym, fl.nextLitIdx)
	litSig := fl.substType(fl.exprConcreteType(lit)).(*gotypes.Signature)
	litTID := fl.b.types.lower(litSig)

	// Collect free local variables captured by lit (in deterministic AST order).
	freeVars := fl.collectFreeVars(lit)
	litPol := fl.b.basePkgPolicy() | (fl.policy & PolicyLinkOnce)
	if len(freeVars) == 0 {
		_ = fl.b.buildFuncBody(litSym, litSig, nil, lit, litPol, fl.subst, nil)
		return fl.emit(irVal{
			op:     OpFuncAddr,
			typeID: litTID,
			auxSym: fl.b.internSym(litSym),
			pos:    lit.Pos(),
			slotID: -1,
		})
	}

	captures := make([]closureCapture, len(freeVars))
	capArgs := make([]int, len(freeVars))
	for i, fv := range freeVars {
		vGoT := fl.substType(fv.Type())
		vTID := fl.b.types.lower(vGoT)
		ptrTID := fl.b.types.ptrTo(vTID)
		cellPtr := fl.varAddr(fv, lit.Pos())

		// Promote captured local stack alloca to heap cell in-place (preserving its
		// lexical/loop block so per-iteration captures get distinct heap cells).
		if sid, ok := fl.varSlot[fv]; ok {
			fl.promoteSlotToHeap(sid)
		}

		captures[i] = closureCapture{v: fv, goType: vGoT, ptrTID: ptrTID}
		capArgs[i] = cellPtr
	}

	_ = fl.b.buildFuncBody(litSym, litSig, nil, lit, litPol, fl.subst, captures)
	res, _ := fl.emitMemTuple(OpMakeClosure, 0, fl.b.internSym(litSym), 0, 0, []TypeID{litTID}, lit.Pos(), capArgs...)
	return res[0]
}

func (fl *funcLowerer) collectFreeVars(lit *ast.FuncLit) []*gotypes.Var {
	litScope := fl.b.info.Scopes[lit.Type]
	seen := make(map[*gotypes.Var]bool)
	addrTaken := make(map[*gotypes.Var]bool)
	var out []*gotypes.Var

	isLocalToLit := func(v *gotypes.Var) bool {
		if litScope == nil {
			return false
		}
		for sc := v.Parent(); sc != nil; sc = sc.Parent() {
			if sc == litScope {
				return true
			}
		}
		return false
	}

	markBaseVar := func(e ast.Expr) {
		for {
			e = ast.Unparen(e)
			switch x := e.(type) {
			case *ast.Ident:
				if v, ok := fl.b.info.Uses[x].(*gotypes.Var); ok && v != nil {
					addrTaken[v] = true
				}
				return
			case *ast.SelectorExpr:
				e = x.X
			case *ast.IndexExpr:
				e = x.X
			default:
				return
			}
		}
	}

	ast.Inspect(lit.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				markBaseVar(x.X)
			}
		case *ast.SelectorExpr:
			if sel, ok := fl.b.info.Selections[x]; ok && sel.Kind() == gotypes.MethodVal {
				markBaseVar(x.X)
			}
		case *ast.Ident:
			v, ok := fl.b.info.Uses[x].(*gotypes.Var)
			if !ok || v == nil || seen[v] {
				return true
			}
			if isPackageVar(v) || v.Parent() == nil || isLocalToLit(v) {
				return true
			}
			// Only capture variables live in the enclosing function (or already captured by it).
			if _, known := fl.varPtr[v]; known {
				seen[v] = true
				out = append(out, v)
			}
		}
		return true
	})

	// Drop non-address-taken zero-sized free variables (e.g. struct{} / [0]T):
	// they carry zero bytes of mutable state so capturing them by heap cell is unnecessary.
	n := 0
	for _, v := range out {
		if !addrTaken[v] {
			vTID := fl.b.types.lower(fl.substType(v.Type()))
			if fl.b.pkg.Type(vTID).Size() == 0 {
				continue
			}
		}
		out[n] = v
		n++
	}
	return out[:n]
}

// recordBoxedImpl registers a concrete-to-interface boxing event for Stage 2 RawSummary.BoxedImpls.
func (b *pkgBuilder) recordBoxedImpl(concreteTID, ifaceTID TypeID, concreteGoT gotypes.Type) {
	if _, ok := b.boxedConcrete[concreteTID]; !ok {
		b.boxedConcrete[concreteTID] = concreteGoT
		b.enqueueBoxedGenericMethods(concreteGoT)
	}
	b.boxedTargets[boxedPair{concrete: concreteTID, iface: ifaceTID}] = struct{}{}
}
