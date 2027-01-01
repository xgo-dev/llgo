package goir

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/token"
	gotypes "go/types"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

func (b *pkgBuilder) isShareableMapHelperType(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	name := canonicalTypeName(t, b.localNamedScope)
	return name != "" && !strings.ContainsRune(name, '\u00b7')
}

func (b *pkgBuilder) canonicalSharedMapInitSym(mapGoT, keyGoT, valGoT gotypes.Type) (string, bool) {
	if b.basePkgPolicy() != 0 || b.pkg.Policy().IsRuntimePkg() {
		return "", false
	}
	if !b.isShareableMapHelperType(mapGoT) || !b.isShareableMapHelperType(keyGoT) || !b.isShareableMapHelperType(valGoT) {
		return "", false
	}
	// Only deduplicate across packages when every type is universal or exported
	// (no package-unexported named types whose canonical Go names are only
	// reachable within their defining package anyway).
	if containsUnexportedPkgType(mapGoT, nil) || containsUnexportedPkgType(keyGoT, nil) || containsUnexportedPkgType(valGoT, nil) {
		return "", false
	}
	raw := fmt.Sprintf("mapinit|%s|%s|%s",
		canonicalTypeName(mapGoT, b.localNamedScope),
		canonicalTypeName(keyGoT, b.localNamedScope),
		canonicalTypeName(valGoT, b.localNamedScope),
	)
	sum := sha256.Sum256([]byte(raw))
	return "llgo.lit.$mapinit." + hex.EncodeToString(sum[:8]), true
}

func (b *pkgBuilder) canShareMapFillHelper(mapGoT, keyGoT, valGoT gotypes.Type, tpl *mapValTpl) bool {
	if b.basePkgPolicy() != 0 || b.pkg.Policy().IsRuntimePkg() || tpl == nil {
		return false
	}
	if !b.isShareableMapHelperType(mapGoT) || !b.isShareableMapHelperType(keyGoT) || !b.isShareableMapHelperType(valGoT) {
		return false
	}
	if containsUnexportedPkgType(mapGoT, nil) || containsUnexportedPkgType(keyGoT, nil) || containsUnexportedPkgType(valGoT, nil) {
		return false
	}
	var walk func(n *mapValTpl) bool
	walk = func(n *mapValTpl) bool {
		if n == nil {
			return false
		}
		if !b.isShareableMapHelperType(n.dstGoT) || !b.isShareableMapHelperType(n.srcGoT) ||
			containsUnexportedPkgType(n.dstGoT, nil) || containsUnexportedPkgType(n.srcGoT, nil) {
			return false
		}
		switch n.kind {
		case tplStruct, tplAddrStruct:
			if !b.isShareableMapHelperType(n.structGoT) || containsUnexportedPkgType(n.structGoT, nil) {
				return false
			}
			for _, f := range n.fields {
				if !walk(f.node) {
					return false
				}
			}
		case tplCall:
			if n.fnObj == nil || !n.fnObj.Exported() {
				return false
			}
			for _, a := range n.args {
				if !walk(a) {
					return false
				}
			}
		case tplMethodCall:
			if n.fnObj == nil || !n.fnObj.Exported() || !walk(n.recv) {
				return false
			}
			for _, a := range n.args {
				if !walk(a) {
					return false
				}
			}
		case tplConvert:
			if !walk(n.args[0]) {
				return false
			}
		}
		return true
	}
	return walk(tpl)
}

