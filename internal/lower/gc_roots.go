package lower

import (
	"encoding/binary"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

// GCRootRegisterSym returns the canonical symbol name of the package global GC
// root registration helper emitted by Stage 6 when HasGlobalGCRoots(pkg) holds.
func GCRootRegisterSym(pkgPath string) string {
	return pkgPath + ".$registerGCRoots"
}

func isGCTrackedGlobal(pkg *goir.Package, g goir.Global) bool {
	if g.External || g.Const || g.IsTLS() || g.IsGLS() || g.Sym == "" {
		return false
	}
	if uint64(g.TypeID) >= uint64(pkg.NumTypes()) {
		return false
	}
	t := pkg.Type(g.TypeID)
	if !t.IsComplete() || t.Size() <= 0 || !t.HasPointers() {
		return false
	}
	// Skip runtime's own unmanaged GC metadata, cframe slab pointers, and
	// unmanaged scheduler / netpoll / OS-slab / code-pointer globals whose
	// targets are either non-Go-heap memory or explicitly scanned in
	// gcScanAllRoots() / gcScanSchedRoots() / gcScanSelectRoots() / ehScanRoots()
	// without racing non-atomic global scans against atomic/sysmon/idle writers.
	if pkg.PkgPath() == "runtime" {
		if name, ok := strings.CutPrefix(g.Sym, "runtime."); ok {
			if strings.HasPrefix(name, "gc") || strings.HasPrefix(name, "cframe") {
				return false
			}
			switch name {
			case "gMainM",
				"rtAllM",
				"rtNetpollOwnerM",
				"ehCrashingM",
				"rtSysmonLastRunnext",
				"rtWorkerEntryPC",
				"rtSysmonEntryPC",
				"rtMainLockedParkG",
				"rtAllP",
				"rtSched",
				"rtAllGBoot",
				"rtAllGPtr",
				"rtAllGDetachedPtr",
				"rtTraceReaderG",
				"rtPollAll",
				"rtPollFree",
				"darwinPollEvents",
				"darwinPollEventsBlock",
				"darwinBootEv",
				"darwinBootOut",
				"rtWinSigWaitG",
				"rtWinSTWSnapPtr",
				"rtWinVEHHandle",
				"winProfEntryPC",
				"rtCgoSetenvPtr",
				"rtCgoUnsetenvPtr",
				"rtSelectActiveOSHead",
				"rtSelectScratchCache",
				"vgetrandomAlloc",
				"rtPanicRing",
				"rtPanicOverflowRing":
				return false
			}
		}
	}
	return true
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

// emitGlobalGCRoots emits a static read-only table of mutable pointer-bearing
// package globals (`<pkg>.$gcRoots`), a static 4-word intrusive list node
// (`<pkg>.$gcRootNode`), and a tiny zero-allocation registration function
// `<pkg>.$registerGCRoots()` that calls `runtime.gcRegisterRootTable(&node)`.
func emitGlobalGCRoots(pkg *goir.Package, cgu *lir.CGU, pl *pkgLowerer, tl *typeLowerer, caps gc.GCModeCaps, prunedGlobals map[string]bool) error {
	if !caps.NeedsShadowRoots || pkg == nil {
		return nil
	}

	type rootItem struct {
		sym  string
		size int64
	}
	var roots []rootItem
	var hasAnyTracked bool
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		if !isGCTrackedGlobal(pkg, g) {
			continue
		}
		hasAnyTracked = true
		if prunedGlobals[g.Sym] {
			continue
		}
		sz := pkg.Type(g.TypeID).Size()
		if g.ElemCount > 0 {
			sz *= g.ElemCount
		}
		roots = append(roots, rootItem{
			sym:  g.Sym,
			size: sz,
		})
	}
	if len(roots) == 0 {
		// If L2 HasGlobalGCRoots was true (only pruned mutable pointer globals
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

	ws := pkg.WordSize()
	putWord := func(dst []byte, v uint64) {
		if ws == 8 {
			binary.LittleEndian.PutUint64(dst, v)
		} else {
			binary.LittleEndian.PutUint32(dst, uint32(v))
		}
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
	tableRelocs := make([]lir.Reloc, len(roots))
	for i, r := range roots {
		off := int64(i) * entrySize
		tableRelocs[i] = lir.Reloc{
			Offset: off,
			Sym:    r.sym,
			Kind:   lir.RelocAbsPtr,
		}
		putWord(tableData[off+ws:off+2*ws], uint64(r.size))
	}

	entriesSym := pkg.PkgPath() + ".$gcRoots"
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
