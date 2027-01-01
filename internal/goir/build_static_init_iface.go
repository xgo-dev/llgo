package goir

import (
	"encoding/binary"
	"go/ast"
	gotypes "go/types"
	"slices"
)

type pendingStaticBoxed struct {
	concreteTID TypeID
	ifaceTID    TypeID
	concreteGoT gotypes.Type
}

type staticIfaceState struct {
	globalBoxed       map[string][]pendingStaticBoxed
	boxSyms           map[string]string // (concreteTID, rawBytes) -> Const Internal rodata global sym
	strSyms           map[string]string // string literal content -> Const Internal rodata byte global sym
	mapFillHelpers    map[string]string // templated map fill canonical key -> pkg.$mapfill.N sym
	shapedCallIdents  map[*ast.Ident]bool
	genericShapeCache map[string]*genericShapeInfo
}

func (b *pkgBuilder) recordGlobalBoxed(ownerSym string, items []pendingStaticBoxed) {
	if ownerSym == "" || len(items) == 0 {
		return
	}
	if b.staticIface.globalBoxed == nil {
		b.staticIface.globalBoxed = make(map[string][]pendingStaticBoxed)
	}
	existing := b.staticIface.globalBoxed[ownerSym]
	var seenConcrete map[TypeID]bool
	if len(existing) > 0 || len(items) > 1 {
		seenConcrete = make(map[TypeID]bool, len(existing)+len(items))
		for _, prev := range existing {
			seenConcrete[prev.concreteTID] = true
		}
	}
	type pairKey struct {
		concrete, iface TypeID
	}
	var seenPair map[pairKey]bool
	if len(items) > 1 {
		seenPair = make(map[pairKey]bool, len(items))
	}
	for _, item := range items {
		if seenPair != nil {
			pk := pairKey{concrete: item.concreteTID, iface: item.ifaceTID}
			if !seenPair[pk] {
				seenPair[pk] = true
				b.recordBoxedImpl(item.concreteTID, item.ifaceTID, item.concreteGoT)
			}
		} else {
			b.recordBoxedImpl(item.concreteTID, item.ifaceTID, item.concreteGoT)
		}
		if seenConcrete != nil {
			if seenConcrete[item.concreteTID] {
				continue
			}
			seenConcrete[item.concreteTID] = true
		}
		existing = append(existing, item)
	}
	b.staticIface.globalBoxed[ownerSym] = existing
}

func staticIfaceBoxDedupKey(tid TypeID, data []byte) string {
	buf := make([]byte, 4+len(data))
	binary.LittleEndian.PutUint32(buf[:4], uint32(tid))
	copy(buf[4:], data)
	return string(buf)
}

func hasNamedMethodRecv(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if pt, ok := u.(*gotypes.Pointer); ok {
		u = gotypes.Unalias(pt.Elem())
	}
	_, isNamed := u.(*gotypes.Named)
	return isNamed
}

func (b *pkgBuilder) canStaticBoxIntoNonEmptyIface(srcGoT gotypes.Type, dstIface *gotypes.Interface) bool {
	if dstIface == nil || dstIface.NumMethods() == 0 {
		return true
	}
	if !hasNamedMethodRecv(srcGoT) {
		return false
	}
	mset := gotypes.NewMethodSet(srcGoT)
	for i := range dstIface.NumMethods() {
		im := dstIface.Method(i)
		sel := mset.Lookup(im.Pkg(), im.Name())
		if sel == nil {
			return false
		}
		fn, ok := sel.Obj().(*gotypes.Func)
		if !ok || fn == nil || b.isNoInterfaceFunc(fn) {
			return false
		}
	}
	return true
}

