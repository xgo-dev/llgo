package goir

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strconv"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/types"
)

const (
	staticSeqLitMinElts    = 4
	staticMapLitMinEntries = 6
	staticSeqLitMaxBytes   = 1 << 20
	staticMapLitMaxBytes   = 4 << 20
)

type staticGlobalPayload struct {
	typeID      TypeID
	data        []byte
	relocs      []GlobalReloc
	funcValSigs map[string]TypeID
	boxed       []pendingStaticBoxed
}

type pendingStaticGlobalInit struct {
	data        []byte
	relocs      []GlobalReloc
	backing     []Global
	funcValSigs map[string]TypeID
	boxed       []pendingStaticBoxed
}

type mapInitHelperKey struct {
	mapTID TypeID
	keyTID TypeID
	valTID TypeID
}

func canCacheStaticVarPayload(t Type, dataLen int64) bool {
	if !t.Valid() || t.Size() <= 0 || dataLen != t.Size() {
		return false
	}
	switch t.Kind() {
	case TypeString, TypeSlice, TypeFunc, TypeInterface:
		// Never fold package-level string vars (preserves -ldflags -X overrides),
		// raw-bytes top-level slice globals, or func/interface vars (handled by
		// summary_globals immutable-global analysis).
		return false
	default:
		return true
	}
}

func (b *pkgBuilder) recordStaticRelocRefs(ownerSym string, rs []GlobalReloc, funcValSigs map[string]TypeID) {
	if len(rs) == 0 {
		return
	}
	refs := make([]string, 0, len(rs))
	for _, rel := range rs {
		if rel.Sym != "" {
			refs = append(refs, rel.Sym)
		}
		if rel.Kind == GlobalRelocFuncVal {
			b.staticFuncValSigs = append(b.staticFuncValSigs, pendingStaticFuncValSig{
				ownerSym:  ownerSym,
				targetSym: rel.Sym,
				sigTypeID: funcValSigs[rel.Sym],
			})
		}
	}
	b.globalInitRefs[ownerSym] = append(b.globalInitRefs[ownerSym], refs...)
}

// isPureInitExpr reports whether expr is guaranteed not to invoke arbitrary
// user code or mutate any package-level variable during package initialization.
func (b *pkgBuilder) isPureInitExpr(expr ast.Expr) bool {
	if expr == nil {
		return true
	}
	pure := true
	ast.Inspect(expr, func(n ast.Node) bool {
		if !pure || n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.BasicLit, *ast.Ident, *ast.ParenExpr, *ast.CompositeLit, *ast.KeyValueExpr,
			*ast.SelectorExpr, *ast.IndexExpr, *ast.IndexListExpr, *ast.SliceExpr,
			*ast.BinaryExpr, *ast.StarExpr,
			*ast.ArrayType, *ast.StructType, *ast.MapType, *ast.FuncType,
			*ast.InterfaceType, *ast.ChanType, *ast.FieldList, *ast.Field, *ast.Ellipsis:
			return true
		case *ast.FuncLit:
			// Constructing a closure without invoking it does not execute its body.
			return false
		case *ast.UnaryExpr:
			if x.Op == token.ARROW {
				pure = false
				return false
			}
			return true
		case *ast.CallExpr:
			funExpr := ast.Unparen(x.Fun)
			if ftv, ok := b.info.Types[funExpr]; ok && ftv.IsType() {
				return true
			}
			if id, ok := funExpr.(*ast.Ident); ok {
				if bi, ok := b.info.Uses[id].(*gotypes.Builtin); ok && bi != nil {
					switch bi.Name() {
					case "len", "cap", "complex", "real", "imag", "min", "max", "make", "new":
						return true
					}
				}
			}
			pure = false
			return false
		default:
			pure = false
			return false
		}
	})
	return pure
}