func (b *pkgBuilder) writeCanonicalMapValTpl(sb *strings.Builder, n *mapValTpl) {
	sb.WriteByte('(')
	sb.WriteString(strconv.Itoa(int(n.kind)))
	sb.WriteByte(':')
	sb.WriteString(canonicalTypeName(n.dstGoT, b.localNamedScope))
	sb.WriteByte(':')
	sb.WriteString(canonicalTypeName(n.srcGoT, b.localNamedScope))
	switch n.kind {
	case tplLeaf:
		sb.WriteString("#L")
		sb.WriteString(strconv.Itoa(n.leafIdx))
	case tplStruct, tplAddrStruct:
		sb.WriteString("#S")
		sb.WriteString(canonicalTypeName(n.structGoT, b.localNamedScope))
		for _, f := range n.fields {
			sb.WriteByte('{')
			for i, p := range f.path {
				if i > 0 {
					sb.WriteByte('.')
				}
				sb.WriteString(strconv.Itoa(p))
			}
			sb.WriteByte('=')
			b.writeCanonicalMapValTpl(sb, f.node)
			sb.WriteByte('}')
		}
	case tplCall:
		sb.WriteString("#C")
		sb.WriteString(n.fnSym)
		for _, a := range n.args {
			b.writeCanonicalMapValTpl(sb, a)
		}
	case tplMethodCall:
		if n.isIface {
			sb.WriteString("#I")
			sb.WriteString(n.slotKey)
		} else {
			sb.WriteString("#M")
			sb.WriteString(n.fnSym)
		}
		b.writeCanonicalMapValTpl(sb, n.recv)
		for _, a := range n.args {
			b.writeCanonicalMapValTpl(sb, a)
		}
	case tplConvert:
		sb.WriteString("#V")
		b.writeCanonicalMapValTpl(sb, n.args[0])
	}
	sb.WriteByte(')')
}

func containsUnexportedPkgType(t gotypes.Type, seen map[gotypes.Type]bool) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if seen[u] {
		return false
	}
	switch x := u.(type) {
	case *gotypes.Named:
		if obj := x.Obj(); obj != nil && obj.Pkg() != nil && !obj.Exported() {
			return true
		}
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		for i := range x.TypeArgs().Len() {
			if containsUnexportedPkgType(x.TypeArgs().At(i), seen) {
				return true
			}
		}
	case *gotypes.Pointer:
		return containsUnexportedPkgType(x.Elem(), seen)
	case *gotypes.Slice:
		return containsUnexportedPkgType(x.Elem(), seen)
	case *gotypes.Array:
		return containsUnexportedPkgType(x.Elem(), seen)
	case *gotypes.Map:
		return containsUnexportedPkgType(x.Key(), seen) || containsUnexportedPkgType(x.Elem(), seen)
	case *gotypes.Chan:
		return containsUnexportedPkgType(x.Elem(), seen)
	case *gotypes.Struct:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		for i := range x.NumFields() {
			f := x.Field(i)
			if f.Name() != "_" && !f.Exported() {
				return true
			}
			if containsUnexportedPkgType(f.Type(), seen) {
				return true
			}
		}
	case *gotypes.Interface:
		if seen == nil {
			seen = make(map[gotypes.Type]bool)
		}
		seen[u] = true
		for i := range x.NumMethods() {
			m := x.Method(i)
			if !m.Exported() || containsUnexportedPkgType(m.Type(), seen) {
				return true
			}
		}
		for i := range x.NumEmbeddeds() {
			if containsUnexportedPkgType(x.EmbeddedType(i), seen) {
				return true
			}
		}
	case *gotypes.Signature:
		if x.Params() != nil {
			for i := range x.Params().Len() {
				if containsUnexportedPkgType(x.Params().At(i).Type(), seen) {
					return true
				}
			}
		}
		if x.Results() != nil {
			for i := range x.Results().Len() {
				if containsUnexportedPkgType(x.Results().At(i).Type(), seen) {
					return true
				}
			}
		}
	}
	return false
}

func canHoistTplLeafType(t Type) bool {
	if !t.Valid() || t.Size() == 0 {
		return true
	}
	switch t.Kind() {
	case TypeBool, TypeInt, TypeInt8, TypeInt16, TypeInt32, TypeInt64,
		TypeUint, TypeUint8, TypeUint16, TypeUint32, TypeUint64, TypeUintptr,
		TypeFloat32, TypeFloat64, TypeComplex64, TypeComplex128,
		TypeString, TypeFunc, TypeInterface:
		return true
	default:
		return false
	}
}

