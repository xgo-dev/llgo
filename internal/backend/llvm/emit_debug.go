package llvm

import (
	"fmt"
	"strconv"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
)

type dbgAlloca struct {
	name  string
	tyStr string
	align int64
}

type paramHome struct {
	slot          string // authoritative home pointer (%cabi.parg.N, %dbg.p.N, or %pK)
	storeVal      string // incoming LLVM param register to store into slot ("" if already stored by CABI or byval)
	storeTy       string // LLVM type of storeVal
	tyStr         string // LLVM value type to load at body use sites
	align         int64
	isIndirectPtr bool // true when slot holds ptr to actual aggregate (PassIndirect)
	needsReload   bool // true when body uses must reload from slot at -O0
	exprStr       string
}

type localHome struct {
	slot  string
	tyStr string
	align int64
}

type funcDebugState struct {
	sp                *lir.DebugSubprogram
	spID              int
	fileID            int
	line0LocID        int
	declLocID         int
	inlScopeIDs       []int // 0-based into sp.InlSites -> distinct !DISubprogram
	inlFileIDs        []int // 0-based into sp.InlSites -> !DIFile of inlined subprogram
	inlCallLocIDs     []int // 0-based into sp.InlSites -> !DILocation for call site
	scopeMD           []int // 0 => spID, 1..N => !DILexicalBlock
	scopeFileID       []int // 0 => fileID, 1..N => !DIFile
	scopeLine0Loc     []int // 0 => line0LocID, 1..N => !DILocation(line: 0, scope: !scopeMD[s])
	varMD             []int // 0-based into sp.Vars -> !DILocalVariable
	varsByVal         map[int][]int
	paramHomes        map[int]*paramHome // OpParam ValueID -> authoritative -O0 home
	localHomes        map[int]*localHome // non-param ValueID -> -O0 stack home for dbg.declare
	varHomes          []*localHome       // 0-based into sp.Vars -> per-var -O0 home for vars with Updates
	addrHomes         map[int]string     // non-hoisted DebugLocAddr ValueID -> -O0 ptr home for DW_OP_deref
	skipCABIParamLoad map[int]bool       // LIR param idx -> skip eager %cabi.param.<idx> prologue load
	dbgAllocas        []dbgAlloca
	phiParamReloads   map[int][]int     // pred block idx -> sorted homed OpParam ValueIDs
	phiReloadName     map[uint64]string // (pred<<32)|paramID -> reloaded SSA name
	updatesBefore     map[int][]anchoredDebugUpdate
	updatesAfter      map[int][]anchoredDebugUpdate
	updatesBlockEnd   map[int][]anchoredDebugUpdate
	invokeAfter       map[int][]anchoredDebugUpdate
}

func funcHasValidLoc(fn *lir.Func) bool {
	if fn == nil {
		return false
	}
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		if fn.BlockTermLoc(bid).IsValid() {
			return true
		}
		for vi := range fn.BlockNumValues(bid) {
			if fn.ValLoc(fn.BlockValueID(bid, vi)).IsValid() {
				return true
			}
		}
	}
	return false
}

func (e *emitter) funcDebugSubprogram(fn *lir.Func) *lir.DebugSubprogram {
	if e.dbg == nil || fn == nil || fn.NumBlocks() == 0 {
		return nil
	}
	sp, ok := e.dbg.subprogramBySym[fn.Spec.Sym]
	if !ok || !sp.IsDefined || sp.IsArtificial {
		return nil
	}
	if e.lineTableOnly && isNonStackRuntimeGlueSym(fn.Spec.Sym) &&
		sp.Line == 0 && !sp.Loc.IsValid() && len(sp.InlSites) == 0 {
		return nil
	}
	if !e.lineTableOnly && sp.Line == 0 && !sp.Loc.IsValid() && len(sp.Vars) == 0 && len(sp.InlSites) == 0 && !funcHasValidLoc(fn) {
		return nil
	}
	return sp
}

