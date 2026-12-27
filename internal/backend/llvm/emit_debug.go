package llvm

import (
	"fmt"
	"slices"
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

type funcDebugState struct {
	sp                *lir.DebugSubprogram
	spID              int
	fileID            int
	line0LocID        int
	declLocID         int
	inlScopeIDs       []int // 0-based into sp.InlSites -> distinct !DISubprogram
	inlFileIDs        []int // 0-based into sp.InlSites -> !DIFile of inlined subprogram
	inlCallLocIDs     []int // 0-based into sp.InlSites -> !DILocation for call site
	varMD             []int // 0-based into sp.Vars -> !DILocalVariable
	varsByVal         map[int][]int
	paramHomes        map[int]*paramHome // OpParam ValueID -> authoritative -O0 home
	skipCABIParamLoad map[int]bool       // LIR param idx -> skip eager %cabi.param.<idx> prologue load
	dbgAllocas        []dbgAlloca
	phiParamReloads   map[int][]int     // pred block idx -> sorted homed OpParam ValueIDs
	phiReloadName     map[uint64]string // (pred<<32)|paramID -> reloaded SSA name
}

func funcHasValidLoc(fn *lir.Func) bool {
	if fn == nil {
		return false
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if b.TermLoc().IsValid() {
			return true
		}
		for vi := range b.NumValues() {
			if b.Value(vi).Loc.IsValid() {
				return true
			}
		}
	}
	return false
}

func (e *emitter) prepareFuncDebug(fs *funcState) error {
	if e.dbg == nil {
		return nil
	}
	sp, ok := e.dbg.subprogramBySym[fs.fn.Spec.Sym]
	if !ok || !sp.IsDefined || sp.IsArtificial {
		return nil
	}
	if !e.lineTableOnly && sp.Line == 0 && !sp.Loc.IsValid() && len(sp.Vars) == 0 && len(sp.InlSites) == 0 && !funcHasValidLoc(fs.fn) {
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
		skipCABIParamLoad: make(map[int]bool),
	}

	// Build inline site scopes and inlinedAt location chain.
	if len(sp.InlSites) > 0 {
		fds.inlScopeIDs = make([]int, len(sp.InlSites))
		fds.inlFileIDs = make([]int, len(sp.InlSites))
		fds.inlCallLocIDs = make([]int, len(sp.InlSites))
		for i, inl := range sp.InlSites {
			fds.inlScopeIDs[i] = ds.internInlinedSubprogram(inl.CalleeSym, inl.CalleeLoc)
			fds.inlFileIDs[i] = ds.mdFileForIdx(inl.CalleeLoc.FileIdx)
		}
		var resolveInlCallLoc func(idx int, depth int) int
		resolveInlCallLoc = func(idx int, depth int) int {
			if fds.inlCallLocIDs[idx] > 0 {
				return fds.inlCallLocIDs[idx]
			}
			inl := sp.InlSites[idx]
			callLine := inl.CallLoc.Line
			if callLine == 0 {
				callLine = inl.Line
			}
			scope := spID
			baseFile := fileID
			inlinedAt := -1
			if inl.Parent >= 0 && int(inl.Parent) < len(sp.InlSites) && depth < len(sp.InlSites) {
				scope = fds.inlScopeIDs[inl.Parent]
				baseFile = fds.inlFileIDs[inl.Parent]
				inlinedAt = resolveInlCallLoc(int(inl.Parent), depth+1)
			}
			scope = ds.internFileScope(scope, inl.CallLoc.FileIdx, baseFile)
			locID := ds.internLoc(callLine, inl.CallLoc.Col, scope, inlinedAt)
			fds.inlCallLocIDs[idx] = locID
			return locID
		}
		for i := range sp.InlSites {
			resolveInlCallLoc(i, 0)
		}
	}

	if e.lineTableOnly {
		fs.dbg = fds
		return nil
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
		var md string
		if dv.ArgIdx > 0 {
			md = fmt.Sprintf(
				`!DILocalVariable(name: "%s", arg: %d, scope: !%d, file: !%d, line: %d, type: !%d)`,
				escapeLLVMString(dv.Name), dv.ArgIdx, spID, vFile, vLine, vType,
			)
		} else {
			md = fmt.Sprintf(
				`!DILocalVariable(name: "%s", scope: !%d, file: !%d, line: %d, type: !%d)`,
				escapeLLVMString(dv.Name), spID, vFile, vLine, vType,
			)
		}
		fds.varMD[i] = ds.addMD(md)
		if dv.ValueID != lir.NoValue && (dv.LocKind == lir.DebugLocAddr || dv.LocKind == lir.DebugLocValue) {
			fds.varsByVal[int(dv.ValueID)] = append(fds.varsByVal[int(dv.ValueID)], i)
		}
	}

	// At -O0 -g, build authoritative parameter homes so dbg.declare and body
	// executable loads share the exact same storage (debugger write-through).
	if e.opts.OptLevel == backend.OptO0 {
		if err := e.setupO0ParamHomes(fs, fds, addrTakenArg); err != nil {
			return err
		}
	}

	fs.dbg = fds
	return nil
}

func (e *emitter) setupO0ParamHomes(fs *funcState, fds *funcDebugState, addrTakenArg map[int32]bool) error {
	for i, dv := range fds.sp.Vars {
		if fds.varMD[i] == 0 || dv.ArgIdx <= 0 || dv.LocKind != lir.DebugLocValue || dv.ValueID == lir.NoValue {
			continue
		}
		if addrTakenArg[dv.ArgIdx] {
			continue
		}
		vid := int(dv.ValueID)
		if vid >= fs.fn.NumValues() {
			continue
		}
		lv := fs.fn.Value(dv.ValueID)
		if lv.Op != lir.OpParam {
			continue
		}
		if _, exists := fds.paramHomes[vid]; exists {
			continue
		}
		pIdx := int(lv.AuxInt)
		tyStr, err := e.llvmType(lv.TypeID)
		if err != nil {
			return err
		}
		if lv.Type().Kind() == lir.PhysVoid || lv.Type().Size() == 0 {
			continue
		}
		lirAlign := max(lv.Type().Align(), 1)

		if fs.cabiPlan != nil {
			pp, ok := fs.cabiPlan.ParamForLIRIndex(pIdx)
			if !ok || pp.Kind == cabi.PassIgnore || pp.IsLIRSRet {
				continue
			}
			switch pp.Kind {
			case cabi.PassCoerce:
				slot := fmt.Sprintf("%%cabi.parg.%d", pp.LIRParamIdx)
				_, bufAl := cabi.CoerceBufferLayout(fs.cabiPlan.Target, pp.Size, pp.Align, pp.CoerceTypes, pp.CoerceOffsets)
				al := min(bufAl, lirAlign)
				home := &paramHome{
					slot:        slot,
					tyStr:       tyStr,
					align:       max(al, 1),
					needsReload: !pp.IsLIRPtr,
					exprStr:     "!DIExpression()",
				}
				fds.paramHomes[vid] = home
				if !pp.IsLIRPtr {
					fds.skipCABIParamLoad[pp.LIRParamIdx] = true
				}

			case cabi.PassByVal:
				slot := "%p" + strconv.Itoa(pp.LLVMStart)
				al := min(max(pp.Align, 1), lirAlign)
				fds.paramHomes[vid] = &paramHome{
					slot:        slot,
					tyStr:       tyStr,
					align:       max(al, 1),
					needsReload: !pp.IsLIRPtr,
					exprStr:     "!DIExpression()",
				}
				if !pp.IsLIRPtr {
					fds.skipCABIParamLoad[pp.LIRParamIdx] = true
				}

			case cabi.PassIndirect:
				slot := fmt.Sprintf("%%dbg.p.%d", pp.LIRParamIdx)
				fds.dbgAllocas = append(fds.dbgAllocas, dbgAlloca{
					name:  slot,
					tyStr: "ptr",
					align: e.rt.addrSize,
				})
				al := min(max(pp.Align, 1), lirAlign)
				fds.paramHomes[vid] = &paramHome{
					slot:          slot,
					storeVal:      "%p" + strconv.Itoa(pp.LLVMStart),
					storeTy:       "ptr",
					tyStr:         tyStr,
					align:         max(al, 1),
					isIndirectPtr: !pp.IsLIRPtr,
					needsReload:   true,
					exprStr:       "!DIExpression(DW_OP_deref)",
				}
				if !pp.IsLIRPtr {
					fds.skipCABIParamLoad[pp.LIRParamIdx] = true
				}

			case cabi.PassDirect:
				slot := fmt.Sprintf("%%dbg.p.%d", pp.LIRParamIdx)
				fds.dbgAllocas = append(fds.dbgAllocas, dbgAlloca{
					name:  slot,
					tyStr: tyStr,
					align: lirAlign,
				})
				fds.paramHomes[vid] = &paramHome{
					slot:        slot,
					storeVal:    "%p" + strconv.Itoa(pp.LLVMStart),
					storeTy:     tyStr,
					tyStr:       tyStr,
					align:       lirAlign,
					needsReload: true,
					exprStr:     "!DIExpression()",
				}
			}
			continue
		}

		// Non-CABI Go-ABI parameter home.
		if pIdx >= 0 && pIdx < len(fs.fn.Spec.Sig.Params) && fs.fn.Spec.Sig.Params[pIdx].IsByVal() {
			slot := "%p" + strconv.Itoa(pIdx)
			fds.paramHomes[vid] = &paramHome{
				slot:        slot,
				tyStr:       tyStr,
				align:       lirAlign,
				needsReload: false,
				exprStr:     "!DIExpression()",
			}
			continue
		}
		slot := fmt.Sprintf("%%dbg.p.%d", pIdx)
		fds.dbgAllocas = append(fds.dbgAllocas, dbgAlloca{
			name:  slot,
			tyStr: tyStr,
			align: lirAlign,
		})
		fds.paramHomes[vid] = &paramHome{
			slot:        slot,
			storeVal:    "%p" + strconv.Itoa(pIdx),
			storeTy:     tyStr,
			tyStr:       tyStr,
			align:       lirAlign,
			needsReload: true,
			exprStr:     "!DIExpression()",
		}
	}

	// Find any OpPhi referencing a homed OpParam so predecessor blocks emit
	// the reload cleanly before their terminator.
	if len(fds.paramHomes) == 0 {
		return nil
	}
	bid := fs.fn.EntryBlock()
	for bi := 0; bi < fs.fn.NumBlocks(); bi++ {
		b := fs.fn.Block(bid)
		for vi := 0; vi < b.NumValues(); vi++ {
			v := fs.fn.Value(b.ValueID(vi))
			if v.Op != lir.OpPhi || fs.isInlineVal[int(v.ID)] {
				continue
			}
			for k := 0; k < v.NumArgs(); k++ {
				argID := int(v.ArgID(k))
				if h, ok := fds.paramHomes[argID]; ok && h.needsReload {
					pred := int(b.Pred(k))
					if fds.phiParamReloads == nil {
						fds.phiParamReloads = make(map[int][]int)
						fds.phiReloadName = make(map[uint64]string)
					}
					if !slices.Contains(fds.phiParamReloads[pred], argID) {
						fds.phiParamReloads[pred] = append(fds.phiParamReloads[pred], argID)
						key := (uint64(uint32(pred)) << 32) | uint64(uint32(argID))
						fds.phiReloadName[key] = fmt.Sprintf("%%dbg.phi.%d.%d", pred, argID)
					}
				}
			}
		}
		bid++
	}
	for pred := range fds.phiParamReloads {
		slices.Sort(fds.phiParamReloads[pred])
	}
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
	if isO0 {
		// Emit in deterministic order matching sp.Vars.
		emittedStore := make(map[string]bool)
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
			e.out.WriteString("  store ")
			e.out.WriteString(h.storeTy)
			e.out.WriteByte(' ')
			e.out.WriteString(h.storeVal)
			e.out.WriteString(", ptr ")
			e.out.WriteString(h.slot)
			e.out.WriteString(", align ")
			e.out.WriteString(strconv.FormatInt(max(al, 1), 10))
			e.out.WriteString(", !dbg !")
			e.out.WriteString(strconv.Itoa(locID))
			e.out.WriteByte('\n')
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
		switch dv.LocKind {
		case lir.DebugLocCoroFrame:
			if coroFramePtr != "" {
				expr := fmt.Sprintf("!DIExpression(DW_OP_plus_uconst, %d, DW_OP_deref)", dv.Offset)
				e.emitDbgValue("ptr", coroFramePtr, varMD, expr, locID)
			}

		case lir.DebugLocAddr:
			if dv.ValueID != lir.NoValue && int(dv.ValueID) < len(fs.isHoistedAlloca) && fs.isHoistedAlloca[int(dv.ValueID)] {
				e.emitDbgDeclare(fs.valExpr[int(dv.ValueID)], varMD, "!DIExpression()", locID)
			}

		case lir.DebugLocValue:
			if dv.ValueID == lir.NoValue {
				continue
			}
			vid := int(dv.ValueID)
			if vid >= fs.fn.NumValues() {
				continue
			}
			lv := fs.fn.Value(dv.ValueID)
			if lv.Op == lir.OpParam {
				if isO0 {
					if h := fds.paramHomes[vid]; h != nil {
						e.emitDbgDeclare(h.slot, varMD, h.exprStr, locID)
						continue
					}
				}
				if err := e.emitOptimizedParamDebugValue(fs, dv, lv, varMD, locID); err != nil {
					return err
				}
			} else if fs.isInlineVal[vid] && lv.Type().Kind() != lir.PhysVoid {
				// Inline constant local variable.
				tyStr, err := e.llvmType(lv.TypeID)
				if err != nil {
					return err
				}
				e.emitDbgValue(tyStr, fs.valExpr[vid], varMD, "!DIExpression()", locID)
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
					elemCT := cabi.CoerceType{Kind: pc.Coerce.Elem}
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
	if len(varIdxs) == 0 {
		return nil
	}
	var locID int
	if v.InlSite > 0 {
		locID = fs.dbg.outerCallLocForInl(v.InlSite)
	} else {
		locID = e.debugLocForValue(fs, v)
	}
	for _, vi := range varIdxs {
		varMD := fs.dbg.varMD[vi]
		if varMD == 0 {
			continue
		}
		dv := fs.dbg.sp.Vars[vi]
		switch dv.LocKind {
		case lir.DebugLocAddr:
			if !fs.isHoistedAlloca[int(v.ID)] {
				e.emitDbgDeclare(fs.valExpr[int(v.ID)], varMD, "!DIExpression()", locID)
			}
		case lir.DebugLocValue:
			if v.Op != lir.OpParam && v.Type().Kind() != lir.PhysVoid {
				tyStr, err := e.llvmType(v.TypeID)
				if err != nil {
					return err
				}
				e.emitDbgValue(tyStr, fs.valExpr[int(v.ID)], varMD, "!DIExpression()", locID)
			}
		}
	}
	return nil
}
