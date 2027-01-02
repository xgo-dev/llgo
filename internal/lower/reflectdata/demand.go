package reflectdata

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) isPrunedMemProfileType(t goir.Type) bool {
	if !e.opts.DisableMemProfile || e.pkg.PkgPath() != "runtime" || !t.Valid() {
		return false
	}
	if cached, ok := e.prunedMProfCache[t.ID()]; ok {
		return cached
	}
	if e.prunedMProfCache == nil {
		e.prunedMProfCache = make(map[goir.TypeID]bool)
	}
	seen := make(map[goir.TypeID]bool)
	queue := []goir.Type{t}
	seen[t.ID()] = true
	push := func(ch goir.Type) {
		if !ch.Valid() || seen[ch.ID()] {
			return
		}
		seen[ch.ID()] = true
		queue = append(queue, ch)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cached, ok := e.prunedMProfCache[cur.ID()]; ok {
			if cached {
				e.prunedMProfCache[t.ID()] = true
				return true
			}
			continue
		}
		if strings.HasPrefix(cur.Name(), "runtime.gcMProf") {
			e.prunedMProfCache[cur.ID()] = true
			e.prunedMProfCache[t.ID()] = true
			return true
		}
		switch cur.Kind() {
		case goir.TypePointer, goir.TypeSlice, goir.TypeArray, goir.TypeChan, goir.TypeVector:
			push(cur.Elem())
		case goir.TypeMap:
			push(cur.Key())
			push(cur.Elem())
		case goir.TypeStruct:
			for i := range cur.NumFields() {
				push(cur.FieldType(i))
			}
		case goir.TypeInterface:
			for i := range cur.NumMethods() {
				push(cur.MethodSig(i))
			}
		case goir.TypeFunc:
			for i := range cur.NumParams() {
				push(cur.Param(i))
			}
			for i := range cur.NumResults() {
				push(cur.Result(i))
			}
		}
		for _, m := range e.concreteMethodsFor(cur) {
			if m.sig != 0 {
				push(e.pkg.Type(m.sig))
			}
		}
		if cur.Kind() != goir.TypePointer {
			if pt, ok := e.ptrToType[e.typeDesc(cur)]; ok {
				push(pt)
			}
		}
	}
	for id := range seen {
		e.prunedMProfCache[id] = false
	}
	return false
}

func (e *emitter) useDemandDriven() bool {
	return e.opts.DemandDriven
}

func (e *emitter) isReachableForeignOwnedType(t goir.Type) bool {
	if len(e.foreignCalledPkgs) == 0 || !isForeignNonGenericNamed(t, e.pkg.PkgPath()) {
		return false
	}
	declPkg := typeDeclPkgPath(t)
	return declPkg != "" && e.foreignCalledPkgs[declPkg]
}

func externalSymPkgPath(sym string) string {
	if sym == "" || strings.HasPrefix(sym, "rtti.") || strings.HasPrefix(sym, "__llgo") {
		return ""
	}
	if recv, _, ok := parseMethodSym(sym); ok {
		if strings.ContainsRune(recv, '[') {
			return ""
		}
		return parseRecvPkgPath(recv, "")
	}
	if strings.ContainsRune(sym, '[') || strings.ContainsRune(sym, '$') {
		return ""
	}
	pkg, _ := parseNamedTypeIdentity(sym)
	return pkg
}

func (e *emitter) recordExternalCalledPkg(sym string) {
	if e.foreignCalledPkgs == nil || sym == "" || e.pkg.Func(sym).IsDefined() {
		return
	}
	calleePkg := externalSymPkgPath(sym)
	if calleePkg == "" || calleePkg == e.pkg.PkgPath() || calleePkg == "runtime" || calleePkg == "unsafe" {
		return
	}
	e.foreignCalledPkgs[calleePkg] = true
}

