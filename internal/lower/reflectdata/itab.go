package reflectdata

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
)

// emitMethodNameGlobal interns a short deduplicated method-name byte array
// (`rtti.mname.<hash>`) shared across all value-receiver nil-pointer thunks
// with the same method name, keeping binary size minimal.
func (e *emitter) emitMethodNameGlobal(meth string) string {
	e.ensureTypes()
	sum := sha256.Sum256([]byte(meth))
	sym := "rtti.mname." + hex.EncodeToString(sum[:12])
	if !e.seenGlobals[sym] {
		e.addGlobalIfNew(lir.Global{
			Sym:         sym,
			TypeID:      e.cgu.AddArrayType(e.i8T, int64(len(meth))),
			Linkage:     lir.LinkOnceODR,
			Vis:         lir.VisHidden,
			Const:       true,
			UnnamedAddr: true,
			Align:       1,
			Data:        []byte(meth),
		})
	}
	return sym
}

// methodSigMatches reports whether concrete method function signature fnSig
// (whose Param(0) is the receiver) matches interface method signature ifaceSig.
func methodSigMatches(fnSig, ifaceSig goir.Type) bool {
	if !fnSig.Valid() || !ifaceSig.Valid() {
		return false
	}
	if fnSig.Kind() != goir.TypeFunc || ifaceSig.Kind() != goir.TypeFunc {
		return false
	}
	if fnSig.NumParams() != 1+ifaceSig.NumParams() || fnSig.NumResults() != ifaceSig.NumResults() {
		return false
	}
	if fnSig.IsVariadic() != ifaceSig.IsVariadic() || fnSig.CallConv() != ifaceSig.CallConv() {
		return false
	}
	for i := range ifaceSig.NumParams() {
		if !fnSig.Param(i + 1).Identical(ifaceSig.Param(i)) {
			return false
		}
	}
	for i := range ifaceSig.NumResults() {
		if !fnSig.Result(i).Identical(ifaceSig.Result(i)) {
			return false
		}
	}
	return true
}

func (e *emitter) lowerSSAType(t goir.Type) lir.TypeID {
	e.ensureTypes()
	if !t.Valid() {
		return e.voidT
	}
	phys, err := e.tm.LowerSSAType(t.ID())
	if err != nil {
		return e.ptrT
	}
	return phys
}

// methodIfaceCallSym returns the function symbol installed into itab.Fun[i]
// and abi.Method.Ifn for concrete type concreteT implementing method m.
//
// Pointer-receiver methods use m.sym directly. Value-receiver methods on boxed
// concrete types (or promoted to *T) synthesize a thin LinkOnceODR + VisHidden
// wrapper thunk `rtti.thunk.<methodSym>` that adapts the 1-word *T interface
// receiver to the by-value (scalar/small OpLoad or >64B ByVal) method ABI.
func (e *emitter) methodIfaceCallSym(concreteT goir.Type, m concreteMethod) string {
	if m.promoted != nil {
		e.ensurePromotedMethodWrapper(m)
	}
	if !m.isValRecv {
		if concreteT.Valid() && concreteT.Kind() == goir.TypePointer && !e.isDirectIface(concreteT) &&
			m.sig != 0 && uint64(m.sig) < uint64(e.pkg.NumTypes()) {
			fnSig := e.pkg.Type(m.sig)
			sigHasRecv := !m.sigNoRecv
			if fnSig.Valid() && fnSig.Kind() == goir.TypeFunc && (!sigHasRecv || fnSig.NumParams() >= 1) {
				return e.ensureIndirectPtrRecvThunk(m.sym, fnSig, sigHasRecv)
			}
		}
		return m.sym
	}
	if m.sig == 0 || uint64(m.sig) >= uint64(e.pkg.NumTypes()) {
		return m.sym
	}
	fnSig := e.pkg.Type(m.sig)
	sigHasRecv := !m.sigNoRecv
	if !fnSig.Valid() || fnSig.Kind() != goir.TypeFunc || (sigHasRecv && fnSig.NumParams() < 1) {
		return m.sym
	}
	// When concreteT is itself a direct-interface single-pointer value type
	// (e.g. map/chan/func or single-pointer struct/array boxed directly in
	// iface.data), iface.data already holds the value itself rather than a *T
	// box. Single-pointer primitives call m.sym directly; direct-iface
	// aggregates adapt the bare PhysPtr receiver into their physical struct or
	// array type via rtti.thunk.<methodSym>. When called through *T
	// (TypePointer), iface.data is *T and MUST still dereference via thunk.
	if concreteT.Valid() && concreteT.Kind() != goir.TypePointer && e.isDirectIface(concreteT) {
		return e.resolveDirectIfaceMethodSym(concreteT, m, fnSig, sigHasRecv)
	}
	recvT := concreteT
	if recvT.Valid() && recvT.Kind() == goir.TypePointer && recvT.Elem().Valid() {
		recvT = recvT.Elem()
	}
	if m.promoted != nil && m.promoted.recvT.Valid() {
		recvT = m.promoted.recvT
	} else if sigHasRecv {
		recvT = fnSig.Param(0)
	}
	if !recvT.Valid() {
		return m.sym
	}
	if concreteT.Valid() && concreteT.Kind() == goir.TypePointer && !e.isDirectIface(concreteT) {
		return e.ensureIndirectPtrValueRecvThunk(m.sym, m.name, recvT, fnSig, sigHasRecv)
	}
	return e.ensurePromotedPtrValueRecvThunk(m.sym, m.name, recvT, fnSig, sigHasRecv)
}

