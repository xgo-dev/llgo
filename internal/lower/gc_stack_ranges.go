package lower

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type packRangeMeta struct {
	size     int64
	align    int64
	ptrWords []int64
	noDemand bool
}

func (fl *funcLowerer) recordPackRangeType(slot ssa.ValueID, goT goir.Type) {
	ws := fl.tl.wordSize
	if ws <= 0 || !goT.Valid() || !goT.HasPointers() {
		return
	}
	sz := goT.Size()
	if sz <= 0 || sz > 256 {
		return
	}
	var ptrWords []int64
	goir.VisitPtrWords(goT, 0, ws, func(w int64) {
		if w >= 0 && (w+1)*ws <= sz {
			ptrWords = append(ptrWords, w)
		}
	})
	if len(ptrWords) == 0 {
		return
	}
	if fl.packRanges == nil {
		fl.packRanges = make(map[ssa.ValueID]packRangeMeta, 4)
	}
	fl.packRanges[slot] = packRangeMeta{
		size:     sz,
		align:    max(goT.Align(), ws),
		ptrWords: ptrWords,
		noDemand: goT.IsNotInHeap(),
	}
}

func (fl *funcLowerer) registerStackRange(slot ssa.ValueID, offset int64, goT goir.Type) {
	if slot == ssa.NoValue || !goT.Valid() || !goT.HasPointers() {
		return
	}
	sym := reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), goT)
	if sym == "" {
		return
	}
	if !fl.pl.seenGlobals[sym] {
		sym = fl.pl.internTypeGCRTTI(goT)
		if sym == "" {
			return
		}
	}
	if offset == 0 {
		fl.recordPackRangeType(slot, goT)
	}
	fl.registerSizedStackRangeOpts(slot, offset, goT.Size(), sym, goT.IsNotInHeap())
}

func (fl *funcLowerer) registerRawStackRange(slot ssa.ValueID, offset int64, rttiSym string) {
	if offset == 0 && rttiSym == "rtti.llgo.single_ptr" && fl.tl.wordSize > 0 {
		if fl.packRanges == nil {
			fl.packRanges = make(map[ssa.ValueID]packRangeMeta, 4)
		}
		fl.packRanges[slot] = packRangeMeta{
			size:     fl.tl.wordSize,
			align:    fl.tl.wordSize,
			ptrWords: []int64{0},
		}
		fl.registerSizedStackRangeOpts(slot, 0, fl.tl.wordSize, rttiSym, false)
		return
	}
	fl.registerSizedStackRangeOpts(slot, offset, 0, rttiSym, false)
}

func (fl *funcLowerer) registerSizedStackRangeOpts(slot ssa.ValueID, offset, size int64, rttiSym string, noDemand bool) {
	if slot == ssa.NoValue || rttiSym == "" || !fl.pl.seenGlobals[rttiSym] {
		return
	}
	fl.meta.stackRanges = append(fl.meta.stackRanges, gcshadow.StackRange{
		Slot:     slot,
		Offset:   offset,
		Size:     size,
		RTTISym:  rttiSym,
		NoDemand: noDemand,
	})
}