func (e *emitter) prepareFuncDebug(fs *funcState) error {
	sp := e.funcDebugSubprogram(fs.fn)
	if sp == nil {
		return nil
	}

	ds := e.dbg
	fileID := ds.mdFileForIdx(sp.Loc.FileIdx)
	line := sp.Line
	if line == 0 {
		line = sp.Loc.Line
	}
	var subTypeID int
	if e.lineTableOnly {
		subTypeID = ds.addMD("!DISubroutineType(types: !{})")
	} else {
		subTypeID = e.mdSubroutineType(sp, fs.fn)
	}

	spFlags := "DISPFlagDefinition"
	if isLocalLinkage(fs.fn.Spec.Linkage) {
		spFlags = "DISPFlagLocalToUnit | " + spFlags
	}
	if e.opts.OptLevel != backend.OptO0 {
		spFlags += " | DISPFlagOptimized"
	}

	dispName := sp.Name
	if dispName == "" {
		dispName = sp.Sym
	}
	linkName := sp.LinkageName
	if linkName == "" {
		linkName = sp.Sym
	}
	spID := ds.addMD(fmt.Sprintf(
		`distinct !DISubprogram(name: "%s", linkageName: "%s", scope: !%d, file: !%d, line: %d, type: !%d, scopeLine: %d, spFlags: %s, unit: !%d)`,
		escapeLLVMString(dispName), escapeLLVMString(linkName), fileID, fileID, line, subTypeID, line, spFlags, ds.cuID,
	))

	line0Loc := ds.internLoc(0, 0, spID, -1)
	declLoc := line0Loc
	if line > 0 {
		declLoc = ds.internLoc(line, sp.Loc.Col, spID, -1)
	}

	fds := &funcDebugState{
		sp:                sp,
		spID:              spID,
		fileID:            fileID,
		line0LocID:        line0Loc,
		declLocID:         declLoc,
		varMD:             make([]int, len(sp.Vars)),
		varsByVal:         make(map[int][]int, len(sp.Vars)),
		paramHomes:        make(map[int]*paramHome),
		localHomes:        make(map[int]*localHome),
		addrHomes:         make(map[int]string),
		skipCABIParamLoad: make(map[int]bool),
	}

	// Build inline site scopes and inlinedAt location chain. In lineTableOnly
	// mode resolve entries lazily on demand so pure inlined leaf functions with
	// zero calls/traps emit zero !DISubprogram / !DILocation metadata.
	if len(sp.InlSites) > 0 {
		fds.inlScopeIDs = make([]int, len(sp.InlSites))
		fds.inlFileIDs = make([]int, len(sp.InlSites))
		fds.inlCallLocIDs = make([]int, len(sp.InlSites))
	}

	if e.lineTableOnly {
		fs.dbg = fds
		return nil
	}

	e.prepareLexicalScopes(fds)
	if len(sp.InlSites) > 0 {
		for i := range sp.InlSites {
			e.ensureInlSite(fds, i, 0)
		}
	}

	// Check which ArgIdx params already have an explicit DebugLocAddr (address-taken GoIR alloca).
	addrTakenArg := make(map[int32]bool)
	for _, dv := range sp.Vars {
		if dv.ArgIdx > 0 && dv.LocKind == lir.DebugLocAddr {
			addrTakenArg[dv.ArgIdx] = true
		}
	}

	// Create !DILocalVariable metadata for every logical variable/param.
	for i, dv := range sp.Vars {
		if dv.Name == "" || dv.Name == "sret" {
			continue
		}
		// Never emit hidden ParamSRet or ParamSwiftSelf as a user variable.
		if dv.ValueID != lir.NoValue && int(dv.ValueID) < fs.fn.NumValues() {
			lv := fs.fn.Value(dv.ValueID)
			if lv.Op == lir.OpParam {
				pIdx := int(lv.AuxInt)
				if pIdx >= 0 && pIdx < len(fs.fn.Spec.Sig.Params) {
					ps := fs.fn.Spec.Sig.Params[pIdx]
					if ps.IsSRet() || ps.IsSwiftSelf() {
						continue
					}
				}
			}
		}
		vFile := fileID
		if dv.Loc.FileIdx != 0 {
			vFile = ds.mdFileForIdx(dv.Loc.FileIdx)
		}
		vLine := dv.Loc.Line
		if vLine == 0 {
			vLine = line
		}
		vType := e.mdTypeForVar(dv)
		fds.varMD[i] = e.emitDbgVarMeta(dv.Name, dv.ArgIdx, fds.scopeMDFor(dv.Scope), vFile, vLine, vType)
		if dv.ValueID != lir.NoValue && (dv.LocKind == lir.DebugLocAddr || dv.LocKind == lir.DebugLocValue) {
			fds.varsByVal[int(dv.ValueID)] = append(fds.varsByVal[int(dv.ValueID)], i)
		}
	}

	// At -O0 -g, build authoritative parameter homes so dbg.declare and body
	// executable loads share the exact same storage (debugger write-through),
	// and home SSA locals so LLVM -O0 does not drop aggregate/non-local dbg.value.
	if e.opts.OptLevel == backend.OptO0 {
		if err := e.setupO0ParamHomes(fs, fds, addrTakenArg); err != nil {
			return err
		}
		if err := e.setupO0LocalHomes(fs, fds); err != nil {
			return err
		}
	}
	if err := e.prepareAnchoredDebugUpdates(fs, fds); err != nil {
		return err
	}

	fs.dbg = fds
	return nil
}

