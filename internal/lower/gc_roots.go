package lower

import (
	"encoding/binary"
	"fmt"
	"strconv"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// GCRootRegisterSym returns the canonical symbol name of the package global GC
// root registration helper emitted by lowering when HasGlobalGCRoots(pkg) holds.
func GCRootRegisterSym(pkgPath string) string {
	return pkgPath + ".$registerGCRoots"
}

func isGCTrackedGlobal(pkg *goir.Package, g goir.Global) bool {
	tracked, err := classifyGCTrackedGlobal(pkg, g)
	if err != nil {
		// Fail-safe for L2 HasGlobalGCRoots; Stage 6 emitGlobalGCRoots fails
		// closed with the explicit classification error.
		return true
	}
	return tracked
}

// HasGlobalGCRoots reports whether pkg defines at least one mutable
// pointer-bearing package global that requires GC root registration.
func HasGlobalGCRoots(pkg *goir.Package) bool {
	if pkg == nil {
		return false
	}
	for i := range pkg.NumGlobals() {
		if isGCTrackedGlobal(pkg, pkg.Global(i)) {
			return true
		}
	}
	return false
}

// computeGlobalGCPtrLayout computes the exact pointer prefix size (ptrData) and
// optional 1-bit-per-word pointer bitmap for a global of type t (single value
// when elemCount == 0, or array of elemCount elements of t when elemCount > 0).
//
// When every Go word in [0, ptrData) is a pointer word (e.g. *T, string, slice,
// interface{}, [N]*T, or structs whose pointer fields form a contiguous prefix),
// ptrMask is nil so the runtime scans [0, ptrData) without allocating a mask
// global. When no pointer words exist, ptrData is 0.
func computeGlobalGCPtrLayout(t goir.Type, elemCount, ws int64) (ptrData int64, ptrMask []byte) {
	if !t.Valid() || !t.HasPointers() || ws <= 0 {
		return 0, nil
	}
	count := int64(1)
	if elemCount > 0 {
		count = elemCount
	}
	elemSize := t.Size()
	if elemSize <= 0 {
		return 0, nil
	}
	totalSize := elemSize * count
	if totalSize <= 0 {
		return 0, nil
	}
	visitAll := func(fn func(w int64)) {
		for i := range count {
			goir.VisitPtrWords(t, i*elemSize, ws, fn)
		}
	}

	maxPtrWord := int64(-1)
	expectedNext := int64(0)
	allContiguous := true
	visitAll(func(w int64) {
		if w < 0 || (w+1)*ws > totalSize {
			return
		}
		if w > maxPtrWord {
			maxPtrWord = w
		}
		if w == expectedNext {
			expectedNext++
		} else {
			allContiguous = false
		}
	})
	if maxPtrWord < 0 {
		return 0, nil
	}
	nWords := maxPtrWord + 1
	ptrData = nWords * ws
	if allContiguous && expectedNext == nWords {
		return ptrData, nil
	}

	maskBytes := (nWords + 7) / 8
	bitmap := make([]byte, maskBytes)
	visitAll(func(w int64) {
		if w < 0 || w >= nWords {
			return
		}
		bitmap[w>>3] |= 1 << (w & 7)
	})
	if bitmapAllOnes(bitmap, nWords) {
		return ptrData, nil
	}
	return ptrData, bitmap
}

func bitmapAllOnes(bitmap []byte, nWords int64) bool {
	fullBytes := nWords >> 3
	for i := range fullBytes {
		if bitmap[i] != 0xff {
			return false
		}
	}
	if rem := nWords & 7; rem != 0 {
		want := byte((1 << rem) - 1)
		if bitmap[fullBytes] != want {
			return false
		}
	}
	return true
}

// emitGlobalGCRoots emits a static read-only table of mutable pointer-bearing
// package globals (`<pkg>.$gcRoots`) with exact ptrData and deduplicated static
// pointer bitmaps (`<pkg>.$gcMask.<idx>`), a static 4-word intrusive list node
// (`<pkg>.$gcRootNode`), and a tiny zero-allocation registration function
// `<pkg>.$registerGCRoots()` that calls `runtime.gcRegisterRootTable(&node)`.
func emitGlobalGCRoots(pkg *goir.Package, cgu *lir.CGU, pl *pkgLowerer, tl *typeLowerer, caps gc.GCModeCaps, prunedGlobals map[string]bool) error {
	if !caps.NeedsShadowRoots || pkg == nil {
		return nil
	}

	ws := pkg.WordSize()
	type rootItem struct {
		sym     string
		ptrData int64
		maskSym string
	}
	var roots []rootItem
	var maskGlobals []lir.Global
	maskSyms := make(map[string]string)
	var hasAnyTracked bool
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		tracked, err := classifyGCTrackedGlobal(pkg, g)
		if err != nil {
			return err
		}
		if !tracked {
			continue
		}
		hasAnyTracked = true
		if prunedGlobals[g.Sym] {
			continue
		}
		ptrData, ptrMask := computeGlobalGCPtrLayout(pkg.Type(g.TypeID), g.ElemCount, ws)
		if ptrData == 0 {
			continue
		}
		var maskSym string
		if len(ptrMask) > 0 {
			key := string(ptrMask)
			var ok bool
			maskSym, ok = maskSyms[key]
			if !ok {
				maskSym = pkg.PkgPath() + ".$gcMask." + strconv.Itoa(len(maskSyms))
				maskSyms[key] = maskSym
				maskGlobals = append(maskGlobals, lir.Global{
					Sym:         maskSym,
					TypeID:      tl.tm.InternArrayType(tl.i8T, int64(len(ptrMask))),
					Linkage:     lir.LinkPrivate,
					Vis:         lir.VisHidden,
					Const:       true,
					UnnamedAddr: true,
					Align:       1,
					Data:        ptrMask,
				})
			}
		}
		roots = append(roots, rootItem{
			sym:     g.Sym,
			ptrData: ptrData,
			maskSym: maskSym,
		})
	}
	if len(roots) == 0 {
		// If L2 HasGlobalGCRoots was true (only pruned or zero-ptrData globals
		// existed), still emit a trivial no-op registration helper so entry
		// startup calls never fail with an undefined symbol.
		if hasAnyTracked {
			regFnSym := GCRootRegisterSym(pkg.PkgPath())
			if !pl.seenFuncs[regFnSym] {
				pl.seenFuncs[regFnSym] = true
				vis := lir.VisDefault
				if pl.opts.HideInternalSymbols {
					vis = lir.VisHidden
				}
				fn := cgu.AddFunc(lir.FuncSpec{
					Sym:     regFnSym,
					Sig:     lir.FuncSig{CallConv: lir.CCGo},
					Linkage: lir.LinkExternal,
					Vis:     vis,
					Attr:    lir.AttrNoUnwind | lir.AttrCold,
					Section: lir.SectionAttr{Kind: 1},
				})
				b0 := fn.AddBlock()
				fn.SetBlock(b0, lir.BlockRet, nil, nil)
			}
		}
		return nil
	}

	putWord := func(dst []byte, v uint64) {
		if ws == 8 {
			binary.LittleEndian.PutUint64(dst, v)
		} else {
			binary.LittleEndian.PutUint32(dst, uint32(v))
		}
	}

	for _, mg := range maskGlobals {
		pl.seenGlobals[mg.Sym] = true
		cgu.Globals = append(cgu.Globals, mg)
	}

	// On Wasm32 (ws=8, as=4) and AVR (ws=4, as=2), Go pointers in memory occupy
	// one Go word via tl.goPtrMemT ({ptr, i32} or {ptr, i16}).
	goPtrMemT := tl.goPtrMemT
	goPtrAlign := tl.tm.GoPtrAlign

	// runtime.gcRootEntry = struct { addr unsafe.Pointer; size uintptr; ptrMask *byte }
	entrySize := 3 * ws
	entryT := cgu.AddStructType(entrySize, goPtrAlign, false, goPtrMemT, tl.wordT, goPtrMemT)
	tableT := cgu.AddArrayType(entryT, int64(len(roots)))
	tableData := make([]byte, int64(len(roots))*entrySize)
	tableRelocs := make([]lir.Reloc, 0, len(roots))
	for i, r := range roots {
		off := int64(i) * entrySize
		tableRelocs = append(tableRelocs, lir.Reloc{
			Offset: off,
			Sym:    r.sym,
			Kind:   lir.RelocAbsPtr,
		})
		putWord(tableData[off+ws:off+2*ws], uint64(r.ptrData))
		if r.maskSym != "" {
			tableRelocs = append(tableRelocs, lir.Reloc{
				Offset: off + 2*ws,
				Sym:    r.maskSym,
				Kind:   lir.RelocAbsPtr,
			})
		}
	}

	entriesSym := pkg.PkgPath() + ".$gcRoots"
	pl.seenGlobals[entriesSym] = true
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     entriesSym,
		TypeID:  tableT,
		Linkage: lir.LinkPrivate,
		Vis:     lir.VisHidden,
		Const:   true,
		Align:   int32(goPtrAlign),
		Data:    tableData,
		Relocs:  tableRelocs,
	})

	// runtime.gcRootTableNode = struct { next *gcRootTableNode; entries unsafe.Pointer; count uintptr; registered uintptr }
	nodeSize := 4 * ws
	nodeT := cgu.AddStructType(nodeSize, goPtrAlign, false, goPtrMemT, goPtrMemT, tl.wordT, tl.wordT)
	nodeData := make([]byte, nodeSize)
	putWord(nodeData[2*ws:3*ws], uint64(len(roots)))
	nodeSym := pkg.PkgPath() + ".$gcRootNode"
	pl.seenGlobals[nodeSym] = true
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     nodeSym,
		TypeID:  nodeT,
		Linkage: lir.LinkPrivate,
		Vis:     lir.VisHidden,
		Const:   false,
		Align:   int32(goPtrAlign),
		Data:    nodeData,
		Relocs: []lir.Reloc{{
			Offset: ws,
			Sym:    entriesSym,
			Kind:   lir.RelocAbsPtr,
		}},
	})

	// Declare runtime.gcRegisterRootTable if not already defined/declared in cgu.
	const regRtSym = "runtime.gcRegisterRootTable"
	if !pl.seenFuncs[regRtSym] {
		pl.seenFuncs[regRtSym] = true
		cgu.AddFunc(lir.FuncSpec{
			Sym: regRtSym,
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   []lir.ParamSpec{{TypeID: tl.ptrT}},
			},
			Linkage: lir.LinkExternal,
		})
	}

	regFnSym := GCRootRegisterSym(pkg.PkgPath())
	if !pl.seenFuncs[regFnSym] {
		pl.seenFuncs[regFnSym] = true
		vis := lir.VisDefault
		if pl.opts.HideInternalSymbols {
			vis = lir.VisHidden
		}
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: regFnSym,
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
			},
			Linkage: lir.LinkExternal,
			Vis:     vis,
			Attr:    lir.AttrNoUnwind | lir.AttrCold,
			Section: lir.SectionAttr{Kind: 1},
		})
		b0 := fn.AddBlock()
		nodePtr := fn.AddValue(b0, lir.OpSymAddr, tl.ptrT, 0, nodeSym)
		callID := fn.AddValue(b0, lir.OpCall, tl.voidT, int64(lir.CCGo), regRtSym, nodePtr)
		fn.Value(callID).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
	}
	return nil
}