func (e *emitter) promoteOwnedTypelink(t goir.Type) {
	if !isDataType(t) || isInternalAuxType(t) {
		return
	}
	sym := e.typeSym(t)
	if _, emitted := e.symCanonical[sym]; emitted {
		e.recordTypeForTypelinks(t, sym, formatGoTypeString(t, e.pkgNames, nil))
	}
	if e.isReachableForeignOwnedType(t) {
		return
	}
	visit := func(ch goir.Type) {
		if !isDataType(ch) || isInternalAuxType(ch) || e.typelinkOwned[ch.ID()] {
			return
		}
		e.typelinkOwned[ch.ID()] = true
		if e.demandQueued[ch.ID()] {
			e.promoteOwnedTypelink(ch)
		}
	}
	switch t.Kind() {
	case goir.TypePointer, goir.TypeSlice, goir.TypeChan, goir.TypeVector:
		visit(t.Elem())
	case goir.TypeArray:
		elem := t.Elem()
		visit(elem)
		if st, ok := e.sliceToElem[e.typeDesc(elem)]; ok {
			visit(st)
		} else if isDataType(elem) {
			desc := "[]" + e.typeDesc(elem)
			sSym := "rtti.type." + keyFromHintDesc(goir.TypeSlice.String(), desc)
			if e.seenGlobals[sSym] && !e.opts.SkipTypelinks {
				e.recordEmittedTypeSym(sSym, "[]"+formatGoTypeString(elem, e.pkgNames, nil))
			}
		}
	case goir.TypeMap:
		visit(t.Key())
		visit(t.Elem())
	case goir.TypeStruct:
		for i := range t.NumFields() {
			visit(t.FieldType(i))
		}
	case goir.TypeInterface:
		for i := range t.NumMethods() {
			visit(t.MethodSig(i))
		}
	case goir.TypeFunc:
		for i := range t.NumParams() {
			visit(t.Param(i))
		}
		for i := range t.NumResults() {
			visit(t.Result(i))
		}
	}
}

func (e *emitter) enqueueType(t goir.Type) {
	if !e.useDemandDriven() || !isDataType(t) {
		return
	}
	if e.curEnqueueOwned && e.typelinkOwned != nil && !e.typelinkOwned[t.ID()] {
		e.typelinkOwned[t.ID()] = true
		if e.demandQueued[t.ID()] {
			e.promoteOwnedTypelink(t)
		}
	}
	if e.demandQueued[t.ID()] {
		return
	}
	e.demandQueued[t.ID()] = true
	e.demandQueue = append(e.demandQueue, t)
}

func (e *emitter) forEachStaticIfaceRelocType(skipPruned bool, fn func(goir.Type)) {
	nTypes := uint64(e.pkg.NumTypes())
	for gi := range e.pkg.NumGlobals() {
		g := e.pkg.Global(gi)
		if skipPruned && e.opts.PrunedGlobals[g.Sym] {
			continue
		}
		for ri := range g.RelocsLen() {
			rel := g.Reloc(ri)
			switch rel.Kind {
			case goir.GlobalRelocTypeDesc:
				if rel.TypeID != 0 && uint64(rel.TypeID) < nTypes {
					fn(e.pkg.Type(rel.TypeID))
				}
			case goir.GlobalRelocITab:
				if rel.IfaceTypeID != 0 && uint64(rel.IfaceTypeID) < nTypes {
					fn(e.pkg.Type(rel.IfaceTypeID))
				}
				if rel.TypeID != 0 && uint64(rel.TypeID) < nTypes {
					fn(e.pkg.Type(rel.TypeID))
				}
			}
		}
	}
}

func unwrapTupleElem0(t goir.Type) goir.Type {
	if t.Valid() && t.IsTuple() && t.NumTupleElems() > 0 {
		return t.TupleElem(0)
	}
	return t
}

func (e *emitter) indexTypesByRecvKey() map[string][]goir.Type {
	byRecv := make(map[string][]goir.Type, e.pkg.NumTypes()/4+1)
	for i := range e.pkg.NumTypes() {
		t := e.pkg.Type(goir.TypeID(i))
		if !isDataType(t) {
			continue
		}
		if rk := typeMethodSetKey(t); rk != "" {
			byRecv[rk] = append(byRecv[rk], t)
		}
	}
	return byRecv
}

