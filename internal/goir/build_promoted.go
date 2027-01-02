package goir

import (
	"cmp"
	"fmt"
	"go/token"
	gotypes "go/types"
	"slices"

	"github.com/xgo-dev/llgo/directive"
)

// isNoInterfaceFunc reports whether method fn (or its generic origin) is
// annotated with //go:nointerface, checking both same-package directives and
// imported L1 ExportData metadata.
func (b *pkgBuilder) isNoInterfaceFunc(fn *gotypes.Func) bool {
	if fn == nil {
		return false
	}
	if b.funcPolicy[fn]&PolicyNoInterface != 0 {
		return true
	}
	if orig := fn.Origin(); orig != nil && orig != fn {
		if b.funcPolicy[orig]&PolicyNoInterface != 0 {
			return true
		}
	}
	if obj := b.lookupObject(fn); obj != nil && obj.IsNoInterface() {
		return true
	}
	return false
}

func hasEmbeddedStructField(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	st, ok := gotypes.Unalias(t).Underlying().(*gotypes.Struct)
	if !ok || st == nil {
		return false
	}
	for i := range st.NumFields() {
		if st.Field(i).Embedded() {
			return true
		}
	}
	return false
}

func hasEmbeddedStructFieldForRecv(t gotypes.Type) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if pt, ok := u.(*gotypes.Pointer); ok {
		u = gotypes.Unalias(pt.Elem())
	}
	return hasEmbeddedStructField(u)
}

// synthesizeBoxedPromotedMethods materializes Go wrapper methods
// `(<concreteRecv>).<Method>` for any promoted embedded struct/interface
// methods (len(sel.Index()) > 1) on concrete types directly boxed into
// interfaces in this package. For composite-reachable concrete types
// (e.g. `(**T)(nil)`, `([]T)(nil)`, `map[K]T`, `chan T`, `[N]T`, `struct{ F T }`,
// `func(T)`) and package-declared embedded structs, it emits lightweight
// bodyless external declarations for the underlying promoted method targets so
// reflectdata can lazily synthesize LinkOnceODR forwarding wrappers only when
// the struct is reflect-visible, avoiding eager wrapper explosion across large
// importing packages.
const maxPromotedFixpointIters = 16

func (b *pkgBuilder) finalizePromotedMethods() error {
	namedDone := 0
	anonDone := 0
	var seenAnon map[string]bool
	for range maxPromotedFixpointIters {
		prevInst := len(b.instQueue)
		prevBoxed := len(b.boxedTargets)
		prevNamed := len(b.types.loweredNamed)
		prevAnon := len(b.loweredEmbedAnon)
		b.synthesizeBoxedPromotedMethods()
		namedDone, anonDone, seenAnon = b.declareEmbeddedStructPromotedTargets(namedDone, anonDone, seenAnon)
		if err := b.drainInstQueue(prevInst); err != nil {
			return err
		}
		b.types.drainPending()
		if len(b.instQueue) == prevInst &&
			len(b.boxedTargets) == prevBoxed &&
			len(b.types.loweredNamed) == prevNamed &&
			len(b.loweredEmbedAnon) == prevAnon {
			return nil
		}
	}
	return nil
}