type coroDescEmit struct {
	nodeSym string
	meta    goir.CoroFrameMeta
}

type coroDescTable struct {
	byOrig map[string]string
	items  []coroDescEmit
}

// coroDescNodeFor lazily assigns a package-qualified LinkPrivate descriptor
// node symbol (`<pkg>.$<idx>$gcCoroNode`) for origSym when origSym has a
// lowered coroutine frame bitmap descriptor. Because the node is referenced
// only by origSym's cold frame-allocation call (coroAllocFrameDesc /
// __llgo.coro.ensureFrame), dead coroutines and their $resume bodies remain
// 100% strippable by linker --gc-sections / -dead_strip / /OPT:REF.
func (pl *pkgLowerer) coroDescNodeFor(origSym string) string {
	if !pl.opts.GCCaps.NeedsShadowRoots || pl.pkg == nil || origSym == "" {
		return ""
	}
	if pl.coroDescs != nil {
		if sym, ok := pl.coroDescs.byOrig[origSym]; ok {
			return sym
		}
	}
	meta, ok := pl.pkg.CoroFrameMeta(origSym)
	if !ok || meta.ResumeSym == "" || meta.PtrData <= 0 || len(meta.PtrBitmap) == 0 {
		return ""
	}
	resFn := pl.pkg.Func(meta.ResumeSym)
	if !resFn.Valid() || !resFn.IsDefined() {
		return ""
	}
	if pl.coroDescs == nil {
		pl.coroDescs = &coroDescTable{byOrig: make(map[string]string)}
	}
	nodeSym := pl.pkg.PkgPath() + ".$" + strconv.Itoa(len(pl.coroDescs.items)) + "$gcCoroNode"
	pl.seenGlobals[nodeSym] = true
	pl.coroDescs.byOrig[origSym] = nodeSym
	pl.coroDescs.items = append(pl.coroDescs.items, coroDescEmit{
		nodeSym: nodeSym,
		meta:    meta,
	})
	return nodeSym
}

