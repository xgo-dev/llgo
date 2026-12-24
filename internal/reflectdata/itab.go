package reflectdata

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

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

func (e *emitter) lowerMemType(t goir.Type) lir.TypeID {
	e.ensureTypes()
	if !t.Valid() {
		return e.voidT
	}
	if phys, ok := e.memTypeCache[t.ID()]; ok {
		return phys
	}
	var phys lir.TypeID
	switch t.Kind() {
	case goir.TypeVoid:
		phys = e.voidT
	case goir.TypeBool:
		phys = e.i1T
	case goir.TypeInt8, goir.TypeUint8:
		phys = e.i8T
	case goir.TypeInt16, goir.TypeUint16:
		phys = e.i16T
	case goir.TypeInt32, goir.TypeUint32:
		phys = e.i32T
	case goir.TypeInt64, goir.TypeUint64:
		phys = e.i64T
	case goir.TypeInt, goir.TypeUint, goir.TypeUintptr:
		phys = e.wordT
	case goir.TypeFloat32:
		phys = e.f32T
	case goir.TypeFloat64:
		phys = e.f64T
	case goir.TypeComplex64:
		phys = e.complex64T
	case goir.TypeComplex128:
		phys = e.complex128T
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeMap, goir.TypeChan:
		phys = e.goPtrMemT
	case goir.TypeFunc:
		if t.IsNativeFunc() {
			phys = e.ptrT
		} else {
			phys = e.goPtrMemT
		}
	case goir.TypeString:
		phys = e.strHdrT
	case goir.TypeSlice:
		phys = e.sliceHdrT
	case goir.TypeInterface:
		phys = e.ifaceHdrT
	case goir.TypeArray:
		phys = e.cgu.AddArrayType(e.lowerMemType(t.Elem()), t.ArrayLen())
	case goir.TypeVector:
		phys = e.cgu.AddVecType(e.lowerSSAType(t.Elem()), t.ArrayLen())
	case goir.TypeStruct:
		phys = e.lowerStructMemType(t)
	default:
		phys = e.ptrT
	}
	e.memTypeCache[t.ID()] = phys
	return phys
}

func (e *emitter) lowerSSAType(t goir.Type) lir.TypeID {
	e.ensureTypes()
	if !t.Valid() {
		return e.voidT
	}
	if phys, ok := e.ssaTypeCache[t.ID()]; ok {
		return phys
	}
	var phys lir.TypeID
	switch t.Kind() {
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeMap, goir.TypeChan, goir.TypeFunc:
		phys = e.ptrT
	default:
		if isLargeAggregate(t) {
			phys = e.ptrT
		} else {
			phys = e.lowerMemType(t)
		}
	}
	e.ssaTypeCache[t.ID()] = phys
	return phys
}

func (e *emitter) lowerStructMemType(t goir.Type) lir.TypeID {
	align := max(t.Align(), 1)
	if t.NumFields() == 0 {
		return e.cgu.AddStructType(t.Size(), align, false)
	}
	fields := make([]lir.TypeID, t.NumFields())
	naturalOK := !t.HasHostLayout()
	var natOff, maxFA int64 = 0, 1
	for i := range t.NumFields() {
		f := t.Field(i)
		ftID := e.lowerMemType(t.FieldType(i))
		fields[i] = ftID
		ft := e.cgu.Type(ftID)
		fa := max(ft.Align(), 1)
		maxFA = max(maxFA, fa)
		aligned := alignUp(natOff, fa)
		if aligned != f.Offset {
			naturalOK = false
		}
		natOff = aligned + ft.Size()
	}
	if naturalOK && align >= maxFA && alignUp(natOff, align) <= t.Size() && t.Size()%align == 0 {
		return e.cgu.AddStructType(t.Size(), align, false, fields...)
	}
	packed := make([]lir.TypeID, 0, len(fields)*2)
	var curOff int64
	for i := range t.NumFields() {
		f := t.Field(i)
		if f.Offset > curOff {
			packed = append(packed, e.cgu.AddArrayType(e.i8T, f.Offset-curOff))
			curOff = f.Offset
		}
		packed = append(packed, fields[i])
		curOff += e.cgu.Type(fields[i]).Size()
	}
	if t.Size() > curOff {
		packed = append(packed, e.cgu.AddArrayType(e.i8T, t.Size()-curOff))
	}
	return e.cgu.AddStructType(t.Size(), align, true, packed...)
}