func (b *pkgBuilder) synthesizeBoxedPromotedMethods() {
	if len(b.boxedTargets) == 0 {
		return
	}
	// Sort (concrete, iface) pairs deterministically by TypeID.
	pairs := make([]boxedPair, 0, len(b.boxedTargets))
	for pair := range b.boxedTargets {
		pairs = append(pairs, pair)
	}
	slices.SortFunc(pairs, func(a, c boxedPair) int {
		return cmp.Or(cmp.Compare(a.concrete, c.concrete), cmp.Compare(a.iface, c.iface))
	})

	nonEmptyIfaceTarget := make(map[TypeID]bool, len(pairs))
	for _, pair := range pairs {
		if pair.iface != 0 && b.pkg.validTypeID(pair.iface) && !b.pkg.Type(pair.iface).IsEmptyInterface() {
			nonEmptyIfaceTarget[pair.concrete] = true
		}
	}

	ptrCache := make(map[gotypes.Type]*gotypes.Pointer, len(pairs))
	ptrOf := func(elem gotypes.Type) *gotypes.Pointer {
		if p, ok := ptrCache[elem]; ok {
			return p
		}
		p := gotypes.NewPointer(elem)
		ptrCache[elem] = p
		return p
	}
	var canonType func(gotypes.Type) gotypes.Type
	canonType = func(t gotypes.Type) gotypes.Type {
		if t == nil {
			return nil
		}
		u := gotypes.Unalias(t)
		if p, ok := u.(*gotypes.Pointer); ok {
			return ptrOf(canonType(p.Elem()))
		}
		return u
	}

	seenConcrete := make(map[TypeID]bool, len(pairs))
	seenSynth := make(map[gotypes.Type]bool, len(pairs)*2)
	synthesizeFor := func(concreteGoT gotypes.Type, nonEmpty bool) {
		concreteGoT = canonType(concreteGoT)
		if concreteGoT == nil || seenSynth[concreteGoT] || containsUninstantiatedTypeParam(concreteGoT, nil) {
			return
		}
		seenSynth[concreteGoT] = true
		if !nonEmpty && !hasEmbeddedStructFieldForRecv(concreteGoT) {
			return
		}
		mset := gotypes.NewMethodSet(concreteGoT)
		if mset == nil || mset.Len() == 0 {
			return
		}

		recvName := canonicalTypeName(concreteGoT, b.localNamedScope)
		for i := range mset.Len() {
			sel := mset.At(i)
			fn, ok := sel.Obj().(*gotypes.Func)
			if !ok || fn == nil || containsUninstantiatedTypeParam(fn.Type(), nil) {
				continue
			}
			if b.isNoInterfaceFunc(fn) {
				if nonEmpty {
					b.ensureNoInterfaceDecl(concreteGoT, sel, fn)
				}
				continue
			}
			if len(sel.Index()) <= 1 {
				if hasEmbeddedStructFieldForRecv(concreteGoT) {
					b.ensureExternalPromotedMethodDecl(fn)
				}
				continue
			}
			// For an unexported promoted method owned by a foreign package, emit
			// a bodyless external declaration for the embedded concrete method so
			// reflectdata sees its signature without colliding with
			// same-named local unexported methods on concreteGoT.
			if !fn.Exported() && fn.Pkg() != nil && fn.Pkg() != b.rawPkg {
				b.ensurePromotedMethodTarget(fn)
				continue
			}
			wrapSym := "(" + recvName + ")." + fn.Name()
			if b.pkg.Func(wrapSym).IsDefined() || b.thunkEmitted[wrapSym] {
				continue
			}
			b.thunkEmitted[wrapSym] = true
			b.emitPromotedMethodWrapper(wrapSym, concreteGoT, sel)
		}
	}
	seenDeclared := make(map[gotypes.Type]bool, len(pairs)*2)
	declarePromotedTargets := func(concreteGoT gotypes.Type) {
		concreteGoT = canonType(concreteGoT)
		if concreteGoT == nil || seenDeclared[concreteGoT] || !hasEmbeddedStructFieldForRecv(concreteGoT) ||
			containsUninstantiatedTypeParam(concreteGoT, nil) {
			return
		}
		seenDeclared[concreteGoT] = true
		mset := gotypes.NewMethodSet(concreteGoT)
		if mset != nil && mset.Len() > 0 {
			for i := range mset.Len() {
				sel := mset.At(i)
				fn, ok := sel.Obj().(*gotypes.Func)
				if !ok || fn == nil || b.isNoInterfaceFunc(fn) || containsUninstantiatedTypeParam(fn.Type(), nil) {
					continue
				}
				if len(sel.Index()) <= 1 {
					b.ensureExternalPromotedMethodDecl(fn)
					continue
				}
				b.ensurePromotedMethodTarget(fn)
			}
		}
		if st := embeddedStructOfRecv(concreteGoT); st != nil {
			b.declareAmbiguousEmbeddedShadowTargets(st)
		}
	}
	visited := make(map[gotypes.Type]bool, len(pairs)*4)
	var walkType func(t gotypes.Type)
	walkType = func(t gotypes.Type) {
		if t == nil {
			return
		}
		u := canonType(t)
		if visited[u] || containsUninstantiatedTypeParam(u, nil) {
			return
		}
		visited[u] = true
		declarePromotedTargets(u)
		// When a composite type reaches a non-pointer struct T with embedded
		// fields (e.g. ([]T)(nil), (**T)(nil), struct{ F T }), callers can also
		// inspect *T via reflect.PointerTo(t) / PtrToThis.
		if _, isPtr := u.(*gotypes.Pointer); !isPtr && hasEmbeddedStructField(u) {
			ptrU := ptrOf(u)
			if !visited[ptrU] {
				visited[ptrU] = true
				declarePromotedTargets(ptrU)
			}
		}
		switch x := u.Underlying().(type) {
		case *gotypes.Pointer:
			walkType(x.Elem())
		case *gotypes.Slice:
			walkType(x.Elem())
		case *gotypes.Array:
			walkType(x.Elem())
		case *gotypes.Map:
			walkType(x.Key())
			walkType(x.Elem())
		case *gotypes.Chan:
			walkType(x.Elem())
		case *gotypes.Struct:
			for i := range x.NumFields() {
				walkType(x.Field(i).Type())
			}
		case *gotypes.Signature:
			if ps := x.Params(); ps != nil {
				for i := range ps.Len() {
					walkType(ps.At(i).Type())
				}
			}
			if rs := x.Results(); rs != nil {
				for i := range rs.Len() {
					walkType(rs.At(i).Type())
				}
			}
		case *gotypes.Interface:
			for i := range x.NumMethods() {
				if msig, ok := x.Method(i).Type().(*gotypes.Signature); ok {
					walkType(msig)
				}
			}
		}
	}
	for _, pair := range pairs {
		if seenConcrete[pair.concrete] {
			continue
		}
		seenConcrete[pair.concrete] = true
		concreteGoT := canonType(b.boxedConcrete[pair.concrete])
		synthesizeFor(concreteGoT, nonEmptyIfaceTarget[pair.concrete])
		if pt, ok := concreteGoT.(*gotypes.Pointer); ok {
			synthesizeFor(pt.Elem(), false)
		}
		walkType(concreteGoT)
	}
}