// internSyntheticGCRTTI emits a LinkOnceODR abi.Type descriptor carrying only
// Size, PtrBytes, alignment, Kind=Struct, and a GCData pointer bitmap for
// compiler-synthesized GC-tracked buffers (e.g. pointer defer slots or
// oversized multi-result sret buffers).
func (pl *pkgLowerer) internSyntheticGCRTTI(sym string, size, ptrBytes int64, bitmap []byte) string {
	if pl.seenGlobals[sym] {
		return sym
	}
	ws := pl.tl.wordSize
	var gcSym string
	if len(bitmap) <= 16 {
		gcSym = "rtti.gcdata." + hex.EncodeToString(bitmap)
	} else {
		sum := sha256.Sum256(bitmap)
		gcSym = "rtti.gcdata.sha." + hex.EncodeToString(sum[:12])
	}
	if !pl.seenGlobals[gcSym] {
		pl.seenGlobals[gcSym] = true
		pl.cgu.Globals = append(pl.cgu.Globals, lir.Global{
			Sym:         gcSym,
			TypeID:      pl.cgu.AddArrayType(pl.tl.i8T, int64(len(bitmap))),
			Linkage:     lir.LinkOnceODR,
			Vis:         lir.VisHidden,
			Const:       true,
			UnnamedAddr: true,
			Align:       1,
			Data:        bitmap,
		})
	}
	var abiSize, gcDataOff int64
	if ws == 8 {
		abiSize, gcDataOff = 48, 32
	} else {
		abiSize, gcDataOff = 32, 20
	}
	data := make([]byte, abiSize)
	if ws == 8 {
		binary.LittleEndian.PutUint64(data[0:8], uint64(size))
		binary.LittleEndian.PutUint64(data[8:16], uint64(ptrBytes))
		data[21] = 8
		data[22] = 8
		data[23] = 25 // abi.Struct
	} else {
		binary.LittleEndian.PutUint32(data[0:4], uint32(size))
		binary.LittleEndian.PutUint32(data[4:8], uint32(ptrBytes))
		data[13] = 4
		data[14] = 4
		data[15] = 25 // abi.Struct
	}
	pl.seenGlobals[sym] = true
	pl.cgu.Globals = append(pl.cgu.Globals, lir.Global{
		Sym:     sym,
		TypeID:  pl.cgu.AddArrayType(pl.tl.i8T, abiSize),
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Const:   true,
		Align:   int32(ws),
		Data:    data,
		Relocs:  []lir.Reloc{{Offset: gcDataOff, Sym: gcSym, Kind: lir.RelocAbsPtr}},
	})
	return sym
}

// internSinglePtrRTTI returns a synthetic LinkOnceODR abi.Type descriptor for a
// 1-word GC pointer slot (used for oversized >64 KiB defer arg heap pointers).
func (pl *pkgLowerer) internSinglePtrRTTI() string {
	ws := pl.tl.wordSize
	return pl.internSyntheticGCRTTI("rtti.llgo.single_ptr", ws, ws, []byte{0x01})
}

// internNoScanGCRTTI returns a deduplicated zero-relocation LinkOnceODR
// abi.Type descriptor for pointer-free types (used by runtime.makeslice /
// runtime.makechan when full rtti.type.* metadata is not needed).
func (pl *pkgLowerer) internNoScanGCRTTI(size int64) string {
	if size < 0 {
		size = 0
	}
	sym := "rtti.llgo.noscan." + strconv.FormatInt(size, 10)
	if pl.seenGlobals[sym] {
		return sym
	}
	ws := pl.tl.wordSize
	abiSize := int64(48)
	if ws == 4 {
		abiSize = 32
	}
	data := make([]byte, abiSize)
	if ws == 8 {
		binary.LittleEndian.PutUint64(data[0:8], uint64(size))
		data[21] = 1
		data[22] = 1
		data[23] = 25 // abi.Struct
	} else {
		binary.LittleEndian.PutUint32(data[0:4], uint32(size))
		data[13] = 1
		data[14] = 1
		data[15] = 25 // abi.Struct
	}
	pl.seenGlobals[sym] = true
	pl.cgu.Globals = append(pl.cgu.Globals, lir.Global{
		Sym:         sym,
		TypeID:      pl.cgu.AddArrayType(pl.tl.i8T, abiSize),
		Linkage:     lir.LinkOnceODR,
		Vis:         lir.VisHidden,
		Const:       true,
		UnnamedAddr: true,
		Align:       int32(ws),
		Data:        data,
	})
	return sym
}

// typeGCRTTISym returns an already-emitted rtti.type.* descriptor for goT when
// available, or falls back to a compact GC-only descriptor (rtti.llgo.gc.* or
// rtti.llgo.noscan.*) so heap/slice/chan allocations never force full reflect
// type metadata into the binary.
func (pl *pkgLowerer) typeGCRTTISym(goT goir.Type) string {
	if rttiSym := reflectdata.TypeSymbol(pl.pkg.PkgPath(), goT); pl.seenGlobals[rttiSym] {
		return rttiSym
	}
	if goT.HasPointers() {
		if sym := pl.internTypeGCRTTI(goT); sym != "" {
			return sym
		}
	}
	return pl.internNoScanGCRTTI(goT.Size())
}