func (e *emitter) scanFuncRTTI(fn goir.Func, byRecv map[string][]goir.Type) {
	if !fn.Valid() || !fn.IsDefined() || e.scannedLiveFuncs[fn.Sym()] {
		return
	}
	e.scannedLiveFuncs[fn.Sym()] = true

	// Authoritative method-bearing receiver types when TypelinkVisible is absent
	// (open-world or standalone lowering without IPA type-domain facts).
	if e.opts.TypelinkVisible == nil {
		if recv, _, ok := parseMethodSym(fn.Sym()); ok {
			for _, t := range byRecv[recv] {
				e.enqueueType(t)
			}
			if base, isPtr := strings.CutPrefix(recv, "*"); isPtr {
				for _, t := range byRecv[base] {
					e.enqueueType(t)
				}
			} else {
				for _, t := range byRecv["*"+recv] {
					e.enqueueType(t)
				}
			}
			if fsig := fn.Sig(); fsig.Valid() && fsig.NumParams() > 0 {
				e.enqueueType(fsig.Param(0))
			}
		}
	}

	nTypes := uint64(e.pkg.NumTypes())
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			op := v.Op()
			if tid := v.AuxType(); tid != 0 && uint64(tid) < nTypes {
				switch op {
				case goir.OpMakeIface, goir.OpTypeAssert, goir.OpMapMake:
					e.enqueueType(e.pkg.Type(tid))
				case goir.OpChanMake:
					ct := e.pkg.Type(tid)
					if !ct.Valid() || ct.Kind() != goir.TypeChan || !ct.Elem().Valid() || ct.Elem().Size() == 0 {
						e.enqueueType(ct)
					}
				}
			}
			switch op {
			case goir.OpMakeIface, goir.OpTypeAssert:
				e.enqueueType(unwrapTupleElem0(v.Type()))
				if v.NumArgs() >= 1 {
					e.enqueueType(v.Arg(0).Type())
				}
			case goir.OpMapMake, goir.OpMapLookup, goir.OpMapAssign, goir.OpMapDelete, goir.OpMapClear, goir.OpMapIterInit, goir.OpMapIterNext:
				if rt := unwrapTupleElem0(v.Type()); rt.Valid() && rt.Kind() == goir.TypeMap {
					e.enqueueType(rt)
				}
				if v.NumArgs() >= 1 {
					if at := v.Arg(0).Type(); at.Valid() && at.Kind() == goir.TypeMap {
						e.enqueueType(at)
					}
				}
			case goir.OpChanMake:
				if ct := unwrapTupleElem0(v.Type()); ct.Valid() && ct.Kind() == goir.TypeChan && (!ct.Elem().Valid() || ct.Elem().Size() == 0) {
					e.enqueueType(ct)
				}
			case goir.OpPanic:
				if v.NumArgs() >= 1 {
					e.enqueueType(v.Arg(0).Type())
				}
			case goir.OpNilCheck:
				if v.NumArgs() >= 1 && v.Arg(0).Valid() && v.Arg(0).Op() == goir.OpIfaceData {
					if at := v.Arg(0).Type(); at.Valid() && at.Kind() == goir.TypePointer {
						e.enqueueType(at.Elem())
					}
				}
			case goir.OpCmpEQ, goir.OpCmpNE:
				if v.NumArgs() >= 1 {
					if argT := v.Arg(0).Type(); argT.Valid() && (argT.Kind() == goir.TypeStruct || argT.Kind() == goir.TypeArray) && isComparable(argT) {
						_ = e.synthesizeEq(argT)
					}
				}
			case goir.OpCall, goir.OpFuncAddr, goir.OpMakeClosure:
				e.recordExternalCalledPkg(v.SymName())
			case goir.OpGlobalAddr:
				if recv, ok := strings.CutPrefix(v.SymName(), "$type."); ok {
					for _, t := range byRecv[recv] {
						e.enqueueType(t)
					}
				}
			}
		}
	}
}

func (e *emitter) emitDemandTypes() error {
	e.demandQueued = make(map[goir.TypeID]bool, e.pkg.NumTypes()/4+1)
	e.scannedLiveFuncs = make(map[string]bool, e.pkg.NumFuncs()/4+1)
	if e.opts.OpenWorldTypelinks && !e.opts.SharedStd {
		e.foreignCalledPkgs = make(map[string]bool)
		e.typelinkOwned = make(map[goir.TypeID]bool, e.pkg.NumTypes()/4+1)
	}
	if e.opts.LiveFuncs != nil {
		e.liveFuncs = make(map[string]bool, len(e.opts.LiveFuncs)+16)
		for sym, ok := range e.opts.LiveFuncs {
			if ok {
				e.liveFuncs[sym] = true
			}
		}
	}
	byRecv := e.indexTypesByRecvKey()
	e.byRecvTypes = byRecv

	// 1. Seed RTTI types directly referenced by live package functions.
	e.curEnqueueOwned = true
	for fi := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		if e.liveFuncs != nil && !e.liveFuncs[fn.Sym()] {
			continue
		}
		e.scanFuncRTTI(fn, byRecv)
	}

	// 1b. Seed RTTI types referenced by non-pruned static interface globals.
	e.forEachStaticIfaceRelocType(true, e.enqueueType)

	// 2. Seed package-owned types (and closed-world reflect-visible / eligible
	//    $typelinks entries). Under OpenWorldTypelinks we seed only declared
	//    named types (plus predeclared types in runtime) and types reachable
	//    from live RTTI-using operations in Step 1, never dumping arbitrary
	//    SSA-internal function signatures, alloca/GEP pointers, or synthetic
	//    compiler auxiliary structs.
	pkgPath := e.pkg.PkgPath()
	for i := range e.pkg.NumTypes() {
		t := e.pkg.Type(goir.TypeID(i))
		if !isDataType(t) || isInternalAuxType(t) || e.isPrunedMemProfileType(t) {
			continue
		}
		if e.opts.OpenWorldTypelinks {
			if pkgPath == "runtime" && isRuntimeOwnedPredeclaredType(t) {
				e.enqueueType(t)
				continue
			}
			if t.Name() != "" && typeDeclPkgPath(t) == pkgPath {
				e.enqueueType(t)
			}
			continue
		}
		declPkg := typeDeclPkgPath(t)
		if declPkg != "" && declPkg == pkgPath {
			if e.isLeafOrSummaryVisible(t) || (t.Kind() == goir.TypePointer && e.isLeafOrSummaryVisible(t.Elem())) {
				e.enqueueType(t)
				continue
			}
		}
		if t.Name() == "" && t.Kind() == goir.TypeStruct && e.isLeafOrSummaryVisible(t) {
			e.enqueueType(t)
			continue
		}
		if !e.opts.SkipTypelinks {
			if t.Kind() == goir.TypeFunc && t.Name() != "" && (e.opts.TypelinkVisible == nil || e.isLeafOrSummaryVisible(t)) {
				e.enqueueType(t)
				continue
			}
			if isTypelinkCompositeKind(t) &&
				(e.opts.TypelinkVisible == nil ||
					isZeroChildUnnamedComposite(t) ||
					e.isLeafOrSummaryVisible(t) ||
					(t.Kind() == goir.TypePointer && len(e.concreteMethodsFor(t)) > 0 && e.isLeafOrSummaryVisible(t.Elem()))) {
				e.enqueueType(t)
			}
		}
	}
	e.curEnqueueOwned = false

	if err := e.drainDemandQueue(); err != nil {
		return err
	}
	return nil
}

