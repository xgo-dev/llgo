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
	fl.registerSizedStackRangeOpts(slot, offset, goT.Size(), sym, goT.IsNotInHeap())
}

func (fl *funcLowerer) registerRawStackRange(slot ssa.ValueID, offset int64, rttiSym string) {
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
