package reflectdata

import (
	"cmp"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

// TypelinkRegisterSym returns the canonical symbol name of the package RTTI
// typelink registration helper emitted by Stage 6 when HasTypelinks(pkg) holds.
func TypelinkRegisterSym(pkgPath string) string {
	return pkgPath + ".$registerTypelinks"
}

// HasTypelinks reports whether pkg emits at least one RTTI type descriptor that
// needs registration in the runtime typelinks registry when reflect is linked.
func HasTypelinks(pkg *goir.Package) bool {
	if pkg == nil || pkg.PkgPath() == "" {
		return false
	}
	for i := range pkg.NumTypes() {
		if isDataType(pkg.Type(goir.TypeID(i))) {
			return true
		}
	}
	return false
}

type emittedTypeRef struct {
	sym string
	str string
}

func (e *emitter) recordEmittedTypeSym(sym, str string) {
	if sym == "" {
		return
	}
	e.emittedTypeSyms = append(e.emittedTypeSyms, emittedTypeRef{sym: sym, str: str})
}

func isTypelinkCompositeKind(t goir.Type) bool {
	if !t.Valid() || t.Name() != "" {
		return false
	}
	switch t.Kind() {
	case goir.TypePointer, goir.TypeArray, goir.TypeChan, goir.TypeMap, goir.TypeSlice:
		return true
	case goir.TypeFunc:
		return !t.IsNativeFunc()
	case goir.TypeStruct:
		return !t.HasHostLayout()
	default:
		return false
	}
}

// inSummaryTypeChildren reports whether composite key tk is indexed as a parent
// key in pkg's RawSummary.TypeChildren (guaranteed to be hashed by SliceHash).
// Standalone unit tests without an attached RawSummary return true.
func (e *emitter) inSummaryTypeChildren(tk string) bool {
	if e.summary == nil {
		return true
	}
	_, ok := e.summary.TypeChildren[tk]
	return ok
}

// isLeafOrSummaryVisible queries TypelinkVisible only on keys guaranteed to be
// hashed by ProgramFacts.ComputeSliceHash (basic types, empty interface,
// TypelinkLeafTypes, and RawSummary.TypeChildren keys).
func (e *emitter) isLeafOrSummaryVisible(t goir.Type) bool {
	if !isDataType(t) {
		return false
	}
	if e.opts.TypelinkVisible == nil {
		return true
	}
	tk := e.typeDesc(t)
	if !isTypelinkCompositeKind(t) {
		return e.opts.TypelinkVisible(tk)
	}
	return e.inSummaryTypeChildren(tk) && e.opts.TypelinkVisible(tk)
}

// isReflectConstructible reports whether t can be obtained or dynamically
// constructed by reflect from reflect-visible leaf types. It queries
// TypelinkVisible strictly on leaf (non-composite) types so SliceHash soundness
// holds even for local OpTypeAssert composites absent from TypeChildren.
func (e *emitter) isReflectConstructible(t goir.Type, active map[goir.TypeID]bool) bool {
	if !isDataType(t) {
		return false
	}
	if e.opts.TypelinkVisible == nil {
		return true
	}
	if !isTypelinkCompositeKind(t) {
		return e.opts.TypelinkVisible(e.typeDesc(t))
	}
	if active[t.ID()] {
		return false
	}
	if active == nil {
		active = make(map[goir.TypeID]bool, 4)
	}
	active[t.ID()] = true
	defer delete(active, t.ID())

	switch t.Kind() {
	case goir.TypePointer, goir.TypeSlice, goir.TypeArray, goir.TypeChan:
		return e.isReflectConstructible(t.Elem(), active)
	case goir.TypeMap:
		return e.isReflectConstructible(t.Key(), active) && e.isReflectConstructible(t.Elem(), active)
	case goir.TypeFunc:
		for i := range t.NumParams() {
			if !e.isReflectConstructible(t.Param(i), active) {
				return false
			}
		}
		for i := range t.NumResults() {
			if !e.isReflectConstructible(t.Result(i), active) {
				return false
			}
		}
		return true
	case goir.TypeStruct:
		for i := range t.NumFields() {
			if !e.isReflectConstructible(t.FieldType(i), active) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func isZeroChildUnnamedComposite(t goir.Type) bool {
	switch t.Kind() {
	case goir.TypeFunc:
		return t.NumParams() == 0 && t.NumResults() == 0
	case goir.TypeStruct:
		return t.NumFields() == 0
	default:
		return false
	}
}

func (e *emitter) recordTypeForTypelinks(t goir.Type, sym, str string) {
	if e.opts.SkipTypelinks || sym == "" {
		return
	}
	if e.opts.OpenWorldTypelinks {
		e.recordEmittedTypeSym(sym, str)
		return
	}
	if t.Kind() == goir.TypeFunc && t.Name() != "" && (e.opts.TypelinkVisible == nil || e.isLeafOrSummaryVisible(t)) {
		e.recordEmittedTypeSym(sym, str)
		return
	}
	if !isTypelinkCompositeKind(t) {
		return
	}
	if e.opts.TypelinkVisible == nil || isZeroChildUnnamedComposite(t) {
		e.recordEmittedTypeSym(sym, str)
		return
	}
	if e.isLeafOrSummaryVisible(t) {
		e.recordEmittedTypeSym(sym, str)
		return
	}
	if t.Kind() == goir.TypePointer && len(e.concreteMethodsFor(t)) > 0 && e.isLeafOrSummaryVisible(t.Elem()) {
		e.recordEmittedTypeSym(sym, str)
	}
}

func (e *emitter) recordSyntheticElemTypelink(elem goir.Type, sym, str string) {
	if e.opts.SkipTypelinks || sym == "" {
		return
	}
	if e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil || e.isLeafOrSummaryVisible(elem) {
		e.recordEmittedTypeSym(sym, str)
	}
}

// recordLocalTypeAssertTypelinks scans defined functions in pkg for both
// comma-ok and non-comma-ok OpTypeAssert targets and registers any unnamed
// composite target (and its structural composite children) constructible from
// reflect-visible types so reflect.{Slice,Array,Map,Chan,Func,Struct}Of and
// PointerTo always match compiled OpTypeAssert descriptors.
func (e *emitter) recordLocalTypeAssertTypelinks() {
	if e.opts.SkipTypelinks || e.opts.OpenWorldTypelinks || e.opts.TypelinkVisible == nil {
		return
	}
	localAsserts := make(map[string]bool)
	seen := make(map[goir.TypeID]bool)
	var mark func(t goir.Type)
	mark = func(t goir.Type) {
		if !isDataType(t) || seen[t.ID()] {
			return
		}
		seen[t.ID()] = true
		localAsserts[e.typeDesc(t)] = true
		switch t.Kind() {
		case goir.TypePointer, goir.TypeSlice, goir.TypeArray, goir.TypeChan, goir.TypeVector:
			mark(t.Elem())
		case goir.TypeMap:
			mark(t.Key())
			mark(t.Elem())
		case goir.TypeStruct:
			for i := range t.NumFields() {
				mark(t.FieldType(i))
			}
		case goir.TypeInterface:
			for i := range t.NumMethods() {
				mark(t.MethodSig(i))
			}
		case goir.TypeFunc:
			for i := range t.NumParams() {
				mark(t.Param(i))
			}
			for i := range t.NumResults() {
				mark(t.Result(i))
			}
		}
	}
	for fi := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		if e.liveFuncs != nil && !e.liveFuncs[fn.Sym()] {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := fn.Value(blk.ValueID(vi))
				if v.Op() == goir.OpTypeAssert && v.AuxType() != 0 && uint64(v.AuxType()) < uint64(e.pkg.NumTypes()) {
					mark(e.pkg.Type(v.AuxType()))
				}
			}
		}
	}
	if len(localAsserts) == 0 {
		return
	}
	for _, t := range e.emittedTypes {
		if localAsserts[e.typeDesc(t)] && isTypelinkCompositeKind(t) && e.isReflectConstructible(t, nil) {
			e.recordEmittedTypeSym(e.typeSym(t), formatGoTypeString(t, e.pkgNames, nil))
		}
	}
}

// emitTypelinks emits a static read-only table of eligible RTTI *abi.Type
// pointers for pkg (`<pkg>.$typelinks`), a 4-word intrusive list node
// (`<pkg>.$typelinkNode`), and a zero-allocation registration helper
// `<pkg>.$registerTypelinks()` calling `runtime.rtRegisterTypelinks(&node)`.
//
// When SkipTypelinks is true, nothing is emitted. When SkipTypelinks is false
// and all descriptors in pkg are filtered out, a no-op `<pkg>.$registerTypelinks`
// is emitted so entry startup links cleanly with zero RTTI retention.
func (e *emitter) emitTypelinks() {
	if e.pkg.PkgPath() == "" || e.opts.SkipTypelinks {
		return
	}
	e.ensureTypes()
	e.recordLocalTypeAssertTypelinks()

	refs := make([]emittedTypeRef, 0, len(e.emittedTypeSyms))
	seen := make(map[string]bool, len(e.emittedTypeSyms))
	for _, r := range e.emittedTypeSyms {
		if r.sym == "" || seen[r.sym] {
			continue
		}
		seen[r.sym] = true
		refs = append(refs, r)
	}
	if len(refs) == 0 {
		if HasTypelinks(e.pkg) {
			regFnSym := TypelinkRegisterSym(e.pkg.PkgPath())
			if !e.seenFuncs[regFnSym] {
				e.seenFuncs[regFnSym] = true
				fn := e.cgu.AddFunc(lir.FuncSpec{
					Sym:     regFnSym,
					Sig:     lir.FuncSig{CallConv: lir.CCGo},
					Linkage: lir.LinkExternal,
					Vis:     e.symVis(),
					Attr:    lir.AttrNoUnwind | lir.AttrCold,
					Section: lir.SectionAttr{Kind: 1},
				})
				b0 := fn.NewBlock()
				b0.Set(lir.BlockRet, nil, nil)
			}
		}
		return
	}
	slices.SortFunc(refs, func(a, b emittedTypeRef) int {
		return cmp.Or(cmp.Compare(a.str, b.str), cmp.Compare(a.sym, b.sym))
	})

	ws := e.wordSize
	wordAlign := e.tm.GoPtrAlign
	tableSym := e.pkg.PkgPath() + ".$typelinks"
	countWord := uint64(len(refs))
	if e.useRel32RTTI() {
		tableT := e.cgu.AddArrayType(e.i32T, int64(len(refs)))
		tableData := make([]byte, int64(len(refs))*4)
		tableRelocs := make([]lir.Reloc, len(refs))
		for i, r := range refs {
			tableRelocs[i] = lir.Reloc{
				Offset: int64(i) * 4,
				Sym:    r.sym,
				Kind:   lir.RelocBaseRel32,
			}
		}
		e.addGlobalIfNew(lir.Global{
			Sym:     tableSym,
			TypeID:  tableT,
			Linkage: lir.LinkInternal,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   4,
			Data:    tableData,
			Relocs:  tableRelocs,
		})
		countWord |= uint64(1) << (uint(ws)*8 - 1)
	} else {
		tableT := e.cgu.AddArrayType(e.goPtrMemT, int64(len(refs)))
		tableData := make([]byte, int64(len(refs))*ws)
		tableRelocs := make([]lir.Reloc, len(refs))
		for i, r := range refs {
			tableRelocs[i] = lir.Reloc{
				Offset: int64(i) * ws,
				Sym:    r.sym,
				Kind:   lir.RelocAbsPtr,
			}
		}
		e.addGlobalIfNew(lir.Global{
			Sym:     tableSym,
			TypeID:  tableT,
			Linkage: lir.LinkInternal,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   int32(wordAlign),
			Data:    tableData,
			Relocs:  tableRelocs,
		})
	}

	// runtime.rtTypelinkNode = struct { next *rtTypelinkNode; types unsafe.Pointer; count uintptr; registered uintptr }
	nodeSize := 4 * ws
	nodeT := e.cgu.AddStructType(nodeSize, wordAlign, false, e.goPtrMemT, e.goPtrMemT, e.wordT, e.wordT)
	nodeData := make([]byte, nodeSize)
	e.putWord(nodeData[2*ws:3*ws], countWord)
	nodeSym := e.pkg.PkgPath() + ".$typelinkNode"
	e.addGlobalIfNew(lir.Global{
		Sym:     nodeSym,
		TypeID:  nodeT,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Const:   false,
		Align:   int32(wordAlign),
		Data:    nodeData,
		Relocs: []lir.Reloc{{
			Offset: ws,
			Sym:    tableSym,
			Kind:   lir.RelocAbsPtr,
		}},
	})

	const regRtSym = "runtime.rtRegisterTypelinks"
	if !e.seenFuncs[regRtSym] && !e.pkg.Func(regRtSym).Valid() {
		e.seenFuncs[regRtSym] = true
		e.cgu.AddFunc(lir.FuncSpec{
			Sym: regRtSym,
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   []lir.ParamSpec{{TypeID: e.ptrT}},
			},
			Linkage: lir.LinkExternal,
		})
	}

	regFnSym := TypelinkRegisterSym(e.pkg.PkgPath())
	if !e.seenFuncs[regFnSym] {
		e.seenFuncs[regFnSym] = true
		fn := e.cgu.AddFunc(lir.FuncSpec{
			Sym:     regFnSym,
			Sig:     lir.FuncSig{CallConv: lir.CCGo},
			Linkage: lir.LinkExternal,
			Vis:     e.symVis(),
			Attr:    lir.AttrNoUnwind | lir.AttrCold,
			Section: lir.SectionAttr{Kind: 1},
		})
		b0 := fn.NewBlock()
		nodePtr := b0.AddValue(lir.OpSymAddr, e.ptrT, 0, nodeSym).ID
		cid := b0.AddValue(lir.OpCall, e.voidT, int64(lir.CCGo), regRtSym, nodePtr)
		cid.AddFlags(lir.FlagNoUnwind)
		b0.Set(lir.BlockRet, nil, nil)
	}
}