// encodeInterface statically encodes a constant concrete value boxed into an
// empty or non-empty interface type (e.g. []color.Color{color.RGBA{...}}).
// Word 0 receives GlobalRelocTypeDesc (empty interface) or GlobalRelocITab
// (non-empty interface); word 1 stores direct-iface pointers inline or points
// to a deduplicated read-only static backing box global.
func (e *staticInitEncoder) encodeInterface(expr ast.Expr, dstType gotypes.Type, t Type) ([]byte, []GlobalReloc, bool) {
	b := e.b
	ws := b.pkg.WordSize()
	if t.Size() != 2*ws {
		return nil, nil, false
	}
	tv, ok := b.info.Types[expr]
	if !ok {
		return nil, nil, false
	}
	if tv.IsNil() {
		return make([]byte, t.Size()), nil, true
	}
	srcGoT := tv.Type
	if srcGoT == nil {
		return nil, nil, false
	}
	if basic, ok := srcGoT.(*gotypes.Basic); ok && basic.Info()&gotypes.IsUntyped != 0 {
		srcGoT = gotypes.Default(srcGoT)
	}
	if srcGoT == nil || containsUninstantiatedTypeParam(srcGoT, nil) {
		return nil, nil, false
	}
	if _, isIface := gotypes.Unalias(srcGoT).Underlying().(*gotypes.Interface); isIface {
		return nil, nil, false
	}
	dstIface, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Interface)
	if !ok {
		return nil, nil, false
	}
	srcTID := b.types.lower(srcGoT)
	srcT := b.pkg.Type(srcTID)
	if !srcT.Valid() || srcT.Kind() == TypeInterface || srcT.Size() <= 0 || srcT.IsNotInHeap() {
		return nil, nil, false
	}
	// Preserve reflect.TypeOf((*NonEmptyIface)(nil)) method-name discovery in
	// summarizeFunc by declining static boxing of (*NonEmptyIface) into any.
	if t.IsEmptyInterface() && srcT.Kind() == TypePointer && srcT.Elem().Valid() &&
		srcT.Elem().Kind() == TypeInterface && !srcT.Elem().IsEmptyInterface() {
		return nil, nil, false
	}
	if !t.IsEmptyInterface() && !b.canStaticBoxIntoNonEmptyIface(srcGoT, dstIface) {
		return nil, nil, false
	}

	srcData, srcRelocs, ok := e.encode(expr, srcGoT, false)
	if !ok || int64(len(srcData)) != srcT.Size() {
		return nil, nil, false
	}

	hdr := make([]byte, t.Size())
	var relocs []GlobalReloc
	if t.IsEmptyInterface() {
		relocs = append(relocs, GlobalReloc{
			Offset: 0,
			Kind:   GlobalRelocTypeDesc,
			TypeID: srcTID,
		})
	} else {
		relocs = append(relocs, GlobalReloc{
			Offset:      0,
			Kind:        GlobalRelocITab,
			TypeID:      srcTID,
			IfaceTypeID: t.ID(),
		})
	}

	if IsDirectIface(srcT) {
		if int64(len(srcData)) != ws {
			return nil, nil, false
		}
		copy(hdr[ws:2*ws], srcData)
		for _, r := range srcRelocs {
			r.Offset += ws
			relocs = append(relocs, r)
		}
	} else {
		var boxSym string
		var dedupKey string
		if len(srcRelocs) == 0 {
			dedupKey = staticIfaceBoxDedupKey(srcTID, srcData)
			if sym, found := e.pendingIfaceBox[dedupKey]; found {
				boxSym = sym
			} else if sym, found := b.staticIface.boxSyms[dedupKey]; found {
				boxSym = sym
			}
		}
		if boxSym == "" {
			boxSym = e.allocSym()
			bg := Global{
				Sym:      boxSym,
				TypeID:   srcTID,
				Const:    true,
				Internal: true,
				Align:    int32(max(srcT.Align(), 1)),
			}
			bg.SetData(srcData)
			bg.SetRelocs(srcRelocs)
			e.pending = append(e.pending, bg)
			if dedupKey != "" {
				if e.pendingIfaceBox == nil {
					e.pendingIfaceBox = make(map[string]string)
				}
				e.pendingIfaceBox[dedupKey] = boxSym
			}
		}
		relocs = append(relocs, GlobalReloc{
			Offset: ws,
			Sym:    boxSym,
			Kind:   GlobalRelocAddr,
		})
	}

	e.pendingBoxed = append(e.pendingBoxed, pendingStaticBoxed{
		concreteTID: srcTID,
		ifaceTID:    t.ID(),
		concreteGoT: srcGoT,
	})
	return hdr, relocs, true
}

func (e *staticInitEncoder) encodePtrComposite(cl *ast.CompositeLit, dstType gotypes.Type, t Type) ([]byte, []GlobalReloc, bool) {
	if e.disallowFreshMutable {
		return nil, nil, false
	}
	ptrU, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Pointer)
	if !ok {
		return nil, nil, false
	}
	elemGoT := ptrU.Elem()
	elemTID := e.b.types.lower(elemGoT)
	elemT := e.b.pkg.Type(elemTID)
	if elemT.Size() <= 0 {
		return nil, nil, false
	}
	elemData, elemRelocs, ok := e.encodeComposite(cl, elemGoT, elemT, false)
	if !ok || int64(len(elemData)) != elemT.Size() {
		return nil, nil, false
	}
	sym := e.allocSym()
	bg := Global{
		Sym:      sym,
		TypeID:   elemTID,
		Internal: true,
		Align:    int32(max(elemT.Align(), 1)),
	}
	bg.SetData(elemData)
	bg.SetRelocs(elemRelocs)
	e.pending = append(e.pending, bg)
	return make([]byte, t.Size()), []GlobalReloc{{Offset: 0, Sym: sym}}, true
}

func collectGlobalBoxedTypes(b *pkgBuilder) map[string][]string {
	if b == nil || len(b.staticIface.globalBoxed) == 0 {
		return nil
	}
	out := make(map[string][]string, len(b.staticIface.globalBoxed))
	for sym, items := range b.staticIface.globalBoxed {
		var keys []string
		for _, item := range items {
			if !b.pkg.validTypeID(item.concreteTID) {
				continue
			}
			if tk := CanonicalTypeKey(b.pkg.Type(item.concreteTID)); tk != "" && tk != "invalid" {
				keys = append(keys, tk)
			}
		}
		if len(keys) == 0 {
			continue
		}
		slices.Sort(keys)
		keys = slices.Compact(keys)
		out[sym] = keys
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
