package reflectdata

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
)

type embedStep struct {
	offset   int64
	derefPtr bool
}

// promotedMethodSpec records how a promoted method on a struct (or *struct)
// forwards to either an embedded concrete method or an embedded interface
// method, allowing Stage 6 reflectdata to synthesize LinkOnceODR wrapper
// thunks for foreign unexported promoted methods omitted by Stage 2.
type promotedMethodSpec struct {
	recvT          goir.Type
	sig            goir.TypeID
	sigHasRecv     bool
	path           []embedStep
	isIface        bool
	ifaceMethodIdx int
	targetSym      string
	targetRecvT    goir.Type
	targetWantPtr  bool
}

type embedCand struct {
	depth  int
	method concreteMethod
}

func (e *emitter) collectPromotedEmbeddedMethods() {
	type structTarget struct {
		t    goir.Type
		ptrT goir.Type
	}
	var targets []structTarget
	for i := range e.pkg.NumTypes() {
		t := e.pkg.Type(goir.TypeID(i))
		if !isDataType(t) || t.Kind() != goir.TypeStruct || t.NumFields() == 0 {
			continue
		}
		if declPkg := typeDeclPkgPath(t); declPkg != "" && declPkg != e.pkg.PkgPath() {
			continue
		}
		hasEmbed := false
		for fi := range t.NumFields() {
			if t.Field(fi).Embedded {
				hasEmbed = true
				break
			}
		}
		if !hasEmbed {
			continue
		}
		ptrT := e.ptrToType[t.ID()]
		targets = append(targets, structTarget{t: t, ptrT: ptrT})
	}
	if len(targets) == 0 {
		return
	}

	// Snapshot existing direct/GoIR-synthesized methods per receiver key so
	// promotion follows Go's shallowest-depth rule without cascading loops.
	for _, st := range targets {
		e.promoteStructMethods(st.t, false, st.t)
		if st.ptrT.Valid() {
			e.promoteStructMethods(st.t, true, st.ptrT)
		} else if st.t.Name() != "" {
			e.promoteStructMethods(st.t, true, goir.Type{})
		}
	}

	for k := range e.methodsByTy {
		sortConcreteMethods(e.methodsByTy[k])
	}
	for k := range e.anonMethodsByKey {
		sortConcreteMethods(e.anonMethodsByKey[k])
	}
}

func (e *emitter) embeddableMethodsByKey(mk string) []concreteMethod {
	base := e.methodsByTy[mk]
	extra := e.callMethodsByTy[mk]
	if len(extra) == 0 {
		return base
	}
	if len(base) == 0 {
		return extra
	}
	out := slices.Clone(base)
	have := make(map[string]bool, len(base))
	for _, cm := range base {
		have[methodKey(cm.name, cm.pkgPath)] = true
	}
	for _, cm := range extra {
		if !have[methodKey(cm.name, cm.pkgPath)] {
			out = append(out, cm)
		}
	}
	return out
}

func (e *emitter) embeddableMethodsFor(t goir.Type) []concreteMethod {
	if !t.Valid() || t.Kind() == goir.TypeInterface {
		return nil
	}
	if mk := typeMethodSetKey(t); mk != "" {
		return e.embeddableMethodsByKey(mk)
	}
	return e.anonMethodsByKey[e.typeKey(t)]
}