func (e *emitter) drainDemandQueue() error {
	for e.demandHead < len(e.demandQueue) {
		t := e.demandQueue[e.demandHead]
		e.demandHead++
		prevOwned := e.curEnqueueOwned
		if e.typelinkOwned != nil {
			owned := e.typelinkOwned[t.ID()]
			if owned && e.isReachableForeignOwnedType(t) {
				owned = false
			}
			e.curEnqueueOwned = owned
		}
		err := e.emitTypeDescriptor(t)
		e.curEnqueueOwned = prevOwned
		if err != nil {
			return err
		}
	}
	return nil
}

// drainNewlyLiveFuncs closes the fixed point when emitted RTTI descriptors or
// itabs reference a package-defined function (e.g. a concrete method kept in
// UncommonType or a promoted wrapper) that was not in the initial live set.
func (e *emitter) drainNewlyLiveFuncs() error {
	if !e.useDemandDriven() || e.liveFuncs == nil {
		return nil
	}
	globCursor := 0
	funcCursor := 0
	for {
		var newlyLive []goir.Func
		checkSym := func(sym string) {
			if sym == "" || e.scannedLiveFuncs[sym] {
				return
			}
			fn := e.pkg.Func(sym)
			if !fn.Valid() || !fn.IsDefined() {
				return
			}
			e.liveFuncs[sym] = true
			newlyLive = append(newlyLive, fn)
		}
		for ; globCursor < len(e.cgu.Globals); globCursor++ {
			for _, r := range e.cgu.Globals[globCursor].Relocs {
				checkSym(r.Sym)
			}
		}
		for ; funcCursor < len(e.cgu.Funcs); funcCursor++ {
			lf := e.cgu.Funcs[funcCursor]
			for bi := range lf.NumBlocks() {
				b := lf.Block(lir.BlockID(bi))
				for vi := range b.NumValues() {
					v := lf.Value(b.ValueID(vi))
					if v.AuxSym != "" {
						checkSym(v.AuxSym)
					}
				}
			}
		}
		if len(newlyLive) == 0 {
			return nil
		}
		e.curEnqueueOwned = true
		for _, fn := range newlyLive {
			e.scanFuncRTTI(fn, e.byRecvTypes)
		}
		e.curEnqueueOwned = false
		if err := e.drainDemandQueue(); err != nil {
			return err
		}
		e.emitItables()
	}
}