// chanMakeRTTISym resolves the descriptor passed to runtime.makechan for a
// channel type t. When the full chan descriptor was not emitted, it falls back
// to a GC-only descriptor for the element type; for nested channel elements
// (chan (chan T)), it forces internTypeGCRTTI (abi.Struct) so runtime.makechan
// never mistakes the inner chan descriptor for the outer channel descriptor.
func (pl *pkgLowerer) chanMakeRTTISym(t goir.Type) string {
	rttiSym := reflectdata.TypeSymbol(pl.pkg.PkgPath(), t)
	if t.Kind() == goir.TypeChan && t.Elem().Valid() && t.Elem().Size() > 0 && !pl.seenGlobals[rttiSym] {
		elemT := t.Elem()
		if elemT.Kind() == goir.TypeChan {
			return pl.internTypeGCRTTI(elemT)
		}
		return pl.typeGCRTTISym(elemT)
	}
	return rttiSym
}

// internTypeGCRTTI returns a content-addressed synthetic GC-only abi.Type
// descriptor for a pointer-bearing Go type whose full rtti.type.* descriptor
// was not needed by reflect, interfaces, maps, or heap allocations.
func (pl *pkgLowerer) internTypeGCRTTI(goT goir.Type) string {
	if !goT.Valid() || !goT.HasPointers() {
		return ""
	}
	ws := pl.tl.wordSize
	maxPtrWord := int64(-1)
	goir.VisitPtrWords(goT, 0, ws, func(w int64) {
		if w > maxPtrWord {
			maxPtrWord = w
		}
	})
	if maxPtrWord < 0 {
		return ""
	}
	ptrBytes := (maxPtrWord + 1) * ws
	bitmap := make([]byte, max(((maxPtrWord+1)+7)/8, 1))
	goir.VisitPtrWords(goT, 0, ws, func(w int64) {
		if w >= 0 && int(w/8) < len(bitmap) {
			bitmap[w/8] |= 1 << (w % 8)
		}
	})
	var hdr [16]byte
	binary.LittleEndian.PutUint64(hdr[0:8], uint64(goT.Size()))
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(ptrBytes))
	h := sha256.New()
	h.Write(hdr[:])
	h.Write(bitmap)
	sym := "rtti.llgo.gc." + hex.EncodeToString(h.Sum(nil)[:12])
	return pl.internSyntheticGCRTTI(sym, goT.Size(), ptrBytes, bitmap)
}

func buildReflectDataOptions(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options, tm *typelayout.Mapper, mayRecover map[string]bool, liveFuncs map[string]bool) reflectdata.Options {
	pkgPath := pkg.PkgPath()
	var liveMethodNames map[string]bool
	var dropStructFields func(string) bool
	var typelinkVisible func(string) bool
	var methodCallable func(string) bool
	pruneMT := false
	keepMethodMeta := false
	skipTypelinks := false
	openWorldTypelinks := false
	if facts != nil {
		keepMethodMeta = facts.MethodMetadataObservableForPkg(pkgPath)
		if liveNames := facts.LiveMethodNamesForPkg(pkgPath); liveNames != nil {
			pruneMT = true
			liveMethodNames = make(map[string]bool, len(liveNames))
			for _, mk := range liveNames {
				liveMethodNames[mk] = true
			}
		}
		caps := facts.ProgramCaps()
		sharedStd := facts.IsSharedStdPkg(pkgPath)
		closedDomain := facts.ClosedTypeDomain()
		skipTypelinks = !sharedStd && closedDomain && !facts.NeedsTypeLinksForPkg(pkgPath)
		openWorldTypelinks = sharedStd || caps.PluginHostOpenWorld || caps.UsesDirectTypeLinks || !closedDomain
		if !openWorldTypelinks {
			dropStructFields = func(typeKey string) bool {
				return facts.CanDropStructFieldsForPkg(pkgPath, typeKey)
			}
			typelinkVisible = func(typeKey string) bool {
				return facts.IsReflectVisibleTypeForPkg(pkgPath, typeKey)
			}
			methodCallable = func(sym string) bool {
				return !facts.HasFunc(sym) || facts.MethodBodyCallable(sym)
			}
		}
	}
	// Return-Flag EH tracks direct-defer recover() depth via O(1) m.ehCallDepth
	// and honors lir.AttrWrapper directly, so rtti.thunk.*/rtti.promoted.* never
	// need runtime.ehEnterWrap(4)/ehLeaveWrap instrumentation.
	emitEHWrap := false
	return reflectdata.Options{
		PruneMethodTables:            pruneMT,
		KeepMethodMetadata:           keepMethodMeta,
		LiveMethodNames:              liveMethodNames,
		DropStructFields:             dropStructFields,
		SkipTypelinks:                skipTypelinks,
		TypelinkVisible:              typelinkVisible,
		MethodCallable:               methodCallable,
		OpenWorldTypelinks:           openWorldTypelinks,
		SharedStd:                    facts != nil && facts.IsSharedStdPkg(pkgPath),
		DemandDriven:                 facts != nil,
		LiveFuncs:                    liveFuncs,
		DisableMemProfile:            opts.DisableMemProfile && pkgPath == "runtime",
		Target:                       opts.Target,
		GoVersion:                    opts.GoVersion,
		CallConv:                     opts.CallConv,
		HideInternalSymbols:          opts.HideInternalSymbols,
		KeepAuthoritativeMethodTypes: facts != nil,
		FuncRelocSigs:                wasmReflectFuncSigs(opts.Target),
		EmitEHWrap:                   emitEHWrap,
		MayRecover: func(sym string) bool {
			// Only consult IPA facts for package-defined targets whose FuncFacts
			// are guaranteed hashed into pkg's ComputeSliceHash object key. For
			// external boxed/promoted targets, fall back conservatively so object
			// cache keys never collide across differing external MayRecover facts.
			if pkg != nil && pkg.Func(sym).IsDefined() {
				return symMayRecoverForPkg(pkg, facts, mayRecover, sym)
			}
			return !isKnownNoRecoverCall(sym)
		},
		Types: tm,
	}
}