func (e *emitter) emitDebugAllocas(fs *funcState) {
	if fs.dbg == nil {
		return
	}
	for _, a := range fs.dbg.dbgAllocas {
		e.out.WriteString("  ")
		e.out.WriteString(a.name)
		e.out.WriteString(" = alloca ")
		e.out.WriteString(a.tyStr)
		e.out.WriteString(", align ")
		e.out.WriteString(strconv.FormatInt(max(a.align, 1), 10))
		e.out.WriteByte('\n')
	}
}

func (e *emitter) emitDbgDeclare(ptrExpr string, varMD int, exprStr string, locID int) {
	e.dbg.usedDeclare = true
	e.out.WriteString("  call void @llvm.dbg.declare(metadata ptr ")
	e.out.WriteString(ptrExpr)
	e.out.WriteString(", metadata !")
	e.out.WriteString(strconv.Itoa(varMD))
	e.out.WriteString(", metadata ")
	e.out.WriteString(exprStr)
	e.out.WriteString("), !dbg !")
	e.out.WriteString(strconv.Itoa(locID))
	e.out.WriteByte('\n')
}

func (e *emitter) emitDbgValue(tyStr, valExpr string, varMD int, exprStr string, locID int) {
	e.dbg.usedValue = true
	e.out.WriteString("  call void @llvm.dbg.value(metadata ")
	e.out.WriteString(tyStr)
	e.out.WriteByte(' ')
	e.out.WriteString(valExpr)
	e.out.WriteString(", metadata !")
	e.out.WriteString(strconv.Itoa(varMD))
	e.out.WriteString(", metadata ")
	e.out.WriteString(exprStr)
	e.out.WriteString("), !dbg !")
	e.out.WriteString(strconv.Itoa(locID))
	e.out.WriteByte('\n')
}

