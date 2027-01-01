package goir

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strconv"
	"strings"
)

const (
	templatedMapRunMin       = 6
	templatedMapSharedRunMin = 4
	templatedMapMaxLeaves    = 8
	templatedMapMaxDepth     = 6
)

// isFullZeroPadStructPaths reports whether n field writes cover every field of
// stT directly (1-hop field paths, no duplicates) and stT contains zero padding
// or blank fields, making OpMemZero on a freshly allocated stack slot redundant.
func isFullZeroPadStructPaths(stT Type, n int, pathAt func(int) []int) bool {
	nf := stT.NumFields()
	if nf <= 0 || n < nf || stT.Size() <= 0 || nf > 64 {
		return false
	}
	var seenMask uint64
	for i := range n {
		p := pathAt(i)
		if len(p) != 1 || p[0] < 0 || p[0] >= nf {
			return false
		}
		bit := uint64(1) << uint(p[0])
		if seenMask&bit != 0 {
			return false
		}
		seenMask |= bit
	}
	wantMask := ^uint64(0)
	if nf < 64 {
		wantMask = uint64(1)<<uint(nf) - 1
	}
	if seenMask != wantMask {
		return false
	}
	var sum int64
	for i := range nf {
		if stT.Field(i).Name == "_" {
			return false
		}
		sum += stT.FieldType(i).Size()
	}
	return sum == stT.Size()
}

type mapValTplKind uint8

const (
	tplLeaf mapValTplKind = iota + 1
	tplStruct
	tplAddrStruct
	tplCall
	tplMethodCall
	tplConvert
)

type mapValTplField struct {
	path []int
	node *mapValTpl
}

type mapValTpl struct {
	kind      mapValTplKind
	dstGoT    gotypes.Type
	dstTID    TypeID
	srcGoT    gotypes.Type
	srcTID    TypeID
	leafIdx   int
	fnObj     *gotypes.Func
	fnSym     string
	fnSig     *gotypes.Signature
	slotKey   string
	isIface   bool
	structGoT gotypes.Type
	structTID TypeID
	fields    []mapValTplField
	recv      *mapValTpl
	args      []*mapValTpl
}

type mapTplLeaf struct {
	expr   ast.Expr
	dstGoT gotypes.Type
	dstTID TypeID
	data   []byte
	relocs []GlobalReloc
}

type parsedMapEntry struct {
	kv     *ast.KeyValueExpr
	tpl    *mapValTpl
	tplKey string
	leaves []mapTplLeaf
}

func (b *pkgBuilder) isPlainGoTemplateFunc(fn *gotypes.Func) bool {
	if fn == nil || b.tpkg.Type(fn.Type()).IsNativeFunc() {
		return false
	}
	if obj := b.lookupObject(fn); obj != nil {
		if _, hasLink := obj.LinkSpec(); hasLink {
			return false
		}
	}
	return true
}

