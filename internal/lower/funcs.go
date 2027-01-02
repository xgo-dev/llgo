package lower

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isGenericInstSym(sym string) bool {
	i := strings.IndexByte(sym, '[')
	return i >= 0 && strings.IndexByte(sym[i+1:], ']') >= 0
}

type pkgLowerer struct {
	pkg                                       *goir.Package
	cgu                                       *lir.CGU
	facts                                     *ipa.ProgramFacts
	opts                                      Options
	tl                                        *typeLowerer
	seenGlobals, seenFuncs, cCallbackWrappers map[string]bool
	cCallbackTargets                          map[string]bool
	strLitSyms, constBoxSyms                  map[string]string
	funcValSyms                               map[string]string
	trampolineSyms                            map[string]string
	pendingTrampolines                        []pendingCCallbackTrampoline
	srcFileMap                                map[uint32]uint32
	debugTypeMap                              map[goir.TypeID]lir.DebugTypeID
	synthDebugTypes                           map[string]lir.DebugTypeID
	mayRecover                                map[string]bool
	cfenceSiteCount                           int
	needEnsureCoroFrame                       bool
	coroDescs                                 *coroDescTable
}

func newPkgLowerer(pkg *goir.Package, cgu *lir.CGU, facts *ipa.ProgramFacts, opts Options, tl *typeLowerer) *pkgLowerer {
	sg := make(map[string]bool, len(cgu.Globals)+16)
	for i := range cgu.Globals {
		sg[cgu.Globals[i].Sym] = true
	}
	sf := make(map[string]bool, len(cgu.Funcs)+pkg.NumFuncs())
	for _, f := range cgu.Funcs {
		sf[f.Spec.Sym] = true
	}
	return &pkgLowerer{
		pkg:               pkg,
		cgu:               cgu,
		facts:             facts,
		opts:              opts,
		tl:                tl,
		seenGlobals:       sg,
		seenFuncs:         sf,
		cCallbackWrappers: make(map[string]bool),
		cCallbackTargets:  collectCCallbackTargets(pkg),
		strLitSyms:        make(map[string]string),
		funcValSyms:       make(map[string]string),
		trampolineSyms:    make(map[string]string),
		srcFileMap:        make(map[uint32]uint32),
		debugTypeMap:      make(map[goir.TypeID]lir.DebugTypeID),
		synthDebugTypes:   make(map[string]lir.DebugTypeID),
	}
}

func (pl *pkgLowerer) internFuncVal(fnSym string) string {
	if sym, ok := pl.funcValSyms[fnSym]; ok {
		return sym
	}
	sym := fnSym + "$fval"
	if !pl.seenGlobals[sym] {
		pl.seenGlobals[sym] = true
		pl.cgu.Globals = append(pl.cgu.Globals, staticdata.NewFuncValGlobal(sym, fnSym, pl.tl.goPtrMemT, pl.tl.wordSize))
	}
	pl.funcValSyms[fnSym] = sym
	return sym
}