func (e *emitter) emitDebugPrologue(fs *funcState) error {
	if fs.dbg == nil {
		return nil
	}
	fds := fs.dbg
	locID := fds.line0LocID
	isO0 := e.opts.OptLevel == backend.OptO0

	// 1. At -O0, materialize incoming param values into newly allocated %dbg.p.* homes.
	emittedStore := make(map[string]bool)
	if isO0 {
		// Emit in deterministic order matching sp.Vars.
		for _, dv := range fds.sp.Vars {
			if dv.ValueID == lir.NoValue {
				continue
			}
			h := fds.paramHomes[int(dv.ValueID)]
			if h == nil || h.storeVal == "" || emittedStore[h.slot] {
				continue
			}
			emittedStore[h.slot] = true
			al := h.align
			if h.storeTy == "ptr" {
				al = e.rt.addrSize
			}
			e.emitDebugStore(h.storeTy, h.storeVal, h.slot, al, locID)
		}
	}

	// 2. Emit parameter bindings, hoisted OpStackAlloc locals, and coro-frame vars.
	coroFramePtr := ""
	if fds.sp.UsesCoroFrame && len(fs.fn.Spec.Sig.Params) > 1 {
		coroFramePtr = "%p1"
	}

	for i, dv := range fds.sp.Vars {
		varMD := fds.varMD[i]
		if varMD == 0 {
			continue
		}
		declLoc := fds.scopeLine0LocFor(dv.Scope)
		switch dv.LocKind {
		case lir.DebugLocCoroFrame:
			if coroFramePtr != "" {
				expr := fmt.Sprintf("!DIExpression(DW_OP_plus_uconst, %d, DW_OP_deref)", dv.Offset)
				e.emitDbgValue("ptr", coroFramePtr, varMD, expr, declLoc)
			}

		case lir.DebugLocAddr:
			if dv.ValueID == lir.NoValue || int(dv.ValueID) >= fs.fn.NumValues() {
				continue
			}
			if int(dv.ValueID) < len(fs.valKind) && fs.isHoistedAllocaVal(dv.ValueID) {
				e.emitDbgDeclare(e.valExprString(fs, dv.ValueID), varMD, "!DIExpression()", declLoc)
			} else if isO0 {
				if slot := fds.addrHomes[int(dv.ValueID)]; slot != "" {
					if fs.fn.ValOp(dv.ValueID) == lir.OpParam && !emittedStore[slot] {
						emittedStore[slot] = true
						e.emitDebugStore("ptr", e.valExprString(fs, dv.ValueID), slot, e.rt.addrSize, locID)
					}
					e.emitDbgDeclare(slot, varMD, "!DIExpression(DW_OP_deref)", declLoc)
				}
			} else if fs.fn.ValOp(dv.ValueID) == lir.OpParam {
				e.emitDbgValue("ptr", e.valExprString(fs, dv.ValueID), varMD, "!DIExpression(DW_OP_deref)", declLoc)
			}

		case lir.DebugLocValue:
			if isO0 && fds.varHomes != nil && fds.varHomes[i] != nil {
				e.emitVarHomePrologue(fs, i, dv, varMD, declLoc)
				continue
			}
			if dv.ValueID == lir.NoValue {
				continue
			}
			vid := int(dv.ValueID)
			if vid >= fs.fn.NumValues() {
				continue
			}
			var lv lir.Value
			fs.fn.FillValue(dv.ValueID, &lv)
			if lv.Op == lir.OpParam {
				if isO0 {
					if h := fds.paramHomes[vid]; h != nil {
						e.emitDbgDeclare(h.slot, varMD, h.exprStr, declLoc)
						continue
					}
				}
				if err := e.emitOptimizedParamDebugValue(fs, dv, &lv, varMD, declLoc); err != nil {
					return err
				}
			} else if isO0 && fds.localHomes[vid] != nil {
				h := fds.localHomes[vid]
				if fs.isSkipEmitVal(dv.ValueID) && !emittedStore[h.slot] {
					emittedStore[h.slot] = true
					e.emitDebugStore(h.tyStr, e.valExprString(fs, dv.ValueID), h.slot, h.align, locID)
				}
				e.emitDbgDeclare(h.slot, varMD, "!DIExpression()", declLoc)
			} else if fs.isSkipEmitVal(dv.ValueID) && e.cgu.Type(lv.TypeID).Kind() != lir.PhysVoid {
				// Inline constant local variable.
				tyStr, err := e.llvmType(lv.TypeID)
				if err != nil {
					return err
				}
				e.emitDbgValue(tyStr, e.valExprString(fs, dv.ValueID), varMD, "!DIExpression()", declLoc)
			}
		}
	}
	return nil
}