func (b *pkgBuilder) ensurePromotedMethodTarget(fn *gotypes.Func) {
	if fn == nil {
		return
	}
	fnSig, ok := fn.Type().(*gotypes.Signature)
	if !ok || fnSig == nil || fnSig.Recv() == nil || fnSig.TypeParams().Len() > 0 {
		return
	}
	recvT := gotypes.Unalias(fnSig.Recv().Type())
	if _, isIface := recvT.Underlying().(*gotypes.Interface); isIface {
		return
	}
	baseRecv := recvT
	if pt, ok := baseRecv.(*gotypes.Pointer); ok {
		baseRecv = gotypes.Unalias(pt.Elem())
	}
	if named, ok := baseRecv.(*gotypes.Named); ok && named.TypeArgs().Len() > 0 {
		targs := make([]gotypes.Type, named.TypeArgs().Len())
		for i := range targs {
			targs[i] = named.TypeArgs().At(i)
		}
		if _, ok := b.enqueueGenericFuncOrExternal(fn.Origin(), targs, fnSig); ok {
			return
		}
	}
	b.ensureExternalPromotedMethodDecl(fn)
}

func (b *pkgBuilder) recordLoweredAnonStruct(st *gotypes.Struct) {
	if st == nil || !hasEmbeddedStructField(st) || containsUninstantiatedTypeParam(st, nil) {
		return
	}
	b.loweredEmbedAnon = append(b.loweredEmbedAnon, st)
}