// internStackMapHdrRTTI emits a LinkOnceODR abi.Type descriptor for a
// stack-allocated Go 1.24+ internal/runtime/maps.Map header whose GCData
// bitmap marks strictly the single dirPtr word (word 2 on 64-bit, word 3 on
// 32-bit) so ShadowFrame.Ranges keeps the map backing directory/group live
// without scanning non-pointer integer header fields.
func (pl *pkgLowerer) internStackMapHdrRTTI() string {
	const sym = "rtti.llgo.stackmap_hdr"
	if pl.seenGlobals[sym] {
		return sym
	}
	ws := pl.tl.wordSize
	const gcSym = "rtti.llgo.stackmap_hdr.gcdata"
	var maskByte byte
	var hdrSize, ptrBytes, abiSize, gcDataOff int64
	if ws == 8 {
		hdrSize, ptrBytes, abiSize, gcDataOff = 48, 24, 48, 32
		maskByte = 0x04 // maps.Map.dirPtr at byte offset 16 (word 2)
	} else {
		hdrSize, ptrBytes, abiSize, gcDataOff = 32, 16, 32, 20
		maskByte = 0x08 // maps.Map.dirPtr at byte offset 12 (word 3)
	}
	if !pl.seenGlobals[gcSym] {
		pl.seenGlobals[gcSym] = true
		pl.cgu.Globals = append(pl.cgu.Globals, lir.Global{
			Sym:     gcSym,
			TypeID:  pl.cgu.AddArrayType(pl.tl.i8T, 1),
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   1,
			Data:    []byte{maskByte},
		})
	}
	data := make([]byte, abiSize)
	if ws == 8 {
		binary.LittleEndian.PutUint64(data[0:8], uint64(hdrSize))
		binary.LittleEndian.PutUint64(data[8:16], uint64(ptrBytes))
		data[21] = 8
		data[22] = 8
		data[23] = 25 // abi.Struct
	} else {
		binary.LittleEndian.PutUint32(data[0:4], uint32(hdrSize))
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

func (pl *pkgLowerer) addGlobal(g lir.Global) string {
	base := g.Sym
	sym := base
	for suffix := 1; pl.seenGlobals[sym]; suffix++ {
		sym = base + "$" + strconv.Itoa(suffix)
	}
	g.Sym = sym
	pl.seenGlobals[sym] = true
	pl.cgu.Globals = append(pl.cgu.Globals, g)
	return sym
}

func (pl *pkgLowerer) internStringLit(s string) string {
	if sym, ok := pl.strLitSyms[s]; ok {
		return sym
	}
	sym := pl.addGlobal(lir.Global{
		Sym:     pl.pkg.PkgPath() + ".$str." + strconv.Itoa(len(pl.strLitSyms)),
		TypeID:  pl.cgu.AddArrayType(pl.tl.i8T, int64(len(s))),
		Linkage: lir.LinkPrivate,
		Vis:     lir.VisHidden,
		Const:   true,
		Align:   1,
		Data:    []byte(s),
	})
	pl.strLitSyms[s] = sym
	return sym
}

// funcLowerMeta carries Go-semantic GC root and TLS metadata from Stage 6.2/6.3
// into Stage 6.4 (gc_shadow.go) without coupling internal/liveness to goir.
type funcLowerMeta struct {
	rootInput                                                liveness.RootInput
	rootType                                                 map[ssa.ValueID]goir.TypeID
	noSafepointCalls                                         map[ssa.ValueID]bool
	safepointHoldBlocks                                      map[ssa.ValueID][]ssa.BlockID
	noEdgeSyncBlocks                                         map[ssa.BlockID]bool
	tlsCalls                                                 []ssa.ValueID
	stackRanges                                              []gcshadow.StackRange
	hasDefer, hasEHWrap, noInlineCalls, usedImplicitNilCheck bool
	ehSlot, deferDrainExPhi, deferMaskSlot                   ssa.ValueID
	deferDrainBlk                                            ssa.BlockID
	deferLiveSlots                                           []ssa.ValueID
	precomputedRanges                                        *gcshadow.PrecomputedRangeAnalysis
}

type deferEntry struct {
	bit                uint
	sym                string
	argTypes, resTypes []goir.Type
	argSlots           []ssa.ValueID
	sretSlot           ssa.ValueID
}

type pendingPhi struct {
	goirPhi goir.Value
	lirPhi  ssa.ValueID
	toGB    ssa.BlockID
}

type mapOpSlots struct {
	stackMap      ssa.ValueID
	stackGroupOff int64
	stackMapSize  int64
	key           ssa.ValueID
	agg           ssa.ValueID
	iter          ssa.ValueID
	iterKey       ssa.ValueID
	iterVal       ssa.ValueID
}

type funcLowerer struct {
	pl          *pkgLowerer
	tl          *typeLowerer
	goFn        goir.Func
	lirFn       *lir.Func
	lsig        loweredSig
	meta        *funcLowerMeta
	forceGoBody bool // true when lowering <sym>$go body of a native-exported func
	firstErr    error

	// Block & value mapping
	entryBlk      []ssa.BlockID
	exitBlk       []ssa.BlockID // Lazy per-GoIR-block exit LIR block (full debug only)
	lirPredOrder  [][]int       // lirPredOrder[toGB][p] = GoIR pred index in toGB.preds
	curBlk        ssa.BlockID
	valMap        map[ssa.ValueID]ssa.ValueID
	goValFirstLIR []ssa.ValueID // Lazy per-GoIR-value first emitted LIR ValueID (full debug only)
	goValLastLIR  []ssa.ValueID // Lazy per-GoIR-value last emitted LIR ValueID (full debug only)
	tupleResults  map[ssa.ValueID][]ssa.ValueID
	sretParam     ssa.ValueID // Single ParamSRet at physical param index 0 (when lsig.hasSRet)
	pendingPhis   []pendingPhi
	stackAllocSet map[ssa.ValueID]bool // Known non-escaping local OpStackAlloc addresses
	noWBSet       map[ssa.ValueID]bool // Known non-Go-heap addresses (stack, TLS, cframe, $resume retOut)

	// Stage 5 coroutine lowering provenance (proven unmanaged pointers / transient retSlots).
	isResumeFn            bool
	isResumeUnwindFn      bool
	resumeTLSGoParam      ssa.ValueID
	resumeFrmGoParam      ssa.ValueID
	resumeFrameLIR        ssa.ValueID
	resumeRetOutLIR       ssa.ValueID
	singleBodyFrameGo     ssa.ValueID
	singleBodyFrameLIR    ssa.ValueID
	singleBodyResPtrSlots []ssa.ValueID
	transientRetSlots     map[ssa.ValueID]bool

	// Pre-allocated b0 slots keyed by GoIR ValueID
	preAllocSlot                     map[ssa.ValueID]ssa.ValueID
	preSRetSlot                      map[ssa.ValueID]ssa.ValueID
	preBoxSlot                       map[ssa.ValueID]ssa.ValueID
	preWordSlot                      map[ssa.ValueID]ssa.ValueID
	preMapSlots                      map[ssa.ValueID]mapOpSlots
	preChanSlot                      map[ssa.ValueID]ssa.ValueID
	preCmpSlot                       map[ssa.ValueID][2]ssa.ValueID
	fusedMakeSlice                   map[ssa.ValueID]bool
	fusedAppendMake                  map[ssa.ValueID]ssa.ValueID
	nextGoWrap                       int
	itabCacheSeq                     int
	blockTLS                         map[ssa.BlockID]ssa.ValueID
	uintptrBaseOf                    map[ssa.ValueID]ssa.ValueID // uintptr SSA value -> originating Go pointer LIR value
	slicePtrCache                    map[ssa.ValueID]ssa.ValueID // slice LIR value -> canonical dominating data-ptr OpSelectN
	goUseCounts                      []int                       // Lazy per-value use counts for single-use FMA contraction
	goNoInBounds                     []bool                      // GoIR values whose derived GEPs must omit LLVM inbounds
	coldBlocks                       []bool                      // Reachable GoIR blocks terminating strictly in panic/trap/unreachable
	inColdBlock                      bool                        // True while lowering a block in coldBlocks
	curGoBlk                         ssa.BlockID
	goLoopInfo                       goir.LoopInfo // Strongly-held per-function read-only loop handle for WB guard outlining
	goLoopInfoReady                  bool
	constGlobals                     map[string]bool // Package Const globals for static non-heap WB elision
	packRanges                       map[ssa.ValueID]packRangeMeta
	freshSkipWB, freshPostOnlyWB     map[ssa.ValueID]bool         // OpStore IDs skipping WB or using post-only Dijkstra WB
	freshRangePre, freshRangeFlush   map[ssa.ValueID]freshRangeWB // OpStore IDs emitting coalesced pre/post range WBs
	elidedNilCheck, implicitNilGuard map[ssa.ValueID]bool         // Dominator-proved and HW-guarded nil checks/calls

	// Defer / EH state
	hasDefer             bool
	hasBlockingC         bool
	defers               []deferEntry
	deferByGoIRVal       map[ssa.ValueID]int
	deferMask            ssa.ValueID
	ehSlot               ssa.ValueID
	ehWrapTok            ssa.ValueID
	exRootSlot           ssa.ValueID
	sharedDeferLPad      ssa.BlockID
	unwindDrainBlk       ssa.BlockID
	unwindDrainExIn      []ssa.ValueID
	deferRetSlots        []ssa.ValueID        // Entry-block return slots preserved across recover()
	entryDomBlks         map[ssa.BlockID]bool // Non-unwinding hammock merges dominating entry exit/LPad
	deferRetFromRet      bool                 // True once recorded from a reachable BlockRet after OpDeferRun
	ownsDStackFrame      bool                 // True when fn pushes or resumes an owned Per-G LIFO dstack frame
	dstackFrameAnchorOff int64                // CoroFrameMeta.DStackAnchorOffset for single-body/$resume reload
	dstackAnchorSlot     ssa.ValueID          // Entry-block OpStackAlloc holding current owned *dstackFrame
}

func applyGoFuncPolicyAttrs(spec *lir.FuncSpec, fn goir.Func) {
	if fn.IsNoInline() {
		spec.Attr |= lir.AttrNoInline
	}
	if fn.IsDefined() && rtcontract.HasAttr(fn.Sym(), rtcontract.AttrNeedsUnwindTable) {
		spec.Attr |= lir.AttrNoTailCalls
	}
	if fn.IsNoRace() {
		spec.Attr |= lir.AttrNoRace
	}
}

func (pl *pkgLowerer) lowerFunc(fn goir.Func) (int, *funcLowerMeta, error) {
	if pl.seenFuncs[fn.Sym()] {
		return -1, nil, nil
	}

	esc := pl.funcEscape(fn.Sym())
	noWrapNative := fn.IsWeak() && (pl.opts.Target.IsFreestanding() || !pl.opts.GCCaps.NeedsShadowRoots || pl.pkg.PkgPath() == "runtime")
	if fn.IsDefined() && fn.Sig().IsNativeFunc() && !noWrapNative {
		return pl.lowerNativeDefinedFunc(fn, esc)
	}
	lsig, err := pl.tl.lowerFuncSig(fn.Sig(), esc, pl.opts.CallConv)
	if err != nil {
		return -1, nil, fmt.Errorf("lower %s sig: %w", fn.Sym(), err)
	}

	vis := lir.VisDefault
	if pl.opts.HideInternalSymbols && fn.IsDefined() && !fn.IsExported() && fn.WasmExportName() == "" &&
		fn.Sym() != "main" && fn.Sym() != "main.main" {
		vis = lir.VisHidden
	}
	spec := lir.FuncSpec{
		Sym:     fn.Sym(),
		Sig:     lsig.sig,
		Linkage: lir.LinkExternal,
		Vis:     vis,
		Attr:    funcFPAttr(pl.pkg.PkgPath(), fn),
		Platform: lir.PlatformAttr{
			TargetFeatures: fn.TargetFeatures(),
		},
	}
	if fn.IsDecl() {
		if attr, ok := runtimeDeclAttrs(fn.Sym(), pl.opts.Target); ok {
			spec.Attr = attr
		}
	} else if rtcontract.HasAttr(fn.Sym(), rtcontract.AttrReadOnly) {
		spec.Attr |= lir.AttrReadOnly | lir.AttrNoUnwind
	}
	applyGoFuncPolicyAttrs(&spec, fn)
	if fn.IsWrapper() {
		spec.Attr |= lir.AttrWrapper
	}
	if attr := hugeLoopFreeOptAttr(pl.pkg, fn); attr != 0 {
		spec.Attr |= attr
	}
	if fn.IsDefined() && isStartupFuncSym(pl.pkg.PkgPath(), fn.Sym()) {
		spec.Section = lir.SectionAttr{Kind: 1}
	}
	if fn.IsDefined() && !fn.IsExported() && (fn.IsLinkOnce() || isGenericInstSym(fn.Sym())) {
		// Use LinkWeakODR (weak_odr) rather than LinkOnceODR so LLVM -O2 GlobalDCE
		// cannot discard a generic instantiation that Stage 4 cross-package inlining
		// causes a downstream package to reference, while still deduplicating across TUs.
		spec.Linkage = lir.LinkWeakODR
	} else if canUsePkgInternalLinkage(pl.pkg, pl.facts, pl.opts, fn, &spec) {
		spec.Linkage = lir.LinkInternal
	}
	applyResumeFuncAttrs(pl.pkg, fn, &spec, pl.opts.OptimizeSize)
	applyRecoverDeferFuncAttrs(fn, &spec, pl.mayRecover)
	pl.applyWasmFuncSpec(&spec, fn)
	applyEmbeddedFuncSpec(&spec, fn, pl.opts.Target)

	lirFn := pl.cgu.AddFunc(spec)
	pl.seenFuncs[fn.Sym()] = true
	fnIdx := len(pl.cgu.Funcs) - 1

	if fn.IsDecl() {
		if pl.isGoJSSPImport(fn) {
			pl.synthesizeGoJSImportBridge(lirFn, fn, lsig)
		} else {
			pl.synthesizeArchSIMDDecl(lirFn, fn, lsig)
		}
		return fnIdx, nil, nil
	}
	lirFn.Reserve(fn.NumBlocks(), fn.NumValues()*2+8, fn.NumValues()*3+16)

	meta := newFuncLowerMeta()
	fl := pl.newFuncLowerer(fn, lirFn, lsig, meta)
	if err := fl.run(); err != nil {
		return -1, nil, fmt.Errorf("lower %s: %w", fn.Sym(), err)
	}
	return fnIdx, meta, nil
}

func (fl *funcLowerer) run() error {
	// Pre-create entry LIR blocks for every GoIR block so forward branch targets exist.
	for bi := range fl.goFn.NumBlocks() {
		fl.entryBlk[bi] = fl.lirFn.AddBlock()
	}
	b0 := fl.entryBlk[0]

	// Compute RPO and cold panic/trap blocks once for entry-slot scanning and lowering.
	rpo := fl.goFn.DomTreeWithCache(fl.pl.opts.Cache).RPO()
	fl.coldBlocks = goir.ColdPanicBlocks(fl.goFn, goir.ConstReachableBlocks(fl.goFn))

	// 1. Emit ParamSRet at physical index 0 (if present), followed by GoIR OpParams.
	if fl.lsig.hasSRet {
		fl.sretParam = fl.lirFn.AddValue(b0, lir.OpParam, fl.tl.ptrT, 0, "sret")
	}
	gb0 := fl.goFn.BlockAt(0)
	fl.isResumeFn = isCoroResumeFunc(fl.pl.pkg, fl.goFn)
	fl.isResumeUnwindFn = isCoroResumeUnwindFunc(fl.pl.pkg, fl.goFn)
	if !fl.isResumeFn && !fl.isResumeUnwindFn {
		fl.singleBodyFrameGo = detectSingleBodyFrameLoadGo(fl.pl.pkg, fl.goFn)
	}
	for vi := range gb0.NumValues() {
		v := gb0.Value(vi)
		if v.Op() != goir.OpParam {
			continue
		}
		goIdx := int(v.AuxInt())
		physIdx := goIdx + fl.lsig.paramOffset
		physT := fl.lsig.sig.Params[physIdx].TypeID
		lid := fl.lirFn.AddValue(b0, lir.OpParam, physT, int64(physIdx), fmt.Sprintf("p%d", goIdx))
		fl.setValDebug(lid, v)
		fl.valMap[v.ID()] = lid
		isUnmanagedResumeParam := (fl.isResumeFn && goIdx <= 2) || (fl.isResumeUnwindFn && goIdx <= 1)
		if isUnmanagedResumeParam {
			// $resume(tls, frame, retOut) and $resumeUnwind(tls, frame, st):
			// TLS, unmanaged cframes, and stack retOut never point into the Go GC heap
			// (verified in verify/lean/CoroRootChain.lean: unmanaged_ptrs_irrelevant_to_gc_mark).
			fl.noWBSet[lid] = true
			if goIdx == 0 {
				fl.resumeTLSGoParam = v.ID()
			} else if goIdx == 1 {
				fl.resumeFrmGoParam, fl.resumeFrameLIR = v.ID(), lid
			} else if fl.isResumeFn && goIdx == 2 {
				fl.resumeRetOutLIR = lid
			}
		}
		if !isUnmanagedResumeParam && v.Type().HasPointers() && !isLargeAggregate(v.Type()) && (fl.forceGoBody || !fl.goFn.Sig().IsNativeFunc()) {
			fl.registerGCRoot(lid, v.TypeID())
		}
	}

	// 2. Detect append(s, make([]T, n)...) fusions, alloc entry slots/defers/dstack, elide nil checks.
	fl.scanFusedAppendMakes(rpo)
	if err := fl.scanAndAllocEntrySlots(b0, rpo); err != nil {
		return err
	}
	// Single-body $sb$resume trampolines skip initDStackEntry; their owner frame
	// anchor is restored via restoreSingleBodyDStackAnchor.
	if !fl.isSingleBodyResumeTrampoline() {
		fl.initDStackEntry(b0, rpo)
	}
	fl.elidedNilCheck, fl.implicitNilGuard = fl.computeElidedNilChecks(rpo)

	// Initialize defer bitmask to 0 in b0 if the function uses defers.
	if fl.hasDefer {
		zero64 := fl.lirFn.AddValue(b0, lir.OpConstInt, fl.tl.i64T, 0, "")
		_ = fl.lirFn.AddValue(b0, lir.OpStore, fl.tl.voidT, fl.tl.i64Align, "", fl.deferMask, zero64)
	}
	fl.emitEHWrapEnter(b0)

	// 3. Lower reachable blocks in reverse postorder (RPO) so every dominating
	// definition lowers into fl.valMap before any dominated use.
	var visited []bool
	if len(rpo) < fl.goFn.NumBlocks() {
		visited = make([]bool, fl.goFn.NumBlocks())
	}
	for _, bid := range rpo {
		bi := int(bid)
		if visited != nil {
			visited[bi] = true
		}
		gb := fl.goFn.BlockAt(bi)
		fl.curGoBlk = bid
		fl.curBlk = fl.entryBlk[bi]
		fl.inColdBlock = bi < len(fl.coldBlocks) && fl.coldBlocks[bi]
		fl.planBlockFreshAllocWBs(bid, gb)
		fl.restoreSingleBodyDStackAnchor(bid)
		fl.emitReflectEntryHook(bi, gb)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			beforeVals := fl.lirFn.NumValues()
			if err := fl.lowerValueChecked(v); err != nil {
				return err
			}
			if fl.inColdBlock {
				fl.markColdCallsFrom(beforeVals)
			}
			fl.recordLoweredValueSpan(v, beforeVals)
			fl.stampLoweredLoc(beforeVals, v)
			fl.postLowerValue(gb, vi, v, beforeVals)
			// Derive GC safepoints from the canonical goir.IsLocalSafepointValue
			// classifier so Stage 6 lowering cannot silently drift out of sync.
			if goir.IsLocalSafepointValue(v) {
				fl.ensureLocalSafepointsMarked(beforeVals)
			}
		}
		fl.recordBlockExit(bid)
		if err := fl.lowerTerminator(gb); err != nil {
			return err
		}
		fl.setBlockDebug(gb)
	}
	if visited != nil {
		for bi := range fl.goFn.NumBlocks() {
			if !visited[bi] {
				fl.lirFn.SetBlock(fl.entryBlk[bi], lir.BlockUnreachable, nil, nil)
			}
		}
	}

	// 4. Emit shared defer unwind-drain block if any invoke routed unwinds to it.
	if fl.hasDefer && len(fl.unwindDrainExIn) > 0 {
		if err := fl.finalizeDeferUnwindDrain(); err != nil {
			return err
		}
	}

	// 5. Wire all OpPhi operands in exact LIR predecessor order.
	for _, pp := range fl.pendingPhis {
		order := fl.lirPredOrder[pp.toGB]
		args := make([]ssa.ValueID, len(order))
		for p, goirPredIdx := range order {
			args[p] = fl.getVal(pp.goirPhi.ArgID(goirPredIdx))
		}
		fl.lirFn.SetValueArgs(pp.lirPhi, args...)
	}
	fl.emitEHWrapLeaves()
	fl.populateFuncDebugMeta()
	fl.packStackRanges()
	return nil
}

func (fl *funcLowerer) allocElemType(v goir.Value) goir.Type {
	if aux := v.AuxType(); aux != 0 {
		return fl.pl.pkg.Type(aux)
	}
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) > 0 && resTypes[0].Kind() == goir.TypePointer {
		return resTypes[0].Elem()
	}
	return fl.pl.pkg.Type(fl.pl.pkg.MemType())
}

