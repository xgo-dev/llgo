package reflectdata

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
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
	depth     int
	ambiguous bool
	method    concreteMethod
}

type embedNode struct {
	depth      int
	path       []embedStep
	hasPtrStep bool // True if any step along path dereferenced an embedded pointer
	isPtr      bool // True if embedded field itself is unnamed *E
	isIface    bool // True if embedded field is a non-empty interface
	ambiguous  bool // True if an ancestor struct was reached via multiple paths at the same depth
	fieldT     goir.Type
	elemT      goir.Type
}

func (e *emitter) collectEmbedNodes(rootStruct goir.Type) []embedNode {
	type bfsItem struct {
		curT       goir.Type
		path       []embedStep
		hasPtrStep bool
		ambiguous  bool
	}
	level := []bfsItem{{curT: rootStruct}}
	visitedDepth := map[goir.TypeID]int{rootStruct.ID(): 0}
	var nodes []embedNode
	for depth := 0; len(level) > 0; depth++ {
		nextDepth := depth + 1
		var nextLevel []bfsItem
		var nextIdx map[goir.TypeID]int
		enqueueNext := func(t goir.Type, path []embedStep, hasPtr, amb bool) {
			if t.Kind() != goir.TypeStruct {
				return
			}
			if prevD, seen := visitedDepth[t.ID()]; seen && prevD < nextDepth {
				return
			}
			if idx, inNext := nextIdx[t.ID()]; inNext {
				nextLevel[idx].ambiguous = true
				if hasPtr {
					nextLevel[idx].hasPtrStep = true
				}
				return
			}
			if nextIdx == nil {
				nextIdx = make(map[goir.TypeID]int)
			}
			visitedDepth[t.ID()] = nextDepth
			nextIdx[t.ID()] = len(nextLevel)
			nextLevel = append(nextLevel, bfsItem{
				curT: t, path: path, hasPtrStep: hasPtr, ambiguous: amb,
			})
		}
		for _, item := range level {
			for fi := range item.curT.NumFields() {
				f := item.curT.Field(fi)
				if !f.Embedded {
					continue
				}
				ft := item.curT.FieldType(fi)
				if !ft.Valid() {
					continue
				}
				if ft.Kind() == goir.TypePointer && ft.Name() == "" {
					elem := ft.Elem()
					if !elem.Valid() {
						continue
					}
					nextPath := append(slices.Clone(item.path), embedStep{offset: f.Offset, derefPtr: true})
					nodes = append(nodes, embedNode{
						depth: nextDepth, path: nextPath, hasPtrStep: true,
						isPtr: true, ambiguous: item.ambiguous, fieldT: ft, elemT: elem,
					})
					enqueueNext(elem, nextPath, true, item.ambiguous)
					continue
				}
				nextPath := append(slices.Clone(item.path), embedStep{offset: f.Offset, derefPtr: false})
				if ft.Kind() == goir.TypeInterface && ft.NumMethods() > 0 {
					nodes = append(nodes, embedNode{
						depth: nextDepth, path: nextPath, hasPtrStep: item.hasPtrStep,
						isIface: true, ambiguous: item.ambiguous, fieldT: ft, elemT: ft,
					})
					continue
				}
				nodes = append(nodes, embedNode{
					depth: nextDepth, path: nextPath, hasPtrStep: item.hasPtrStep,
					ambiguous: item.ambiguous, fieldT: ft, elemT: ft,
				})
				enqueueNext(ft, nextPath, item.hasPtrStep, item.ambiguous)
			}
		}
		level = nextLevel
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
			ptrKey := "*" + recvKey
			// A method declared directly on *T shadows any embedded method of
			// the same name/package even for value type T (Go method-set rules),
			// preventing embedded value methods from leaking onto T.
			for _, cm := range e.methodsByTy[ptrKey] {
				if cm.promoted == nil && !cm.isValRecv {
					if fn := e.pkg.Func(cm.sym); !fn.Valid() || fn.Policy()&goir.PolicyWrapper == 0 {
						haveKey[methodKey(cm.name, cm.pkgPath)] = true
					}
				}
			}
			for _, cm := range e.callMethodsByTy[ptrKey] {
				if !cm.isValRecv {
					haveKey[methodKey(cm.name, cm.pkgPath)] = true
				}
			}
			for mk := range e.noInterfaceByTy[ptrKey] {
				haveKey[mk] = true
			}
		}
	}

	declPkg := typeDeclPkgPath(rootStruct)
	isForeignStruct := isNamed && declPkg != "" && declPkg != e.pkg.PkgPath()

	// IR build already emits promoted wrappers for boxed exported/same-package
	// methods and bodyless external declarations for direct methods of lowered
	// foreign embedded structs. Always promote missing foreign unexported
	// methods; also promote missing exported/same-package methods when reflect
	// typelinks are active, rootStruct is reflect-visible, and rootStruct was
	// not injected post-Stage-2 by cross-package optimization (whose foreign
	// direct method declarations may be absent from e.pkg).
	allowReflectPromoted := !e.isOptInjectedForeignNamed(rootStruct) && !e.opts.SkipTypelinks && e.isTypeReflectObservable(rootStruct)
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
					depth:     node.depth,
					ambiguous: node.ambiguous,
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
					depth:     node.depth,
					ambiguous: node.ambiguous,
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
			if !hasPtr {
				// Direct pointer-receiver methods on an embedded struct *E at
				// node.depth shadow deeper embedded methods and create same-depth
				// ambiguity even when computing value type T's method set.
				for _, pm := range e.embeddableMethodsByKey("*" + ek) {
					if pm.promoted != nil || pm.isValRecv || e.noInterfaceSyms[pm.sym] {
						continue
					}
					if fn := e.pkg.Func(pm.sym); fn.Valid() && fn.Policy()&goir.PolicyWrapper != 0 {
						continue
					}
					mk := methodKey(pm.name, pm.pkgPath)
					if !haveKey[mk] {
						cands[mk] = append(cands[mk], embedCand{depth: node.depth})
					}
				}
			}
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
				depth:     node.depth,
				ambiguous: node.ambiguous,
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
		if len(winners) != 1 || winners[0].ambiguous || winners[0].method.sym == "" {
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