func (b *pkgBuilder) declareStructPromotedTargets(t gotypes.Type) {
	ptrT := gotypes.NewPointer(t)
	_, isAnonStruct := t.(*gotypes.Struct)
	for _, recvT := range []gotypes.Type{t, ptrT} {
		mset := gotypes.NewMethodSet(recvT)
		if mset == nil {
			continue
		}
		if isAnonStruct && recvT == ptrT && mset.Len() > 0 {
			// Ensure *struct{...} is present in b.pkg.types so reflectdata
			// populates PtrToThis and pointer-receiver promoted methods even
			// when only the value struct type is referenced statically.
			if id, ok := b.types.anonInFlight[t]; ok {
				b.types.ptrTo(id)
			} else {
				b.types.ptrTo(b.types.lower(t))
			}
		}
		for i := range mset.Len() {
			sel := mset.At(i)
			if len(sel.Index()) <= 1 {
				continue
			}
			fn, ok := sel.Obj().(*gotypes.Func)
			if !ok || fn == nil || b.isNoInterfaceFunc(fn) || containsUninstantiatedTypeParam(fn.Type(), nil) {
				continue
			}
			b.ensurePromotedMethodTarget(fn)
		}
	}
	if st, ok := t.Underlying().(*gotypes.Struct); ok && st != nil {
		b.declareAmbiguousEmbeddedShadowTargets(st)
	}
}

// declareEmbeddedStructPromotedTargets emits promoted concrete method targets
// (and ambiguous shadow declarations) for all lowered structs with embedded
// fields that may emit RTTI in b.pkg: package-owned named structs, instantiated
// generic named structs, and anonymous structs (including type aliases to
// anonymous structs). When reflect is linked and a struct is reflect-visible,
// reflectdata populates complete UncommonType method tables consistently across
// packages so LinkOnceODR descriptors never lose promoted methods or miss
// cross-package ambiguity.
func (b *pkgBuilder) declareEmbeddedStructPromotedTargets(namedStart, anonStart int, seenAnon map[string]bool) (int, int, map[string]bool) {
	if b.rawPkg == nil || b.rawPkg.Scope() == nil || b.pkg.PkgPath() == "runtime" {
		return namedStart, anonStart, seenAnon
	}
	// Snapshot newly lowered slices so parameter/result types lowered while
	// declaring method targets are processed cleanly on the next fixed-point pass.
	namedEnd := len(b.types.loweredNamed)
	anonEnd := len(b.loweredEmbedAnon)
	var namedSnap []*gotypes.Named
	if namedStart < namedEnd {
		namedSnap = slices.Clone(b.types.loweredNamed[namedStart:namedEnd])
	}
	var anonSnap []*gotypes.Struct
	if anonStart < anonEnd {
		anonSnap = slices.Clone(b.loweredEmbedAnon[anonStart:anonEnd])
	}

	for _, named := range namedSnap {
		if named == nil || containsUninstantiatedTypeParam(named, nil) || !hasEmbeddedStructField(named) {
			continue
		}
		isLocal := named.Obj() != nil && named.Obj().Pkg() == b.rawPkg
		isInstGeneric := named.TypeArgs().Len() > 0
		if isLocal || isInstGeneric {
			b.declareStructPromotedTargets(named)
		}
		// For lowered foreign or instantiated generic named structs with
		// embedded fields, declare any direct method (value or pointer
		// receiver) that overrides or shadows a method of an embedded field,
		// so reflectdata never synthesizes a bogus promoted wrapper for it
		// even when the struct is not directly boxed in b.pkg. Non-overriding
		// direct methods on unboxed structs (such as reflect.Value or
		// atomic.Pointer[T] embedding noCopy) are skipped.
		if (isLocal && !isInstGeneric) || named.NumMethods() == 0 {
			continue
		}
		st, ok := named.Underlying().(*gotypes.Struct)
		if !ok || st == nil {
			continue
		}
		embKeys := collectEmbeddedMethodKeys(st)
		if len(embKeys) == 0 {
			continue
		}
		for i := range named.NumMethods() {
			fn := named.Method(i)
			if fn == nil || b.isNoInterfaceFunc(fn) || containsUninstantiatedTypeParam(fn.Type(), nil) {
				continue
			}
			if embKeys[promotedMethodKey(fn)] {
				if isInstGeneric {
					b.ensurePromotedMethodTarget(fn)
				} else {
					b.ensureExternalPromotedMethodDecl(fn)
				}
			}
		}
	}

	for _, st := range anonSnap {
		if st == nil || containsUninstantiatedTypeParam(st, nil) {
			continue
		}
		key := canonicalTypeName(st, b.localNamedScope)
		if seenAnon == nil {
			seenAnon = make(map[string]bool, len(anonSnap))
		}
		if seenAnon[key] {
			continue
		}
		seenAnon[key] = true
		b.declareStructPromotedTargets(st)
	}
	return namedEnd, anonEnd, seenAnon
}