// isTrivialNoPanicBlankInit reports whether expr is a provably side-effect-free,
// non-panicking compile-time assertion initializer (e.g. `var _ io.Reader = (*T)(nil)`
// or `var _ fs.StatFS = dirFS("")`) whose discarded value can be omitted from pkg.init.
func (b *pkgBuilder) isTrivialNoPanicBlankInit(expr ast.Expr) bool {
	if expr == nil {
		return true
	}
	switch x := expr.(type) {
	case *ast.ParenExpr:
		return b.isTrivialNoPanicBlankInit(x.X)
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		if tv, ok := b.info.Types[x]; ok && (tv.Value != nil || tv.IsNil()) {
			return true
		}
		return false
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			if cl, ok := x.X.(*ast.CompositeLit); ok {
				return b.isTrivialNoPanicBlankInit(cl)
			}
		}
		return false
	case *ast.CompositeLit:
		if tv, ok := b.info.Types[x]; ok && tv.Type != nil {
			if mt, isMap := gotypes.Unalias(tv.Type).Underlying().(*gotypes.Map); isMap && typeContainsInterface(mt.Key(), nil) {
				return false
			}
		}
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if !b.isTrivialNoPanicBlankInit(kv.Value) {
					return false
				}
			} else if !b.isTrivialNoPanicBlankInit(elt) {
				return false
			}
		}
		return true
	case *ast.CallExpr:
		if len(x.Args) == 1 {
			if tv, ok := b.info.Types[x.Fun]; ok && tv.IsType() {
				if b.isPanickingConversion(tv.Type, x.Args[0]) {
					return false
				}
				return b.isTrivialNoPanicBlankInit(x.Args[0])
			}
		}
		return false
	}
	return false
}

// precomputeStaticGlobalInits evaluates static initializers in dependency order
// (b.info.InitOrder) while tracking whether earlier initializers could have
// mutated any package variable. During the clean prefix, immutable same-package
// var aliases (such as unicode.Lu = _Lu) fold directly into static relocations.
func (b *pkgBuilder) precomputeStaticGlobalInits() map[*gotypes.Var]*pendingStaticGlobalInit {
	results := make(map[*gotypes.Var]*pendingStaticGlobalInit, len(b.info.InitOrder))
	cleanPrefix := true
	for _, initItem := range b.info.InitOrder {
		if len(initItem.Lhs) != 1 {
			cleanPrefix = false
			continue
		}
		v := initItem.Lhs[0]
		if v == nil || v.Name() == "_" {
			if !b.isPureInitExpr(initItem.Rhs) {
				cleanPrefix = false
			}
			continue
		}
		if b.varBuiltin(v) != directive.BuiltinNone || len(b.varEmbeds[v]) > 0 {
			continue
		}
		var external, weak bool
		var storage types.StorageClass
		if obj := b.tpkg.Object(v); obj != nil {
			storage = obj.StorageClass()
			weak = obj.IsWeak()
			if ls, ok := obj.LinkSpec(); ok && ls.IsForeign() {
				external = true
			}
		}
		if external {
			if !b.isPureInitExpr(initItem.Rhs) {
				cleanPrefix = false
			}
			continue
		}
		if initItem.Rhs != nil {
			if data, relocs, backing, funcValSigs, boxed, ok := b.encodeTopLevelStaticInit(initItem.Rhs, v.Type(), cleanPrefix); ok {
				results[v] = &pendingStaticGlobalInit{
					data:        data,
					relocs:      relocs,
					backing:     backing,
					funcValSigs: funcValSigs,
					boxed:       boxed,
				}
				b.staticInitVars[v] = true
				tid := b.types.lower(v.Type())
				t := b.pkg.Type(tid)
				if cleanPrefix && !weak && storage == 0 && canCacheStaticVarPayload(t, int64(len(data))) {
					b.staticVarPayloads[v] = staticGlobalPayload{
						typeID:      tid,
						data:        data,
						relocs:      relocs,
						funcValSigs: funcValSigs,
						boxed:       boxed,
					}
				}
				continue
			}
		}
		if !b.isPureInitExpr(initItem.Rhs) {
			cleanPrefix = false
		}
	}
	return results
}

func (fl *funcLowerer) recordInitExtraRef(sym string) {
	if fl.trackInitRefs && sym != "" {
		fl.initExtraRefs = append(fl.initExtraRefs, sym)
	}
}