func (e *emitter) emitOptimizedParamDebugValue(
	fs *funcState,
	dv lir.DebugVar,
	lv *lir.Value,
	varMD int,
	locID int,
) error {
	pIdx := int(lv.AuxInt)
	varBits := e.debugVarSizeBits(dv)

	if fs.cabiPlan != nil {
		pp, ok := fs.cabiPlan.ParamForLIRIndex(pIdx)
		if !ok || pp.Kind == cabi.PassIgnore || pp.IsLIRSRet {
			return nil
		}
		switch pp.Kind {
		case cabi.PassIndirect, cabi.PassByVal:
			e.emitDbgValue("ptr", "%p"+strconv.Itoa(pp.LLVMStart), varMD, "!DIExpression(DW_OP_deref)", locID)
			return nil
		case cabi.PassDirect:
			lp := fs.cabiPlan.LLVMParams[pp.LLVMStart]
			e.emitDbgValue(lp.TypeStr, "%p"+strconv.Itoa(pp.LLVMStart), varMD, "!DIExpression()", locID)
			return nil
		case cabi.PassCoerce:
			pieces := fs.cabiPlan.PiecesForSourceArg(pp.SourceArgIdx)
			if len(pieces) == 0 && dv.ArgIdx > 0 {
				pieces = fs.cabiPlan.PiecesForSourceArg(dv.ArgIdx)
			}
			for _, pc := range pieces {
				pExpr := "%p" + strconv.Itoa(pc.LLVMParamIdx)
				if pc.Coerce.Kind == cabi.CoerceArray && pc.Coerce.Count > 1 {
					elemCT := pc.Coerce.ElemType()
					elemTyStr := elemCT.LLVMString()
					elemBits := elemCT.Size(e.rt.addrSize) * 8
					arrTyStr := pc.Coerce.LLVMString()
					preElems := fs.cabiArrayElems[pc.LLVMParamIdx]
					for ci := int64(0); ci < pc.Coerce.Count; ci++ {
						fragOff := pc.BitOffset + ci*elemBits
						if varBits > 0 && fragOff >= varBits {
							break
						}
						fragSz := elemBits
						if varBits > 0 && fragOff+fragSz > varBits {
							fragSz = varBits - fragOff
						}
						if fragSz <= 0 {
							continue
						}
						var tmp string
						if int(ci) < len(preElems) && preElems[ci] != "" {
							tmp = preElems[ci]
						} else {
							tmp = fs.nextTmp("dbg.e")
							e.out.WriteString("  ")
							e.out.WriteString(tmp)
							e.out.WriteString(" = extractvalue ")
							e.out.WriteString(arrTyStr)
							e.out.WriteByte(' ')
							e.out.WriteString(pExpr)
							e.out.WriteString(", ")
							e.out.WriteString(strconv.FormatInt(ci, 10))
							e.out.WriteString(", !dbg !")
							e.out.WriteString(strconv.Itoa(locID))
							e.out.WriteByte('\n')
						}
						expr := formatFragmentExpr(fragOff, fragSz, varBits)
						e.emitDbgValue(elemTyStr, tmp, varMD, expr, locID)
					}
					continue
				}
				fragOff := pc.BitOffset
				fragSz := pc.BitSize
				if varBits > 0 {
					if fragOff >= varBits {
						continue
					}
					if fragOff+fragSz > varBits {
						fragSz = varBits - fragOff
					}
				}
				if fragSz <= 0 {
					continue
				}
				lp := fs.cabiPlan.LLVMParams[pc.LLVMParamIdx]
				expr := formatFragmentExpr(fragOff, fragSz, varBits)
				e.emitDbgValue(lp.TypeStr, pExpr, varMD, expr, locID)
			}
			return nil
		}
	}

	// Non-CABI Go-ABI parameter at -O2.
	if lv.Type().Kind() == lir.PhysVoid || e.omitZeroSizedGoParam(fs.fn.Spec.Sig.CallConv, fs.fn.Spec.Sig.Params, pIdx, lv.TypeID) {
		return nil
	}
	pExpr := "%p" + strconv.Itoa(pIdx)
	if pIdx >= 0 && pIdx < len(fs.fn.Spec.Sig.Params) && fs.fn.Spec.Sig.Params[pIdx].IsByVal() {
		e.emitDbgValue("ptr", pExpr, varMD, "!DIExpression(DW_OP_deref)", locID)
		return nil
	}
	tyStr, err := e.llvmType(lv.TypeID)
	if err != nil {
		return err
	}
	e.emitDbgValue(tyStr, pExpr, varMD, "!DIExpression()", locID)
	return nil
}