type promotedMKey struct {
	name string
	pkg  string
}

func promotedMethodKey(fn *gotypes.Func) promotedMKey {
	var pkgPath string
	if !fn.Exported() && fn.Pkg() != nil {
		pkgPath = fn.Pkg().Path()
	}
	return promotedMKey{name: fn.Name(), pkg: pkgPath}
}

func embeddedStructOfRecv(t gotypes.Type) *gotypes.Struct {
	if t == nil {
		return nil
	}
	u := gotypes.Unalias(t)
	if pt, ok := u.(*gotypes.Pointer); ok {
		u = gotypes.Unalias(pt.Elem())
	}
	st, _ := u.Underlying().(*gotypes.Struct)
	return st
}

func embeddedLookupType(ft gotypes.Type) gotypes.Type {
	if _, isPtr := ft.(*gotypes.Pointer); isPtr {
		return ft
	}
	if _, isIface := ft.Underlying().(*gotypes.Interface); isIface {
		return ft
	}
	return gotypes.NewPointer(ft)
}

func collectEmbeddedMethodKeys(st *gotypes.Struct) map[promotedMKey]bool {
	var keys map[promotedMKey]bool
	for i := range st.NumFields() {
		f := st.Field(i)
		if !f.Embedded() {
			continue
		}
		ft := gotypes.Unalias(f.Type())
		if containsUninstantiatedTypeParam(ft, nil) {
			continue
		}
		mset := gotypes.NewMethodSet(embeddedLookupType(ft))
		if mset == nil {
			continue
		}
		for mi := range mset.Len() {
			fn, ok := mset.At(mi).Obj().(*gotypes.Func)
			if !ok || fn == nil || containsUninstantiatedTypeParam(fn.Type(), nil) {
				continue
			}
			if keys == nil {
				keys = make(map[promotedMKey]bool, mset.Len())
			}
			keys[promotedMethodKey(fn)] = true
		}
	}
	return keys
}

// declareAmbiguousEmbeddedShadowTargets emits bodyless external declarations
// for foreign concrete methods that collide at depth 1 across multiple embedded
// fields of st. Because Go's MethodSet omits ambiguous methods on both T and
// *T, declaring the colliding foreign method ensures reflectdata sees both
// sides of the ambiguity instead of promoting the surviving local/interface one.
func (b *pkgBuilder) declareAmbiguousEmbeddedShadowTargets(st *gotypes.Struct) {
	if st == nil {
		return
	}
	nEmb := 0
	for i := range st.NumFields() {
		if st.Field(i).Embedded() {
			nEmb++
		}
	}
	if nEmb < 2 {
		return
	}
	counts := make(map[promotedMKey]int)
	var foreignOrder []promotedMKey
	var funcsByKey map[promotedMKey][]*gotypes.Func
	for i := range st.NumFields() {
		f := st.Field(i)
		if !f.Embedded() {
			continue
		}
		ft := gotypes.Unalias(f.Type())
		if containsUninstantiatedTypeParam(ft, nil) {
			continue
		}
		mset := gotypes.NewMethodSet(embeddedLookupType(ft))
		if mset == nil {
			continue
		}
		seenInField := make(map[promotedMKey]bool, mset.Len())
		for mi := range mset.Len() {
			fn, ok := mset.At(mi).Obj().(*gotypes.Func)
			if !ok || fn == nil || b.isNoInterfaceFunc(fn) || containsUninstantiatedTypeParam(fn.Type(), nil) {
				continue
			}
			k := promotedMethodKey(fn)
			if seenInField[k] {
				continue
			}
			seenInField[k] = true
			counts[k]++
			if fn.Pkg() != nil && fn.Pkg() != b.rawPkg {
				if funcsByKey == nil {
					funcsByKey = make(map[promotedMKey][]*gotypes.Func)
				}
				if _, exists := funcsByKey[k]; !exists {
					foreignOrder = append(foreignOrder, k)
				}
				funcsByKey[k] = append(funcsByKey[k], fn)
			}
		}
	}
	for _, k := range foreignOrder {
		if counts[k] < 2 {
			continue
		}
		for _, fn := range funcsByKey[k] {
			b.ensureExternalPromotedMethodDecl(fn)
		}
	}
}