func (fl *funcLowerer) emitTemplatedMapRun(
	mVal int,
	litGoT, keyGoT, valGoT gotypes.Type,
	litTID, keyTID TypeID,
	run []parsedMapEntry,
	disallowFresh bool,
) bool {
	runN := int64(len(run))
	keyT := fl.b.pkg.Type(keyTID)
	keySz := keyT.Size()
	nLeaves := len(run[0].leaves)

	// Detect run-invariant (hoisted) and zero-sized leaves from probe outputs.
	var hoistedMask uint64
	var zeroMask uint64
	totalRowBytes := keySz
	for li := range nLeaves {
		l0 := run[0].leaves[li]
		lT := fl.b.pkg.Type(l0.dstTID)
		if lT.Size() == 0 {
			zeroMask |= 1 << uint(li)
			continue
		}
		if canHoistTplLeafType(lT) {
			inv := true
			for r := 1; r < len(run); r++ {
				lr := run[r].leaves[li]
				if !bytes.Equal(l0.data, lr.data) || !slices.Equal(l0.relocs, lr.relocs) {
					inv = false
					break
				}
			}
			if inv {
				hoistedMask |= 1 << uint(li)
				continue
			}
		}
		totalRowBytes += lT.Size()
	}
	if totalRowBytes <= 0 || runN > staticMapLitMaxBytes/totalRowBytes {
		return false
	}

	enc := fl.b.newStaticInitEncoder(fl.allowPkgVarRead, disallowFresh)
	kBuf := make([]byte, runN*keySz)
	var kRelocs []GlobalReloc
	colBufs := make([][]byte, nLeaves)
	colRelocs := make([][]GlobalReloc, nLeaves)
	for li := range nLeaves {
		bit := uint64(1) << uint(li)
		if (hoistedMask|zeroMask)&bit != 0 {
			continue
		}
		lSz := fl.b.pkg.Type(run[0].leaves[li].dstTID).Size()
		colBufs[li] = make([]byte, runN*lSz)
	}

	for r, ent := range run {
		kb, kr, ok := enc.encode(ent.kv.Key, keyGoT, false)
		if !ok || int64(len(kb)) != keySz {
			return false
		}
		kOff := int64(r) * keySz
		copy(kBuf[kOff:kOff+keySz], kb)
		for _, rel := range kr {
			rel.Offset += kOff
			kRelocs = append(kRelocs, rel)
		}
		for li := range nLeaves {
			bit := uint64(1) << uint(li)
			if (hoistedMask|zeroMask)&bit != 0 {
				continue
			}
			leaf := ent.leaves[li]
			lSz := fl.b.pkg.Type(leaf.dstTID).Size()
			lb, lr, ok := enc.encode(leaf.expr, leaf.dstGoT, false)
			if !ok || int64(len(lb)) != lSz {
				return false
			}
			lOff := int64(r) * lSz
			copy(colBufs[li][lOff:lOff+lSz], lb)
			for _, rel := range lr {
				rel.Offset += lOff
				colRelocs[li] = append(colRelocs[li], rel)
			}
		}
	}

	kSym := enc.allocPrefixedSym("$mapk.")
	kGlob := Global{
		Sym:       kSym,
		TypeID:    keyTID,
		ElemCount: runN,
		Const:     true,
		Internal:  true,
		Align:     int32(max(keyT.Align(), 1)),
	}
	kGlob.SetData(kBuf)
	kGlob.SetRelocs(kRelocs)

	colSyms := make([]string, nLeaves)
	colGlobs := make([]Global, nLeaves)
	for li := range nLeaves {
		if colBufs[li] == nil {
			continue
		}
		lTID := run[0].leaves[li].dstTID
		lT := fl.b.pkg.Type(lTID)
		cSym := enc.allocPrefixedSym("$mapc.")
		cGlob := Global{
			Sym:       cSym,
			TypeID:    lTID,
			ElemCount: runN,
			Const:     true,
			Internal:  true,
			Align:     int32(max(lT.Align(), 1)),
		}
		cGlob.SetData(colBufs[li])
		cGlob.SetRelocs(colRelocs[li])
		colSyms[li] = cSym
		colGlobs[li] = cGlob
	}

	helperSym, err := fl.b.getOrBuildMapFillHelper(litGoT, keyGoT, valGoT, litTID, keyTID, run[0].tplKey, run[0].tpl, run[0].leaves, hoistedMask, zeroMask)
	if err != nil {
		fl.setErr(err)
		return false
	}

	backing := enc.commit()
	fl.b.pkg.AddGlobal(kGlob)
	fl.b.recordStaticRelocRefs(kSym, kGlob.relocs, enc.funcValSigs)
	fl.recordInitExtraRef(kSym)
	for li := range nLeaves {
		if colSyms[li] == "" {
			continue
		}
		fl.b.pkg.AddGlobal(colGlobs[li])
		fl.b.recordStaticRelocRefs(colSyms[li], colGlobs[li].relocs, enc.funcValSigs)
		fl.recordInitExtraRef(colSyms[li])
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
	fl.recordInitExtraRef(helperSym)

	runPos := run[0].kv.Pos()
	intTID := fl.b.types.basic(TypeInt)
	nVal := fl.emitConstInt(intTID, runN)
	keySliceTID := fl.b.types.lower(gotypes.NewSlice(keyGoT))
	kAddr := fl.emit(irVal{op: OpGlobalAddr, typeID: fl.b.types.ptrTo(keyTID), auxSym: fl.b.internSym(kSym), pos: runPos, slotID: -1})
	kSlRes, _ := fl.emitMemTuple(OpSliceMake, 0, 0, keySliceTID, 0, []TypeID{keySliceTID}, runPos, kAddr, nVal, nVal)
	callArgs := []int{mVal, kSlRes[0]}
	for li := range nLeaves {
		bit := uint64(1) << uint(li)
		if zeroMask&bit != 0 {
			continue
		}
		leaf := run[0].leaves[li]
		if hoistedMask&bit != 0 {
			callArgs = append(callArgs, fl.lowerExprAs(leaf.expr, leaf.dstGoT))
			continue
		}
		colSliceTID := fl.b.types.lower(gotypes.NewSlice(leaf.dstGoT))
		cAddr := fl.emit(irVal{op: OpGlobalAddr, typeID: fl.b.types.ptrTo(leaf.dstTID), auxSym: fl.b.internSym(colSyms[li]), pos: runPos, slotID: -1})
		cSlRes, _ := fl.emitMemTuple(OpSliceMake, 0, 0, colSliceTID, 0, []TypeID{colSliceTID}, runPos, cAddr, nVal, nVal)
		callArgs = append(callArgs, cSlRes[0])
	}
	fl.emitDirectCall(helperSym, nil, callArgs, runPos)
	return true
}

func (b *pkgBuilder) getOrBuildMapFillHelper(
	mapGoT, keyGoT, valGoT gotypes.Type,
	mapTID, keyTID TypeID,
	tplKey string,
	tpl *mapValTpl,
	leaves []mapTplLeaf,
	hoistedMask, zeroMask uint64,
) (string, error) {
	fullKey := fmt.Sprintf("%s|H%x|Z%x", tplKey, hoistedMask, zeroMask)
	if sym, ok := b.staticIface.mapFillHelpers[fullKey]; ok {
		return sym, nil
	}
	if b.staticIface.mapFillHelpers == nil {
		b.staticIface.mapFillHelpers = make(map[string]string)
	}
	pol := b.basePkgPolicy() | PolicyNoInline | PolicySkipCrossInl
	var sym string
	if b.canShareMapFillHelper(mapGoT, keyGoT, valGoT, tpl) {
		var sb strings.Builder
		sb.WriteString("mapfill|")
		sb.WriteString(canonicalTypeName(mapGoT, b.localNamedScope))
		sb.WriteByte('|')
		sb.WriteString(canonicalTypeName(keyGoT, b.localNamedScope))
		sb.WriteByte('|')
		sb.WriteString(canonicalTypeName(valGoT, b.localNamedScope))
		sb.WriteByte('|')
		b.writeCanonicalMapValTpl(&sb, tpl)
		fmt.Fprintf(&sb, "|H%x|Z%x", hoistedMask, zeroMask)
		sum := sha256.Sum256([]byte(sb.String()))
		sym = "llgo.lit.$mapfill." + hex.EncodeToString(sum[:8])
		pol |= PolicyLinkOnce
	} else {
		sym = fmt.Sprintf("%s.$mapfill.%d", b.pkg.PkgPath(), len(b.staticIface.mapFillHelpers))
	}
	b.staticIface.mapFillHelpers[fullKey] = sym
	if b.pkg.Func(sym).Valid() {
		return sym, nil
	}

	keySliceGoT := gotypes.NewSlice(keyGoT)
	keySliceTID := b.types.lower(keySliceGoT)
	params := []*gotypes.Var{
		gotypes.NewParam(token.NoPos, b.rawPkg, "m", mapGoT),
		gotypes.NewParam(token.NoPos, b.rawPkg, "keys", keySliceGoT),
	}
	leafParamIdx := make([]int, len(leaves))
	leafSliceTID := make([]TypeID, len(leaves))
	for li, leaf := range leaves {
		bit := uint64(1) << uint(li)
		if zeroMask&bit != 0 {
			leafParamIdx[li] = -1
			continue
		}
		leafParamIdx[li] = len(params)
		if hoistedMask&bit != 0 {
			params = append(params, gotypes.NewParam(token.NoPos, b.rawPkg, fmt.Sprintf("h%d", li), leaf.dstGoT))
		} else {
			slGoT := gotypes.NewSlice(leaf.dstGoT)
			leafSliceTID[li] = b.types.lower(slGoT)
			params = append(params, gotypes.NewParam(token.NoPos, b.rawPkg, fmt.Sprintf("c%d", li), slGoT))
		}
	}
	sig := gotypes.NewSignatureType(nil, nil, nil, gotypes.NewTuple(params...), nil, false)
	sigID := b.types.lowerFuncSig(sig, directive.CallConvGo, false, false)

	hfl := newFuncLowerer(b, sym, sig, sigID, pol, nil, nil)
	intTID := b.types.basic(TypeInt)
	boolTID := b.types.basic(TypeBool)
	keyPtrTID := b.types.ptrTo(keyTID)

	mParam := hfl.emit(irVal{op: OpParam, typeID: mapTID, auxInt: 0, slotID: -1})
	keysParam := hfl.emit(irVal{op: OpParam, typeID: keySliceTID, auxInt: 1, slotID: -1})
	nVal := hfl.emit(irVal{op: OpSliceLen, typeID: intTID, args: []int{keysParam}, slotID: -1})
	keysBase := hfl.emit(irVal{op: OpSlicePtr, typeID: keyPtrTID, args: []int{keysParam}, slotID: -1})

	leafBases := make([]int, len(leaves))
	leafPtrTIDs := make([]TypeID, len(leaves))
	for li, leaf := range leaves {
		pIdx := leafParamIdx[li]
		if pIdx < 0 {
			continue
		}
		bit := uint64(1) << uint(li)
		if hoistedMask&bit != 0 {
			leafBases[li] = hfl.emit(irVal{op: OpParam, typeID: leaf.dstTID, auxInt: int64(pIdx), slotID: -1})
		} else {
			colParam := hfl.emit(irVal{op: OpParam, typeID: leafSliceTID[li], auxInt: int64(pIdx), slotID: -1})
			ptrTID := b.types.ptrTo(leaf.dstTID)
			leafPtrTIDs[li] = ptrTID
			leafBases[li] = hfl.emit(irVal{op: OpSlicePtr, typeID: ptrTID, args: []int{colParam}, slotID: -1})
		}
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

	val := emitMapValTpl(hfl, tpl, leaves, leafBases, leafPtrTIDs, curI, hoistedMask, zeroMask)
	hfl.emitMemTuple(OpMapAssign, 0, 0, 0, 0, nil, token.NoPos, mParam, kVal, val)
	oneInt := hfl.emitConstInt(intTID, 1)
	nextI := hfl.emit(irVal{op: OpAdd, typeID: intTID, args: []int{curI, oneInt}, slotID: -1})
	hfl.emitStore(idxSlot.ptrVal, nextI, token.NoPos)
	hfl.termPlain(condBlk)

	hfl.curBlk = doneBlk
	hfl.termRet()

	if err := hfl.finish(); err != nil {
		return "", err
	}
	return sym, nil
}

func emitMapValTpl(
	hfl *funcLowerer,
	n *mapValTpl,
	leaves []mapTplLeaf,
	leafBases []int,
	leafPtrTIDs []TypeID,
	curI int,
	hoistedMask, zeroMask uint64,
) int {
	var raw int
	switch n.kind {
	case tplLeaf:
		li := n.leafIdx
		bit := uint64(1) << uint(li)
		if zeroMask&bit != 0 {
			raw = hfl.emitZeroValue(n.dstTID)
		} else if hoistedMask&bit != 0 {
			raw = leafBases[li]
		} else {
			ePtr := hfl.emit(irVal{op: OpIndexAddr, typeID: leafPtrTIDs[li], args: []int{leafBases[li], curI}, slotID: -1})
			raw = hfl.emitLoad(n.dstTID, ePtr, token.NoPos)
		}
		return raw

	case tplStruct, tplAddrStruct:
		vals := make([]int, len(n.fields))
		for i, f := range n.fields {
			vals[i] = emitMapValTpl(hfl, f.node, leaves, leafBases, leafPtrTIDs, curI, hoistedMask, zeroMask)
		}
		var ptr int
		skipZero := false
		if n.kind == tplAddrStruct {
			ptr = hfl.emitHeapAlloc(n.structTID, token.NoPos)
		} else {
			ptr = hfl.emitAllocInEntry(n.structTID, n.structGoT).ptrVal
			allNonZero := true
			for _, v := range vals {
				if hfl.isLiteralZeroVal(v) {
					allNonZero = false
					break
				}
			}
			if allNonZero && isFullZeroPadStructPaths(hfl.b.pkg.Type(n.structTID), len(n.fields), func(i int) []int { return n.fields[i].path }) {
				skipZero = true
			} else {
				hfl.emitMemTuple(OpMemZero, 0, 0, 0, 0, nil, token.NoPos, ptr)
			}
		}
		for i, f := range n.fields {
			if !skipZero && hfl.isLiteralZeroVal(vals[i]) {
				continue
			}
			curPtr := ptr
			curT := hfl.b.pkg.Type(n.structTID)
			for _, step := range f.path {
				ft := curT.FieldType(step)
				curPtr = hfl.emit(irVal{
					op:     OpFieldAddr,
					typeID: hfl.b.types.ptrTo(ft.ID()),
					args:   []int{curPtr},
					auxInt: int64(step),
					slotID: -1,
				})
				curT = ft
			}
			hfl.emitStore(curPtr, vals[i], token.NoPos)
		}
		if n.kind == tplAddrStruct {
			raw = ptr
		} else {
			raw = hfl.emitLoad(n.structTID, ptr, token.NoPos)
		}

	case tplCall:
		args := make([]int, len(n.args))
		for i, a := range n.args {
			args[i] = emitMapValTpl(hfl, a, leaves, leafBases, leafPtrTIDs, curI, hoistedMask, zeroMask)
		}
		res := hfl.emitCallToFuncObj(n.fnObj, n.fnSym, n.fnSig, args, token.NoPos)
		raw = res[0]

	case tplMethodCall:
		recvVal := emitMapValTpl(hfl, n.recv, leaves, leafBases, leafPtrTIDs, curI, hoistedMask, zeroMask)
		args := make([]int, 1+len(n.args))
		args[0] = recvVal
		for i, a := range n.args {
			args[i+1] = emitMapValTpl(hfl, a, leaves, leafBases, leafPtrTIDs, curI, hoistedMask, zeroMask)
		}
		if n.isIface {
			resTIDs := hfl.sigResultTIDs(n.fnSig)
			res, _ := hfl.emitMemTuple(OpIfaceCall, 0, hfl.b.internSym(n.slotKey), 0, 0, resTIDs, token.NoPos, args...)
			raw = res[0]
		} else {
			res := hfl.emitCallToFuncObj(n.fnObj, n.fnSym, n.fnSig, args, token.NoPos)
			raw = res[0]
		}

	case tplConvert:
		argVal := emitMapValTpl(hfl, n.args[0], leaves, leafBases, leafPtrTIDs, curI, hoistedMask, zeroMask)
		raw = hfl.emitAssignConvert(argVal, n.args[0].dstGoT, n.srcGoT, token.NoPos)
		dk := hfl.b.pkg.Type(n.srcTID).Kind()
		if dk == TypeFloat32 || dk == TypeFloat64 {
			if hfl.vals[raw].op != OpConvert || hfl.vals[raw].typeID != n.srcTID {
				raw = hfl.emit(irVal{
					op:      OpConvert,
					typeID:  n.srcTID,
					auxType: n.srcTID,
					args:    []int{raw},
					slotID:  -1,
				})
			}
		}
	}

	if n.srcTID != n.dstTID || !gotypes.Identical(n.srcGoT, n.dstGoT) {
		return hfl.emitAssignConvert(raw, n.srcGoT, n.dstGoT, token.NoPos)
	}
	return raw
}