// collectCallMethodsByTy lazily indexes cross-package concrete methods
// referenced only via OpCall or RawSummary.BoxedImpls (without a FuncDecl in
// pkg). Invoked only when pkg defines at least one struct with an Embedded
// field, keeping packages without embedded structs completely zero-overhead.
func (e *emitter) collectCallMethodsByTy() {
	if e.callMethodsByTy != nil {
		return
	}
	e.callMethodsByTy = make(map[string][]concreteMethod)
	seenCall := make(map[string]map[string]bool)
	var callValRecvs []string
	seenCallValRecv := make(map[string]bool)
	addCallMethod := func(recv, mname, mPkg, sym string, sigID goir.TypeID) {
		mk := methodKey(mname, mPkg)
		if e.hasConcreteMethod(recv, mk) || (seenCall[recv] != nil && seenCall[recv][mk]) {
			return
		}
		if seenCall[recv] == nil {
			seenCall[recv] = make(map[string]bool)
		}
		seenCall[recv][mk] = true
		isVal := !strings.HasPrefix(recv, "*")
		if isVal && !seenCallValRecv[recv] {
			seenCallValRecv[recv] = true
			callValRecvs = append(callValRecvs, recv)
		}
		e.callMethodsByTy[recv] = append(e.callMethodsByTy[recv], concreteMethod{
			name:      mname,
			pkgPath:   mPkg,
			sym:       sym,
			sig:       sigID,
			sigNoRecv: true,
			isValRecv: isVal,
		})
	}

	for i := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(i)
		if !fn.IsDefined() {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op() != goir.OpCall || v.NumArgs() < 1 {
					continue
				}
				sym := v.SymName()
				if e.noInterfaceSyms[sym] {
					continue
				}
				recv, mname, ok := parseMethodSym(sym)
				if !ok {
					continue
				}
				mPkg := parseRecvPkgPath(recv, e.pkg.PkgPath())
				if isExportedName(mname) || mPkg == "" || mPkg == e.pkg.PkgPath() {
					continue
				}
				var expParams []goir.Type
				for ai := 1; ai < v.NumArgs(); ai++ {
					if pt := v.Arg(ai).Type(); pt.Valid() && !pt.IsMemory() {
						expParams = append(expParams, pt)
					}
				}
				var resTypes []goir.Type
				if vt := v.Type(); vt.Valid() && !vt.IsMemory() && vt.Kind() != goir.TypeVoid {
					if vt.IsTuple() {
						for ti := range vt.NumTupleElems() {
							if et := vt.TupleElem(ti); et.Valid() && !et.IsMemory() {
								resTypes = append(resTypes, et)
							}
						}
					} else {
						resTypes = []goir.Type{vt}
					}
				}
				desc := encodeCanonicalFuncParts(expParams, resTypes, false, directive.CallConvGo, nil)
				if sigT, hasSig := e.unnamedFuncByDesc[desc]; hasSig {
					addCallMethod(recv, mname, mPkg, sym, sigT.ID())
				}
			}
		}
	}
	if e.summary != nil && len(e.summary.BoxedImpls) > 0 {
		ifaceSigBySlot := make(map[string]goir.TypeID)
		for i := range e.pkg.NumTypes() {
			it := e.pkg.Type(goir.TypeID(i))
			if !isDataType(it) || it.Kind() != goir.TypeInterface {
				continue
			}
			for mi := range it.NumMethods() {
				im := it.Method(mi)
				mPkg := im.PkgPath
				if !isExportedName(im.Name) && mPkg == "" {
					mPkg = interfacePkgPath(it)
				}
				if sk := goir.MethodSlotKey(im.Name, mPkg, e.pkg.PkgPath(), it.MethodSig(mi), false); sk != "" {
					if _, exists := ifaceSigBySlot[sk]; !exists {
						ifaceSigBySlot[sk] = im.SigID
					}
				}
			}
		}
		for _, impl := range e.summary.BoxedImpls {
			recv, mname, ok := parseMethodSym(impl.ConcreteMethod)
			if !ok {
				continue
			}
			mPkg := parseRecvPkgPath(recv, e.pkg.PkgPath())
			if isExportedName(mname) || mPkg == "" || mPkg == e.pkg.PkgPath() {
				continue
			}
			if sigID := ifaceSigBySlot[impl.SlotKey]; sigID != 0 {
				addCallMethod(recv, mname, mPkg, impl.ConcreteMethod, sigID)
			}
		}
	}
	slices.Sort(callValRecvs)
	for _, recv := range callValRecvs {
		ptrRecv := "*" + recv
		if seenCall[ptrRecv] == nil {
			seenCall[ptrRecv] = make(map[string]bool)
		}
		for _, cm := range e.callMethodsByTy[recv] {
			mk := methodKey(cm.name, cm.pkgPath)
			if e.hasConcreteMethod(ptrRecv, mk) || seenCall[ptrRecv][mk] {
				continue
			}
			seenCall[ptrRecv][mk] = true
			e.callMethodsByTy[ptrRecv] = append(e.callMethodsByTy[ptrRecv], cm)
		}
	}
}
