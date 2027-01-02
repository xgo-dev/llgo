package goir

import (
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
)

func stmtContainsLabel(n ast.Node) bool {
	if n == nil {
		return false
	}
	found := false
	ast.Inspect(n, func(cur ast.Node) bool {
		if found || cur == nil {
			return false
		}
		if _, isLit := cur.(*ast.FuncLit); isLit {
			return false
		}
		if _, isLbl := cur.(*ast.LabeledStmt); isLbl {
			found = true
			return false
		}
		return true
	})
	return found
}

func stmtsContainLabel(list []ast.Stmt) bool {
	for _, st := range list {
		if stmtContainsLabel(st) {
			return true
		}
	}
	return false
}

func clauseEndsWithFallthrough(body []ast.Stmt) bool {
	if len(body) == 0 {
		return false
	}
	last := body[len(body)-1]
	for {
		if lbl, ok := last.(*ast.LabeledStmt); ok {
			last = lbl.Stmt
			continue
		}
		break
	}
	br, ok := last.(*ast.BranchStmt)
	return ok && br.Tok == token.FALLTHROUGH
}

// computeConstSwitchLiveClauses returns a per-clause liveness mask for a
// switch with a compile-time constant tag value. Clauses that cannot be reached
// by matching, fallthrough, or a goto label are marked false so dead branches
// never reference unlinked symbols (e.g. GOROOT issue9608).
func (fl *funcLowerer) computeConstSwitchLiveClauses(tagConst constant.Value, clauses []*ast.CaseClause, defaultIdx int) (live []bool, exactMatch int, pruned bool) {
	live = make([]bool, len(clauses))
	exactMatch = -1
	for i, cc := range clauses {
		if len(cc.List) == 0 {
			continue
		}
		if exactMatch >= 0 {
			continue
		}
		hasNonConst := false
		matchedConst := false
		for _, expr := range cc.List {
			tv, ok := fl.b.info.Types[expr]
			if !ok || tv.Value == nil {
				hasNonConst = true
				continue
			}
			if constant.Compare(tagConst, token.EQL, tv.Value) {
				matchedConst = true
				break
			}
		}
		if matchedConst {
			live[i] = true
			exactMatch = i
		} else if hasNonConst {
			live[i] = true
		}
	}
	if defaultIdx >= 0 && exactMatch < 0 {
		live[defaultIdx] = true
	}
	for i, cc := range clauses {
		if stmtsContainLabel(cc.Body) {
			live[i] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for i := 0; i+1 < len(clauses); i++ {
			if live[i] && !live[i+1] && clauseEndsWithFallthrough(clauses[i].Body) {
				live[i+1] = true
				changed = true
			}
		}
	}
	for _, l := range live {
		if !l {
			pruned = true
			break
		}
	}
	return live, exactMatch, pruned
}

// tryLowerConstSwitch handles constant-tag switches with pruned dead clauses.
// It returns true if the switch was lowered completely.
func (fl *funcLowerer) tryLowerConstSwitch(s *ast.SwitchStmt, tagConst constant.Value, clauses []*ast.CaseClause, defaultIdx int, label string) bool {
	live, exactMatch, pruned := fl.computeConstSwitchLiveClauses(tagConst, clauses, defaultIdx)
	if !pruned {
		return false
	}

	doneBlk := fl.newBlock()
	bodyBlks := make([]int, len(clauses))
	for i := range clauses {
		if live[i] {
			bodyBlks[i] = fl.newBlock()
		} else {
			bodyBlks[i] = doneBlk
		}
	}

	var tagVal int
	var tagGoT gotypes.Type
	if s.Tag != nil {
		tagGoT = fl.exprConcreteType(s.Tag)
		tagVal = fl.lowerExpr(s.Tag)
	} else {
		tagGoT = gotypes.Typ[gotypes.Bool]
		tagVal = fl.emitConstBool(true)
	}

	defBlk := doneBlk
	if defaultIdx >= 0 && live[defaultIdx] {
		defBlk = bodyBlks[defaultIdx]
	}

	boolTID := fl.b.types.basic(TypeBool)
	jumped := false
	for i, cc := range clauses {
		if len(cc.List) == 0 {
			continue
		}
		if exactMatch >= 0 && i > exactMatch {
			break
		}
		if !live[i] {
			continue
		}
		for _, expr := range cc.List {
			if tv, ok := fl.b.info.Types[expr]; ok && tv.Value != nil {
				if constant.Compare(tagConst, token.EQL, tv.Value) {
					fl.termPlain(bodyBlks[i])
					jumped = true
					break
				}
				continue
			}
			rhsGoT := fl.exprConcreteType(expr)
			cmpT := chooseCompareType(tagGoT, rhsGoT)
			lhs := fl.emitAssignConvert(tagVal, tagGoT, cmpT, expr.Pos())
			rhs := fl.lowerExprAs(expr, cmpT)
			cmp := fl.emit(irVal{op: OpCmpEQ, typeID: boolTID, args: []int{lhs, rhs}, pos: expr.Pos(), slotID: -1})
			nextTest := fl.newBlock()
			fl.termIf(cmp, bodyBlks[i], nextTest)
			fl.curBlk = nextTest
		}
		if jumped {
			break
		}
	}
	if !jumped {
		fl.termPlain(defBlk)
	}

	fl.lowerSwitchBodiesLive(clauses, bodyBlks, live, doneBlk, label)
	return true
}

func (fl *funcLowerer) lowerSwitchBodiesLive(clauses []*ast.CaseClause, bodyBlks []int, live []bool, doneBlk int, label string) {
	const fallthroughKey = "$fallthrough"
	prevFall, hadFall := fl.labels[fallthroughKey]
	defer func() {
		if hadFall {
			fl.labels[fallthroughKey] = prevFall
		} else {
			delete(fl.labels, fallthroughKey)
		}
	}()

	fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: -1})
	for i, cc := range clauses {
		if !live[i] {
			continue
		}
		fl.curBlk = bodyBlks[i]
		if i+1 < len(bodyBlks) {
			fl.labels[fallthroughKey] = bodyBlks[i+1]
		} else {
			fl.labels[fallthroughKey] = doneBlk
		}
		prevCase := fl.pushScope(cc.Pos())
		for _, stmt := range cc.Body {
			fl.lowerStmt(stmt)
		}
		if fl.curBlk >= 0 {
			fl.termPlain(doneBlk)
		}
		fl.popScope(prevCase)
	}
	fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]
	fl.curBlk = doneBlk
}