func (fl *funcLowerer) emitCoroAllocCall(szVal ssa.ValueID) ssa.ValueID {
	if nodeSym := fl.pl.coroDescNodeFor(fl.goFn.Sym()); nodeSym != "" {
		nodePtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, nodeSym)
		return fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.coroAllocFrameDesc", szVal, nodePtr)
	}
	return fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.coroAllocFrame", szVal)
}

// emitCoroFrameDescs materializes the packed bitmap blob (`<pkg>.$gcCoroBitmaps`)
// and per-coroutine 6-word intrusive descriptor nodes (`<pkg>.$<idx>$gcCoroNode`)
// requested by live lowered coroutine allocation sites. Each node is LinkPrivate
// and referenced strictly by its owner coroutine so lir.ShardCGU co-locates the
// owner, node, and LinkInternal $resume in one shard while preserving full linker
// dead-stripping while omitting local symtab/STABS entries on Mach-O.
func emitCoroFrameDescs(pkg *goir.Package, cgu *lir.CGU, pl *pkgLowerer, tl *typeLowerer, caps gc.GCModeCaps) error {
	if !caps.NeedsShadowRoots || pkg == nil || pl.coroDescs == nil || len(pl.coroDescs.items) == 0 {
		return nil
	}

	funcBySym := make(map[string]*lir.Func, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn != nil && fn.Spec.Sym != "" {
			funcBySym[fn.Spec.Sym] = fn
		}
	}

	items := pl.coroDescs.items
	bitmapOffs := make([]int64, len(items))
	var bitmapBlob []byte
	for i, it := range items {
		rf := funcBySym[it.meta.ResumeSym]
		if rf == nil || rf.NumBlocks() == 0 {
			return fmt.Errorf("coro desc %s: missing lowered resume func %s", it.nodeSym, it.meta.ResumeSym)
		}
		bitmapOffs[i] = int64(len(bitmapBlob))
		bitmapBlob = append(bitmapBlob, it.meta.PtrBitmap...)
	}

	ws := pkg.WordSize()
	putWord := func(dst []byte, v uint64) {
		if ws == 8 {
			binary.LittleEndian.PutUint64(dst, v)
		} else {
			binary.LittleEndian.PutUint32(dst, uint32(v))
		}
	}

	goPtrMemT := tl.goPtrMemT
	goPtrAlign := tl.tm.GoPtrAlign

	bitmapsSym := pkg.PkgPath() + ".$gcCoroBitmaps"
	pl.seenGlobals[bitmapsSym] = true
	bitmapsT := cgu.AddArrayType(tl.i8T, int64(len(bitmapBlob)))
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     bitmapsSym,
		TypeID:  bitmapsT,
		Linkage: lir.LinkPrivate,
		Vis:     lir.VisHidden,
		Const:   true,
		Align:   1,
		Data:    bitmapBlob,
	})

	// runtime.gcCoroDescNode = struct {
	//   next *gcCoroDescNode; registered uint32 (+pad);
	//   resumePC uintptr; ptrData uintptr; ptrBitmap *byte; bitmapLen uintptr
	// }
	nodeSize := 6 * ws
	nodeT := cgu.AddStructType(nodeSize, goPtrAlign, false, goPtrMemT, tl.wordT, goPtrMemT, tl.wordT, goPtrMemT, tl.wordT)
	for i, it := range items {
		nodeData := make([]byte, nodeSize)
		putWord(nodeData[3*ws:4*ws], uint64(it.meta.PtrData))
		putWord(nodeData[5*ws:6*ws], uint64(len(it.meta.PtrBitmap)))
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:     it.nodeSym,
			TypeID:  nodeT,
			Linkage: lir.LinkPrivate,
			Vis:     lir.VisHidden,
			Const:   false,
			Align:   int32(goPtrAlign),
			Data:    nodeData,
			Relocs: []lir.Reloc{
				{
					Offset: 2 * ws,
					Sym:    it.meta.ResumeSym,
					Kind:   lir.RelocAbsFuncPtr,
				},
				{
					Offset: 4 * ws,
					Sym:    bitmapsSym,
					Addend: bitmapOffs[i],
					Kind:   lir.RelocAbsPtr,
				},
			},
		})
	}
	return nil
}