// methodIfaceCallSym returns the function symbol installed into itab.Fun[i]
// and abi.Method.Ifn for concrete type concreteT implementing method m.
//
// Pointer-receiver methods use m.sym directly. Value-receiver methods on boxed
// concrete types (or promoted to *T) synthesize a thin LinkOnceODR + VisHidden
// wrapper thunk `rtti.thunk.<methodSym>` that adapts the 1-word *T interface
// receiver to the by-value (scalar/small OpLoad or >64B ByVal) method ABI.
func (e *emitter) methodIfaceCallSym(concreteT goir.Type, m concreteMethod) string {
	if !m.isValRecv {
		return m.sym
	}
	if m.sig == 0 || uint64(m.sig) >= uint64(e.pkg.NumTypes()) {
		return m.sym
	}
	fnSig := e.pkg.Type(m.sig)
	if !fnSig.Valid() || fnSig.Kind() != goir.TypeFunc || fnSig.NumParams() < 1 {
		return m.sym
	}
	// When concreteT is itself a direct-interface single-pointer value type
	// (e.g. map/chan/func value receiver boxed directly in iface.data), iface.data
	// already holds the value itself rather than a *T box. When called through
	// *T (TypePointer), iface.data is *T and MUST still dereference via thunk.
	if concreteT.Valid() && concreteT.Kind() != goir.TypePointer && e.isDirectIface(concreteT) {
		return m.sym
	}
	return e.ensureValueRecvThunk(m.sym, fnSig.Param(0), fnSig, true)
}