// mergeLinearBlocks collapses trivial single-predecessor BlockPlain chains
// (A -> B where A.kind == BlockPlain and B has sole predecessor A, B != 0)
// before DomTree/Mem2Reg/MemSSA, cutting block count on goto/switch/select-heavy
// functions (such as GOROOT rangegen).
func (fl *funcLowerer) mergeLinearBlocks() {
	merged := false
	deadBlk := make([]bool, len(fl.blocks))
	for bi := 1; bi < len(fl.blocks); bi++ {
		if deadBlk[bi] {
			continue
		}
		blk := fl.blocks[bi]
		for blk.kind == BlockPlain && len(blk.succs) == 1 {
			succID := blk.succs[0]
			if succID <= 0 || succID == bi || deadBlk[succID] {
				break
			}
			succ := fl.blocks[succID]
			if len(succ.preds) != 1 {
				break
			}
			hasPhi := false
			for _, vid := range succ.values {
				if !fl.vals[vid].dead && fl.vals[vid].op == OpPhi {
					hasPhi = true
					break
				}
			}
			if hasPhi {
				break
			}
			for _, vid := range succ.values {
				fl.vals[vid].block = bi
			}
			blk.values = append(blk.values, succ.values...)
			blk.kind = succ.kind
			blk.controls = succ.controls
			blk.succs = succ.succs
			blk.swCases = succ.swCases
			blk.termPos = succ.termPos
			blk.termScope = succ.termScope
			for si, ns := range blk.succs {
				nsBlk := fl.blocks[ns]
				for pi := range nsBlk.preds {
					if nsBlk.preds[pi].from == succID && nsBlk.preds[pi].succSlot == si {
						nsBlk.preds[pi].from = bi
						break
					}
				}
			}
			deadBlk[succID] = true
			merged = true
		}
	}
	if !merged {
		return
	}
	remap := make([]int, len(fl.blocks))
	newBlocks := make([]*irBlock, 0, len(fl.blocks))
	for i, blk := range fl.blocks {
		if deadBlk[i] {
			remap[i] = -1
			continue
		}
		remap[i] = len(newBlocks)
		blk.id = remap[i]
		blk.preds = nil
		newBlocks = append(newBlocks, blk)
	}
	for _, blk := range newBlocks {
		for si, oldSucc := range blk.succs {
			ns := remap[oldSucc]
			blk.succs[si] = ns
			newBlocks[ns].preds = append(newBlocks[ns].preds, irEdge{from: blk.id, succSlot: si})
		}
		for _, vid := range blk.values {
			fl.vals[vid].block = blk.id
		}
	}
	fl.blocks = newBlocks
}