// ensureValueRecvThunk synthesizes `rtti.thunk.<methodSym>` taking
// ([ParamSRet@0,] *T, args...) and forwarding to methodSym with the unboxed
// value receiver T (OpLoad for scalar/small types, OpConstZero for 0B types,
// direct pointer forwarding to callee ParamByVal for >64B aggregates).
func (e *emitter) ensureValueRecvThunk(methodSym, methName string, recvT, sig goir.Type, sigIncludesRecv bool) string {
	thunkSym := ThunkSymbol(methodSym)
	if e.seenFuncs[thunkSym] {
		return thunkSym
	}
	e.seenFuncs[thunkSym] = true
	e.ensureTypes()

	paramStart := 0
	if sigIncludesRecv {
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

	thunkParams := make([]lir.ParamSpec, 0, 1+len(explicitTypes)+len(resTypes))
	calleeParams := make([]lir.ParamSpec, 0, 1+len(explicitTypes)+len(resTypes))

	// Param 0: thunk always receives boxed *T (plain PhysPtr matching lowerIfaceCall).
	thunkParams = append(thunkParams, lir.ParamSpec{TypeID: e.ptrT})
	recvSpec, _, err := e.tm.ParamSpecFor(recvT)
	if err != nil {
		recvSpec = lir.ParamSpec{TypeID: e.lowerSSAType(recvT)}
	}
	calleeParams = append(calleeParams, recvSpec)

	for _, pt := range explicitTypes {
		ps, _, err := e.tm.ParamSpecFor(pt)
		if err != nil {
			ps = lir.ParamSpec{TypeID: e.lowerSSAType(pt)}
		}
		thunkParams = append(thunkParams, ps)
		calleeParams = append(calleeParams, ps)
	}

	// Results: share canonical Stage 6 typelayout SRet / multi-return ABI rules.
	rl, err := e.tm.PlanResultLayout(resTypes)
	if err != nil {
		rl = typelayout.ResultLayout{}
	}
	hasSRet := rl.HasSRet
	results := rl.Results
	multiRetStruct := rl.MultiRetStruct
	paramOffset := 0
	if hasSRet {
		thunkParams = append([]lir.ParamSpec{rl.SRetSpec}, thunkParams...)
		calleeParams = append([]lir.ParamSpec{rl.SRetSpec}, calleeParams...)
		paramOffset = 1
	}

	calleeSig := lir.FuncSig{CallConv: cc, Params: calleeParams, Results: results}

	// For cross-package methods not present in e.pkg.Funcs, emit an external
	// FuncSpec declaration so Stage 7 LLVM backend sees exact ByVal/SRet attrs
	// on the direct OpCall. Never declare methods that exist in e.pkg.Funcs
	// (Stage 6 pkgLowerer.lowerFunc will lower them).
	if !e.seenFuncs[methodSym] && !e.pkg.Func(methodSym).Valid() {
		e.seenFuncs[methodSym] = true
		e.cgu.AddFunc(lir.FuncSpec{
			Sym:     methodSym,
			Sig:     calleeSig,
			Linkage: lir.LinkExternal,
			Vis:     e.symVis(),
		})
	}

	needEHWrap := e.opts.EmitEHWrap && (e.opts.MayRecover == nil || e.opts.MayRecover(methodSym))
	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     thunkSym,
		Sig:     lir.FuncSig{CallConv: cc, Params: thunkParams, Results: results},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    e.ehWrapAttr(needEHWrap),
	})
	b0 := fn.NewBlock()

	var sretArg lir.ValueID
	if hasSRet {
		sretArg = b0.AddValue(lir.OpParam, e.ptrT, 0, "sret").ID
	}
	recvPtr := b0.AddValue(lir.OpParam, e.ptrT, int64(paramOffset), "recv").ID
	explicitArgs := make([]lir.ValueID, 0, len(thunkParams)-(paramOffset+1))
	for i := paramOffset + 1; i < len(thunkParams); i++ {
		explicitArgs = append(explicitArgs, b0.AddValue(lir.OpParam, thunkParams[i].TypeID, int64(i), "").ID)
	}

	// Guard against calling a value-receiver method through a (*T)(nil) interface
	// value (including zero-sized and >64B value receivers per Go spec), panicking
	// with Go's exact panicwrap message.
	nullPtr := b0.AddValue(lir.OpConstNull, e.ptrT, 0, "").ID
	isNil := b0.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "", recvPtr, nullPtr).ID
	bTrap := fn.NewBlock()
	bOK := fn.NewBlock()
	b0.Set(lir.BlockIf, []lir.ValueID{isNil}, []lir.BlockID{bTrap.BlockID(), bOK.BlockID()})
	if methName == "" {
		if _, parsed, ok := parseMethodSym(methodSym); ok {
			methName = parsed
		} else {
			methName = methodSym
		}
	}
	methSym := e.emitMethodNameGlobal(methName)
	recvRTTI := bTrap.AddValue(lir.OpSymAddr, e.ptrT, 0, e.typeSym(recvT)).ID
	methPtr := bTrap.AddValue(lir.OpSymAddr, e.ptrT, 0, methSym).ID
	methLen := bTrap.AddValue(lir.OpConstInt, e.wordT, int64(len(methName)), "").ID
	bTrap.AddValue(lir.OpCall, e.voidT, int64(lir.CCGo), "runtime.rtPanicWrap", recvRTTI, methPtr, methLen)
	bTrap.Set(lir.BlockUnreachable, nil, nil)

	callArgs := make([]lir.ValueID, 0, len(thunkParams))
	if hasSRet {
		callArgs = append(callArgs, sretArg)
	}
	switch {
	case isLargeAggregate(recvT):
		callArgs = append(callArgs, recvPtr)
	case recvT.Size() == 0:
		callArgs = append(callArgs, bOK.AddValue(lir.OpConstZero, e.lowerSSAType(recvT), 0, "").ID)
	default:
		recvPhys := e.lowerSSAType(recvT)
		callArgs = append(callArgs, bOK.AddValue(lir.OpLoad, recvPhys, max(recvT.Align(), 1), "", recvPtr).ID)
	}
	callArgs = append(callArgs, explicitArgs...)

	needCallSig := hasSRet || cc.Spec().RequiresExplicitCallSig
	for _, p := range calleeParams {
		if p.Attr != 0 {
			needCallSig = true
			break
		}
	}

	wrapTok := e.emitEHWrapEnter(bOK, needEHWrap)

	switch len(results) {
	case 0:
		cv := bOK.AddValue(lir.OpCall, e.voidT, int64(cc), methodSym, callArgs...)
		cv.AddFlags(lir.FlagNoInline)
		if needCallSig {
			fn.SetCallSig(cv.ID, calleeSig)
		}
		e.emitEHWrapLeave(bOK, needEHWrap, wrapTok)
		bOK.Set(lir.BlockRet, nil, nil)
	case 1:
		rv := bOK.AddValue(lir.OpCall, results[0], int64(cc), methodSym, callArgs...)
		rv.AddFlags(lir.FlagNoInline)
		if needCallSig {
			fn.SetCallSig(rv.ID, calleeSig)
		}
		e.emitEHWrapLeave(bOK, needEHWrap, wrapTok)
		bOK.Set(lir.BlockRet, []lir.ValueID{rv.ID}, nil)
	default:
		tup := bOK.AddValue(lir.OpCall, multiRetStruct, int64(cc), methodSym, callArgs...)
		tup.AddFlags(lir.FlagNoInline)
		if needCallSig {
			fn.SetCallSig(tup.ID, calleeSig)
		}
		rets := make([]lir.ValueID, len(results))
		for ri, rt := range results {
			rets[ri] = bOK.AddValue(lir.OpSelectN, rt, int64(rl.ResultFieldIndex(ri)), "", tup.ID).ID
		}
		e.emitEHWrapLeave(bOK, needEHWrap, wrapTok)
		bOK.Set(lir.BlockRet, rets, nil)
	}
	return thunkSym
}

