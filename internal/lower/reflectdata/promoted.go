package reflectdata

import (
	"crypto/sha256"
	"encoding/hex"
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

type embedNode struct {
	depth      int
	path       []embedStep
	hasPtrStep bool // True if any step along path dereferenced an embedded pointer
	isPtr      bool // True if embedded field itself is unnamed *E
	isIface    bool // True if embedded field is a non-empty interface
	fieldT     goir.Type
	elemT      goir.Type
}

func (e *emitter) collectEmbedNodes(rootStruct goir.Type) []embedNode {
	type bfsItem struct {
		curT       goir.Type
		path       []embedStep
		hasPtrStep bool
		depth      int
	}
	queue := []bfsItem{{curT: rootStruct, depth: 0}}
	visited := map[goir.TypeID]bool{rootStruct.ID(): true}
	var nodes []embedNode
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
				nodes = append(nodes, embedNode{
					depth: nextDepth, path: nextPath, hasPtrStep: true,
					isPtr: true, fieldT: ft, elemT: elem,
				})
				if elem.Kind() == goir.TypeStruct && !visited[elem.ID()] {
					visited[elem.ID()] = true
					queue = append(queue, bfsItem{curT: elem, path: nextPath, hasPtrStep: true, depth: nextDepth})
				}
				continue
			}
			nextPath := append(slices.Clone(item.path), embedStep{offset: f.Offset, derefPtr: false})
			if ft.Kind() == goir.TypeInterface && ft.NumMethods() > 0 {
				nodes = append(nodes, embedNode{
					depth: nextDepth, path: nextPath, hasPtrStep: item.hasPtrStep,
					isIface: true, fieldT: ft, elemT: ft,
				})
				continue
			}
			nodes = append(nodes, embedNode{
				depth: nextDepth, path: nextPath, hasPtrStep: item.hasPtrStep,
				fieldT: ft, elemT: ft,
			})
			if ft.Kind() == goir.TypeStruct && !visited[ft.ID()] {
				visited[ft.ID()] = true
				queue = append(queue, bfsItem{curT: ft, path: nextPath, hasPtrStep: item.hasPtrStep, depth: nextDepth})
			}
		}
	}
	return nodes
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
		targets = append(targets, structTarget{t: t, ptrT: e.ptrToType[e.typeDesc(t)]})
	}
	if len(targets) == 0 {
		return
	}

	// Lazily index OpCall / BoxedImpls foreign unexported methods only when
	// pkg actually has at least one package-owned struct with an Embedded field.
	e.collectCallMethodsByTy()

	dirtyNamed := make(map[string]bool)
	dirtyAnon := make(map[string]bool)
	for _, st := range targets {
		nodes := e.collectEmbedNodes(st.t)
		if len(nodes) == 0 {
			continue
		}
		e.promoteStructMethods(st.t, nodes, false, st.t, dirtyNamed, dirtyAnon)
		if st.ptrT.Valid() {
			e.promoteStructMethods(st.t, nodes, true, st.ptrT, dirtyNamed, dirtyAnon)
		} else if st.t.Name() != "" {
			e.promoteStructMethods(st.t, nodes, true, goir.Type{}, dirtyNamed, dirtyAnon)
		}
	}

	for k := range dirtyNamed {
		sortConcreteMethods(e.methodsByTy[k])
	}
	for k := range dirtyAnon {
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

func (e *emitter) promoteStructMethods(
	rootStruct goir.Type,
	nodes []embedNode,
	ptrRecv bool,
	recvT goir.Type,
	dirtyNamed, dirtyAnon map[string]bool,
) {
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
	if isNamed {
		for _, cm := range e.callMethodsByTy[recvKey] {
			haveKey[methodKey(cm.name, cm.pkgPath)] = true
		}
		for mk := range e.noInterfaceByTy[recvKey] {
			haveKey[mk] = true
		}
		if !ptrRecv {
			for mk := range e.noInterfaceByTy["*"+recvKey] {
				haveKey[mk] = true
			}
		}
	}

	// IR build already emits promoted wrappers for boxed exported/same-package
	// methods. Always promote missing foreign unexported methods; also promote
	// missing exported/same-package methods when reflect typelinks are active
	// and rootStruct is reflect-visible (e.g., declaring package of an embedded
	// struct only inspected via composite reflect.TypeOf in a downstream package).
	allowReflectPromoted := !e.opts.SkipTypelinks && e.isTypeReflectObservable(rootStruct)
	wantPromotedMethod := func(mname, mPkg string) (string, bool) {
		if mname == "" {
			return "", false
		}
		isForeignUnexp := !isExportedName(mname) && mPkg != "" && mPkg != e.pkg.PkgPath()
		if !isForeignUnexp {
			if !allowReflectPromoted {
				return "", false
			}
			if !isExportedName(mname) && mPkg == "" {
				return "", false
			}
		}
		mk := methodKey(mname, mPkg)
		if haveKey[mk] || (recvKey != "" && e.isNoInterfaceMethod(recvKey, mname, mPkg)) {
			return "", false
		}
		return mk, true
	}

	fieldDepth := make(map[string]int)
	recordFields := func(st goir.Type, depth int) {
		for fi := range st.NumFields() {
			f := st.Field(fi)
			if f.Name == "" || f.Name == "_" {
				continue
			}
			fPkg := f.PkgPath
			if !isExportedName(f.Name) && fPkg == "" {
				fPkg = typeDeclPkgPath(st)
			}
			mk := methodKey(f.Name, fPkg)
			if prev, ok := fieldDepth[mk]; !ok || depth < prev {
				fieldDepth[mk] = depth
			}
		}
	}
	recordFields(rootStruct, 0)
	for _, node := range nodes {
		if node.elemT.Valid() && node.elemT.Kind() == goir.TypeStruct {
			recordFields(node.elemT, node.depth)
		}
	}

	declPkg := typeDeclPkgPath(rootStruct)
	isForeignStruct := isNamed && declPkg != "" && declPkg != e.pkg.PkgPath()
	makeSym := func(mname, mPkg string) string {
		disambig := func() string {
			sum := sha256.Sum256([]byte(recvKey + "\x00" + anonKey + "\x00" + mPkg + "\x00" + mname))
			return "rtti.promoted." + sanitizeHint(recvKey+anonKey) + "." + hex.EncodeToString(sum[:8]) + "." + mname
		}
		if isForeignStruct {
			return disambig()
		}
		var base string
		if isNamed {
			base = "(" + recvKey + ")." + mname
		} else {
			base = "rtti.promoted." + anonKey + "." + mname
		}
		if e.pkg.Func(base).Valid() {
			return disambig()
		}
		if prev, exists := e.promotedBySym[base]; exists && prev.recvT.ID() != recvT.ID() {
			return disambig()
		}
		return base
	}

	cands := make(map[string][]embedCand)
	recordBlocked := func(embedKey string, depth int) {
		if embedKey == "" || len(e.noInterfaceByTy) == 0 {
			return
		}
		for mk := range e.noInterfaceByTy[embedKey] {
			if !haveKey[mk] {
				cands[mk] = append(cands[mk], embedCand{depth: depth})
			}
		}
	}
	for _, node := range nodes {
		if node.isPtr {
			if ek := typeMethodSetKey(node.elemT); ek != "" {
				recordBlocked("*"+ek, node.depth)
				recordBlocked(ek, node.depth)
			}
			for _, em := range e.embeddableMethodsFor(node.fieldT) {
				if em.promoted != nil || e.noInterfaceSyms[em.sym] {
					continue
				}
				mk, ok := wantPromotedMethod(em.name, em.pkgPath)
				if !ok {
					continue
				}
				spec := &promotedMethodSpec{
					recvT:         recvT,
					sig:           em.sig,
					sigHasRecv:    !em.sigNoRecv,
					path:          node.path,
					targetSym:     em.sym,
					targetRecvT:   node.elemT,
					targetWantPtr: !em.isValRecv,
				}
				if !em.isValRecv {
					spec.targetRecvT = node.fieldT
				}
				cands[mk] = append(cands[mk], embedCand{
					depth: node.depth,
					method: concreteMethod{
						name: em.name, pkgPath: em.pkgPath, sym: makeSym(em.name, em.pkgPath),
						sig: em.sig, sigNoRecv: em.sigNoRecv, isValRecv: !ptrRecv, promoted: spec,
					},
				})
			}
			continue
		}

		if node.isIface {
			ifacePkg := interfacePkgPath(node.fieldT)
			for mi := range node.fieldT.NumMethods() {
				im := node.fieldT.Method(mi)
				mPkg := im.PkgPath
				if !isExportedName(im.Name) && mPkg == "" {
					mPkg = ifacePkg
				}
				mk, ok := wantPromotedMethod(im.Name, mPkg)
				if !ok {
					continue
				}
				spec := &promotedMethodSpec{
					recvT: recvT, sig: im.SigID, sigHasRecv: false,
					path: node.path, isIface: true, ifaceMethodIdx: mi,
				}
				cands[mk] = append(cands[mk], embedCand{
					depth: node.depth,
					method: concreteMethod{
						name: im.Name, pkgPath: mPkg, sym: makeSym(im.Name, mPkg),
						sig: im.SigID, sigNoRecv: true, isValRecv: !ptrRecv, promoted: spec,
					},
				})
			}
			continue
		}

		hasPtr := ptrRecv || node.hasPtrStep
		var fieldMethods []concreteMethod
		if hasPtr {
			if mk := typeMethodSetKey(node.fieldT); mk != "" {
				fieldMethods = e.embeddableMethodsByKey("*" + mk)
			} else if pt, ok := e.ptrToType[e.typeDesc(node.fieldT)]; ok {
				fieldMethods = e.embeddableMethodsFor(pt)
			}
			if len(fieldMethods) == 0 {
				fieldMethods = e.embeddableMethodsFor(node.fieldT)
			}
		} else {
			fieldMethods = e.embeddableMethodsFor(node.fieldT)
		}
		if ek := typeMethodSetKey(node.fieldT); ek != "" {
			recordBlocked(ek, node.depth)
			recordBlocked("*"+ek, node.depth)
		}
		for _, em := range fieldMethods {
			if em.promoted != nil || e.noInterfaceSyms[em.sym] || (!em.isValRecv && !hasPtr) {
				continue
			}
			mk, ok := wantPromotedMethod(em.name, em.pkgPath)
			if !ok {
				continue
			}
			spec := &promotedMethodSpec{
				recvT: recvT, sig: em.sig, sigHasRecv: !em.sigNoRecv,
				path: node.path, targetSym: em.sym, targetRecvT: node.fieldT, targetWantPtr: !em.isValRecv,
			}
			cands[mk] = append(cands[mk], embedCand{
				depth: node.depth,
				method: concreteMethod{
					name: em.name, pkgPath: em.pkgPath, sym: makeSym(em.name, em.pkgPath),
					sig: em.sig, sigNoRecv: em.sigNoRecv, isValRecv: !ptrRecv, promoted: spec,
				},
			})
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
		if len(winners) != 1 || winners[0].method.sym == "" {
			continue
		}
		if fd, ok := fieldDepth[mk]; ok && fd <= minDepth {
			continue
		}
		cm := winners[0].method
		if cm.promoted != nil && !cm.promoted.recvT.Valid() {
			cm.promoted.recvT = rootStruct
		}
		if cm.promoted != nil {
			e.promotedBySym[cm.sym] = cm.promoted
		}
		if isNamed {
			e.methodsByTy[recvKey] = append(e.methodsByTy[recvKey], cm)
			dirtyNamed[recvKey] = true
		} else {
			e.anonMethodsByKey[anonKey] = append(e.anonMethodsByKey[anonKey], cm)
			dirtyAnon[anonKey] = true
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

	needEHWrap := e.opts.EmitEHWrap && (spec.isIface || e.opts.MayRecover == nil || e.opts.MayRecover(spec.targetSym))
	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     m.sym,
		Sig:     lir.FuncSig{CallConv: cc, Params: wrapParams, Results: rl.Results},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    e.ehWrapAttr(needEHWrap),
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
		slotVal := cur.AddValue(lir.OpStackAlloc, e.ptrT, spec.recvT.Size(), "recv_slot")
		if align := spec.recvT.Align(); align > e.wordSize {
			slotVal.AddFlags(lir.EncodeAlignFlag(align))
		}
		slot := slotVal.ID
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
		wrapTok := e.emitEHWrapEnter(cur, needEHWrap)
		switch len(rl.Results) {
		case 0:
			cv := cur.AddValue(op, e.voidT, int64(cc), sym, args...)
			if needEHWrap {
				cv.AddFlags(lir.FlagNoInline)
			}
			if needSig {
				fn.SetCallSig(cv.ID, calleeSig)
			}
			e.emitEHWrapLeave(cur, needEHWrap, wrapTok)
			cur.Set(lir.BlockRet, nil, nil)
		case 1:
			rv := cur.AddValue(op, rl.Results[0], int64(cc), sym, args...)
			if needEHWrap {
				rv.AddFlags(lir.FlagNoInline)
			}
			if needSig {
				fn.SetCallSig(rv.ID, calleeSig)
			}
			e.emitEHWrapLeave(cur, needEHWrap, wrapTok)
			cur.Set(lir.BlockRet, []lir.ValueID{rv.ID}, nil)
		default:
			tup := cur.AddValue(op, rl.MultiRetStruct, int64(cc), sym, args...)
			if needEHWrap {
				tup.AddFlags(lir.FlagNoInline)
			}
			if needSig {
				fn.SetCallSig(tup.ID, calleeSig)
			}
			rets := make([]lir.ValueID, len(rl.Results))
			for ri, rt := range rl.Results {
				rets[ri] = cur.AddValue(lir.OpSelectN, rt, int64(rl.ResultFieldIndex(ri)), "", tup.ID).ID
			}
			e.emitEHWrapLeave(cur, needEHWrap, wrapTok)
			cur.Set(lir.BlockRet, rets, nil)
		}
	}

	if spec.isIface {
		ifc := cur.AddValue(lir.OpLoad, e.ifaceHdrT, e.tm.WordAlign, "", curPtr).ID
		tab := cur.AddValue(lir.OpSelectN, e.ptrT, 0, "", ifc).ID
		data := cur.AddValue(lir.OpSelectN, e.ptrT, int64(e.tm.IfaceDataFieldIdx), "", ifc).ID
		emitNilGuard(tab)
		funOff := alignUp(2*e.wordSize+4, e.wordSize) + int64(spec.ifaceMethodIdx)*e.wordSize
		fnPtr := cur.AddValue(lir.OpLoad, e.ptrT, e.tm.PtrAlign, "", cur.AddValue(lir.OpFieldPtr, e.ptrT, funOff, "itab.fun", tab).ID).ID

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

func (e *emitter) ehWrapAttr(needEHWrap bool) lir.FuncAttr {
	if needEHWrap {
		return lir.AttrWrapper | lir.AttrPreserveFP | lir.AttrNoInline | lir.AttrNoTailCalls
	}
	return lir.AttrWrapper
}

func (e *emitter) emitEHWrapEnter(b *lir.Block, needEHWrap bool) lir.ValueID {
	if !needEHWrap {
		return 0
	}
	kVal := b.AddValue(lir.OpConstInt, e.i32T, 4, "").ID
	tv := b.AddValue(lir.OpCall, e.i32T, int64(lir.CCGo), "runtime.ehEnterWrap", kVal)
	tv.AddFlags(lir.FlagNoUnwind)
	return tv.ID
}

func (e *emitter) emitEHWrapLeave(b *lir.Block, needEHWrap bool, tok lir.ValueID) {
	if !needEHWrap {
		return
	}
	lv := b.AddValue(lir.OpCall, e.voidT, int64(lir.CCGo), "runtime.ehLeaveWrap", tok)
	lv.AddFlags(lir.FlagNoUnwind)
}