func (fl *funcLowerer) parseMapValTemplate(
	expr ast.Expr,
	dstGoT gotypes.Type,
	probe *staticInitEncoder,
	leaves *[]mapTplLeaf,
	depth int,
) (*mapValTpl, bool) {
	if expr == nil || depth > templatedMapMaxDepth {
		return nil, false
	}
	expr = ast.Unparen(expr)
	dstTID := fl.b.types.lower(dstGoT)
	dstT := fl.b.pkg.Type(dstTID)

	// 1. Always try static-encodable leaf first (folds constants, strings,
	// func values, &global, boxed static interfaces, and constant conversions).
	if len(*leaves) < templatedMapMaxLeaves {
		pCopy := *probe
		pCopy.pending = nil
		pCopy.pendingBoxed = nil
		pCopy.funcValSigs = nil
		pCopy.pendingFuncLits = nil
		pCopy.pendingMethodThunks = nil
		pCopy.pendingGenericInsts = nil
		if data, relocs, ok := pCopy.encode(expr, dstGoT, false); ok && int64(len(data)) == dstT.Size() {
			probe.nextSeq = pCopy.nextSeq
			probe.pendingStr = pCopy.pendingStr
			probe.pendingCstr = pCopy.pendingCstr
			probe.pendingIfaceBox = pCopy.pendingIfaceBox
			idx := len(*leaves)
			*leaves = append(*leaves, mapTplLeaf{
				expr:   expr,
				dstGoT: dstGoT,
				dstTID: dstTID,
				data:   data,
				relocs: relocs,
			})
			return &mapValTpl{
				kind:    tplLeaf,
				dstGoT:  dstGoT,
				dstTID:  dstTID,
				srcGoT:  dstGoT,
				srcTID:  dstTID,
				leafIdx: idx,
			}, true
		}
	}

	// 2. &StructLit{...}
	if ue, ok := expr.(*ast.UnaryExpr); ok && ue.Op == token.AND {
		if cl, ok := ast.Unparen(ue.X).(*ast.CompositeLit); ok {
			stGoT := fl.exprConcreteType(cl)
			if stNode, ok := fl.parseMapStructTpl(cl, stGoT, true, dstGoT, dstTID, probe, leaves, depth+1); ok {
				return stNode, true
			}
		}
		return nil, false
	}

	// 3. Struct composite literal (or elided pointer struct literal).
	if cl, ok := expr.(*ast.CompositeLit); ok {
		litGoT := fl.exprConcreteType(cl)
		if ptrU, isPtr := gotypes.Unalias(litGoT).Underlying().(*gotypes.Pointer); isPtr {
			return fl.parseMapStructTpl(cl, ptrU.Elem(), true, dstGoT, dstTID, probe, leaves, depth+1)
		}
		return fl.parseMapStructTpl(cl, litGoT, false, dstGoT, dstTID, probe, leaves, depth+1)
	}

	// 4. Call expressions: explicit conversion, static pkg func call, or direct method call.
	call, ok := expr.(*ast.CallExpr)
	if !ok || call.Ellipsis.IsValid() {
		return nil, false
	}
	funExpr := ast.Unparen(call.Fun)

	// 4a. Non-constant explicit type conversion T(x).
	if ftv, ok := fl.b.info.Types[funExpr]; ok && ftv.IsType() {
		if len(call.Args) != 1 {
			return nil, false
		}
		srcGoT := fl.exprConcreteType(call.Args[0])
		if srcGoT == nil {
			return nil, false
		}
		argNode, ok := fl.parseMapValTemplate(call.Args[0], srcGoT, probe, leaves, depth+1)
		if !ok {
			return nil, false
		}
		targetGoT := fl.substType(ftv.Type)
		return &mapValTpl{
			kind:   tplConvert,
			dstGoT: dstGoT,
			dstTID: dstTID,
			srcGoT: targetGoT,
			srcTID: fl.b.types.lower(targetGoT),
			args:   []*mapValTpl{argNode},
		}, true
	}

	// 4b. Selector call: either MethodVal (x.M(...)) or package function (pkg.F(...)).
	if selExpr, ok := funExpr.(*ast.SelectorExpr); ok {
		if sel, hasSel := fl.b.info.Selections[selExpr]; hasSel {
			if sel.Kind() != gotypes.MethodVal {
				return nil, false
			}
			fn, indices, isIface := fl.resolveSelectionMethod(sel)
			if fn == nil || len(indices) != 1 {
				return nil, false
			}
			if _, isInst := fl.b.info.Instances[selExpr.Sel]; isInst {
				return nil, false
			}
			sig, ok := fn.Type().(*gotypes.Signature)
			if !ok || sig.Variadic() || sig.Results().Len() != 1 || sig.Params().Len() != len(call.Args) {
				return nil, false
			}
			if !fl.b.isPlainGoTemplateFunc(fn) {
				return nil, false
			}
			recvGoT := fl.exprConcreteType(selExpr.X)
			if recvGoT == nil {
				return nil, false
			}
			if !isIface {
				if sig.Recv() == nil || fl.b.types.lower(recvGoT) != fl.b.types.lower(sig.Recv().Type()) {
					return nil, false
				}
			}
			recvNode, ok := fl.parseMapValTemplate(selExpr.X, recvGoT, probe, leaves, depth+1)
			if !ok {
				return nil, false
			}
			argNodes := make([]*mapValTpl, len(call.Args))
			for i, aExpr := range call.Args {
				an, ok := fl.parseMapValTemplate(aExpr, sig.Params().At(i).Type(), probe, leaves, depth+1)
				if !ok {
					return nil, false
				}
				argNodes[i] = an
			}
			resGoT := sig.Results().At(0).Type()
			node := &mapValTpl{
				kind:    tplMethodCall,
				dstGoT:  dstGoT,
				dstTID:  dstTID,
				srcGoT:  resGoT,
				srcTID:  fl.b.types.lower(resGoT),
				fnObj:   fn,
				fnSig:   sig,
				isIface: isIface,
				recv:    recvNode,
				args:    argNodes,
			}
			if isIface {
				node.slotKey = fl.ifaceSlotKey(fn)
			} else {
				node.fnSym = fl.b.funcSym(fn)
			}
			return node, true
		}
		if fn, ok := fl.b.info.Uses[selExpr.Sel].(*gotypes.Func); ok && fn != nil {
			return fl.parseMapStaticFuncCallTpl(selExpr.Sel, fn, call, dstGoT, dstTID, probe, leaves, depth+1)
		}
		return nil, false
	}

	// 4c. Same-package direct function call F(...).
	if id, ok := funExpr.(*ast.Ident); ok {
		if fn, ok := fl.b.info.Uses[id].(*gotypes.Func); ok && fn != nil {
			return fl.parseMapStaticFuncCallTpl(id, fn, call, dstGoT, dstTID, probe, leaves, depth+1)
		}
	}
	return nil, false
}