// dataResultTypes extracts the semantic non-memory result Go types of v.
func (fl *funcLowerer) dataResultTypes(v goir.Value) []goir.Type {
	t := v.Type()
	if t.IsMemory() || t.Kind() == goir.TypeVoid {
		return nil
	}
	if t.IsTuple() {
		n := t.NumTupleElems()
		out := make([]goir.Type, 0, n)
		for i := range n {
			et := t.TupleElem(i)
			if !et.IsMemory() {
				out = append(out, et)
			}
		}
		return out
	}
	return []goir.Type{t}
}

func (fl *funcLowerer) registerGCRoot(lirVal ssa.ValueID, goTID goir.TypeID) {
	if lirVal == ssa.NoValue || fl.stackAllocSet[lirVal] {
		return
	}
	gt := fl.pl.pkg.Type(goTID)
	if !gt.Valid() || !gt.HasPointers() || isLargeAggregate(gt) {
		return
	}
	fl.meta.rootInput.GCRoots[lirVal] = true
	fl.meta.rootType[lirVal] = goTID
}

func (fl *funcLowerer) registerBaseOf(derived, base ssa.ValueID) {
	if derived == ssa.NoValue || base == ssa.NoValue || derived == base {
		return
	}
	fl.meta.rootInput.BaseOf[derived] = base
}