func (b *pkgBuilder) emitPromotedMethodWrapper(wrapSym string, recvGoT gotypes.Type, sel *gotypes.Selection) {
	fn := sel.Obj().(*gotypes.Func)
	fnSig, ok := fn.Type().(*gotypes.Signature)
	if !ok || fnSig == nil {
		return
	}

	// Build wrapper signature with recvGoT as parameter 0 followed by fnSig's explicit params.
	paramVars := make([]*gotypes.Var, 0, 1+fnSig.Params().Len())
	paramVars = append(paramVars, gotypes.NewParam(token.NoPos, b.rawPkg, "recv", recvGoT))
	for i := range fnSig.Params().Len() {
		paramVars = append(paramVars, fnSig.Params().At(i))
	}
	wrapSig := gotypes.NewSignatureType(
		nil, nil, nil,
		gotypes.NewTuple(paramVars...),
		fnSig.Results(),
		fnSig.Variadic(),
	)
	sigID := b.types.lowerFuncSig(wrapSig, directive.CallConvGo, false, false)
	sub := newFuncLowerer(b, wrapSym, wrapSig, sigID, b.basePkgPolicy()|PolicyLinkOnce|PolicyWrapper, nil, nil)
	sigT := b.pkg.Type(sigID)

	params := make([]int, sigT.NumParams())
	for i := range sigT.NumParams() {
		params[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: sigT.ParamID(i), auxInt: int64(i), slotID: -1})
	}

	wantRecvT := fnSig.Recv().Type()
	_, wantPtr := gotypes.Unalias(wantRecvT).(*gotypes.Pointer)
	var recvVal int
	curGoT := recvGoT
	var curPtr int
	if pt, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Pointer); ok {
		curPtr = params[0]
		sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
		curGoT = pt.Elem()
	} else {
		slot := sub.emitAllocInEntry(sigT.ParamID(0), curGoT)
		sub.emitStore(slot.ptrVal, params[0], token.NoPos)
		curPtr = slot.ptrVal
	}

	fieldSteps := sel.Index()[:len(sel.Index())-1]
	for idxPos, fieldIdx := range fieldSteps {
		st, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
		if !ok || fieldIdx < 0 || fieldIdx >= st.NumFields() {
			sub.termRet()
			_ = sub.finish()
			return
		}
		fGoT := st.Field(fieldIdx).Type()
		fTID := b.types.lower(fGoT)
		curPtr = sub.emit(irVal{
			op:     OpFieldAddr,
			typeID: b.types.ptrTo(fTID),
			args:   []int{curPtr},
			auxInt: int64(fieldIdx),
			slotID: -1,
		})
		if fpt, ok := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); ok {
			curPtr = sub.emitLoad(fTID, curPtr, token.NoPos)
			if idxPos < len(fieldSteps)-1 || !wantPtr {
				sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
			}
			curGoT = fpt.Elem()
		} else {
			curGoT = fGoT
		}
	}

	if _, isIface := gotypes.Unalias(curGoT).Underlying().(*gotypes.Interface); isIface {
		recvVal = sub.emitLoad(b.types.lower(curGoT), curPtr, token.NoPos)
		slotKey := canonicalIfaceSlotKey(fn, b.localNamedScope)
		callArgs := append([]int{recvVal}, params[1:]...)
		res, _ := sub.emitMemTuple(OpIfaceCall, 0, b.internSym(slotKey), 0, 0, sub.resTIDs, token.NoPos, callArgs...)
		sub.termRet(res...)
		_ = sub.finish()
		return
	}

	if wantPtr {
		recvVal = curPtr
	} else {
		recvVal = sub.emitLoad(b.types.lower(curGoT), curPtr, token.NoPos)
	}
	targetSym := sub.resolveMethodCallSym(fn, wantRecvT)
	callArgs := append([]int{recvVal}, params[1:]...)
	res := sub.emitDirectCall(targetSym, sub.resTIDs, callArgs, token.NoPos)
	sub.termRet(res...)
	_ = sub.finish()
}

