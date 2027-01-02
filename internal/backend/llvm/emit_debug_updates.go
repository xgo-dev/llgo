package llvm

import (
	"fmt"
	"strconv"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

type anchoredDebugUpdate struct {
	varIdx int
	valID  lir.ValueID
	loc    lir.SrcLoc
	scope  int32
}

func (fds *funcDebugState) scopeMDFor(scope int32) int {
	if fds == nil {
		return 0
	}
	if scope > 0 && int(scope) < len(fds.scopeMD) && fds.scopeMD[scope] > 0 {
		return fds.scopeMD[scope]
	}
	return fds.spID
}

func (fds *funcDebugState) scopeFileIDFor(scope int32) int {
	if fds == nil {
		return 0
	}
	if scope > 0 && int(scope) < len(fds.scopeFileID) && fds.scopeFileID[scope] > 0 {
		return fds.scopeFileID[scope]
	}
	return fds.fileID
}

func (fds *funcDebugState) scopeLine0LocFor(scope int32) int {
	if fds == nil {
		return 0
	}
	if scope > 0 && int(scope) < len(fds.scopeLine0Loc) && fds.scopeLine0Loc[scope] > 0 {
		return fds.scopeLine0Loc[scope]
	}
	return fds.line0LocID
}

func (e *emitter) prepareLexicalScopes(fds *funcDebugState) {
	n := len(fds.sp.Scopes)
	fds.scopeMD = make([]int, n+1)
	fds.scopeFileID = make([]int, n+1)
	fds.scopeLine0Loc = make([]int, n+1)
	fds.scopeMD[0] = fds.spID
	fds.scopeFileID[0] = fds.fileID
	fds.scopeLine0Loc[0] = fds.line0LocID
	if n == 0 {
		return
	}
	ds := e.dbg
	var ensure func(sc int32, depth int) int
	ensure = func(sc int32, depth int) int {
		if sc <= 0 || int(sc) > n || depth > n {
			return fds.spID
		}
		if fds.scopeMD[sc] > 0 {
			return fds.scopeMD[sc]
		}
		rec := fds.sp.Scopes[sc-1]
		parentMD := ensure(rec.Parent, depth+1)
		sFile := fds.fileID
		if rec.Loc.FileIdx != 0 {
			sFile = ds.mdFileForIdx(rec.Loc.FileIdx)
		}
		md := ds.addMD(fmt.Sprintf(
			`distinct !DILexicalBlock(scope: !%d, file: !%d, line: %d, column: %d)`,
			parentMD, sFile, rec.Loc.Line, rec.Loc.Col,
		))
		fds.scopeMD[sc] = md
		fds.scopeFileID[sc] = sFile
		fds.scopeLine0Loc[sc] = ds.internLoc(0, 0, md, -1)
		return md
	}
	for i := 1; i <= n; i++ {
		ensure(int32(i), 0)
	}
}

func (e *emitter) prepareAnchoredDebugUpdates(fs *funcState, fds *funcDebugState) error {
	isO0 := e.opts.OptLevel == backend.OptO0
	fn := fs.fn
	var invokeNormByCtrl map[int]int

	for i, dv := range fds.sp.Vars {
		if fds.varMD[i] == 0 || dv.LocKind != lir.DebugLocValue || len(dv.Updates) == 0 {
			continue
		}
		var tyStr string
		if isO0 {
			valTypeID := dv.TypeID
			if dv.ValueID != lir.NoValue && int(dv.ValueID) < fn.NumValues() {
				valTypeID = fn.ValTypeID(dv.ValueID)
			}
			pt := e.cgu.Type(valTypeID)
			if pt.Kind() == lir.PhysVoid || pt.Size() == 0 {
				continue
			}
			var err error
			tyStr, err = e.llvmType(valTypeID)
			if err != nil {
				return err
			}
			al := max(pt.Align(), 1)
			slot := fmt.Sprintf("%%dbg.v.%d", i)
			fds.dbgAllocas = append(fds.dbgAllocas, dbgAlloca{name: slot, tyStr: tyStr, align: al})
			if fds.varHomes == nil {
				fds.varHomes = make([]*localHome, len(fds.sp.Vars))
			}
			fds.varHomes[i] = &localHome{slot: slot, tyStr: tyStr, align: al}
		}

		for _, u := range dv.Updates {
			if u.ValueID == lir.NoValue || int(u.ValueID) >= fn.NumValues() {
				continue
			}
			if e.cgu.Type(fn.ValTypeID(u.ValueID)).Kind() == lir.PhysVoid {
				continue
			}
			if isO0 {
				uTy, err := e.llvmType(fn.ValTypeID(u.ValueID))
				if err != nil || uTy != tyStr {
					continue
				}
			}
			item := anchoredDebugUpdate{
				varIdx: i,
				valID:  u.ValueID,
				loc:    u.Loc,
				scope:  u.Scope,
			}
			if u.AtBlockEnd {
				if int(u.AnchorBlk) < 0 || int(u.AnchorBlk) >= fn.NumBlocks() {
					continue
				}
				if fds.updatesBlockEnd == nil {
					fds.updatesBlockEnd = make(map[int][]anchoredDebugUpdate)
				}
				fds.updatesBlockEnd[int(u.AnchorBlk)] = append(fds.updatesBlockEnd[int(u.AnchorBlk)], item)
				continue
			}
			if u.AnchorID == lir.NoValue || int(u.AnchorID) >= fn.NumValues() {
				continue
			}
			if u.Before {
				if fds.updatesBefore == nil {
					fds.updatesBefore = make(map[int][]anchoredDebugUpdate)
				}
				fds.updatesBefore[int(u.AnchorID)] = append(fds.updatesBefore[int(u.AnchorID)], item)
				continue
			}
			if fs.isInvokeCtrlVal(u.AnchorID) {
				if invokeNormByCtrl == nil {
					invokeNormByCtrl = make(map[int]int)
					for bi := range fn.NumBlocks() {
						bid := lir.BlockID(bi)
						if fn.BlockKind(bid) == lir.BlockInvoke && fn.BlockNumControls(bid) > 0 && fn.BlockNumSuccs(bid) > 0 {
							invokeNormByCtrl[int(fn.BlockControl(bid, 0))] = int(fn.BlockSucc(bid, 0))
						}
					}
				}
				if normBlk, ok := invokeNormByCtrl[int(u.AnchorID)]; ok {
					if fds.invokeAfter == nil {
						fds.invokeAfter = make(map[int][]anchoredDebugUpdate)
					}
					fds.invokeAfter[normBlk] = append(fds.invokeAfter[normBlk], item)
				}
				continue
			}
			if fds.updatesAfter == nil {
				fds.updatesAfter = make(map[int][]anchoredDebugUpdate)
			}
			fds.updatesAfter[int(u.AnchorID)] = append(fds.updatesAfter[int(u.AnchorID)], item)
		}
	}
	return nil
}

func (fds *funcDebugState) hasUpdateAfterVal(vi int, vid lir.ValueID) bool {
	if fds == nil || fds.updatesAfter == nil {
		return false
	}
	for _, u := range fds.updatesAfter[int(vid)] {
		if u.varIdx == vi && u.valID == vid {
			return true
		}
	}
	return false
}

func (e *emitter) debugValExprForUpdate(fs *funcState, valID lir.ValueID, locID int) string {
	if fs.dbg != nil {
		if ph := fs.dbg.paramHomes[int(valID)]; ph != nil && ph.needsReload {
			return e.emitParamHomeReload(fs, ph, locID, "")
		}
	}
	return e.valExprString(fs, valID)
}

func (e *emitter) emitAnchoredUpdateList(fs *funcState, list []anchoredDebugUpdate) error {
	if len(list) == 0 || fs.dbg == nil {
		return nil
	}
	fds := fs.dbg
	isO0 := e.opts.OptLevel == backend.OptO0
	for _, u := range list {
		varMD := fds.varMD[u.varIdx]
		if varMD == 0 {
			continue
		}
		locID := e.debugLocFor(fs, u.loc, 0, u.scope)
		if isO0 {
			if fds.varHomes == nil || fds.varHomes[u.varIdx] == nil {
				continue
			}
			h := fds.varHomes[u.varIdx]
			valExpr := e.debugValExprForUpdate(fs, u.valID, locID)
			e.emitDebugStore(h.tyStr, valExpr, h.slot, h.align, locID)
			continue
		}
		tyStr, err := e.llvmType(fs.fn.ValTypeID(u.valID))
		if err != nil {
			return err
		}
		e.emitDbgValue(tyStr, e.valExprString(fs, u.valID), varMD, "!DIExpression()", locID)
	}
	return nil
}

func (e *emitter) emitBlockPostPhiDebug(fs *funcState, bi int, phiVals []lir.ValueID) error {
	if fs.dbg == nil {
		return nil
	}
	var curVal lir.Value
	for _, pvid := range phiVals {
		fs.fn.FillValue(pvid, &curVal)
		if err := e.emitPostDefDebug(fs, &curVal); err != nil {
			return err
		}
		if fs.dbg.updatesAfter != nil {
			if err := e.emitAnchoredUpdateList(fs, fs.dbg.updatesAfter[int(pvid)]); err != nil {
				return err
			}
		}
	}
	if fs.dbg.invokeAfter != nil {
		if err := e.emitAnchoredUpdateList(fs, fs.dbg.invokeAfter[bi]); err != nil {
			return err
		}
	}
	return nil
}

func (e *emitter) emitBlockBeforeValDebug(fs *funcState, vid lir.ValueID) error {
	if fs.dbg == nil || fs.dbg.updatesBefore == nil {
		return nil
	}
	return e.emitAnchoredUpdateList(fs, fs.dbg.updatesBefore[int(vid)])
}

func (e *emitter) emitBlockSkippedValDebug(fs *funcState, vid lir.ValueID, isInvoke bool) error {
	if fs.dbg == nil {
		return nil
	}
	if err := e.emitBlockBeforeValDebug(fs, vid); err != nil {
		return err
	}
	if !isInvoke && fs.isHoistedAllocaVal(vid) {
		var curVal lir.Value
		fs.fn.FillValue(vid, &curVal)
		if err := e.emitPostDefDebug(fs, &curVal); err != nil {
			return err
		}
	}
	if !isInvoke && fs.dbg.updatesAfter != nil {
		return e.emitAnchoredUpdateList(fs, fs.dbg.updatesAfter[int(vid)])
	}
	return nil
}

func (e *emitter) emitBlockEndDebug(fs *funcState, bi int) error {
	if fs.dbg == nil || fs.dbg.updatesBlockEnd == nil {
		return nil
	}
	return e.emitAnchoredUpdateList(fs, fs.dbg.updatesBlockEnd[bi])
}

func (e *emitter) emitBlockAfterValDebug(fs *funcState, v *lir.Value) error {
	if fs.dbg == nil {
		return nil
	}
	if err := e.emitPostDefDebug(fs, v); err != nil {
		return err
	}
	if fs.dbg.updatesAfter != nil {
		return e.emitAnchoredUpdateList(fs, fs.dbg.updatesAfter[int(v.ID)])
	}
	return nil
}

func (e *emitter) emitVarHomePrologue(fs *funcState, i int, dv lir.DebugVar, varMD, declLoc int) {
	fds := fs.dbg
	h := fds.varHomes[i]
	if dv.ValueID != lir.NoValue && int(dv.ValueID) < fs.fn.NumValues() {
		op := fs.fn.ValOp(dv.ValueID)
		if op == lir.OpParam || fs.isSkipEmitVal(dv.ValueID) {
			valExpr := e.debugValExprForUpdate(fs, dv.ValueID, fds.line0LocID)
			e.emitDebugStore(h.tyStr, valExpr, h.slot, h.align, fds.line0LocID)
		}
	}
	e.emitDbgDeclare(h.slot, varMD, "!DIExpression()", declLoc)
}

func (e *emitter) emitDbgVarMeta(name string, argIdx int32, scopeMD, vFile int, vLine uint32, vType int) int {
	if argIdx > 0 {
		return e.dbg.addMD(
			`!DILocalVariable(name: "` + escapeLLVMString(name) +
				`", arg: ` + strconv.FormatInt(int64(argIdx), 10) +
				`, scope: !` + strconv.Itoa(scopeMD) +
				`, file: !` + strconv.Itoa(vFile) +
				`, line: ` + strconv.FormatUint(uint64(vLine), 10) +
				`, type: !` + strconv.Itoa(vType) + `)`,
		)
	}
	return e.dbg.addMD(
		`!DILocalVariable(name: "` + escapeLLVMString(name) +
			`", scope: !` + strconv.Itoa(scopeMD) +
			`, file: !` + strconv.Itoa(vFile) +
			`, line: ` + strconv.FormatUint(uint64(vLine), 10) +
			`, type: !` + strconv.Itoa(vType) + `)`,
	)
}