type indexedConcrete struct {
	typ     goir.Type
	key     string
	typeSym string
	hash    uint32
	methods map[string]concreteMethod // keyed by methodKey(name, pkgPath)
}

func (e *emitter) isCallableUncommonMethod(m concreteMethod) bool {
	if e.useDemandDriven() && !e.opts.OpenWorldTypelinks && !e.isMethodReachable(m) {
		return false
	}
	if !e.opts.PruneMethodTables {
		return true
	}
	if len(e.opts.LiveMethodNames) == 0 {
		return false
	}
	return e.isLiveConcreteMethod(m)
}

func (e *emitter) isLiveConcreteMethod(m concreteMethod) bool {
	if !e.opts.PruneMethodTables || e.opts.LiveMethodNames == nil {
		return true
	}
	if e.opts.LiveMethodNames[methodKey(m.name, m.pkgPath)] {
		return true
	}
	if m.sig != 0 && uint64(m.sig) < uint64(e.pkg.NumTypes()) {
		if sk := goir.MethodSlotKey(m.name, m.pkgPath, e.pkg.PkgPath(), e.pkg.Type(m.sig), !m.sigNoRecv); sk != "" && e.opts.LiveMethodNames[sk] {
			return true
		}
	}
	return false
}

func (e *emitter) isLiveIfaceMethod(iface goir.Type, mi int) bool {
	if !e.opts.PruneMethodTables || e.opts.LiveMethodNames == nil {
		return true
	}
	m := iface.Method(mi)
	mPkg := m.PkgPath
	if mPkg == "" {
		mPkg = e.pkg.PkgPath()
	}
	if e.opts.LiveMethodNames[methodKey(m.Name, mPkg)] {
		return true
	}
	if sk := goir.MethodSlotKey(m.Name, mPkg, e.pkg.PkgPath(), iface.MethodSig(mi), false); sk != "" && e.opts.LiveMethodNames[sk] {
		return true
	}
	return false
}