// promotedMethodWrapperSym returns `(<concreteRecv>).<Method>` when sel is a
// promoted method on concreteGoT, or b.funcSym(fn) otherwise.
func (b *pkgBuilder) boxedMethodSym(concreteGoT gotypes.Type, sel *gotypes.Selection, fn *gotypes.Func) string {
	if len(sel.Index()) > 1 && concreteGoT != nil {
		return fmt.Sprintf("(%s).%s", canonicalTypeName(concreteGoT, b.localNamedScope), fn.Name())
	}
	return b.funcSym(fn)
}

func (b *pkgBuilder) ensureExternalPromotedMethodDecl(fn *gotypes.Func) {
	if fn == nil {
		return
	}
	fnSig, ok := fn.Type().(*gotypes.Signature)
	if !ok || fnSig == nil || fnSig.Recv() == nil || fnSig.TypeParams().Len() > 0 {
		return
	}
	if _, isIface := gotypes.Unalias(fnSig.Recv().Type()).Underlying().(*gotypes.Interface); isIface {
		return
	}
	if obj := b.lookupObject(fn); obj != nil {
		if ls, ok := obj.LinkSpec(); ok && ls.Variadic {
			return
		}
	}
	targetSym := b.funcSym(fn)
	if targetSym == "" || b.pkg.Func(targetSym).Valid() {
		return
	}
	sigID := b.types.lowerFuncSig(fnSig, directive.CallConvGo, true, false)
	fb := b.pkg.NewFuncBuilder(targetSym, sigID)
	fb.SetPolicy(b.basePkgPolicy())
	b.pkg.AddFunc(fb)
}

// ensureNoInterfaceDecl emits a bodyless PolicyNoInterface declaration for a
// foreign or promoted //go:nointerface method when its concrete receiver is
// directly converted into a non-empty interface, so reflectdata refuses to
// synthesize a static itab for it.
func (b *pkgBuilder) ensureNoInterfaceDecl(concreteGoT gotypes.Type, sel *gotypes.Selection, fn *gotypes.Func) {
	if fn == nil || concreteGoT == nil {
		return
	}
	fnSig, ok := fn.Type().(*gotypes.Signature)
	if !ok || fnSig == nil {
		return
	}
	sym := b.boxedMethodSym(concreteGoT, sel, fn)
	if sym == "" || b.pkg.Func(sym).Valid() {
		return
	}
	paramVars := make([]*gotypes.Var, 0, 1+fnSig.Params().Len())
	paramVars = append(paramVars, gotypes.NewParam(token.NoPos, b.rawPkg, "recv", concreteGoT))
	for i := range fnSig.Params().Len() {
		paramVars = append(paramVars, fnSig.Params().At(i))
	}
	declSig := gotypes.NewSignatureType(
		nil, nil, nil,
		gotypes.NewTuple(paramVars...),
		fnSig.Results(),
		fnSig.Variadic(),
	)
	sigID := b.types.lowerFuncSig(declSig, directive.CallConvGo, false, false)
	fb := b.pkg.NewFuncBuilder(sym, sigID)
	fb.SetPolicy(b.basePkgPolicy() | PolicyNoInterface)
	b.pkg.AddFunc(fb)
}