func (fl *funcLowerer) markSafepoint(callID ssa.ValueID, keepAlives []ssa.ValueID) {
	fl.meta.rootInput.Safepoints[callID] = true
	if len(keepAlives) > 0 {
		fl.meta.rootInput.KeepAlives[callID] = append(fl.meta.rootInput.KeepAlives[callID], keepAlives...)
	}
	// Runtime helpers are //go:nosplit (no shadow frame of their own) yet many
	// allocate via gcAllocObject (which can trigger GC) while reading pointer
	// arguments passed by the caller (e.g. growslice, concatstrings, selectgo,
	// slicebytetostring, stringtoslicebyte, convT, mapassign, newproc). Keep
	// every GC-traceable argument rooted in the caller's shadow stack across
	// runtime.* safepoint calls so dead-after-call inputs cannot be swept.
	if fl.lirFn.ValOp(callID) == lir.OpCall && strings.HasPrefix(fl.lirFn.ValAuxSym(callID), "runtime.") {
		for ai := range fl.lirFn.NumValueArgs(callID) {
			arg := fl.lirFn.ValueArg(callID, ai)
			var ka ssa.ValueID
			if fl.meta.rootInput.GCRoots[arg] {
				ka = arg
			} else if _, hasBase := fl.meta.rootInput.BaseOf[arg]; hasBase {
				ka = arg
			} else if basePtr, ok := fl.uintptrBaseOf[arg]; ok {
				ka = basePtr
			}
			if ka != ssa.NoValue {
				fl.meta.rootInput.KeepAlives[callID] = append(fl.meta.rootInput.KeepAlives[callID], ka)
			}
		}
	}
}