func (fl *funcLowerer) isLiteralZeroVal(vid int) bool {
	if vid <= 0 || vid >= len(fl.vals) {
		return false
	}
	v := fl.vals[vid]
	switch v.op {
	case OpConstInt, OpConstFloat:
		return v.auxInt == 0
	case OpConstNil, OpConstZero:
		return true
	case OpConstString:
		return fl.b.pkg.Symbol(v.auxSym) == ""
	default:
		return false
	}
}

func (fl *funcLowerer) canStaticLowerLit() bool {
	return len(fl.subst) == 0 && !fl.b.inExternalGeneric
}

func (fl *funcLowerer) commitStaticConstGlobal(g Global, enc *staticInitEncoder) {
	fl.b.pkg.AddGlobal(g)
	fl.b.recordStaticRelocRefs(g.Sym, g.relocs, enc.funcValSigs)
	if len(enc.pendingBoxed) > 0 {
		fl.b.recordGlobalBoxed(g.Sym, enc.pendingBoxed)
		for _, pb := range enc.pendingBoxed {
			fl.recordBoxedConcrete(pb.concreteTID, pb.concreteGoT)
		}
	}
	backing := enc.commit()
	for _, bg := range backing {
		fl.b.pkg.AddGlobal(bg)
		fl.b.recordStaticRelocRefs(bg.Sym, bg.relocs, enc.funcValSigs)
	}
	fl.recordInitExtraRef(g.Sym)
}

func (e *staticInitEncoder) allocPrefixedSym(prefix string) string {
	sym := e.b.pkg.PkgPath() + "." + prefix + strconv.Itoa(e.nextSeq)
	e.nextSeq++
	return sym
}

// isPureBlankFieldExpr probes whether a blank '_' struct field initializer is
// side-effect-free and non-panicking on a scratch encoder copy so no aux
// globals or thunks leak.
func (e *staticInitEncoder) isPureBlankFieldExpr(valExpr ast.Expr, fGoT gotypes.Type) bool {
	probe := *e
	probe.pending = nil
	probe.pendingCstr = nil
	probe.pendingStr = nil
	probe.pendingIfaceBox = nil
	probe.pendingBoxed = nil
	probe.funcValSigs = nil
	probe.pendingFuncLits = nil
	probe.pendingMethodThunks = nil
	probe.pendingGenericInsts = nil
	_, _, ok := probe.encode(valExpr, fGoT, false)
	return ok
}

// tryLowerStaticStructOrArrayLit lowers a pure constant struct or array
// composite literal to a read-only .rodata template global, avoiding
// element-by-element store/write-barrier bloat in functions and pkg.init.
func (fl *funcLowerer) tryLowerStaticStructOrArrayLit(x *ast.CompositeLit, litGoT gotypes.Type, litTID TypeID, heapAlloc bool) (int, bool) {
	if !fl.canStaticLowerLit() || len(x.Elts) < staticSeqLitMinElts {
		return 0, false
	}
	t := fl.b.pkg.Type(litTID)
	sz := t.Size()
	if sz <= 0 || sz > staticSeqLitMaxBytes {
		return 0, false
	}
	switch t.Kind() {
	case TypeArray:
		elemSz := t.Elem().Size()
		if sz > 256 && int64(len(x.Elts))*elemSz*4 < sz {
			return 0, false
		}
	case TypeStruct:
		if sz > 256 && structLitInitBytes(x, litGoT, t)*4 < sz {
			return 0, false
		}
	}
	enc := fl.b.newStaticInitEncoder(fl.allowPkgVarRead, !fl.isTopLevelPkgInit)
	data, relocs, ok := enc.encodeComposite(x, litGoT, t, false)
	if !ok || int64(len(data)) != sz {
		return 0, false
	}
	sym := enc.allocPrefixedSym("$lit.")
	g := Global{
		Sym:      sym,
		TypeID:   litTID,
		Const:    true,
		Internal: true,
		Align:    int32(max(t.Align(), 1)),
	}
	g.SetData(data)
	g.SetRelocs(relocs)
	fl.commitStaticConstGlobal(g, &enc)

	srcPtr := fl.emit(irVal{
		op:     OpGlobalAddr,
		typeID: fl.b.types.ptrTo(litTID),
		auxSym: fl.b.internSym(sym),
		pos:    x.Pos(),
		slotID: -1,
	})
	if !heapAlloc {
		return fl.emitLoad(litTID, srcPtr, x.Pos()), true
	}
	dstPtr := fl.emitHeapAlloc(litTID, x.Pos())
	szVal := fl.emitConstInt(fl.b.types.basic(TypeInt), sz)
	fl.emitMemTuple(OpMemCopy, 0, 0, 0, 0, nil, x.Pos(), dstPtr, srcPtr, szVal)
	return dstPtr, true
}

