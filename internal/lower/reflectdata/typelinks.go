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

// emitTypelinks emits a static read-only table of all RTTI *abi.Type pointers
// emitted for pkg (`<pkg>.$typelinks`), a 4-word intrusive list node
// (`<pkg>.$typelinkNode`), and a zero-allocation registration helper
// `<pkg>.$registerTypelinks()` calling `runtime.rtRegisterTypelinks(&node)`.
//
// Entry main only invokes `<pkg>.$registerTypelinks()` when package `reflect`
// is reachable, allowing the system linker to dead-strip typelink tables from
// non-reflection binaries with zero size overhead.
func (e *emitter) emitTypelinks() {
	if e.pkg.PkgPath() == "" || len(e.emittedTypeSyms) == 0 {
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