// internMultiSRetRTTI returns a synthetic LinkOnceODR abi.Type descriptor whose
// GCData bitmap marks every pointer word across a multi-result oversized sret
// return buffer.
func (pl *pkgLowerer) internMultiSRetRTTI(resTypes []goir.Type, offsets []int64, totalSize int64) string {
	ws := pl.tl.wordSize
	maxPtrWord := int64(-1)
	for i, rt := range resTypes {
		if !rt.HasPointers() {
			continue
		}
		goir.VisitPtrWords(rt, offsets[i], ws, func(w int64) {
			if w > maxPtrWord {
				maxPtrWord = w
			}
		})
	}
	if maxPtrWord < 0 {
		return ""
	}
	ptrBytes := (maxPtrWord + 1) * ws
	bitmap := make([]byte, max(((maxPtrWord+1)+7)/8, 1))
	for i, rt := range resTypes {
		if !rt.HasPointers() {
			continue
		}
		goir.VisitPtrWords(rt, offsets[i], ws, func(w int64) {
			if w >= 0 && int(w/8) < len(bitmap) {
				bitmap[w/8] |= 1 << (w % 8)
			}
		})
	}
	h := sha256.New()
	var hdr [24]byte
	binary.LittleEndian.PutUint64(hdr[0:8], uint64(ws))
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(totalSize))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(ptrBytes))
	h.Write(hdr[:])
	h.Write(bitmap)
	sym := "rtti.llgo.sret." + hex.EncodeToString(h.Sum(nil)[:12])
	return pl.internSyntheticGCRTTI(sym, max(totalSize, 1), ptrBytes, bitmap)
}

func (fl *funcLowerer) isSingleBodyResumeTrampoline() bool {
	if !fl.isResumeFn {
		return false
	}
	_, meta, ok := resolveCoroOwnerMeta(fl.pl.pkg, fl.goFn.Sym())
	return ok && meta.IsSingleBody
}