func formatFragmentExpr(bitOff, bitSz, totalVarBits int64) string {
	if totalVarBits > 0 && bitOff == 0 && bitSz >= totalVarBits {
		return "!DIExpression()"
	}
	return fmt.Sprintf("!DIExpression(DW_OP_LLVM_fragment, %d, %d)", bitOff, bitSz)
}

func (fds *funcDebugState) outerCallLocForInl(inlSite int32) int {
	if fds == nil || inlSite <= 0 || int(inlSite) > len(fds.sp.InlSites) {
		return fds.line0LocID
	}
	idx := int(inlSite) - 1
	for steps := 0; steps < len(fds.sp.InlSites); steps++ {
		p := fds.sp.InlSites[idx].Parent
		if p < 0 || int(p) >= len(fds.sp.InlSites) {
			if idx < len(fds.inlCallLocIDs) && fds.inlCallLocIDs[idx] > 0 {
				return fds.inlCallLocIDs[idx]
			}
			return fds.line0LocID
		}
		idx = int(p)
	}
	return fds.line0LocID
}

func (e *emitter) emitPostDefDebug(fs *funcState, v *lir.Value) error {
	if fs.dbg == nil {
		return nil
	}
	varIdxs := fs.dbg.varsByVal[int(v.ID)]
	var localH *localHome
	var addrSlot string
	if e.opts.OptLevel == backend.OptO0 {
		localH = fs.dbg.localHomes[int(v.ID)]
		addrSlot = fs.dbg.addrHomes[int(v.ID)]
	}
	if len(varIdxs) == 0 && localH == nil && addrSlot == "" {
		return nil
	}
	var locID int
	if v.InlSite > 0 {
		locID = fs.dbg.outerCallLocForInl(v.InlSite)
	} else {
		locID = e.debugLocForValue(fs, v)
	}
	if len(varIdxs) == 0 {
		// Coroutine resume merge OpPhi refreshing an existing -O0 debug home.
		if addrSlot != "" && !fs.isHoistedAllocaVal(v.ID) {
			e.emitDebugStore("ptr", e.valExprString(fs, v.ID), addrSlot, e.rt.addrSize, locID)
		} else if localH != nil && v.Op != lir.OpParam && e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid {
			e.emitDebugStore(localH.tyStr, e.valExprString(fs, v.ID), localH.slot, localH.align, locID)
		}
		return nil
	}
	storedLocal := false
	storedAddr := false
	for _, vi := range varIdxs {
		varMD := fs.dbg.varMD[vi]
		if varMD == 0 {
			continue
		}
		dv := fs.dbg.sp.Vars[vi]
		switch dv.LocKind {
		case lir.DebugLocAddr:
			if !fs.isHoistedAllocaVal(v.ID) {
				if addrSlot != "" {
					if !storedAddr {
						storedAddr = true
						e.emitDebugStore("ptr", e.valExprString(fs, v.ID), addrSlot, e.rt.addrSize, locID)
					}
					continue
				}
				e.emitDbgValue("ptr", e.valExprString(fs, v.ID), varMD, "!DIExpression(DW_OP_deref)", locID)
			}
		case lir.DebugLocValue:
			if v.Op != lir.OpParam && e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid {
				if e.opts.OptLevel == backend.OptO0 && fs.dbg.varHomes != nil && fs.dbg.varHomes[vi] != nil {
					if !fs.dbg.hasUpdateAfterVal(vi, v.ID) {
						vh := fs.dbg.varHomes[vi]
						e.emitDebugStore(vh.tyStr, e.valExprString(fs, v.ID), vh.slot, vh.align, locID)
					}
					continue
				}
				if localH != nil {
					if !storedLocal {
						storedLocal = true
						e.emitDebugStore(localH.tyStr, e.valExprString(fs, v.ID), localH.slot, localH.align, locID)
					}
					continue
				}
				tyStr, err := e.llvmType(v.TypeID)
				if err != nil {
					return err
				}
				e.emitDbgValue(tyStr, e.valExprString(fs, v.ID), varMD, "!DIExpression()", locID)
			}
		}
	}
	return nil
}