func (e *emitter) promoteStructMethods(rootStruct goir.Type, ptrRecv bool, recvT goir.Type) {
	isNamed := rootStruct.Name() != ""
	var recvKey, anonKey string
	var existing []concreteMethod
	if isNamed {
		recvKey = rootStruct.Name()
		if ptrRecv {
			recvKey = "*" + recvKey
		}
		existing = e.methodsByTy[recvKey]
	} else {
		if !recvT.Valid() {
			return
		}
		anonKey = e.typeKey(recvT)
		existing = e.anonMethodsByKey[anonKey]
	}

	haveKey := make(map[string]bool, len(existing))
	for _, cm := range existing {
		haveKey[methodKey(cm.name, cm.pkgPath)] = true
	}

	type bfsItem struct {
		curT       goir.Type
		path       []embedStep
		hasPtrStep bool
		depth      int
	}
	queue := []bfsItem{{curT: rootStruct, hasPtrStep: ptrRecv, depth: 0}}
	visited := map[goir.TypeID]bool{rootStruct.ID(): true}
	cands := make(map[string][]embedCand)
	addCand := func(mk string, depth int, cm concreteMethod) {
		// Stage 2 already emits promoted wrappers for exported and same-package
		// methods; only synthesize foreign unexported promoted methods here so
		// dead exported methods on embedded types are never resurrected.
		if isExportedName(cm.name) || cm.pkgPath == "" || cm.pkgPath == e.pkg.PkgPath() {
			return
		}
		if haveKey[mk] {
			return
		}
		cands[mk] = append(cands[mk], embedCand{depth: depth, method: cm})
	}

	makeSym := func(mname, mPkg string) string {
		var base string
		if isNamed {
			base = "(" + recvKey + ")." + mname
		} else {
			base = "rtti.promoted." + anonKey + "." + mname
		}
		if e.pkg.Func(base).Valid() {
			return "rtti.promoted." + sanitizeHint(recvKey+anonKey) + "." + sanitizeHint(mPkg) + "." + mname
		}
		if prev, exists := e.promotedBySym[base]; exists && prev.recvT.ID() != recvT.ID() {
			return "rtti.promoted." + sanitizeHint(recvKey+anonKey) + "." + sanitizeHint(mPkg) + "." + mname
		}
		return base
	}

	for head := 0; head < len(queue); head++ {
		item := queue[head]
		for fi := range item.curT.NumFields() {
			f := item.curT.Field(fi)
			if !f.Embedded {
				continue
			}
			ft := item.curT.FieldType(fi)
			if !ft.Valid() {
				continue
			}
			nextDepth := item.depth + 1

			if ft.Kind() == goir.TypePointer && ft.Name() == "" {
				elem := ft.Elem()
				if !elem.Valid() {
					continue
				}
				nextPath := append(slices.Clone(item.path), embedStep{offset: f.Offset, derefPtr: true})
				for _, em := range e.embeddableMethodsFor(ft) {
					if em.promoted != nil {
						continue
					}
					mk := methodKey(em.name, em.pkgPath)
					wrapSym := makeSym(em.name, em.pkgPath)
					spec := &promotedMethodSpec{
						recvT:         recvT,
						sig:           em.sig,
						sigHasRecv:    !em.sigNoRecv,
						path:          nextPath,
						targetSym:     em.sym,
						targetRecvT:   elem,
						targetWantPtr: !em.isValRecv,
					}
					if !em.isValRecv {
						spec.targetRecvT = ft
					}
					addCand(mk, nextDepth, concreteMethod{
						name:      em.name,
						pkgPath:   em.pkgPath,
						sym:       wrapSym,
						sig:       em.sig,
						sigNoRecv: em.sigNoRecv,
						isValRecv: !ptrRecv,
						promoted:  spec,
					})
				}
				if elem.Kind() == goir.TypeStruct && !visited[elem.ID()] {
					visited[elem.ID()] = true
					queue = append(queue, bfsItem{
						curT:       elem,
						path:       nextPath,
						hasPtrStep: true,
						depth:      nextDepth,
					})
				}
				continue
			}

			nextPath := append(slices.Clone(item.path), embedStep{offset: f.Offset, derefPtr: false})
			if ft.Kind() == goir.TypeInterface && ft.NumMethods() > 0 {
				ifacePkg := interfacePkgPath(ft)
				for mi := range ft.NumMethods() {
					im := ft.Method(mi)
					mPkg := im.PkgPath
					if !isExportedName(im.Name) && mPkg == "" {
						mPkg = ifacePkg
					}
					mk := methodKey(im.Name, mPkg)
					wrapSym := makeSym(im.Name, mPkg)
					spec := &promotedMethodSpec{
						recvT:          recvT,
						sig:            im.SigID,
						sigHasRecv:     false,
						path:           nextPath,
						isIface:        true,
						ifaceMethodIdx: mi,
					}
					addCand(mk, nextDepth, concreteMethod{
						name:      im.Name,
						pkgPath:   mPkg,
						sym:       wrapSym,
						sig:       im.SigID,
						sigNoRecv: true,
						isValRecv: !ptrRecv,
						promoted:  spec,
					})
				}
				continue
			}

			var fieldMethods []concreteMethod
			if item.hasPtrStep {
				if mk := typeMethodSetKey(ft); mk != "" {
					fieldMethods = e.embeddableMethodsByKey("*" + mk)
				} else if pt, ok := e.ptrToType[ft.ID()]; ok {
					fieldMethods = e.embeddableMethodsFor(pt)
				}
				if len(fieldMethods) == 0 {
					fieldMethods = e.embeddableMethodsFor(ft)
				}
			} else {
				fieldMethods = e.embeddableMethodsFor(ft)
			}
			for _, em := range fieldMethods {
				if em.promoted != nil {
					continue
				}
				if !em.isValRecv && !item.hasPtrStep {
					continue
				}
				mk := methodKey(em.name, em.pkgPath)
				wrapSym := makeSym(em.name, em.pkgPath)
				spec := &promotedMethodSpec{
					recvT:         recvT,
					sig:           em.sig,
					sigHasRecv:    !em.sigNoRecv,
					path:          nextPath,
					targetSym:     em.sym,
					targetRecvT:   ft,
					targetWantPtr: !em.isValRecv,
				}
				addCand(mk, nextDepth, concreteMethod{
					name:      em.name,
					pkgPath:   em.pkgPath,
					sym:       wrapSym,
					sig:       em.sig,
					sigNoRecv: em.sigNoRecv,
					isValRecv: !ptrRecv,
					promoted:  spec,
				})
			}
			if ft.Kind() == goir.TypeStruct && !visited[ft.ID()] {
				visited[ft.ID()] = true
				queue = append(queue, bfsItem{
					curT:       ft,
					path:       nextPath,
					hasPtrStep: item.hasPtrStep,
					depth:      nextDepth,
				})
			}
		}
	}

	if len(cands) == 0 {
		return
	}
	keys := make([]string, 0, len(cands))
	for mk := range cands {
		keys = append(keys, mk)
	}
	slices.Sort(keys)
	for _, mk := range keys {
		list := cands[mk]
		minDepth := list[0].depth
		for _, c := range list[1:] {
			if c.depth < minDepth {
				minDepth = c.depth
			}
		}
		var winners []embedCand
		for _, c := range list {
			if c.depth == minDepth {
				winners = append(winners, c)
			}
		}
		if len(winners) != 1 {
			continue
		}
		cm := winners[0].method
		if cm.promoted != nil && !cm.promoted.recvT.Valid() {
			// Synthetic pointer receiver for named struct without *T in pkg.
			cm.promoted.recvT = rootStruct
		}
		if cm.promoted != nil {
			e.promotedBySym[cm.sym] = cm.promoted
		}
		if isNamed {
			e.methodsByTy[recvKey] = append(e.methodsByTy[recvKey], cm)
		} else {
			e.anonMethodsByKey[anonKey] = append(e.anonMethodsByKey[anonKey], cm)
		}
	}
}