// tryLowerStaticSliceLit lowers a pure constant slice literal []T{...} into a
// read-only .rodata backing array + OpSliceMake + single OpMemCopy.
func (fl *funcLowerer) tryLowerStaticSliceLit(
	x *ast.CompositeLit,
	litTID TypeID,
	elemGoT gotypes.Type,
	elemTID TypeID,
	elemPtrTID TypeID,
	indices []int64,
	valExprs []ast.Expr,
	maxLen int64,
	heapAlloc bool,
) (int, bool) {
	if !fl.canStaticLowerLit() || len(x.Elts) < staticSeqLitMinElts || maxLen <= 0 {
		return 0, false
	}
	elemT := fl.b.pkg.Type(elemTID)
	elemSz := elemT.Size()
	if elemSz <= 0 || maxLen > staticSeqLitMaxBytes/elemSz {
		return 0, false
	}
	totalBytes := maxLen * elemSz
	if totalBytes > 256 && int64(len(x.Elts))*elemSz*4 < totalBytes {
		return 0, false
	}

	enc := fl.b.newStaticInitEncoder(fl.allowPkgVarRead, !fl.isTopLevelPkgInit)
	buf := make([]byte, totalBytes)
	var relocs []GlobalReloc
	for i, valExpr := range valExprs {
		eb, er, ok := enc.encode(valExpr, elemGoT, false)
		if !ok || int64(len(eb)) != elemSz {
			return 0, false
		}
		off := indices[i] * elemSz
		copy(buf[off:off+elemSz], eb)
		for _, r := range er {
			r.Offset += off
			relocs = append(relocs, r)
		}
	}

	sym := enc.allocPrefixedSym("$lit.")
	g := Global{
		Sym:       sym,
		TypeID:    elemTID,
		ElemCount: maxLen,
		Const:     true,
		Internal:  true,
		Align:     int32(max(elemT.Align(), 1)),
	}
	g.SetData(buf)
	g.SetRelocs(relocs)
	fl.commitStaticConstGlobal(g, &enc)

	intTID := fl.b.types.basic(TypeInt)
	lenV := fl.emitConstInt(intTID, maxLen)
	res, _ := fl.emitMemTuple(OpSliceMake, 0, 0, litTID, 0, []TypeID{litTID}, x.Pos(), lenV, lenV)
	slVal := res[0]
	basePtr := fl.emit(irVal{op: OpSlicePtr, typeID: elemPtrTID, args: []int{slVal}, pos: x.Pos(), slotID: -1})
	srcPtr := fl.emit(irVal{op: OpGlobalAddr, typeID: elemPtrTID, auxSym: fl.b.internSym(sym), pos: x.Pos(), slotID: -1})
	szVal := fl.emitConstInt(intTID, totalBytes)
	fl.emitMemTuple(OpMemCopy, 0, 0, 0, 0, nil, x.Pos(), basePtr, srcPtr, szVal)

	if heapAlloc {
		ptr := fl.emitHeapAlloc(litTID, x.Pos())
		fl.emitStore(ptr, slVal, x.Pos())
		return ptr, true
	}
	return slVal, true
}