func (fl *funcLowerer) parseMapStaticFuncCallTpl(
	id *ast.Ident,
	fn *gotypes.Func,
	call *ast.CallExpr,
	dstGoT gotypes.Type,
	dstTID TypeID,
	probe *staticInitEncoder,
	leaves *[]mapTplLeaf,
	depth int,
) (*mapValTpl, bool) {
	if _, isInst := fl.b.info.Instances[id]; isInst {
		return nil, false
	}
	if !fl.b.isPlainGoTemplateFunc(fn) || fl.isCVariadicFunc(fn) {
		return nil, false
	}
	sig, ok := fn.Type().(*gotypes.Signature)
	if !ok || sig.Recv() != nil || sig.Variadic() || sig.Results().Len() != 1 || sig.Params().Len() != len(call.Args) {
		return nil, false
	}
	argNodes := make([]*mapValTpl, len(call.Args))
	for i, aExpr := range call.Args {
		an, ok := fl.parseMapValTemplate(aExpr, sig.Params().At(i).Type(), probe, leaves, depth)
		if !ok {
			return nil, false
		}
		argNodes[i] = an
	}
	resGoT := sig.Results().At(0).Type()
	return &mapValTpl{
		kind:   tplCall,
		dstGoT: dstGoT,
		dstTID: dstTID,
		srcGoT: resGoT,
		srcTID: fl.b.types.lower(resGoT),
		fnObj:  fn,
		fnSym:  fl.b.funcSym(fn),
		fnSig:  sig,
		args:   argNodes,
	}, true
}

