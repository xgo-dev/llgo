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

type indexedConcrete struct {
	typ     goir.Type
	key     string
	typeSym string
	hash    uint32
	methods map[string]concreteMethod // keyed by methodKey(name, pkgPath)
}

func (e *emitter) matchInterfaceMethods(iface goir.Type, ic *indexedConcrete) []string {
	n := iface.NumMethods()
	if len(ic.methods) < n {
		return nil
	}
	matched := make([]string, 0, n)
	for mi := range n {
		m := iface.Method(mi)
		mPkg := m.PkgPath
		if mPkg == "" {
			mPkg = e.pkg.PkgPath()
		}
		cm, ok := ic.methods[methodKey(m.Name, mPkg)]
		if !ok || cm.sig == 0 || uint64(cm.sig) >= uint64(e.pkg.NumTypes()) {
			return nil
		}
		if !methodSigMatches(e.pkg.Type(cm.sig), iface.MethodSig(mi)) {
			return nil
		}
		matched = append(matched, cm.sym)
	}
	return matched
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
		if recvKey == "" {
			continue
		}
		cMethods := e.methodsByTy[recvKey]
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
		concreteByRecv[recvKey] = ic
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
				matched := e.matchInterfaceMethods(iface, ic)
				if matched == nil || !slices.Contains(matched, impl.ConcreteMethod) {
					continue
				}
				addReq(itabReq{
					sym:         "rtti.itab." + e.typeKey(iface) + "." + ic.key,
					ifaceSym:    e.typeSym(iface),
					concreteSym: ic.typeSym,
					hash:        ic.hash,
					methods:     matched,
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
				if ic, ok := concreteByRecv[recvKey]; ok {
					matched = e.matchInterfaceMethods(dstT, ic)
				}
				if matched == nil && recvKey != "" {
					cand := make([]string, 0, dstT.NumMethods())
					okAll := true
					for mi := range dstT.NumMethods() {
						m := dstT.Method(mi)
						sym := boxedMethodsByRecv[recvKey][m.Name]
						if sym == "" && strings.HasPrefix(recvKey, "*") {
							sym = boxedMethodsByRecv[recvKey[1:]][m.Name]
						}
						if sym == "" {
							if strings.HasPrefix(recvKey, "*") {
								sym = "(" + recvKey + ")." + m.Name
							} else {
								sym = recvKey + "." + m.Name
							}
						}
						if sym == "" {
							okAll = false
							break
						}
						cand = append(cand, sym)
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
				if matched := e.matchInterfaceMethods(iface, ic); matched != nil {
					addReq(itabReq{
						sym:         "rtti.itab." + ifaceKey + "." + ic.key,
						ifaceSym:    ifaceSym,
						concreteSym: ic.typeSym,
						hash:        ic.hash,
						methods:     matched,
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