// ensureValueRecvThunk synthesizes `rtti.thunk.<methodSym>` taking
// ([ParamSRet@0,] *T, args...) and forwarding to methodSym with the unboxed
// value receiver T (OpLoad for scalar/small types, OpConstZero for 0B types,
// direct pointer forwarding to callee ParamByVal for >64B aggregates).
func (e *emitter) ensureValueRecvThunk(methodSym string, recvT, sig goir.Type, sigIncludesRecv bool) string {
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

	cc := lowerCallConv(sig.CallConv())
	if cc == lir.CCGo && e.callConv != lir.CCGo {
		cc = e.callConv
	}

	thunkParams := make([]lir.ParamSpec, 0, 1+len(explicitTypes)+len(resTypes))
	calleeParams := make([]lir.ParamSpec, 0, 1+len(explicitTypes)+len(resTypes))

	// Param 0: thunk always receives boxed *T (plain PhysPtr matching lowerIfaceCall).
	thunkParams = append(thunkParams, lir.ParamSpec{TypeID: e.ptrT})
	if isLargeAggregate(recvT) {
		calleeParams = append(calleeParams, lir.ParamSpec{
			TypeID:    e.ptrT,
			Attr:      lir.ParamByVal,
			ByValSize: recvT.Size(),
		})
	} else {
		calleeParams = append(calleeParams, lir.ParamSpec{TypeID: e.lowerSSAType(recvT)})
	}

	for _, pt := range explicitTypes {
		if isLargeAggregate(pt) {
			ps := lir.ParamSpec{TypeID: e.ptrT, Attr: lir.ParamByVal, ByValSize: pt.Size()}
			thunkParams = append(thunkParams, ps)
			calleeParams = append(calleeParams, ps)
		} else {
			ps := lir.ParamSpec{TypeID: e.lowerSSAType(pt)}
			thunkParams = append(thunkParams, ps)
			calleeParams = append(calleeParams, ps)
		}
	}

	// Results: mirror internal/lower/types.go lowerCallSig single-SRet-at-index-0
	// rules exactly so VerifyAggregateLimit(64) and LLVM sret rules always pass.
	var results []lir.TypeID
	var retTupleOff int64
	var retTupleMaxAlign int64 = 1
	hasSRet := false
	for _, rt := range resTypes {
		if isLargeAggregate(rt) {
			hasSRet = true
			break
		}
		physT := e.lowerSSAType(rt)
		pt := e.cgu.Type(physT)
		fa := max(pt.Align(), 1)
		retTupleMaxAlign = max(retTupleMaxAlign, fa)
		retTupleOff = alignUp(retTupleOff, fa) + pt.Size()
		results = append(results, physT)
	}
	if !hasSRet && len(results) >= 2 && alignUp(retTupleOff, retTupleMaxAlign) > maxScalarAggregateBytes {
		hasSRet = true
	}

	var multiRetStruct lir.TypeID
	paramOffset := 0
	if hasSRet {
		var sretOff int64
		var sretMaxAlign int64 = 1
		for _, rt := range resTypes {
			fa := max(rt.Align(), 1)
			sretMaxAlign = max(sretMaxAlign, fa)
			sretOff = alignUp(sretOff, fa) + rt.Size()
		}
		sretSize := max(alignUp(sretOff, sretMaxAlign), 1)
		sretSpec := lir.ParamSpec{TypeID: e.ptrT, Attr: lir.ParamSRet, ByValSize: sretSize}
		thunkParams = append([]lir.ParamSpec{sretSpec}, thunkParams...)
		calleeParams = append([]lir.ParamSpec{sretSpec}, calleeParams...)
		results = nil
		paramOffset = 1
	} else if len(results) >= 2 {
		multiRetStruct = e.cgu.AddStructType(alignUp(retTupleOff, retTupleMaxAlign), retTupleMaxAlign, false, results...)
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

	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     thunkSym,
		Sig:     lir.FuncSig{CallConv: cc, Params: thunkParams, Results: results},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
	})
	b0 := fn.NewBlock()

	callArgs := make([]lir.ValueID, 0, len(thunkParams))
	if hasSRet {
		callArgs = append(callArgs, b0.AddValue(lir.OpParam, e.ptrT, 0, "sret").ID)
	}
	recvPtr := b0.AddValue(lir.OpParam, e.ptrT, int64(paramOffset), "recv").ID
	switch {
	case isLargeAggregate(recvT):
		callArgs = append(callArgs, recvPtr)
	case recvT.Size() == 0:
		callArgs = append(callArgs, b0.AddValue(lir.OpConstZero, e.lowerSSAType(recvT), 0, "").ID)
	default:
		recvPhys := e.lowerSSAType(recvT)
		callArgs = append(callArgs, b0.AddValue(lir.OpLoad, recvPhys, max(recvT.Align(), 1), "", recvPtr).ID)
	}

	for i := paramOffset + 1; i < len(thunkParams); i++ {
		callArgs = append(callArgs, b0.AddValue(lir.OpParam, thunkParams[i].TypeID, int64(i), "").ID)
	}

	needCallSig := hasSRet || cc != lir.CCGo
	for _, p := range calleeParams {
		if p.Attr != 0 {
			needCallSig = true
			break
		}
	}

	switch len(results) {
	case 0:
		cid := b0.AddValue(lir.OpCall, e.voidT, int64(cc), methodSym, callArgs...).ID
		if needCallSig {
			fn.SetCallSig(cid, calleeSig)
		}
		b0.Set(lir.BlockRet, nil, nil)
	case 1:
		rv := b0.AddValue(lir.OpCall, results[0], int64(cc), methodSym, callArgs...).ID
		if needCallSig {
			fn.SetCallSig(rv, calleeSig)
		}
		b0.Set(lir.BlockRet, []lir.ValueID{rv}, nil)
	default:
		tup := b0.AddValue(lir.OpCall, multiRetStruct, int64(cc), methodSym, callArgs...).ID
		if needCallSig {
			fn.SetCallSig(tup, calleeSig)
		}
		rets := make([]lir.ValueID, len(results))
		for ri, rt := range results {
			rets[ri] = b0.AddValue(lir.OpSelectN, rt, int64(ri), "", tup).ID
		}
		b0.Set(lir.BlockRet, rets, nil)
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
		if !methodSigMatches(e.pkg.Type(cm.sig), iface.MethodSig(mi)) {
			return nil, nil
		}
		ifnSyms = append(ifnSyms, e.methodIfaceCallSym(ic.typ, cm))
		rawSyms = append(rawSyms, cm.sym)
	}
	return ifnSyms, rawSyms
}