func (e *emitter) matchInterfaceMethods(iface goir.Type, ic *indexedConcrete) (ifnSyms []string, rawSyms []string) {
	n := iface.NumMethods()
	if len(ic.methods) < n {
		return nil, nil
	}
	ifnSyms = make([]string, 0, n)
	rawSyms = make([]string, 0, n)
	for mi := range n {
		m := iface.Method(mi)
		mPkg := m.PkgPath
		if mPkg == "" {
			mPkg = e.pkg.PkgPath()
		}
		cm, ok := ic.methods[methodKey(m.Name, mPkg)]
		if !ok || cm.sig == 0 || uint64(cm.sig) >= uint64(e.pkg.NumTypes()) {
			return nil, nil
		}
		if cm.sigNoRecv {
			if !e.pkg.Type(cm.sig).Identical(iface.MethodSig(mi)) {
				return nil, nil
			}
		} else if !methodSigMatches(e.pkg.Type(cm.sig), iface.MethodSig(mi)) {
			return nil, nil
		}
		if e.isLiveIfaceMethod(iface, mi) {
			ifnSyms = append(ifnSyms, e.methodIfaceCallSym(ic.typ, cm))
		} else {
			ifnSyms = append(ifnSyms, "")
		}
		rawSyms = append(rawSyms, cm.sym)
	}
	return ifnSyms, rawSyms
}

