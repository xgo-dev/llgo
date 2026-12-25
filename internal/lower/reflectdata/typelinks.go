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

// isReflectConstructible reports whether t can be obtained or dynamically
// constructed by reflect (either directly in the reflect-visible closure, or
// an unnamed composite whose component types are all reflect-constructible).
func (e *emitter) isReflectConstructible(t goir.Type, active map[goir.TypeID]bool) bool {
	if !isDataType(t) {
		return false
	}
	if e.opts.TypelinkVisible == nil {
		return true
	}
	if e.opts.TypelinkVisible(e.typeDesc(t)) {
		return true
	}
	if !isTypelinkCompositeKind(t) {
		return false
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

func (e *emitter) recordTypeForTypelinks(t goir.Type, sym, str string) {
	if e.opts.SkipTypelinks || sym == "" {
		return
	}
	if e.opts.OpenWorldTypelinks {
		e.recordEmittedTypeSym(sym, str)
		return
	}
	if !isTypelinkCompositeKind(t) {
		return
	}
	if e.isReflectConstructible(t, nil) {
		e.recordEmittedTypeSym(sym, str)
	}
}

func (e *emitter) recordSyntheticElemTypelink(elem goir.Type, sym, str string) {
	if e.opts.SkipTypelinks || sym == "" {
		return
	}
	if e.opts.OpenWorldTypelinks || e.isReflectConstructible(elem, nil) {
		e.recordEmittedTypeSym(sym, str)
	}
}

func (e *emitter) recordSyntheticFuncTypelink(params, results []goir.Type, sym, str string) {
	if e.opts.SkipTypelinks || sym == "" {
		return
	}
	if !e.opts.OpenWorldTypelinks && e.opts.TypelinkVisible != nil {
		for _, pt := range params {
			if !e.isReflectConstructible(pt, nil) {
				return
			}
		}
		for _, rt := range results {
			if !e.isReflectConstructible(rt, nil) {
				return
			}
		}
	}
	e.recordEmittedTypeSym(sym, str)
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

	tableSym := e.pkg.PkgPath() + ".$typelinks"
	e.addGlobalIfNew(lir.Global{
		Sym:     tableSym,
		TypeID:  tableT,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Const:   true,
		Align:   int32(ws),
		Data:    tableData,
		Relocs:  tableRelocs,
	})

	// runtime.rtTypelinkNode = struct { next *rtTypelinkNode; types unsafe.Pointer; count uintptr; registered uintptr }
	nodeSize := 4 * ws
	nodeT := e.cgu.AddStructType(nodeSize, ws, false, e.goPtrMemT, e.goPtrMemT, e.wordT, e.wordT)
	nodeData := make([]byte, nodeSize)
	e.putWord(nodeData[2*ws:3*ws], uint64(len(refs)))
	nodeSym := e.pkg.PkgPath() + ".$typelinkNode"
	e.addGlobalIfNew(lir.Global{
		Sym:     nodeSym,
		TypeID:  nodeT,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Const:   false,
		Align:   int32(ws),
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
		})
		b0 := fn.NewBlock()
		nodePtr := b0.AddValue(lir.OpSymAddr, e.ptrT, 0, nodeSym).ID
		cid := b0.AddValue(lir.OpCall, e.voidT, int64(lir.CCGo), regRtSym, nodePtr)
		cid.AddFlags(lir.FlagNoUnwind)
		b0.Set(lir.BlockRet, nil, nil)
	}
}