func (fl *funcLowerer) ensureLocalSafepointsMarked(fromVal int) {
	for id := ssa.ValueID(fromVal); int(id) < fl.lirFn.NumValues(); id++ {
		if fl.meta.rootInput.Safepoints[id] || fl.meta.noSafepointCalls[id] {
			continue
		}
		op := fl.lirFn.ValOp(id)
		if op != lir.OpCall && op != lir.OpCallIndirect {
			continue
		}
		if op == lir.OpCall {
			switch fl.lirFn.ValAuxSym(id) {
			case "runtime.tlsPtr", "runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange",
				"runtime.mapaccess1_faststr", "runtime.mapaccess2_faststr",
				"runtime.mapaccess1_fast64", "runtime.mapaccess2_fast64",
				"runtime.mapaccess1_fast32", "runtime.mapaccess2_fast32":
				continue
			}
		}
		fl.markSafepoint(id, nil)
	}
}

func (fl *funcLowerer) emitTLSLoad(blk ssa.BlockID) ssa.ValueID {
	if id, ok := fl.blockTLS[blk]; ok {
		return id
	}
	id := fl.lirFn.AddValue(blk, lir.OpCall, fl.tl.ptrT, 0, "runtime.tlsPtr")
	fl.lirFn.AddValueFlags(id, lir.FlagNoUnwind)
	fl.noWBSet[id] = true
	fl.blockTLS[blk] = id
	fl.meta.tlsCalls = append(fl.meta.tlsCalls, id)
	return id
}

