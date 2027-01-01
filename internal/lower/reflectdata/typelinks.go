package reflectdata

import (
	"cmp"
	"slices"
	"strings"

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
	if !t.Valid() || t.Name() != "" || isUnambiguousInternalAuxType(t) {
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

func isRuntimeOwnedPredeclaredType(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	if isPredeclaredBasicType(t) || t.Name() == "error" {
		return true
	}
	return t.Name() == "" && t.Kind() == goir.TypeInterface && t.NumMethods() == 0
}

func isForeignNonGenericNamed(t goir.Type, pkgPath string) bool {
	if !t.Valid() {
		return false
	}
	name := t.Name()
	if name == "" || strings.ContainsRune(name, '[') {
		return false
	}
	declPkg := typeDeclPkgPath(t)
	return declPkg != "" && declPkg != pkgPath
}

func isForeignNonGenericMethodOwner(t goir.Type, pkgPath string) bool {
	if !t.Valid() {
		return false
	}
	base := t
	if base.Kind() == goir.TypePointer && base.Name() == "" {
		base = base.Elem()
	}
	return isForeignNonGenericNamed(base, pkgPath) && typeDeclPkgPath(base) != "runtime"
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

// isMinimalOnlyAuxType reports whether t should emit only a minimal GC-only
// descriptor (no $fields, no Eq/Hash, no *T, no $typelinks). Unambiguous
// compiler-only aux types ($deferState/$deferNode*/empty-name fields) always
// qualify; synthetic-shape unnamed structs (struct{r0...}, struct{cap0...})
// qualify unless explicitly referenced by a real RTTI operation (OpMakeIface /
// OpTypeAssert / OpMap* / OpPanic / field of a real type) under DemandDriven or
// direct non-demand OpMakeIface/OpTypeAssert.
func (e *emitter) isMinimalOnlyAuxType(t goir.Type) bool {
	if isUnambiguousInternalAuxType(t) {
		return true
	}
	if !isInternalAuxType(t) {
		return false
	}
	if e.useDemandDriven() {
		return false
	}
	return !e.explicitRTTIAuxUsed[t.ID()]
}

func (e *emitter) recordExplicitRTTIAuxUses() {
	if e.useDemandDriven() {
		return
	}
	var mark func(t goir.Type)
	seen := make(map[goir.TypeID]bool)
	mark = func(t goir.Type) {
		if !isDataType(t) || seen[t.ID()] {
			return
		}
		seen[t.ID()] = true
		if isInternalAuxType(t) && !isUnambiguousInternalAuxType(t) {
			if e.explicitRTTIAuxUsed == nil {
				e.explicitRTTIAuxUsed = make(map[goir.TypeID]bool)
			}
			e.explicitRTTIAuxUsed[t.ID()] = true
		}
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
	nTypes := uint64(e.pkg.NumTypes())
	for fi := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				switch v.Op() {
				case goir.OpMakeIface, goir.OpTypeAssert:
					if tid := v.AuxType(); tid != 0 && uint64(tid) < nTypes {
						mark(e.pkg.Type(tid))
					}
					mark(unwrapTupleElem0(v.Type()))
					if v.NumArgs() >= 1 {
						mark(v.Arg(0).Type())
					}
				case goir.OpPanic:
					if v.NumArgs() >= 1 {
						mark(v.Arg(0).Type())
					}
				}
			}
		}
	}
	e.forEachStaticIfaceRelocType(false, mark)
}

func (e *emitter) recordTypeForTypelinks(t goir.Type, sym, str string) {
	if e.opts.SkipTypelinks || sym == "" {
		return
	}
	if e.isMinimalOnlyAuxType(t) || e.isOptInjectedForeignNamed(t) {
		return
	}
	pkgPath := e.pkg.PkgPath()
	// Predeclared basic types (including unsafe.Pointer), predeclared error,
	// and empty interface{} are owned exclusively by runtime so they are not
	// duplicated in every package's $typelinks table.
	if isRuntimeOwnedPredeclaredType(t) {
		if e.opts.OpenWorldTypelinks && pkgPath == "runtime" {
			e.recordEmittedTypeSym(sym, str)
		}
		return
	}
	if e.opts.OpenWorldTypelinks && e.typelinkOwned != nil && !e.typelinkOwned[t.ID()] {
		return
	}
	// Non-generic named types are owned exclusively by their declaring package.
	// Generic instantiations (containing '[') may appear only in downstream
	// packages and are registered where emitted.
	if name := t.Name(); name != "" {
		if isForeignNonGenericNamed(t, pkgPath) {
			return
		}
		if e.opts.OpenWorldTypelinks {
			e.recordEmittedTypeSym(sym, str)
			return
		}
		if t.Kind() == goir.TypeFunc && (e.opts.TypelinkVisible == nil || e.isLeafOrSummaryVisible(t)) {
			e.recordEmittedTypeSym(sym, str)
		}
		return
	}
	if e.opts.OpenWorldTypelinks {
		// Deduplicate method-bearing *T pointers to non-generic foreign named
		// types: T's declaring package already emits and registers *T.
		if t.Kind() == goir.TypePointer {
			if elem := t.Elem(); isForeignNonGenericNamed(elem, pkgPath) && typeDeclPkgPath(elem) != "runtime" &&
				(len(e.concreteMethodsFor(t)) > 0 || e.foreignHasDeclMethod[elem.Name()]) {
				return
			}
		}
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
	if e.opts.SkipTypelinks || sym == "" || e.isMinimalOnlyAuxType(elem) {
		return
	}
	if e.opts.OpenWorldTypelinks {
		if e.typelinkOwned != nil && !e.typelinkOwned[elem.ID()] {
			return
		}
		if isForeignNonGenericNamed(elem, e.pkg.PkgPath()) && typeDeclPkgPath(elem) != "runtime" {
			return
		}
		e.recordEmittedTypeSym(sym, str)
		return
	}
	if e.opts.TypelinkVisible == nil || e.isLeafOrSummaryVisible(elem) {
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

// initOptInjectedFilter indexes the pre-optimization named types recorded in
// pkg's RawSummary together with types directly referenced by local RTTI-using
// operations. Cross-package devirtualization can inject downstream named
// receiver types (and their pointer types) into upstream packages such as fmt;
// because upstream object files are linked before downstream declaring
// packages, emitting hollow Mcount=0 LinkOnceODR descriptors for those injected
// foreign types would shadow the declaring package's authoritative LinkWeakODR
// descriptor and lose concrete methods at runtime.
func (e *emitter) initOptInjectedFilter() {
	if e.summary == nil {
		return
	}
	e.origLeafSet = make(map[string]bool, len(e.summary.TypelinkLeafTypes))
	for _, k := range e.summary.TypelinkLeafTypes {
		e.origLeafSet[k] = true
	}
	e.foreignHasDeclMethod = make(map[string]bool)
	for fi := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(fi)
		if !fn.Valid() {
			continue
		}
		recv, _, ok := parseMethodSym(fn.Sym())
		if !ok {
			continue
		}
		baseRecv := recv
		if len(baseRecv) > 0 && baseRecv[0] == '*' {
			baseRecv = baseRecv[1:]
		}
		e.foreignHasDeclMethod[baseRecv] = true
	}

	e.localRTTIUsed = make(map[string]bool)
	seen := make(map[goir.TypeID]bool)
	var mark func(t goir.Type)
	mark = func(t goir.Type) {
		if !isDataType(t) || seen[t.ID()] {
			return
		}
		seen[t.ID()] = true
		e.localRTTIUsed[e.typeDesc(t)] = true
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
	markAux := func(tid goir.TypeID) {
		if tid != 0 && uint64(tid) < uint64(e.pkg.NumTypes()) {
			mark(e.pkg.Type(tid))
		}
	}
	markResults := func(t goir.Type) {
		if !t.Valid() {
			return
		}
		if t.IsTuple() {
			for i := range t.NumTupleElems() {
				mark(t.TupleElem(i))
			}
			return
		}
		mark(t)
	}
	for fi := range e.pkg.NumFuncs() {
		fn := e.pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := fn.Value(blk.ValueID(vi))
				switch v.Op() {
				case goir.OpMakeIface:
					markAux(v.AuxType())
					markResults(v.Type())
					if v.NumArgs() >= 1 {
						mark(v.Arg(0).Type())
					}
				case goir.OpTypeAssert:
					markAux(v.AuxType())
					markResults(v.Type())
				case goir.OpAlloc, goir.OpHeapAlloc:
					markAux(v.AuxType())
					markResults(v.Type())
				case goir.OpSliceMake, goir.OpSliceAppend, goir.OpChanMake:
					markAux(v.AuxType())
					markResults(v.Type())
				case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
					markResults(v.Type())
					for ai := range v.NumArgs() {
						mark(v.Arg(ai).Type())
					}
				case goir.OpMapMake, goir.OpMapLookup, goir.OpMapAssign, goir.OpMapDelete, goir.OpMapClear, goir.OpMapIterInit, goir.OpMapIterNext:
					markAux(v.AuxType())
					markResults(v.Type())
					for ai := range v.NumArgs() {
						mark(v.Arg(ai).Type())
					}
				case goir.OpMakeClosure, goir.OpDeferPush, goir.OpGoSpawn:
					markResults(v.Type())
					for ai := range v.NumArgs() {
						mark(v.Arg(ai).Type())
					}
				case goir.OpCall, goir.OpCallIndirect, goir.OpIfaceCall:
					markResults(v.Type())
				case goir.OpPanic:
					if v.NumArgs() >= 1 {
						mark(v.Arg(0).Type())
					}
				}
			}
		}
	}
	e.forEachStaticIfaceRelocType(false, mark)
}

func (e *emitter) isOptInjectedForeignNamed(t goir.Type) bool {
	if e.summary == nil || !t.Valid() {
		return false
	}
	base := t
	if base.Kind() == goir.TypePointer {
		base = base.Elem()
	}
	if !base.Valid() || base.Name() == "" {
		return false
	}
	declPkg := typeDeclPkgPath(base)
	if declPkg == "" || declPkg == e.pkg.PkgPath() {
		return false
	}
	return !e.origLeafSet[e.typeDesc(base)]
}

func (e *emitter) shouldSkipOptInjectedForeignType(t goir.Type) bool {
	if !e.isOptInjectedForeignNamed(t) {
		return false
	}
	if !e.localRTTIUsed[e.typeDesc(t)] {
		return true
	}
	base := t
	if base.Kind() == goir.TypePointer {
		base = base.Elem()
	}
	return e.foreignHasDeclMethod[base.Name()]
}