func (e *emitter) emitItables() {
	e.ensureTypes()
	ws := e.wordSize
	type itabReq struct {
		sym, ifaceSym, concreteSym string
		ifaceT, concreteT          goir.Type
		hash                       uint32
		methods                    []string
	}
	var reqs []itabReq
	seenReq := make(map[string]bool)
	addReq := func(r itabReq) {
		if !seenReq[r.sym] {
			seenReq[r.sym] = true
			e.recordItabMethodSigs(r.ifaceT, r.concreteT, r.methods)
			reqs = append(reqs, r)
		}
	}

	// Pre-index all emitted non-empty interfaces and method-bearing concrete types
	// once outside the O(I x C) matching loop.
	var ifaces []goir.Type
	var concretes []*indexedConcrete
	concreteByRecv := make(map[string]*indexedConcrete)
	concreteByTypeKey := make(map[string]*indexedConcrete)
	ifacesBySlot := make(map[string][]goir.Type)

	addSlotIface := func(slot string, iface goir.Type) {
		if slot == "" {
			return
		}
		for _, existing := range ifacesBySlot[slot] {
			if existing.ID() == iface.ID() {
				return
			}
		}
		ifacesBySlot[slot] = append(ifacesBySlot[slot], iface)
	}

	for _, t := range e.emittedTypes {
		if t.Kind() == goir.TypeInterface && t.NumMethods() > 0 {
			ifaces = append(ifaces, t)
			if name := t.Name(); name != "" {
				addSlotIface(name, t)
			}
			addSlotIface(e.typeDesc(t), t)
			for mi := range t.NumMethods() {
				m := t.Method(mi)
				if name := t.Name(); name != "" {
					addSlotIface(name+"."+m.Name, t)
					addSlotIface(fmt.Sprintf("%s.%s#%d", name, m.Name, mi), t)
				}
				addSlotIface(fmt.Sprintf("%s#%d", m.Name, mi), t)
			}
			continue
		}
		recvKey := typeMethodSetKey(t)
		cMethods := e.concreteMethodsFor(t)
		if len(cMethods) == 0 {
			continue
		}
		byKey := make(map[string]concreteMethod, len(cMethods))
		for _, cm := range cMethods {
			byKey[methodKey(cm.name, cm.pkgPath)] = cm
		}
		ic := &indexedConcrete{
			typ:     t,
			key:     e.typeKey(t),
			typeSym: e.typeSym(t),
			hash:    typeHash32(e.typeDesc(t)),
			methods: byKey,
		}
		concretes = append(concretes, ic)
		if recvKey != "" {
			concreteByRecv[recvKey] = ic
		}
		concreteByTypeKey[ic.key] = ic
	}

	// 1. Boxed implementations recorded by Stage 2 in pkg.Summary().BoxedImpls.
	// Resolve BOTH interface and concrete descriptors against emitted pkg types
	// so every RelocAbsPtr target is guaranteed to exist.
	if !e.useDemandDriven() && e.summary != nil && len(e.summary.BoxedImpls) > 0 {
		impls := slices.Clone(e.summary.BoxedImpls)
		slices.SortFunc(impls, func(a, b goir.IfaceImpl) int {
			return cmp.Or(cmp.Compare(a.SlotKey, b.SlotKey), cmp.Compare(a.ConcreteMethod, b.ConcreteMethod))
		})
		for _, impl := range slices.Compact(impls) {
			recv, _, ok := parseMethodSym(impl.ConcreteMethod)
			if !ok {
				continue
			}
			ic, ok := concreteByRecv[recv]
			if !ok {
				continue
			}
			for _, iface := range ifacesBySlot[impl.SlotKey] {
				ifnSyms, rawSyms := e.matchInterfaceMethods(iface, ic)
				if ifnSyms == nil || !slices.Contains(rawSyms, impl.ConcreteMethod) {
					continue
				}
				addReq(itabReq{
					sym: "rtti.itab." + e.typeKey(iface) + "." + ic.key, ifaceSym: e.typeSym(iface),
					concreteSym: ic.typeSym, ifaceT: iface, concreteT: ic.typ, hash: ic.hash, methods: ifnSyms,
				})
			}
		}
	}

	// 2. Active OpMakeIface boxing sites in pkg functions (guarantees every
	// non-empty interface boxing site emits its exact itab even under
	// PruneMethodTables == true or when the concrete type is defined in an
	// imported dependency package).
	boxedMethodsByRecv := make(map[string]map[string]string)
	if e.summary != nil {
		for _, impl := range e.summary.BoxedImpls {
			recv, mname, ok := parseMethodSym(impl.ConcreteMethod)
			if !ok {
				continue
			}
			if boxedMethodsByRecv[recv] == nil {
				boxedMethodsByRecv[recv] = make(map[string]string)
			}
			boxedMethodsByRecv[recv][mname] = impl.ConcreteMethod
		}
	}
	seenBoxedPair := make(map[[2]goir.TypeID]bool)
	addBoxedItab := func(dstT, srcT goir.Type) {
		if !dstT.Valid() || dstT.Kind() != goir.TypeInterface || dstT.NumMethods() == 0 {
			return
		}
		if !srcT.Valid() || srcT.Kind() == goir.TypeInterface {
			return
		}
		pair := [2]goir.TypeID{dstT.ID(), srcT.ID()}
		if seenBoxedPair[pair] {
			return
		}
		seenBoxedPair[pair] = true
		recvKey := typeMethodSetKey(srcT)
		var matched []string
		if recvKey != "" {
			if ic, ok := concreteByRecv[recvKey]; ok {
				matched, _ = e.matchInterfaceMethods(dstT, ic)
			}
		} else if ic, ok := concreteByTypeKey[e.typeKey(srcT)]; ok {
			matched, _ = e.matchInterfaceMethods(dstT, ic)
		}
		if matched == nil && recvKey != "" {
			ic := concreteByRecv[recvKey]
			cand := make([]string, 0, dstT.NumMethods())
			okAll := true
			for mi := range dstT.NumMethods() {
				m := dstT.Method(mi)
				mPkg := m.PkgPath
				if mPkg == "" {
					mPkg = e.pkg.PkgPath()
				}
				if e.isNoInterfaceMethod(recvKey, m.Name, mPkg) {
					okAll = false
					break
				}
				if !e.isLiveIfaceMethod(dstT, mi) {
					cand = append(cand, "")
					continue
				}
				if ic != nil {
					if cm, ok := ic.methods[methodKey(m.Name, mPkg)]; ok && cm.sig != 0 {
						cand = append(cand, e.methodIfaceCallSym(srcT, cm))
						continue
					}
				}
				rawSym := boxedMethodsByRecv[recvKey][m.Name]
				promotedFromVal := false
				if rawSym == "" && strings.HasPrefix(recvKey, "*") {
					if vs := boxedMethodsByRecv[recvKey[1:]][m.Name]; vs != "" {
						rawSym = vs
						promotedFromVal = true
					}
				}
				if rawSym == "" {
					// Match parseMethodSym and goir.canonicalFuncSym:
					// both value and pointer receivers use "(recvKey).Method".
					rawSym = "(" + recvKey + ")." + m.Name
				}
				if rawSym == "" || e.noInterfaceSyms[rawSym] {
					okAll = false
					break
				}
				ifnSym := rawSym
				isDirect := e.isDirectIface(srcT)
				switch {
				case promotedFromVal && srcT.Kind() == goir.TypePointer && srcT.Elem().Valid() && !isDirect:
					ifnSym = e.ensureIndirectPtrValueRecvThunk(rawSym, m.Name, srcT.Elem(), dstT.MethodSig(mi), false)
				case promotedFromVal && srcT.Kind() == goir.TypePointer && srcT.Elem().Valid():
					ifnSym = e.ensurePromotedPtrValueRecvThunk(rawSym, m.Name, srcT.Elem(), dstT.MethodSig(mi), false)
				case strings.HasPrefix(recvKey, "*") && !isDirect:
					ifnSym = e.ensureIndirectPtrRecvThunk(rawSym, dstT.MethodSig(mi), false)
				case !strings.HasPrefix(recvKey, "*") && !isDirect:
					ifnSym = e.ensureValueRecvThunk(rawSym, m.Name, srcT, dstT.MethodSig(mi), false)
				case !strings.HasPrefix(recvKey, "*") && e.isDirectIfaceAggregate(srcT):
					ifnSym = e.ensureDirectIfaceValueRecvThunk(rawSym, srcT, dstT.MethodSig(mi), false)
				}
				cand = append(cand, ifnSym)
			}
			if okAll {
				matched = cand
			}
		}
		if matched == nil && recvKey == "" {
			// Anonymous struct (or pointer to anonymous struct) boxed into a
			// non-empty interface (e.g. net/http `struct{ io.Reader }`).
			// Match synthesized promoted wrappers in pkg by exact receiver type.
			cand := make([]string, 0, dstT.NumMethods())
			okAll := true
			for mi := range dstT.NumMethods() {
				m := dstT.Method(mi)
				if !e.isLiveIfaceMethod(dstT, mi) {
					cand = append(cand, "")
					continue
				}
				mSig := dstT.MethodSig(mi)
				var rawSym string
				for fi2 := range e.pkg.NumFuncs() {
					f := e.pkg.FuncAt(fi2)
					if !f.IsDefined() || f.IsNoInterface() {
						continue
					}
					_, mname, ok := parseMethodSym(f.Sym())
					if !ok || mname != m.Name {
						continue
					}
					fsig := f.Sig()
					if fsig.NumParams() > 0 && fsig.Param(0).Identical(srcT) && methodSigMatches(fsig, mSig) {
						rawSym = f.Sym()
						break
					}
				}
				if rawSym == "" {
					okAll = false
					break
				}
				ifnSym := rawSym
				if srcT.Kind() == goir.TypePointer && !e.isDirectIface(srcT) {
					ifnSym = e.ensureIndirectPtrRecvThunk(rawSym, mSig, false)
				} else if srcT.Kind() != goir.TypePointer && !e.isDirectIface(srcT) {
					ifnSym = e.ensureValueRecvThunk(rawSym, m.Name, srcT, mSig, false)
				} else if srcT.Kind() != goir.TypePointer && e.isDirectIfaceAggregate(srcT) {
					ifnSym = e.ensureDirectIfaceValueRecvThunk(rawSym, srcT, mSig, false)
				}
				cand = append(cand, ifnSym)
			}
			if okAll {
				matched = cand
			}
		}
		if matched != nil {
			addReq(itabReq{
				sym: "rtti.itab." + e.typeKey(dstT) + "." + e.typeKey(srcT), ifaceSym: e.typeSym(dstT),
				concreteSym: e.typeSym(srcT), ifaceT: dstT, concreteT: srcT, hash: typeHash32(e.typeDesc(srcT)), methods: matched,
			})
		}
	}
	for fi := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(fi)
		if !fn.IsDefined() || (e.liveFuncs != nil && !e.liveFuncs[fn.Sym()]) {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op() != goir.OpMakeIface {
					continue
				}
				dstT := v.Type()
				if dstT.IsTuple() && dstT.NumTupleElems() > 0 {
					dstT = dstT.TupleElem(0)
				}
				var srcT goir.Type
				if v.AuxType() != 0 && uint64(v.AuxType()) < uint64(e.pkg.NumTypes()) {
					srcT = e.pkg.Type(v.AuxType())
				} else if v.NumArgs() >= 1 {
					srcT = v.Arg(0).Type()
				}
				addBoxedItab(dstT, srcT)
			}
		}
	}
	nTypes := uint64(e.pkg.NumTypes())
	for gi := range e.pkg.NumGlobals() {
		g := e.pkg.Global(gi)
		if e.opts.PrunedGlobals[g.Sym] {
			continue
		}
		for ri := range g.RelocsLen() {
			rel := g.Reloc(ri)
			if rel.Kind == goir.GlobalRelocITab && rel.IfaceTypeID != 0 && uint64(rel.IfaceTypeID) < nTypes && rel.TypeID != 0 && uint64(rel.TypeID) < nTypes {
				addBoxedItab(e.pkg.Type(rel.IfaceTypeID), e.pkg.Type(rel.TypeID))
			}
		}
	}

	// 3. Full-table mode: matching (non-empty interface, concrete type) pairs in pkg.
	if !e.useDemandDriven() && !e.opts.PruneMethodTables {
		for _, iface := range ifaces {
			ifaceKey, ifaceSym := e.typeKey(iface), e.typeSym(iface)
			for _, ic := range concretes {
				if ifnSyms, _ := e.matchInterfaceMethods(iface, ic); ifnSyms != nil {
					addReq(itabReq{
						sym: "rtti.itab." + ifaceKey + "." + ic.key, ifaceSym: ifaceSym,
						concreteSym: ic.typeSym, ifaceT: iface, concreteT: ic.typ, hash: ic.hash, methods: ifnSyms,
					})
				}
			}
		}
	}

	// Emit Go abi.ITab layout: { Inter (goPtr), Type (goPtr), Hash (i32), Fun ([N]goPtr) }.
	// Fun starts at alignUp(2*ws+4, ws): offset 24 on 64-bit (ws=8), offset 12 on ILP32 (ws=4).
	funOff := alignUp(2*ws+4, ws)
	for _, r := range reqs {
		nFun := int64(len(r.methods))
		itabSize := funOff + nFun*ws
		itabT := e.cgu.AddStructType(itabSize, e.tm.GoPtrAlign, false,
			e.goPtrMemT, e.goPtrMemT, e.i32T, e.cgu.AddArrayType(e.goPtrMemT, nFun))
		data := make([]byte, itabSize)
		binary.LittleEndian.PutUint32(data[2*ws:2*ws+4], r.hash)
		relocs := make([]lir.Reloc, 0, 2+len(r.methods))
		relocs = append(relocs,
			lir.Reloc{Offset: 0, Sym: r.ifaceSym, Kind: lir.RelocAbsPtr},
			lir.Reloc{Offset: ws, Sym: r.concreteSym, Kind: lir.RelocAbsPtr},
		)
		for i, mSym := range r.methods {
			if mSym != "" {
				relocs = append(relocs, lir.Reloc{Offset: funOff + int64(i)*ws, Sym: mSym, Kind: lir.RelocAbsFuncPtr})
			}
		}
		e.addGlobalIfNew(lir.Global{
			Sym: r.sym, TypeID: itabT, Linkage: lir.LinkOnceODR, Vis: e.symVis(),
			Const: true, Align: int32(e.tm.GoPtrAlign), Data: data, Relocs: relocs,
		})
	}
}