func (fl *funcLowerer) getVal(goID ssa.ValueID) ssa.ValueID {
	id, ok := fl.valMap[goID]
	if !ok {
		panic(fmt.Sprintf("lower %s: unmapped goir value %s", fl.goFn.Sym(), goID))
	}
	return id
}

func (fl *funcLowerer) bindSingleOrTuple(v goir.Value, lirVal ssa.ValueID) {
	if v.Type().IsTuple() {
		fl.tupleResults[v.ID()] = []ssa.ValueID{lirVal}
	} else {
		fl.valMap[v.ID()] = lirVal
	}
}

func (fl *funcLowerer) resolveArgs(v goir.Value) []ssa.ValueID {
	out := make([]ssa.ValueID, v.NumArgs())
	for i := range out {
		out[i] = fl.getVal(v.ArgID(i))
	}
	return out
}

func (fl *funcLowerer) recordOutgoingEdges(gb goir.Block) []ssa.BlockID {
	succs := make([]ssa.BlockID, gb.NumSuccs())
	for i := range gb.NumSuccs() {
		se := gb.SuccEdge(i)
		succs[i] = fl.entryBlk[se.Block()]
		fl.lirPredOrder[se.Block()] = append(fl.lirPredOrder[se.Block()], se.Index())
	}
	return succs
}