func (e *emitter) emitItables() {
	e.ensureTypes()
	ws := e.wordSize
	type itabReq struct {
		sym, ifaceSym, concreteSym string
		hash                       uint32
		methods                    []string
	}
	var reqs []itabReq
	seenReq := make(map[string]bool)
	addReq := func(r itabReq) {
		if !seenReq[r.sym] {
			seenReq[r.sym] = true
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
	if e.summary != nil && len(e.summary.BoxedImpls) > 0 {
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
					sym:         "rtti.itab." + e.typeKey(iface) + "." + ic.key,
					ifaceSym:    e.typeSym(iface),
					concreteSym: ic.typeSym,
					hash:        ic.hash,
					methods:     ifnSyms,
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
	for fi := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(fi)
		if !fn.IsDefined() {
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
				if !dstT.Valid() || dstT.Kind() != goir.TypeInterface || dstT.NumMethods() == 0 {
					continue
				}
				var srcT goir.Type
				if v.AuxType() != 0 && uint64(v.AuxType()) < uint64(e.pkg.NumTypes()) {
					srcT = e.pkg.Type(v.AuxType())
				} else if v.NumArgs() >= 1 {
					srcT = v.Arg(0).Type()
				}
				if !srcT.Valid() || srcT.Kind() == goir.TypeInterface {
					continue
				}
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
					cand := make([]string, 0, dstT.NumMethods())
					okAll := true
					for mi := range dstT.NumMethods() {
						m := dstT.Method(mi)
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
						if rawSym == "" {
							okAll = false
							break
						}
						ifnSym := rawSym
						if promotedFromVal && srcT.Kind() == goir.TypePointer && srcT.Elem().Valid() {
							ifnSym = e.ensureValueRecvThunk(rawSym, srcT.Elem(), dstT.MethodSig(mi), false)
						} else if !strings.HasPrefix(recvKey, "*") && !e.isDirectIface(srcT) {
							ifnSym = e.ensureValueRecvThunk(rawSym, srcT, dstT.MethodSig(mi), false)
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
						mSig := dstT.MethodSig(mi)
						var rawSym string
						for fi2 := range e.pkg.NumFuncs() {
							f := e.pkg.FuncAt(fi2)
							if !f.IsDefined() {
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
						if srcT.Kind() != goir.TypePointer && !e.isDirectIface(srcT) {
							ifnSym = e.ensureValueRecvThunk(rawSym, srcT, mSig, false)
						}
						cand = append(cand, ifnSym)
					}
					if okAll {
						matched = cand
					}
				}
				if matched != nil {
					addReq(itabReq{
						sym:         "rtti.itab." + e.typeKey(dstT) + "." + e.typeKey(srcT),
						ifaceSym:    e.typeSym(dstT),
						concreteSym: e.typeSym(srcT),
						hash:        typeHash32(e.typeDesc(srcT)),
						methods:     matched,
					})
				}
			}
		}
	}

	// 3. Full-table mode: matching (non-empty interface, concrete type) pairs in pkg.
	if !e.opts.PruneMethodTables {
		for _, iface := range ifaces {
			ifaceKey, ifaceSym := e.typeKey(iface), e.typeSym(iface)
			for _, ic := range concretes {
				if ifnSyms, _ := e.matchInterfaceMethods(iface, ic); ifnSyms != nil {
					addReq(itabReq{
						sym:         "rtti.itab." + ifaceKey + "." + ic.key,
						ifaceSym:    ifaceSym,
						concreteSym: ic.typeSym,
						hash:        ic.hash,
						methods:     ifnSyms,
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
		itabT := e.cgu.AddStructType(itabSize, ws, false,
			e.goPtrMemT, e.goPtrMemT, e.i32T, e.cgu.AddArrayType(e.goPtrMemT, nFun))
		data := make([]byte, itabSize)
		binary.LittleEndian.PutUint32(data[2*ws:2*ws+4], r.hash)
		relocs := make([]lir.Reloc, 0, 2+len(r.methods))
		relocs = append(relocs,
			lir.Reloc{Offset: 0, Sym: r.ifaceSym, Kind: lir.RelocAbsPtr},
			lir.Reloc{Offset: ws, Sym: r.concreteSym, Kind: lir.RelocAbsPtr},
		)
		for i, mSym := range r.methods {
			relocs = append(relocs, lir.Reloc{Offset: funOff + int64(i)*ws, Sym: mSym, Kind: lir.RelocAbsPtr})
		}
		e.addGlobalIfNew(lir.Global{
			Sym: r.sym, TypeID: itabT, Linkage: lir.LinkOnceODR,
			Const: true, Align: int32(ws), Data: data, Relocs: relocs,
		})
	}
}