// packStackRanges coalesces >= 2 entry-block always-live (rangeStrong)
// OpStackAlloc StackRanges into a single word-aligned combined OpStackAlloc +
// one content-addressed rtti.llgo.gc.<hash> descriptor on the main lowering
// goroutine prior to concurrent gcshadow.Apply.
func (fl *funcLowerer) packStackRanges() {
	if !fl.pl.opts.GCCaps.NeedsShadowRoots || len(fl.meta.stackRanges) < 2 ||
		len(fl.meta.rootInput.Safepoints) == 0 || len(fl.packRanges) < 2 {
		return
	}
	ws := fl.tl.wordSize
	if ws != 4 && ws != 8 {
		return
	}
	b0 := fl.lirFn.Block(0)
	afterAllocsPos := 0
	slotPos := make(map[ssa.ValueID]int, 16)
	for vi := range b0.NumValues() {
		vid := b0.ValueID(vi)
		op := fl.lirFn.ValOp(vid)
		if op == lir.OpPhi || op == lir.OpParam || op == lir.OpStackAlloc {
			if op == lir.OpStackAlloc {
				slotPos[vid] = vi
			}
			afterAllocsPos = vi + 1
			continue
		}
		break
	}
	if len(slotPos) < 2 {
		return
	}

	// Exclude control slots (ehSlot, deferMaskSlot, dstackAnchorSlot). For
	// fl.hasDefer functions, mutate S_0 in place and leave S_1..S_{k-1} as
	// 0-use 1-byte dead OpStackAllocs (removed by LLVM DCE) so every b0
	// OpStackAlloc keeps its exact 1:1 pre-shadow ValueID across gcshadow.Apply
	// for applyDeferRecoverCallAttrs.
	var excluded map[ssa.ValueID]bool
	markExcluded := func(s ssa.ValueID) {
		if s == ssa.NoValue {
			return
		}
		if excluded == nil {
			excluded = make(map[ssa.ValueID]bool, 4)
		}
		excluded[s] = true
	}
	markExcluded(fl.meta.ehSlot)
	markExcluded(fl.meta.deferMaskSlot)
	markExcluded(fl.dstackAnchorSlot)
	deferLiveSet := make(map[ssa.ValueID]bool, len(fl.meta.deferLiveSlots))
	for _, s := range fl.meta.deferLiveSlots {
		deferLiveSet[s] = true
	}

	slotCount := make(map[ssa.ValueID]int, len(fl.meta.stackRanges))
	for _, sr := range fl.meta.stackRanges {
		slotCount[sr.Slot]++
	}
	candCount := 0
	for _, sr := range fl.meta.stackRanges {
		if _, ok := slotPos[sr.Slot]; !ok || excluded[sr.Slot] || slotCount[sr.Slot] != 1 || sr.Offset != 0 {
			continue
		}
		if _, hasMeta := fl.packRanges[sr.Slot]; hasMeta && sr.Size > 0 && sr.Size == fl.lirFn.ValAuxInt(sr.Slot) {
			candCount++
		}
	}
	if candCount < 2 {
		return
	}

	alwaysStrong, skipZero, precomp := gcshadow.ComputeAlwaysStrongRanges(fl.pl.cgu, fl.lirFn, gcshadow.Input{
		RootInput:     fl.meta.rootInput,
		StackRanges:   fl.meta.stackRanges,
		HasDefer:      fl.meta.hasDefer,
		EHSlot:        fl.meta.ehSlot,
		DeferDrainBlk: fl.meta.deferDrainBlk,
	}, fl.pl.opts.Cache)
	fl.meta.precomputedRanges = precomp
	if len(alwaysStrong) < 2 {
		return
	}

	type packItem struct {
		rangeIdx int
		slot     ssa.ValueID
		meta     packRangeMeta
		align    int64
	}
	var groups [4][]packItem // bit0: noDemand, bit1: skipZero
	for ri, sr := range fl.meta.stackRanges {
		if _, ok := slotPos[sr.Slot]; !ok || excluded[sr.Slot] || slotCount[sr.Slot] != 1 || sr.Offset != 0 {
			continue
		}
		if !alwaysStrong[sr.Slot] || fl.meta.rootInput.GCRoots[sr.Slot] {
			continue
		}
		pm, hasMeta := fl.packRanges[sr.Slot]
		if !hasMeta || sr.Size != pm.size || fl.lirFn.ValAuxInt(sr.Slot) != pm.size {
			continue
		}
		align := max(pm.align, ws)
		if expA := lir.DecodeAlignFlag(fl.lirFn.ValFlags(sr.Slot)); expA > align {
			align = expA
		}
		it := packItem{rangeIdx: ri, slot: sr.Slot, meta: pm, align: align}
		gIdx := 0
		if sr.NoDemand || pm.noDemand {
			gIdx |= 1
		}
		if skipZero[sr.Slot] {
			gIdx |= 2
		}
		groups[gIdx] = append(groups[gIdx], it)
	}

	repl := make(map[ssa.ValueID]ssa.ValueID)
	var deadAllocs []ssa.ValueID
	dropRange := make([]bool, len(fl.meta.stackRanges))
	var newRanges []gcshadow.StackRange
	const maxPackedBytes = 512

	packGroup := func(items []packItem, noDemand, skipZ bool) {
		for start := 0; start < len(items); {
			curOff := int64(0)
			maxAlign := ws
			end := start
			var offs []int64
			for end < len(items) {
				it := items[end]
				off := alignUp(curOff, it.align)
				nextEnd := off + it.meta.size
				if end > start && nextEnd > maxPackedBytes {
					break
				}
				offs = append(offs, off)
				curOff = nextEnd
				if it.align > maxAlign {
					maxAlign = it.align
				}
				end++
			}
			chunk := items[start:end]
			start = end
			if len(chunk) < 2 {
				continue
			}
			totalSz := alignUp(curOff, maxAlign)
			maxPtrWord := int64(-1)
			for i, it := range chunk {
				baseW := offs[i] / ws
				for _, w := range it.meta.ptrWords {
					if pw := baseW + w; pw > maxPtrWord {
						maxPtrWord = pw
					}
				}
			}
			if maxPtrWord < 0 {
				continue
			}
			ptrBytes := (maxPtrWord + 1) * ws
			bitmap := make([]byte, max(((maxPtrWord+1)+7)/8, 1))
			for i, it := range chunk {
				baseW := offs[i] / ws
				for _, w := range it.meta.ptrWords {
					pw := baseW + w
					bitmap[pw>>3] |= 1 << (pw & 7)
				}
			}
			var hdr [24]byte
			binary.LittleEndian.PutUint64(hdr[0:8], uint64(ws))
			binary.LittleEndian.PutUint64(hdr[8:16], uint64(totalSz))
			binary.LittleEndian.PutUint64(hdr[16:24], uint64(ptrBytes))
			h := sha256.New()
			h.Write(hdr[:])
			h.Write(bitmap)
			sym := "rtti.llgo.gc." + hex.EncodeToString(h.Sum(nil)[:12])
			sym = fl.pl.internSyntheticGCRTTI(sym, totalSz, ptrBytes, bitmap)

			var packedSlot ssa.ValueID
			var fpInsertPos int
			if fl.hasDefer {
				packedSlot = chunk[0].slot
				fl.lirFn.MutateValue(packedSlot, lir.OpStackAlloc, fl.tl.ptrT, totalSz, "gc_packed_ranges")
				if maxAlign > ws {
					fl.lirFn.AddValueFlags(packedSlot, lir.EncodeAlignFlag(maxAlign))
				}
				fpInsertPos = afterAllocsPos
				anyDeferLive := false
				for i, it := range chunk {
					dropRange[it.rangeIdx] = true
					if deferLiveSet[it.slot] {
						anyDeferLive = true
					}
					if i == 0 {
						continue
					}
					fp := fl.lirFn.InsertValueAt(0, fpInsertPos, lir.OpFieldPtr, fl.tl.ptrT, offs[i], "", packedSlot)
					fpInsertPos++
					repl[it.slot] = fp
					deadAllocs = append(deadAllocs, it.slot)
				}
				if anyDeferLive && !deferLiveSet[packedSlot] {
					deferLiveSet[packedSlot] = true
					fl.meta.deferLiveSlots = append(fl.meta.deferLiveSlots, packedSlot)
				}
			} else {
				packedSlot = fl.lirFn.InsertValueAt(0, afterAllocsPos, lir.OpStackAlloc, fl.tl.ptrT, totalSz, "gc_packed_ranges")
				if maxAlign > ws {
					fl.lirFn.AddValueFlags(packedSlot, lir.EncodeAlignFlag(maxAlign))
				}
				afterAllocsPos++
				fpInsertPos = afterAllocsPos
				for i, it := range chunk {
					dropRange[it.rangeIdx] = true
					if offs[i] == 0 {
						repl[it.slot] = packedSlot
					} else {
						fp := fl.lirFn.InsertValueAt(0, fpInsertPos, lir.OpFieldPtr, fl.tl.ptrT, offs[i], "", packedSlot)
						fpInsertPos++
						repl[it.slot] = fp
					}
				}
			}
			newRanges = append(newRanges, gcshadow.StackRange{
				Slot:     packedSlot,
				Offset:   0,
				Size:     totalSz,
				RTTISym:  sym,
				NoDemand: noDemand,
				SkipZero: skipZ,
			})
		}
	}

	for gIdx := range groups {
		packGroup(groups[gIdx], gIdx&1 != 0, gIdx&2 != 0)
	}
	if len(repl) == 0 {
		return
	}
	precomp.InvalidateRanges()

	if fl.hasDefer {
		rewriteLIRUsesKeepingDefs(fl.lirFn, repl)
		for _, dead := range deadAllocs {
			fl.lirFn.MutateValue(dead, lir.OpStackAlloc, fl.tl.ptrT, 1, "gc_packed_dead")
		}
	} else {
		fl.lirFn.EliminateValues(repl)
	}
	if len(fl.meta.rootInput.BaseOf) > 0 {
		updated := make(map[ssa.ValueID]ssa.ValueID, len(fl.meta.rootInput.BaseOf))
		for k, v := range fl.meta.rootInput.BaseOf {
			if nk, ok := repl[k]; ok {
				k = nk
			}
			if nv, ok := repl[v]; ok {
				v = nv
			}
			if k != v {
				updated[k] = v
			}
		}
		fl.meta.rootInput.BaseOf = updated
	}
	for spID, kas := range fl.meta.rootInput.KeepAlives {
		for i, ka := range kas {
			if nka, ok := repl[ka]; ok {
				kas[i] = nka
			}
		}
		fl.meta.rootInput.KeepAlives[spID] = kas
	}
	kept := make([]gcshadow.StackRange, 0, len(fl.meta.stackRanges)-len(repl)+len(newRanges))
	for i, sr := range fl.meta.stackRanges {
		if !dropRange[i] {
			kept = append(kept, sr)
		}
	}
	kept = append(kept, newRanges...)
	fl.meta.stackRanges = kept
}