func (fl *funcLowerer) lowerTerminator(gb goir.Block) error {
	switch gb.Kind() {
	case goir.BlockPlain:
		succs := fl.recordOutgoingEdges(gb)
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockPlain, nil, succs)

	case goir.BlockIf:
		cond := fl.lowerColdBlockIfCond(gb, fl.getVal(gb.Control(0)))
		succs := fl.recordOutgoingEdges(gb)
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{cond}, succs)

	case goir.BlockSwitch:
		tag := fl.getVal(gb.Control(0))
		succs := fl.recordOutgoingEdges(gb)
		cases := make([]int64, gb.NumSwitchCases())
		for i := range cases {
			cases[i] = gb.SwitchCase(i)
		}
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockSwitch, []ssa.ValueID{tag}, succs, cases...)

	case goir.BlockRet:
		if fl.hasDefer {
			fl.recordDeferRetSlots(gb)
		}
		if fl.lsig.hasSRet {
			for i := range gb.NumControls() {
				rv := fl.getVal(gb.Control(i))
				rt := fl.goFn.Sig().Result(i)
				if rt.Size() == 0 {
					continue
				}
				dst := fl.sretParam
				if off := fl.lsig.sretResultOffset[i]; off > 0 {
					dst = fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, off, "", fl.sretParam)
				}
				if isLargeAggregate(rt) {
					sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, rt.Size(), "")
					_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(rt.Align(), 1), "", dst, rv, sz)
				} else {
					_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(rt.Align(), 1), "", dst, rv)
				}
			}
			fl.lirFn.SetBlock(fl.curBlk, lir.BlockRet, nil, nil)
		} else {
			scalarRets := make([]ssa.ValueID, gb.NumControls())
			for i := range gb.NumControls() {
				scalarRets[i] = fl.getVal(gb.Control(i))
			}
			fl.lirFn.SetBlock(fl.curBlk, lir.BlockRet, scalarRets, nil)
		}

	case goir.BlockExit:
		fl.lowerBlockExit(gb)

	case goir.BlockUnreachable:
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockUnreachable, nil, nil)

	default:
		return fmt.Errorf("unsupported goir.BlockKind %s in %s", gb.Kind(), gb)
	}
	return nil
}