// ensurePromotedMethodWrapper lazily emits a LinkOnceODR + VisHidden LIR
// forwarding wrapper for promoted embedded methods (such as foreign unexported
// struct/interface methods skipped by Stage 2) when referenced by an itab or
// callable UncommonType slot.
func (e *emitter) ensurePromotedMethodWrapper(m concreteMethod) {
	spec := m.promoted
	if spec == nil || e.seenFuncs[m.sym] || e.pkg.Func(m.sym).IsDefined() {
		return
	}
	if spec.sig == 0 || uint64(spec.sig) >= uint64(e.pkg.NumTypes()) {
		return
	}
	sig := e.pkg.Type(spec.sig)
	if !sig.Valid() || sig.Kind() != goir.TypeFunc {
		return
	}
	e.seenFuncs[m.sym] = true
	e.ensureTypes()

	paramStart := 0
	if spec.sigHasRecv {
		paramStart = 1
	}
	nExplicit := max(sig.NumParams()-paramStart, 0)
	explicitTypes := make([]goir.Type, nExplicit)
	for i := range nExplicit {
		explicitTypes[i] = sig.Param(paramStart + i)
	}
	resTypes := make([]goir.Type, sig.NumResults())
	for i := range resTypes {
		resTypes[i] = sig.Result(i)
	}

	cc := typelayout.LowerCallConv(sig.CallConv())
	if cc == lir.CCGo && e.callConv != lir.CCGo {
		cc = e.callConv
	}

	wrapParams := make([]lir.ParamSpec, 0, 2+len(explicitTypes))
	if !m.isValRecv {
		wrapParams = append(wrapParams, lir.ParamSpec{TypeID: e.ptrT})
	} else {
		rs, _, err := e.tm.ParamSpecFor(spec.recvT)
		if err != nil {
			rs = lir.ParamSpec{TypeID: e.lowerSSAType(spec.recvT)}
		}
		wrapParams = append(wrapParams, rs)
	}
	explicitSpecs := make([]lir.ParamSpec, len(explicitTypes))
	for i, pt := range explicitTypes {
		ps, _, err := e.tm.ParamSpecFor(pt)
		if err != nil {
			ps = lir.ParamSpec{TypeID: e.lowerSSAType(pt)}
		}
		explicitSpecs[i] = ps
		wrapParams = append(wrapParams, ps)
	}

	rl, err := e.tm.PlanResultLayout(resTypes)
	if err != nil {
		rl = typelayout.ResultLayout{}
	}
	paramOffset := 0
	if rl.HasSRet {
		wrapParams = append([]lir.ParamSpec{rl.SRetSpec}, wrapParams...)
		paramOffset = 1
	}

	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     m.sym,
		Sig:     lir.FuncSig{CallConv: cc, Params: wrapParams, Results: rl.Results},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
	})
	cur := fn.NewBlock()

	emitNilGuard := func(ptr lir.ValueID) {
		nullPtr := cur.AddValue(lir.OpConstNull, e.ptrT, 0, "").ID
		isNil := cur.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "", ptr, nullPtr).ID
		bTrap := fn.NewBlock()
		bOK := fn.NewBlock()
		cur.Set(lir.BlockIf, []lir.ValueID{isNil}, []lir.BlockID{bTrap.BlockID(), bOK.BlockID()})
		bTrap.AddValue(lir.OpCall, e.voidT, int64(lir.CCGo), "runtime.checkNil", ptr)
		bTrap.Set(lir.BlockUnreachable, nil, nil)
		cur = bOK
	}

	var sretArg lir.ValueID
	if rl.HasSRet {
		sretArg = cur.AddValue(lir.OpParam, e.ptrT, 0, "sret").ID
	}
	recvParam := cur.AddValue(lir.OpParam, wrapParams[paramOffset].TypeID, int64(paramOffset), "recv").ID
	explicitArgs := make([]lir.ValueID, 0, len(explicitSpecs))
	for i := paramOffset + 1; i < len(wrapParams); i++ {
		explicitArgs = append(explicitArgs, cur.AddValue(lir.OpParam, wrapParams[i].TypeID, int64(i), "").ID)
	}

	var curPtr lir.ValueID
	if !m.isValRecv {
		curPtr = recvParam
		emitNilGuard(curPtr)
	} else if isLargeAggregate(spec.recvT) {
		curPtr = recvParam
	} else if spec.recvT.Size() == 0 {
		curPtr = cur.AddValue(lir.OpSymAddr, e.ptrT, 0, "runtime.gcZeroBase").ID
	} else {
		slot := cur.AddValue(lir.OpStackAlloc, e.ptrT, spec.recvT.Size(), "recv_slot").ID
		cur.AddValue(lir.OpStore, e.voidT, max(spec.recvT.Align(), 1), "", slot, recvParam)
		curPtr = slot
	}

	for idxPos, step := range spec.path {
		if step.offset != 0 {
			curPtr = cur.AddValue(lir.OpFieldPtr, e.ptrT, step.offset, "", curPtr).ID
		}
		if step.derefPtr {
			curPtr = cur.AddValue(lir.OpLoad, e.ptrT, e.addrSize, "", curPtr).ID
			if idxPos < len(spec.path)-1 || spec.isIface || !spec.targetWantPtr {
				emitNilGuard(curPtr)
			}
		}
	}

	emitForwardRet := func(calleeSig lir.FuncSig, op lir.Op, sym string, args []lir.ValueID) {
		needSig := op == lir.OpCallIndirect || rl.HasSRet || cc.Spec().RequiresExplicitCallSig
		if !needSig {
			for _, p := range calleeSig.Params {
				if p.Attr != 0 {
					needSig = true
					break
				}
			}
		}
		switch len(rl.Results) {
		case 0:
			cid := cur.AddValue(op, e.voidT, int64(cc), sym, args...).ID
			if needSig {
				fn.SetCallSig(cid, calleeSig)
			}
			cur.Set(lir.BlockRet, nil, nil)
		case 1:
			rv := cur.AddValue(op, rl.Results[0], int64(cc), sym, args...).ID
			if needSig {
				fn.SetCallSig(rv, calleeSig)
			}
			cur.Set(lir.BlockRet, []lir.ValueID{rv}, nil)
		default:
			tup := cur.AddValue(op, rl.MultiRetStruct, int64(cc), sym, args...).ID
			if needSig {
				fn.SetCallSig(tup, calleeSig)
			}
			rets := make([]lir.ValueID, len(rl.Results))
			for ri, rt := range rl.Results {
				rets[ri] = cur.AddValue(lir.OpSelectN, rt, int64(ri), "", tup).ID
			}
			cur.Set(lir.BlockRet, rets, nil)
		}
	}

	if spec.isIface {
		ifc := cur.AddValue(lir.OpLoad, e.ifaceHdrT, e.wordSize, "", curPtr).ID
		tab := cur.AddValue(lir.OpSelectN, e.ptrT, 0, "", ifc).ID
		data := cur.AddValue(lir.OpSelectN, e.ptrT, int64(e.tm.IfaceDataFieldIdx), "", ifc).ID
		emitNilGuard(tab)
		funOff := alignUp(2*e.wordSize+4, e.wordSize) + int64(spec.ifaceMethodIdx)*e.wordSize
		fnPtr := cur.AddValue(lir.OpLoad, e.ptrT, e.addrSize, "", cur.AddValue(lir.OpFieldPtr, e.ptrT, funOff, "itab.fun", tab).ID).ID

		calleeParams := make([]lir.ParamSpec, 0, 2+len(explicitSpecs))
		if rl.HasSRet {
			calleeParams = append(calleeParams, rl.SRetSpec)
		}
		calleeParams = append(calleeParams, lir.ParamSpec{TypeID: e.ptrT})
		calleeParams = append(calleeParams, explicitSpecs...)
		calleeSig := lir.FuncSig{CallConv: cc, Params: calleeParams, Results: rl.Results}

		callArgs := make([]lir.ValueID, 0, 1+len(calleeParams))
		callArgs = append(callArgs, fnPtr)
		if rl.HasSRet {
			callArgs = append(callArgs, sretArg)
		}
		callArgs = append(callArgs, data)
		callArgs = append(callArgs, explicitArgs...)
		emitForwardRet(calleeSig, lir.OpCallIndirect, "", callArgs)
		return
	}

	calleeParams := make([]lir.ParamSpec, 0, 2+len(explicitSpecs))
	if rl.HasSRet {
		calleeParams = append(calleeParams, rl.SRetSpec)
	}
	var targetRecvSpec lir.ParamSpec
	if spec.targetWantPtr {
		targetRecvSpec = lir.ParamSpec{TypeID: e.ptrT}
	} else {
		rs, _, rerr := e.tm.ParamSpecFor(spec.targetRecvT)
		if rerr != nil {
			rs = lir.ParamSpec{TypeID: e.lowerSSAType(spec.targetRecvT)}
		}
		targetRecvSpec = rs
	}
	calleeParams = append(calleeParams, targetRecvSpec)
	calleeParams = append(calleeParams, explicitSpecs...)
	calleeSig := lir.FuncSig{CallConv: cc, Params: calleeParams, Results: rl.Results}

	if !e.seenFuncs[spec.targetSym] && !e.pkg.Func(spec.targetSym).Valid() {
		e.seenFuncs[spec.targetSym] = true
		e.cgu.AddFunc(lir.FuncSpec{
			Sym:     spec.targetSym,
			Sig:     calleeSig,
			Linkage: lir.LinkExternal,
			Vis:     e.symVis(),
		})
	}

	callArgs := make([]lir.ValueID, 0, len(calleeParams))
	if rl.HasSRet {
		callArgs = append(callArgs, sretArg)
	}
	switch {
	case spec.targetWantPtr || isLargeAggregate(spec.targetRecvT):
		callArgs = append(callArgs, curPtr)
	case spec.targetRecvT.Size() == 0:
		callArgs = append(callArgs, cur.AddValue(lir.OpConstZero, e.lowerSSAType(spec.targetRecvT), 0, "").ID)
	default:
		callArgs = append(callArgs, cur.AddValue(lir.OpLoad, e.lowerSSAType(spec.targetRecvT), max(spec.targetRecvT.Align(), 1), "", curPtr).ID)
	}
	callArgs = append(callArgs, explicitArgs...)
	emitForwardRet(calleeSig, lir.OpCall, spec.targetSym, callArgs)
}