// tryLowerStaticMapLit lowers a large pure constant map[K]V{...} literal into
// read-only .rodata key/value tables plus a single call to a shared compact
// package helper that populates the map in a loop.
func (fl *funcLowerer) tryLowerStaticMapLit(x *ast.CompositeLit, litGoT, keyGoT, valGoT gotypes.Type, litTID TypeID, heapAlloc bool) (int, bool) {
	n := int64(len(x.Elts))
	if !fl.canStaticLowerLit() || n < staticMapLitMinEntries {
		return 0, false
	}
	keyTID := fl.b.types.lower(keyGoT)
	valTID := fl.b.types.lower(valGoT)
	keyT := fl.b.pkg.Type(keyTID)
	valT := fl.b.pkg.Type(valTID)
	keySz := keyT.Size()
	valSz := valT.Size()
	if keySz <= 0 || valSz < 0 {
		return 0, false
	}
	if n > staticMapLitMaxBytes/(keySz+valSz) {
		return 0, false
	}

	enc := fl.b.newStaticInitEncoder(fl.allowPkgVarRead, !fl.isTopLevelPkgInit)
	kBuf := make([]byte, n*keySz)
	var kRelocs []GlobalReloc
	var vBuf []byte
	var vRelocs []GlobalReloc
	if valSz > 0 {
		vBuf = make([]byte, n*valSz)
	}
	for i, elt := range x.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			return 0, false
		}
		kb, kr, ok := enc.encode(kv.Key, keyGoT, false)
		if !ok || int64(len(kb)) != keySz {
			return 0, false
		}
		kOff := int64(i) * keySz
		copy(kBuf[kOff:kOff+keySz], kb)
		for _, r := range kr {
			r.Offset += kOff
			kRelocs = append(kRelocs, r)
		}

		vb, vr, ok := enc.encode(kv.Value, valGoT, false)
		if !ok || int64(len(vb)) != valSz {
			return 0, false
		}
		if valSz > 0 {
			vOff := int64(i) * valSz
			copy(vBuf[vOff:vOff+valSz], vb)
			for _, r := range vr {
				r.Offset += vOff
				vRelocs = append(vRelocs, r)
			}
		}
	}

	kSym := enc.allocPrefixedSym("$mapk.")
	kGlob := Global{
		Sym:       kSym,
		TypeID:    keyTID,
		ElemCount: n,
		Const:     true,
		Internal:  true,
		Align:     int32(max(keyT.Align(), 1)),
	}
	kGlob.SetData(kBuf)
	kGlob.SetRelocs(kRelocs)

	var vSym string
	var vGlob Global
	if valSz > 0 {
		vSym = enc.allocPrefixedSym("$mapv.")
		vGlob = Global{
			Sym:       vSym,
			TypeID:    valTID,
			ElemCount: n,
			Const:     true,
			Internal:  true,
			Align:     int32(max(valT.Align(), 1)),
		}
		vGlob.SetData(vBuf)
		vGlob.SetRelocs(vRelocs)
	}

	backing := enc.commit()
	fl.b.pkg.AddGlobal(kGlob)
	fl.b.recordStaticRelocRefs(kSym, kGlob.relocs, enc.funcValSigs)
	fl.recordInitExtraRef(kSym)
	if valSz > 0 {
		fl.b.pkg.AddGlobal(vGlob)
		fl.b.recordStaticRelocRefs(vSym, vGlob.relocs, enc.funcValSigs)
		fl.recordInitExtraRef(vSym)
	}
	if len(enc.pendingBoxed) > 0 {
		fl.b.recordGlobalBoxed(kSym, enc.pendingBoxed)
		for _, pb := range enc.pendingBoxed {
			fl.recordBoxedConcrete(pb.concreteTID, pb.concreteGoT)
		}
	}
	for _, bg := range backing {
		fl.b.pkg.AddGlobal(bg)
		fl.b.recordStaticRelocRefs(bg.Sym, bg.relocs, enc.funcValSigs)
	}

	helperSym, err := fl.b.getOrBuildMapInitHelper(litGoT, keyGoT, valGoT, litTID, keyTID, valTID)
	if err != nil {
		fl.setErr(err)
		return 0, false
	}
	fl.recordInitExtraRef(helperSym)

	intTID := fl.b.types.basic(TypeInt)
	nVal := fl.emitConstInt(intTID, n)
	keySliceTID := fl.b.types.lower(gotypes.NewSlice(keyGoT))
	kAddr := fl.emit(irVal{op: OpGlobalAddr, typeID: fl.b.types.ptrTo(keyTID), auxSym: fl.b.internSym(kSym), pos: x.Pos(), slotID: -1})
	kSlRes, _ := fl.emitMemTuple(OpSliceMake, 0, 0, keySliceTID, 0, []TypeID{keySliceTID}, x.Pos(), kAddr, nVal, nVal)
	callArgs := []int{kSlRes[0]}
	if valSz > 0 {
		valSliceTID := fl.b.types.lower(gotypes.NewSlice(valGoT))
		vAddr := fl.emit(irVal{op: OpGlobalAddr, typeID: fl.b.types.ptrTo(valTID), auxSym: fl.b.internSym(vSym), pos: x.Pos(), slotID: -1})
		vSlRes, _ := fl.emitMemTuple(OpSliceMake, 0, 0, valSliceTID, 0, []TypeID{valSliceTID}, x.Pos(), vAddr, nVal, nVal)
		callArgs = append(callArgs, vSlRes[0])
	}
	res := fl.emitDirectCall(helperSym, []TypeID{litTID}, callArgs, x.Pos())
	mVal := res[0]
	if heapAlloc {
		ptr := fl.emitHeapAlloc(litTID, x.Pos())
		fl.emitStore(ptr, mVal, x.Pos())
		return ptr, true
	}
	return mVal, true
}