func (fl *funcLowerer) parseMapStructTpl(
	cl *ast.CompositeLit,
	stGoT gotypes.Type,
	addrOf bool,
	dstGoT gotypes.Type,
	dstTID TypeID,
	probe *staticInitEncoder,
	leaves *[]mapTplLeaf,
	depth int,
) (*mapValTpl, bool) {
	u, ok := gotypes.Unalias(stGoT).Underlying().(*gotypes.Struct)
	if !ok {
		return nil, false
	}
	stTID := fl.b.types.lower(stGoT)
	fields := make([]mapValTplField, 0, len(cl.Elts))
	for i, elt := range cl.Elts {
		var path []int
		var fGoT gotypes.Type
		var valExpr ast.Expr
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			keyID, ok := kv.Key.(*ast.Ident)
			if !ok {
				return nil, false
			}
			valExpr = kv.Value
			for fi := range u.NumFields() {
				if u.Field(fi).Name() == keyID.Name {
					path = []int{fi}
					fGoT = u.Field(fi).Type()
					break
				}
			}
			if len(path) == 0 {
				if obj, idx, _ := gotypes.LookupFieldOrMethod(stGoT, false, fl.b.rawPkg, keyID.Name); obj != nil && len(idx) > 0 {
					if fv, ok := obj.(*gotypes.Var); ok {
						path = idx
						fGoT = fv.Type()
					}
				}
			}
		} else {
			if i >= u.NumFields() {
				return nil, false
			}
			path = []int{i}
			fGoT = u.Field(i).Type()
			valExpr = elt
		}
		if len(path) == 0 || fGoT == nil {
			return nil, false
		}
		if len(path) == 1 && u.Field(path[0]).Name() == "_" {
			if !probe.isPureBlankFieldExpr(valExpr, fGoT) {
				return nil, false
			}
			continue
		}
		fnNode, ok := fl.parseMapValTemplate(valExpr, fGoT, probe, leaves, depth)
		if !ok {
			return nil, false
		}
		fields = append(fields, mapValTplField{path: path, node: fnNode})
	}
	kind := tplStruct
	srcGoT := stGoT
	srcTID := stTID
	if addrOf {
		kind = tplAddrStruct
		srcGoT = gotypes.NewPointer(stGoT)
		srcTID = fl.b.types.ptrTo(stTID)
	}
	return &mapValTpl{
		kind:      kind,
		dstGoT:    dstGoT,
		dstTID:    dstTID,
		srcGoT:    srcGoT,
		srcTID:    srcTID,
		structGoT: stGoT,
		structTID: stTID,
		fields:    fields,
	}, true
}

func writeMapValTplKey(sb *strings.Builder, n *mapValTpl) {
	sb.WriteByte('(')
	sb.WriteString(strconv.Itoa(int(n.kind)))
	sb.WriteByte(':')
	sb.WriteString(strconv.FormatUint(uint64(n.dstTID), 10))
	sb.WriteByte(':')
	sb.WriteString(strconv.FormatUint(uint64(n.srcTID), 10))
	switch n.kind {
	case tplLeaf:
		sb.WriteString("#L")
		sb.WriteString(strconv.Itoa(n.leafIdx))
	case tplStruct, tplAddrStruct:
		sb.WriteString("#S")
		sb.WriteString(strconv.FormatUint(uint64(n.structTID), 10))
		for _, f := range n.fields {
			sb.WriteByte('{')
			for i, p := range f.path {
				if i > 0 {
					sb.WriteByte('.')
				}
				sb.WriteString(strconv.Itoa(p))
			}
			sb.WriteByte('=')
			writeMapValTplKey(sb, f.node)
			sb.WriteByte('}')
		}
	case tplCall:
		sb.WriteString("#C")
		sb.WriteString(n.fnSym)
		for _, a := range n.args {
			writeMapValTplKey(sb, a)
		}
	case tplMethodCall:
		if n.isIface {
			sb.WriteString("#I")
			sb.WriteString(n.slotKey)
		} else {
			sb.WriteString("#M")
			sb.WriteString(n.fnSym)
		}
		writeMapValTplKey(sb, n.recv)
		for _, a := range n.args {
			writeMapValTplKey(sb, a)
		}
	case tplConvert:
		sb.WriteString("#V")
		writeMapValTplKey(sb, n.args[0])
	}
	sb.WriteByte(')')
}

