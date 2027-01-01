package lower

import (
	"cmp"
	"encoding/binary"
	"slices"
	"strconv"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

// GCRootRegisterSym returns the canonical symbol name of the package global GC
// root registration helper emitted by lowering when HasGlobalGCRoots(pkg) holds.
func GCRootRegisterSym(pkgPath string) string {
	return pkgPath + ".$registerGCRoots"
}

// CoroDescRegisterSym returns the canonical symbol name of the package coroutine
// frame pointer-bitmap descriptor registration helper.
func CoroDescRegisterSym(pkgPath string) string {
	return pkgPath + ".$registerCoroDescs"
}

// PkgMayHaveCoroDescs reports whether rawSum contains at least one reachable
// defined function that may suspend and therefore may emit lowered coroutine
// frame pointer-bitmap descriptors.
func PkgMayHaveCoroDescs(rawSum *goir.RawSummary, facts *ipa.ProgramFacts) bool {
	if rawSum == nil || facts == nil {
		return false
	}
	isRuntime := rawSum.PkgPath == "runtime"
	for i := range rawSum.Funcs {
		fs := &rawSum.Funcs[i]
		if fs.IsDecl || fs.Sym == "" || (isRuntime && fs.IsNoSplit) {
			continue
		}
		ff := facts.Func(fs.Sym)
		if ff.Reachable() && ff.MaySuspend() {
			return true
		}
	}
	return false
}

func pkgMayHaveCoroDescsFromPkg(pkg *goir.Package, facts *ipa.ProgramFacts) bool {
	if pkg == nil || facts == nil {
		return false
	}
	isRuntime := pkg.PkgPath() == "runtime"
	for i := range pkg.NumFuncs() {
		fn := pkg.FuncAt(i)
		if !fn.Valid() || !fn.IsDefined() || (isRuntime && fn.IsNoSplit()) {
			continue
		}
		ff := facts.Func(fn.Sym())
		if ff.Reachable() && ff.MaySuspend() {
			return true
		}
	}
	return false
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
					Linkage:     lir.LinkInternal,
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
		Linkage: lir.LinkInternal,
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
		Linkage: lir.LinkInternal,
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

// emitCoroFrameDescs emits a shared packed bitmap blob (`<pkg>.$gcCoroBitmaps`),
// a package-qualified shard-co-located 6-word intrusive descriptor node
// (`<pkg>.$<idx>$gcCoroNode`) and companion helper (`<pkg>.$<idx>$gcCoroReg`
// with OwnerSym=<resumeSym>) for each lowered coroutine resume function, and a
// package startup helper `<pkg>.$registerCoroDescs()` calling each helper.
// Package-qualifying the helper and node symbols prevents cross-package linker
// collisions when LinkOnceODR generics or promoted wrappers emit identical
// `$resume` names in multiple packages, while OwnerSym co-location keeps every
// `$resume` symbol LinkInternal across CGU sharding.
func emitCoroFrameDescs(pkg *goir.Package, cgu *lir.CGU, pl *pkgLowerer, tl *typeLowerer, caps gc.GCModeCaps, facts *ipa.ProgramFacts) error {
	if !caps.NeedsShadowRoots || pkg == nil {
		return nil
	}

	type descItem struct {
		resumeSym string
		ptrData   int64
		bitmapOff int64
		bitmapLen int64
	}
	var items []descItem
	var bitmapBlob []byte
	seenResume := make(map[string]bool)

	for _, origSym := range pkg.CoroFrameSyms() {
		meta, ok := pkg.CoroFrameMeta(origSym)
		if !ok || meta.ResumeSym == "" || meta.PtrData <= 0 || len(meta.PtrBitmap) == 0 {
			continue
		}
		if seenResume[meta.ResumeSym] {
			continue
		}
		rf := cgu.Func(meta.ResumeSym)
		if rf == nil || rf.NumBlocks() == 0 {
			continue
		}
		seenResume[meta.ResumeSym] = true
		off := int64(len(bitmapBlob))
		bitmapBlob = append(bitmapBlob, meta.PtrBitmap...)
		items = append(items, descItem{
			resumeSym: meta.ResumeSym,
			ptrData:   meta.PtrData,
			bitmapOff: off,
			bitmapLen: int64(len(meta.PtrBitmap)),
		})
	}

	regFnSym := CoroDescRegisterSym(pkg.PkgPath())
	if len(items) == 0 {
		if pkgMayHaveCoroDescsFromPkg(pkg, facts) && !pl.seenFuncs[regFnSym] {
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
		return nil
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
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Const:   true,
		Align:   1,
		Data:    bitmapBlob,
	})

	const regRtSym = "runtime.gcRegisterCoroDescNode"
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

	slices.SortFunc(items, func(a, b descItem) int {
		return cmp.Compare(a.resumeSym, b.resumeSym)
	})
	// runtime.gcCoroDescNode = struct {
	//   next *gcCoroDescNode; registered uintptr;
	//   resumePC uintptr; ptrData uintptr; ptrBitmap *byte; bitmapLen uintptr
	// }
	nodeSize := 6 * ws
	nodeT := cgu.AddStructType(nodeSize, goPtrAlign, false, goPtrMemT, tl.wordT, goPtrMemT, tl.wordT, goPtrMemT, tl.wordT)
	helperSyms := make([]string, 0, len(items))
	pkgPrefix := pkg.PkgPath() + ".$"
	for idx, it := range items {
		idStr := strconv.Itoa(idx)
		nodeSym := pkgPrefix + idStr + "$gcCoroNode"
		pl.seenGlobals[nodeSym] = true
		nodeData := make([]byte, nodeSize)
		putWord(nodeData[3*ws:4*ws], uint64(it.ptrData))
		putWord(nodeData[5*ws:6*ws], uint64(it.bitmapLen))
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:     nodeSym,
			TypeID:  nodeT,
			Linkage: lir.LinkInternal,
			Vis:     lir.VisHidden,
			Const:   false,
			Align:   int32(goPtrAlign),
			Data:    nodeData,
			Relocs: []lir.Reloc{
				{
					Offset: 2 * ws,
					Sym:    it.resumeSym,
					Kind:   lir.RelocAbsFuncPtr,
				},
				{
					Offset: 4 * ws,
					Sym:    bitmapsSym,
					Addend: it.bitmapOff,
					Kind:   lir.RelocAbsPtr,
				},
			},
		})

		helperSym := pkgPrefix + idStr + "$gcCoroReg"
		if !pl.seenFuncs[helperSym] {
			pl.seenFuncs[helperSym] = true
			hfn := cgu.AddFunc(lir.FuncSpec{
				Sym:      helperSym,
				OwnerSym: it.resumeSym,
				Sig:      lir.FuncSig{CallConv: lir.CCGo},
				Linkage:  lir.LinkInternal,
				Vis:      lir.VisHidden,
				Attr:     lir.AttrNoUnwind | lir.AttrCold,
				Section:  lir.SectionAttr{Kind: 1},
			})
			hb := hfn.AddBlock()
			nodePtr := hfn.AddValue(hb, lir.OpSymAddr, tl.ptrT, 0, nodeSym)
			callID := hfn.AddValue(hb, lir.OpCall, tl.voidT, int64(lir.CCGo), regRtSym, nodePtr)
			hfn.Value(callID).AddFlags(lir.FlagNoUnwind)
			hfn.SetBlock(hb, lir.BlockRet, nil, nil)
		}
		helperSyms = append(helperSyms, helperSym)
	}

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
		for _, helperSym := range helperSyms {
			callID := fn.AddValue(b0, lir.OpCall, tl.voidT, int64(lir.CCGo), helperSym)
			fn.Value(callID).AddFlags(lir.FlagNoUnwind)
		}
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
	}
	return nil
}