func (b *pkgBuilder) getOrBuildMapInitHelper(mapGoT, keyGoT, valGoT gotypes.Type, mapTID, keyTID, valTID TypeID) (string, error) {
	key := mapInitHelperKey{mapTID: mapTID, keyTID: keyTID, valTID: valTID}
	if sym, ok := b.mapInitHelpers[key]; ok {
		return sym, nil
	}
	pol := b.basePkgPolicy() | PolicyNoInline | PolicySkipCrossInl
	var sym string
	if shareSym, ok := b.canonicalSharedMapInitSym(mapGoT, keyGoT, valGoT); ok {
		sym = shareSym
		pol |= PolicyLinkOnce
	} else {
		sym = fmt.Sprintf("%s.$mapinit.%d", b.pkg.PkgPath(), len(b.mapInitHelpers))
	}
	b.mapInitHelpers[key] = sym
	if b.pkg.Func(sym).Valid() {
		return sym, nil
	}

	hasVals := b.pkg.Type(valTID).Size() > 0
	keySliceGoT := gotypes.NewSlice(keyGoT)
	keySliceTID := b.types.lower(keySliceGoT)
	params := []*gotypes.Var{gotypes.NewParam(token.NoPos, b.rawPkg, "keys", keySliceGoT)}
	var valSliceTID TypeID
	if hasVals {
		valSliceGoT := gotypes.NewSlice(valGoT)
		valSliceTID = b.types.lower(valSliceGoT)
		params = append(params, gotypes.NewParam(token.NoPos, b.rawPkg, "vals", valSliceGoT))
	}
	resVars := []*gotypes.Var{gotypes.NewParam(token.NoPos, b.rawPkg, "", mapGoT)}
	sig := gotypes.NewSignatureType(nil, nil, nil, gotypes.NewTuple(params...), gotypes.NewTuple(resVars...), false)
	sigID := b.types.lowerFuncSig(sig, directive.CallConvGo, false, false)

	hfl := newFuncLowerer(b, sym, sig, sigID, pol, nil, nil)
	intTID := b.types.basic(TypeInt)
	boolTID := b.types.basic(TypeBool)
	keyPtrTID := b.types.ptrTo(keyTID)

	keysParam := hfl.emit(irVal{op: OpParam, typeID: keySliceTID, auxInt: 0, slotID: -1})
	var valsParam, valsBase int
	var valPtrTID TypeID
	if hasVals {
		valsParam = hfl.emit(irVal{op: OpParam, typeID: valSliceTID, auxInt: 1, slotID: -1})
	}

	nVal := hfl.emit(irVal{op: OpSliceLen, typeID: intTID, args: []int{keysParam}, slotID: -1})
	mRes, _ := hfl.emitMemTuple(OpMapMake, 0, 0, mapTID, 0, []TypeID{mapTID}, token.NoPos, nVal)
	mVal := mRes[0]
	keysBase := hfl.emit(irVal{op: OpSlicePtr, typeID: keyPtrTID, args: []int{keysParam}, slotID: -1})
	if hasVals {
		valPtrTID = b.types.ptrTo(valTID)
		valsBase = hfl.emit(irVal{op: OpSlicePtr, typeID: valPtrTID, args: []int{valsParam}, slotID: -1})
	}

	idxSlot := hfl.emitAllocInEntry(intTID, gotypes.Typ[gotypes.Int])
	zeroInt := hfl.emitConstInt(intTID, 0)
	hfl.emitStore(idxSlot.ptrVal, zeroInt, token.NoPos)

	condBlk := hfl.newBlock()
	bodyBlk := hfl.newBlock()
	doneBlk := hfl.newBlock()
	hfl.termPlain(condBlk)

	hfl.curBlk = condBlk
	curI := hfl.emitLoad(intTID, idxSlot.ptrVal, token.NoPos)
	cond := hfl.emit(irVal{op: OpCmpLT, typeID: boolTID, args: []int{curI, nVal}, slotID: -1})
	hfl.termIf(cond, bodyBlk, doneBlk)

	hfl.curBlk = bodyBlk
	kPtr := hfl.emit(irVal{op: OpIndexAddr, typeID: keyPtrTID, args: []int{keysBase, curI}, slotID: -1})
	kVal := hfl.emitLoad(keyTID, kPtr, token.NoPos)
	var vVal int
	if hasVals {
		vPtr := hfl.emit(irVal{op: OpIndexAddr, typeID: valPtrTID, args: []int{valsBase, curI}, slotID: -1})
		vVal = hfl.emitLoad(valTID, vPtr, token.NoPos)
	} else {
		vVal = hfl.emitZeroValue(valTID)
	}
	hfl.emitMemTuple(OpMapAssign, 0, 0, 0, 0, nil, token.NoPos, mVal, kVal, vVal)
	oneInt := hfl.emitConstInt(intTID, 1)
	nextI := hfl.emit(irVal{op: OpAdd, typeID: intTID, args: []int{curI, oneInt}, slotID: -1})
	hfl.emitStore(idxSlot.ptrVal, nextI, token.NoPos)
	hfl.termPlain(condBlk)

	hfl.curBlk = doneBlk
	hfl.termRet(mVal)

	if err := hfl.finish(); err != nil {
		return "", err
	}
	return sym, nil
}

func buildInternalGlobalSet(p *Package) map[string]bool {
	var out map[string]bool
	for i := range p.NumGlobals() {
		g := p.Global(i)
		if g.Internal && g.Sym != "" {
			if out == nil {
				out = make(map[string]bool, 8)
			}
			out[g.Sym] = true
		}
	}
	return out
}

func structLitInitBytes(x *ast.CompositeLit, litGoT gotypes.Type, t Type) int64 {
	stU, ok := gotypes.Unalias(litGoT).Underlying().(*gotypes.Struct)
	if !ok || stU.NumFields() != t.NumFields() {
		return 0
	}
	var total int64
	for i, elt := range x.Elts {
		fi := i
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			id, ok := kv.Key.(*ast.Ident)
			if !ok {
				return 0
			}
			fi = -1
			for j := range stU.NumFields() {
				if stU.Field(j).Name() == id.Name {
					fi = j
					break
				}
			}
			if fi < 0 {
				return 0
			}
		}
		if fi < 0 || fi >= t.NumFields() || t.Field(fi).Name == "_" {
			continue
		}
		total += t.FieldType(fi).Size()
	}
	return total
}