// tryLowerTemplatedMapLit lowers contiguous uniform-shape runs (N >= 6) of a
// non-static map[K]V literal into read-only .rodata columnar leaf tables plus a
// deduplicated package loop helper pkg.$mapfill.N, preserving exact left-to-right
// Go evaluation order and falling back inline for short/non-templated runs.
func (fl *funcLowerer) tryLowerTemplatedMapLit(
	x *ast.CompositeLit,
	litGoT, keyGoT, valGoT gotypes.Type,
	litTID TypeID,
	heapAlloc bool,
) (int, bool) {
	totalN := len(x.Elts)
	if !fl.canStaticLowerLit() || totalN < templatedMapSharedRunMin {
		return 0, false
	}
	keyTID := fl.b.types.lower(keyGoT)
	valTID := fl.b.types.lower(valGoT)
	keyT := fl.b.pkg.Type(keyTID)
	keySz := keyT.Size()
	if keySz <= 0 {
		return 0, false
	}

	disallowFresh := !fl.isTopLevelPkgInit
	// Disable folding reads of mutable package vars in templated map literals:
	// inline entries or tplCall/tplMethodCall evaluations can mutate package
	// variables between map entries, so folding or hoisting their initial
	// payloads into .rodata columns would observe stale values.
	probe := fl.b.newStaticInitEncoder(false, disallowFresh)

	entries := make([]parsedMapEntry, totalN)
	var keyPrefix strings.Builder
	keyPrefix.WriteString(strconv.FormatUint(uint64(litTID), 10))
	keyPrefix.WriteByte('|')
	keyPrefix.WriteString(strconv.FormatUint(uint64(keyTID), 10))
	keyPrefix.WriteByte('|')
	keyPrefix.WriteString(strconv.FormatUint(uint64(valTID), 10))
	keyPrefix.WriteByte('|')
	prefixStr := keyPrefix.String()

	for i, elt := range x.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		entries[i].kv = kv
		kProbe := probe
		kProbe.pending = nil
		kProbe.pendingBoxed = nil
		kProbe.funcValSigs = nil
		kProbe.pendingFuncLits = nil
		kProbe.pendingMethodThunks = nil
		kProbe.pendingGenericInsts = nil
		kb, _, ok := kProbe.encode(kv.Key, keyGoT, false)
		if !ok || int64(len(kb)) != keySz {
			continue
		}
		probe.nextSeq = kProbe.nextSeq
		probe.pendingStr = kProbe.pendingStr
		probe.pendingCstr = kProbe.pendingCstr
		probe.pendingIfaceBox = kProbe.pendingIfaceBox

		var leaves []mapTplLeaf
		tpl, ok := fl.parseMapValTemplate(kv.Value, valGoT, &probe, &leaves, 0)
		if !ok {
			continue
		}
		var sb strings.Builder
		sb.WriteString(prefixStr)
		writeMapValTplKey(&sb, tpl)
		entries[i].tpl = tpl
		entries[i].tplKey = sb.String()
		entries[i].leaves = leaves
	}

	minRunFor := func(tpl *mapValTpl) int {
		if fl.b.canShareMapFillHelper(litGoT, keyGoT, valGoT, tpl) {
			return templatedMapSharedRunMin
		}
		return templatedMapRunMin
	}

	hasRun := false
	for i := 0; i < totalN; {
		k := entries[i].tplKey
		if k == "" {
			i++
			continue
		}
		j := i + 1
		for j < totalN && entries[j].tplKey == k {
			j++
		}
		if j-i >= minRunFor(entries[i].tpl) {
			hasRun = true
			break
		}
		i = j
	}
	if !hasRun {
		return 0, false
	}

	intTID := fl.b.types.basic(TypeInt)
	hintV := fl.emitConstInt(intTID, int64(totalN))
	res, _ := fl.emitMemTuple(OpMapMake, 0, 0, litTID, 0, []TypeID{litTID}, x.Pos(), hintV)
	mVal := res[0]

	emitInline := func(idx int) {
		kv := entries[idx].kv
		if kv == nil {
			return
		}
		k := fl.lowerExprAs(kv.Key, keyGoT)
		v := fl.lowerExprAs(kv.Value, valGoT)
		fl.emitMemTuple(OpMapAssign, 0, 0, 0, 0, nil, kv.Pos(), mVal, k, v)
	}

	for i := 0; i < totalN; {
		k := entries[i].tplKey
		if k == "" {
			emitInline(i)
			i++
			continue
		}
		j := i + 1
		for j < totalN && entries[j].tplKey == k {
			j++
		}
		if j-i < minRunFor(entries[i].tpl) {
			for r := i; r < j; r++ {
				emitInline(r)
			}
			i = j
			continue
		}
		if !fl.emitTemplatedMapRun(mVal, litGoT, keyGoT, valGoT, litTID, keyTID, entries[i:j], disallowFresh) {
			for r := i; r < j; r++ {
				emitInline(r)
			}
		}
		i = j
	}

	if heapAlloc {
		ptr := fl.emitHeapAlloc(litTID, x.Pos())
		fl.emitStore(ptr, mVal, x.Pos())
		return ptr, true
	}
	return mVal, true
}