func rewriteLIRUsesKeepingDefs(fn *lir.Func, repl map[ssa.ValueID]ssa.ValueID) {
	var argBuf, ctrlBuf []ssa.ValueID
	var succBuf []ssa.BlockID
	var caseBuf []int64
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			n := fn.NumValueArgs(vid)
			argBuf = argBuf[:0]
			changed := false
			for ai := range n {
				a := fn.ValueArg(vid, ai)
				if na, ok := repl[a]; ok {
					a, changed = na, true
				}
				argBuf = append(argBuf, a)
			}
			if changed {
				fn.SetValueArgs(vid, argBuf...)
			}
		}
		ctrlBuf = ctrlBuf[:0]
		ctrlChanged := false
		for ci := range b.NumControls() {
			c := b.Control(ci)
			if nc, ok := repl[c]; ok {
				c, ctrlChanged = nc, true
			}
			ctrlBuf = append(ctrlBuf, c)
		}
		if ctrlChanged {
			succBuf, caseBuf = succBuf[:0], caseBuf[:0]
			for si := range b.NumSuccs() {
				succBuf = append(succBuf, b.Succ(si))
			}
			for ci := range b.NumSwitchCases() {
				caseBuf = append(caseBuf, b.SwitchCase(ci))
			}
			fn.SetBlock(bid, b.Kind(), ctrlBuf, succBuf, caseBuf...)
		}
	}
	if fn.DebugMeta != nil {
		for i := range fn.DebugMeta.Vars {
			if nid, ok := repl[fn.DebugMeta.Vars[i].ValueID]; ok {
				fn.DebugMeta.Vars[i].ValueID = nid
			}
		}
		for i := range fn.DebugMeta.InlSites {
			if nid, ok := repl[fn.DebugMeta.InlSites[i].CallVal]; ok {
				fn.DebugMeta.InlSites[i].CallVal = nid
			}
		}
	}
}
