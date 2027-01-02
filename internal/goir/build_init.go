package goir

import (
	"fmt"
	"go/token"
	gotypes "go/types"
	"slices"

	"github.com/xgo-dev/llgo/directive"
)

const (
	initChunkMaxStmts  = 64
	initChunkMaxValues = 512
)

func (b *pkgBuilder) buildPkgInit() error {
	sym := b.pkg.PkgPath() + ".init"
	sig := gotypes.NewSignatureType(nil, nil, nil, nil, nil, false)
	sigID := b.types.lowerFuncSig(sig, directive.CallConvGo, false, false)
	mainFL := newFuncLowerer(b, sym, sig, sigID, b.basePkgPolicy(), nil, nil)
	curFL := mainFL
	allowPkgVarRead := true
	chunkIdx, chunkStmts := 0, 0
	flushChunk := func() error {
		if curFL == mainFL {
			return nil
		}
		curFL.allowPkgVarRead = false
		curFL.trackInitRefs = false
		curFL.termRet()
		if err := curFL.finish(); err != nil {
			return err
		}
		mainFL.emitDirectCall(curFL.sym, nil, nil, curFL.funcPos)
		curFL = mainFL
		return nil
	}
	prepareChunk := func() error {
		if chunkStmts == 0 || (chunkStmts < initChunkMaxStmts && len(curFL.vals) <= initChunkMaxValues) {
			return nil
		}
		if err := flushChunk(); err != nil {
			return err
		}
		chunkSym := fmt.Sprintf("%s$p%d", sym, chunkIdx)
		for b.pkg.Func(chunkSym).Valid() {
			chunkIdx++
			chunkSym = fmt.Sprintf("%s$p%d", sym, chunkIdx)
		}
		chunkIdx++
		curFL = newFuncLowerer(b, chunkSym, sig, sigID, b.basePkgPolicy()|PolicyNoInline, nil, nil)
		chunkStmts = 0
		return nil
	}

	for _, initItem := range b.info.InitOrder {
		stmtSum := b.analyzeInitStmt(initItem)
		stmtIdx := len(b.initStmts)
		b.initStmts = append(b.initStmts, stmtSum)

		lhsVars := initItem.Lhs
		if len(lhsVars) == 1 {
			v := lhsVars[0]
			if b.staticInitVars[v] || (v.Name() == "_" && b.isTrivialNoPanicBlankInit(initItem.Rhs)) {
				continue
			}
			if err := prepareChunk(); err != nil {
				return err
			}
			if v.Name() != "_" && stmtSum.Pure {
				helperSym := fmt.Sprintf("%s.init$v%d", b.pkg.PkgPath(), stmtIdx)
				var pos token.Pos
				if initItem.Rhs != nil {
					pos = initItem.Rhs.Pos()
				}
				hfl := newFuncLowerer(b, helperSym, sig, sigID, b.basePkgPolicy()|PolicySkipCrossInl, nil, nil)
				hfl.allowPkgVarRead = allowPkgVarRead
				hfl.isTopLevelPkgInit = true
				hfl.funcPos = pos
				val := hfl.lowerExprAs(initItem.Rhs, v.Type())
				hfl.isTopLevelPkgInit = false
				hfl.allowPkgVarRead = false
				gPtr := hfl.emitGlobalAddr(v)
				hfl.emitStore(gPtr, val, pos)
				hfl.termRet()
				if err := hfl.finish(); err != nil {
					return err
				}
				if !curFL.funcPos.IsValid() && pos.IsValid() {
					curFL.funcPos = pos
				}
				curFL.emitDirectCall(helperSym, nil, nil, pos)
				b.initStmts[stmtIdx].InitFuncSym = helperSym
				b.initStmts[stmtIdx].Refs = []string{helperSym}
				chunkStmts++
				continue
			}
			if !b.isPureInitExpr(initItem.Rhs) {
				allowPkgVarRead = false
			}
			curFL.allowPkgVarRead = allowPkgVarRead
			curFL.isTopLevelPkgInit = true
			curFL.trackInitRefs = true
			curFL.initExtraRefs = curFL.initExtraRefs[:0]
			if !curFL.funcPos.IsValid() && initItem.Rhs != nil {
				curFL.funcPos = initItem.Rhs.Pos()
			}
			val := curFL.lowerExprAs(initItem.Rhs, v.Type())
			curFL.isTopLevelPkgInit = false
			if v.Name() != "_" {
				gPtr := curFL.emitGlobalAddr(v)
				curFL.emitStore(gPtr, val, initItem.Rhs.Pos())
			}
		} else {
			if err := prepareChunk(); err != nil {
				return err
			}
			allowPkgVarRead = false
			curFL.allowPkgVarRead = false
			curFL.isTopLevelPkgInit = true
			curFL.trackInitRefs = true
			curFL.initExtraRefs = curFL.initExtraRefs[:0]
			if !curFL.funcPos.IsValid() && initItem.Rhs != nil {
				curFL.funcPos = initItem.Rhs.Pos()
			}
			vals := curFL.lowerMultiExpr(initItem.Rhs, len(lhsVars))
			curFL.isTopLevelPkgInit = false
			for i, v := range lhsVars {
				if v.Name() == "_" || i >= len(vals) {
					continue
				}
				srcT := curFL.tupleElemType(initItem.Rhs, i)
				conv := curFL.emitAssignConvert(vals[i], srcT, v.Type(), initItem.Rhs.Pos())
				gPtr := curFL.emitGlobalAddr(v)
				curFL.emitStore(gPtr, conv, initItem.Rhs.Pos())
			}
		}
		chunkStmts++
		if len(curFL.initExtraRefs) > 0 {
			st := &b.initStmts[stmtIdx]
			st.Refs = append(st.Refs, curFL.initExtraRefs...)
			slices.Sort(st.Refs)
			st.Refs = slices.Compact(st.Refs)
			for _, defSym := range st.Defines {
				b.globalInitRefs[defSym] = append(b.globalInitRefs[defSym], curFL.initExtraRefs...)
			}
		}
	}
	if err := flushChunk(); err != nil {
		return err
	}
	mainFL.allowPkgVarRead = false
	mainFL.trackInitRefs = false

	for _, initFnSym := range b.initSyms {
		mainFL.emitDirectCall(initFnSym, nil, nil, token.NoPos)
		b.initStmts = append(b.initStmts, InitStmtSummary{
			Pure: false,
			Refs: []string{initFnSym},
		})
	}

	mainFL.termRet()
	if err := mainFL.finish(); err != nil {
		return err
	}
	b.pkg.AddInitSym(b.internSym(sym))
	return nil
}
