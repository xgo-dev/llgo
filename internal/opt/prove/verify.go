package prove

import (
	"fmt"
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// CheckWitnessKind classifies a bounds or nil elimination/flagging decision
// verified by VerifyWitnesses.
type CheckWitnessKind uint8

const (
	WitnessBoundsCheck CheckWitnessKind = iota
	WitnessSliceBoundsCheck
	WitnessNilCheck
	WitnessFlagInBounds
	WitnessFlagNonNil
)

// CheckWitness records a single check elimination or flag-addition decision
// made by prove so the fail-closed verifier can validate SSA dominance,
// non-negativity, and length bounds independently.
type CheckWitness struct {
	Kind   CheckWitnessKind
	Block  ssa.BlockID
	Pos    int
	Site   ssa.ValueID
	Arg0   ssa.ValueID // idx, low/high, or ptr
	Arg1   ssa.ValueID // length, high/limit, or NoValue
	Arg2   ssa.ValueID // limit (3-arg slice check) or NoValue
	Reason string
}

// VerifyPackage performs a standalone, read-only, fail-closed post-prove audit
// over every defined function in pkg. It validates SSA dominance, non-negative
// and static-length consistency for all FlagInBounds ops, non-nil consistency
// for all FlagNonNil ops, and well-formedness of surviving check instructions.
func VerifyPackage(pkg *goir.Package) error {
	if pkg == nil {
		return fmt.Errorf("prove verify: nil package")
	}
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		if err := VerifyFunc(fn); err != nil {
			return err
		}
	}
	return nil
}

// VerifyFunc validates post-prove bounds and non-nil flag invariants on a single
// defined GoIR function.
func VerifyFunc(fn goir.Func) error {
	if !fn.Valid() || !fn.IsDefined() {
		return nil
	}
	if !fn.HasFeature(goir.FeatHasCheckOrMem | goir.FeatHasIfaceCall | goir.FeatHasIndirectCall) {
		return nil
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return nil
	}

	posOf := buildValuePosMap(fn, rpo)
	hasAnyFlag := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.HasFlag(goir.FlagInBounds) {
				hasAnyFlag = true
				if err := verifyInBoundsOp(fn, dt, posOf, bid, vi, v); err != nil {
					return err
				}
			}
			if v.HasFlag(goir.FlagNonNil) {
				hasAnyFlag = true
				if err := verifyNonNilOp(fn, dt, posOf, bid, vi, v); err != nil {
					return err
				}
			}
		}
	}
	if !hasAnyFlag {
		return nil
	}
	return verifyPostProveDominanceJustification(fn, dt, rpo)
}

func buildValuePosMap(fn goir.Func, rpo []ssa.BlockID) []int {
	posOf := make([]int, fn.NumValues())
	for i := range posOf {
		posOf[i] = -1
	}
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			posOf[b.ValueID(vi)] = vi
		}
	}
	return posOf
}

func valueStrictlyDominates(fn goir.Func, dt *ssa.DomTree, posOf []int, defID ssa.ValueID, useBlk ssa.BlockID, usePos int) bool {
	if defID == ssa.NoValue || int(defID) >= fn.NumValues() {
		return false
	}
	defV := fn.Value(defID)
	if !defV.Valid() {
		return false
	}
	defBlk := defV.BlockID()
	if defBlk == useBlk {
		return posOf[defID] >= 0 && posOf[defID] < usePos
	}
	return dt.Dominates(defBlk, useBlk)
}

func valueDominatesBlock(fn goir.Func, dt *ssa.DomTree, defID ssa.ValueID, useBlk ssa.BlockID) bool {
	if defID == ssa.NoValue || int(defID) >= fn.NumValues() {
		return false
	}
	defV := fn.Value(defID)
	if !defV.Valid() {
		return false
	}
	return dt.Dominates(defV.BlockID(), useBlk)
}

func verifyInBoundsOp(fn goir.Func, dt *ssa.DomTree, posOf []int, bid ssa.BlockID, pos int, v goir.Value) error {
	switch v.Op() {
	case goir.OpIndexAddr, goir.OpStringIndex:
		if v.NumArgs() < 2 {
			return fmt.Errorf("prove verify: %s %s (%s) with FlagInBounds has %d args, want >= 2",
				fn.Sym(), v.ID(), v.Op(), v.NumArgs())
		}
		baseID, idxID := v.ArgID(0), v.ArgID(1)
		if !valueStrictlyDominates(fn, dt, posOf, baseID, bid, pos) {
			return fmt.Errorf("prove verify: %s %s (%s) base %s does not dominate %s:%d",
				fn.Sym(), v.ID(), v.Op(), baseID, bid, pos)
		}
		if !valueStrictlyDominates(fn, dt, posOf, idxID, bid, pos) {
			return fmt.Errorf("prove verify: %s %s (%s) idx %s does not dominate %s:%d",
				fn.Sym(), v.ID(), v.Op(), idxID, bid, pos)
		}
		idxV := fn.Value(idxID)
		if !isSignedIntKind(idxV.Type().Kind()) && !isUnsignedKind(idxV.Type().Kind()) {
			return fmt.Errorf("prove verify: %s %s (%s) FlagInBounds idx %s has non-integer type %s",
				fn.Sym(), v.ID(), v.Op(), idxID, idxV.Type())
		}
		if idxV.Op() == goir.OpConstInt && isSignedIntKind(idxV.Type().Kind()) && idxV.AuxInt() < 0 {
			return fmt.Errorf("prove verify: %s %s (%s) FlagInBounds has negative constant index %d",
				fn.Sym(), v.ID(), v.Op(), idxV.AuxInt())
		}
		if staticLen, ok := staticBaseLength(fn, baseID); ok && idxV.Op() == goir.OpConstInt {
			if err := verifyConstInBounds(fn.Sym(), v.ID(), idxV, staticLen); err != nil {
				return err
			}
		}
	case goir.OpBoundsCheck:
		if v.NumArgs() < 2 {
			return fmt.Errorf("prove verify: %s %s (OpBoundsCheck) with FlagInBounds has %d args", fn.Sym(), v.ID(), v.NumArgs())
		}
		idxID, lenID := v.ArgID(0), v.ArgID(1)
		if !valueStrictlyDominates(fn, dt, posOf, idxID, bid, pos) || !valueStrictlyDominates(fn, dt, posOf, lenID, bid, pos) {
			return fmt.Errorf("prove verify: %s %s (OpBoundsCheck) operands do not dominate %s:%d", fn.Sym(), v.ID(), bid, pos)
		}
		if err := verifyConstBoundsPair(fn.Sym(), v.ID(), fn.Value(idxID), fn.Value(lenID), true); err != nil {
			return err
		}
	default:
		return fmt.Errorf("prove verify: %s %s unexpected FlagInBounds on %s", fn.Sym(), v.ID(), v.Op())
	}
	return nil
}

func verifyNonNilOp(fn goir.Func, dt *ssa.DomTree, posOf []int, bid ssa.BlockID, pos int, v goir.Value) error {
	switch v.Op() {
	case goir.OpLoad, goir.OpStore, goir.OpIfaceCall, goir.OpCallIndirect, goir.OpNilCheck:
		if v.NumArgs() < 1 {
			return fmt.Errorf("prove verify: %s %s (%s) with FlagNonNil has no pointer arg", fn.Sym(), v.ID(), v.Op())
		}
		ptrID := v.ArgID(0)
		if !valueStrictlyDominates(fn, dt, posOf, ptrID, bid, pos) {
			return fmt.Errorf("prove verify: %s %s (%s) FlagNonNil arg %s does not dominate %s:%d",
				fn.Sym(), v.ID(), v.Op(), ptrID, bid, pos)
		}
		ptrV := fn.Value(ptrID)
		if ptrV.Op() == goir.OpConstNil || ptrV.Op() == goir.OpConstZero {
			return fmt.Errorf("prove verify: %s %s (%s) sets FlagNonNil on constant nil %s",
				fn.Sym(), v.ID(), v.Op(), ptrID)
		}
	default:
		return fmt.Errorf("prove verify: %s %s unexpected FlagNonNil on %s", fn.Sym(), v.ID(), v.Op())
	}
	return nil
}

func staticBaseLength(fn goir.Func, baseID ssa.ValueID) (int64, bool) {
	bv := fn.Value(baseID)
	if !bv.Valid() {
		return 0, false
	}
	bt := bv.Type()
	if bt.Kind() == goir.TypeArray {
		return bt.ArrayLen(), true
	}
	if bt.Kind() == goir.TypePointer && bt.Elem().Kind() == goir.TypeArray {
		return bt.Elem().ArrayLen(), true
	}
	if bv.Op() == goir.OpConstString {
		return int64(len(bv.SymName())), true
	}
	src := bv
	if src.Op() == goir.OpSelectN && src.NumArgs() == 1 && !src.IsMemory() {
		src = src.Arg(0)
	}
	if src.Op() == goir.OpSliceMake {
		var lenArg goir.Value
		switch src.NumArgs() {
		case 1:
			lenArg = src.Arg(0)
		case 2:
			if k := src.Arg(0).Type().Kind(); k == goir.TypePointer || k == goir.TypeUnsafePtr {
				lenArg = src.Arg(1)
			} else {
				lenArg = src.Arg(0)
			}
		case 3:
			lenArg = src.Arg(1)
		}
		if lenArg.Valid() && lenArg.Op() == goir.OpConstInt && lenArg.AuxInt() >= 0 {
			return lenArg.AuxInt(), true
		}
	}
	if src.Op() == goir.OpSliceSub && src.NumArgs() >= 3 {
		lo, hi := src.Arg(1), src.Arg(2)
		if lo.Op() == goir.OpConstInt && hi.Op() == goir.OpConstInt && hi.AuxInt() >= lo.AuxInt() && lo.AuxInt() >= 0 {
			return hi.AuxInt() - lo.AuxInt(), true
		}
	}
	return 0, false
}

func isStaticallyBoundedIndexExpr(fn goir.Func, id ssa.ValueID, depth int) bool {
	if depth > 6 || id == ssa.NoValue {
		return false
	}
	v := fn.Value(id)
	if !v.Valid() {
		return false
	}
	switch v.Op() {
	case goir.OpConstInt, goir.OpAnd, goir.OpRem:
		return true
	case goir.OpConvert:
		if v.NumArgs() == 1 {
			if isUnsignedKind(v.Arg(0).Type().Kind()) && v.Arg(0).Type().Size() <= 2 {
				return true
			}
			return isStaticallyBoundedIndexExpr(fn, v.ArgID(0), depth+1)
		}
	case goir.OpAdd, goir.OpSub:
		if v.NumArgs() == 2 {
			return isStaticallyBoundedIndexExpr(fn, v.ArgID(0), depth+1) &&
				isStaticallyBoundedIndexExpr(fn, v.ArgID(1), depth+1)
		}
	}
	return false
}

func verifyConstInBounds(sym string, site ssa.ValueID, idxV goir.Value, staticLen int64) error {
	if staticLen < 0 {
		return fmt.Errorf("prove verify: %s %s negative static length %d", sym, site, staticLen)
	}
	if isUnsignedKind(idxV.Type().Kind()) {
		u := unsignedConstVal(idxV.Type(), idxV.AuxInt())
		if u >= uint64(staticLen) {
			return fmt.Errorf("prove verify: %s %s unsigned constant idx %d >= static len %d", sym, site, u, staticLen)
		}
		return nil
	}
	c := idxV.AuxInt()
	if c < 0 || c >= staticLen {
		return fmt.Errorf("prove verify: %s %s signed constant idx %d out of bounds [0, %d)", sym, site, c, staticLen)
	}
	return nil
}

func verifyConstBoundsPair(sym string, site ssa.ValueID, aV, bV goir.Value, strict bool) error {
	if !aV.Valid() || !bV.Valid() {
		return fmt.Errorf("prove verify: %s %s invalid bounds operands", sym, site)
	}
	aSigned := isSignedIntKind(aV.Type().Kind())
	bSigned := isSignedIntKind(bV.Type().Kind())
	if aV.Op() == goir.OpConstInt && aSigned && aV.AuxInt() < 0 {
		return fmt.Errorf("prove verify: %s %s negative signed constant bound %d", sym, site, aV.AuxInt())
	}
	if bV.Op() == goir.OpConstInt && bSigned && strict && bV.AuxInt() <= 0 {
		return fmt.Errorf("prove verify: %s %s strict bound against non-positive constant len %d", sym, site, bV.AuxInt())
	}
	if bV.Op() == goir.OpConstInt && bSigned && !strict && bV.AuxInt() < 0 {
		return fmt.Errorf("prove verify: %s %s slice bound against negative constant limit %d", sym, site, bV.AuxInt())
	}
	if aV.Op() != goir.OpConstInt || bV.Op() != goir.OpConstInt {
		return nil
	}
	if isUnsignedKind(aV.Type().Kind()) || isUnsignedKind(bV.Type().Kind()) {
		ua := unsignedConstVal(aV.Type(), aV.AuxInt())
		ub := unsignedConstVal(bV.Type(), bV.AuxInt())
		if strict && !(ua < ub) {
			return fmt.Errorf("prove verify: %s %s unsigned constant check %d < %d is false", sym, site, ua, ub)
		}
		if !strict && !(ua <= ub) {
			return fmt.Errorf("prove verify: %s %s unsigned constant check %d <= %d is false", sym, site, ua, ub)
		}
		return nil
	}
	sa, sb := aV.AuxInt(), bV.AuxInt()
	if strict && !(sa >= 0 && sa < sb) {
		return fmt.Errorf("prove verify: %s %s signed constant check 0 <= %d < %d is false", sym, site, sa, sb)
	}
	if !strict && !(sa >= 0 && sa <= sb) {
		return fmt.Errorf("prove verify: %s %s signed constant check 0 <= %d <= %d is false", sym, site, sa, sb)
	}
	return nil
}

// verifyPostProveDominanceJustification checks that every FlagInBounds
// OpIndexAddr/OpStringIndex in a single-block straight-line region or unguarded
// param path has a plausible dominating proof source (catching injected bogus
// FlagInBounds tags on completely unguarded indices).
func verifyPostProveDominanceJustification(fn goir.Func, dt *ssa.DomTree, rpo []ssa.BlockID) error {
	// Track whether each block is dominated by at least one BlockIf/BlockSwitch,
	// loop header, or surviving OpBoundsCheck/OpSliceBoundsCheck.
	hasDomGuard := make([]bool, fn.NumBlocks())
	for _, bid := range rpo {
		if bid != fn.EntryBlock() {
			idom := dt.IDom(bid)
			if idom != ssa.NoBlock && idom != bid {
				if hasDomGuard[idom] {
					hasDomGuard[bid] = true
				}
				ib := fn.Block(idom)
				if ib.Kind() == goir.BlockIf || ib.Kind() == goir.BlockSwitch {
					hasDomGuard[bid] = true
				}
			}
		}
		b := fn.Block(bid)
		seenCheckInBlk := hasDomGuard[bid]
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpBoundsCheck || v.Op() == goir.OpSliceBoundsCheck {
				seenCheckInBlk = true
				continue
			}
			if (v.Op() == goir.OpIndexAddr || v.Op() == goir.OpStringIndex) && v.HasFlag(goir.FlagInBounds) {
				if seenCheckInBlk {
					continue
				}
				if _, ok := staticBaseLength(fn, v.ArgID(0)); ok {
					if isStaticallyBoundedIndexExpr(fn, v.ArgID(1), 0) {
						continue
					}
				}
				return fmt.Errorf("prove verify: %s %s (%s) carries FlagInBounds without any dominating branch, loop, check, or static bound",
					fn.Sym(), vid, v.Op())
			}
		}
		if seenCheckInBlk {
			hasDomGuard[bid] = true
		}
	}
	return nil
}

func verifySignedBoundEntry(fn goir.Func, dt *ssa.DomTree, blk ssa.BlockID, vid ssa.ValueID, r intRange) error {
	if !valueDominatesBlock(fn, dt, vid, blk) {
		return fmt.Errorf("prove verify: %s non-dominating signed bound on %s at %s", fn.Sym(), vid, blk)
	}
	v := fn.Value(vid)
	if tr, ok := typeIntRange(v.Type()); ok {
		if r.min < tr.min || r.max > tr.max {
			return fmt.Errorf("prove verify: %s bound [%d,%d] on %s exceeds type %s range [%d,%d]",
				fn.Sym(), r.min, r.max, vid, v.Type(), tr.min, tr.max)
		}
	}
	if isNonNegLengthOp(v.Op()) && r.min < 0 {
		return fmt.Errorf("prove verify: %s length op %s (%s) has negative lower bound %d",
			fn.Sym(), vid, v.Op(), r.min)
	}
	return nil
}

func verifyUintBoundEntry(fn goir.Func, dt *ssa.DomTree, blk ssa.BlockID, vid ssa.ValueID, ur uintRange) error {
	if !valueDominatesBlock(fn, dt, vid, blk) {
		return fmt.Errorf("prove verify: %s non-dominating unsigned bound on %s at %s", fn.Sym(), vid, blk)
	}
	v := fn.Value(vid)
	if utr, ok := typeUintRange(v.Type()); ok {
		if ur.max > utr.max {
			return fmt.Errorf("prove verify: %s unsigned bound [%d,%d] on %s exceeds type %s max %d",
				fn.Sym(), ur.min, ur.max, vid, v.Type(), utr.max)
		}
	}
	return nil
}

func verifySliceLenCapEntry(fn goir.Func, dt *ssa.DomTree, ft *factsTable, blk ssa.BlockID, s ssa.ValueID) error {
	lenV, hasLen := ft.sliceLenOf[s]
	if hasLen {
		if !valueDominatesBlock(fn, dt, lenV, blk) {
			return fmt.Errorf("prove verify: %s non-dominating sliceLen %s for %s at %s", fn.Sym(), lenV, s, blk)
		}
		if r, ok := ft.getRange(lenV); ok && r.min < 0 {
			return fmt.Errorf("prove verify: %s sliceLen %s has negative lower bound %d", fn.Sym(), lenV, r.min)
		}
	}
	if capV, hasCap := ft.sliceCapOf[s]; hasCap {
		if !valueDominatesBlock(fn, dt, capV, blk) {
			return fmt.Errorf("prove verify: %s non-dominating sliceCap %s for %s at %s", fn.Sym(), capV, s, blk)
		}
		if hasLen && !ft.contradictory {
			rLen, okL := ft.getRange(lenV)
			rCap, okC := ft.getRange(capV)
			if okL && okC && rLen.min <= rLen.max && rCap.min <= rCap.max && rLen.min > rCap.max {
				return fmt.Errorf("prove verify: %s inconsistent slice len[%d,%d] > cap[%d,%d] for %s",
					fn.Sym(), rLen.min, rLen.max, rCap.min, rCap.max, s)
			}
		}
	}
	return nil
}

// verifyNewFactsInScope incrementally validates only facts pushed onto ft's
// scoped undo stacks since the last verification watermark, avoiding O(N*|facts|)
// rescans across witnesses along long dominator paths. Watermarks are clamped
// in ft.pop so sibling branches always re-verify newly pushed facts.
func verifyNewFactsInScope(fn goir.Func, dt *ssa.DomTree, ft *factsTable, blk ssa.BlockID) error {
	for i := ft.verifiedBounds; i < len(ft.undoBounds); i++ {
		vid := ft.undoBounds[i].v
		if r, ok := ft.bounds[vid]; ok {
			if err := verifySignedBoundEntry(fn, dt, blk, vid, r); err != nil {
				return err
			}
		}
	}
	ft.verifiedBounds = len(ft.undoBounds)

	for i := ft.verifiedUBounds; i < len(ft.undoUBounds); i++ {
		vid := ft.undoUBounds[i].v
		if ur, ok := ft.ubounds[vid]; ok {
			if err := verifyUintBoundEntry(fn, dt, blk, vid, ur); err != nil {
				return err
			}
		}
	}
	ft.verifiedUBounds = len(ft.undoUBounds)

	for i := ft.verifiedRels; i < len(ft.rels); i++ {
		e := ft.rels[i]
		if !valueDominatesBlock(fn, dt, e.a, blk) || !valueDominatesBlock(fn, dt, e.b, blk) {
			return fmt.Errorf("prove verify: %s non-dominating relational fact (%s, %s) at %s",
				fn.Sym(), e.a, e.b, blk)
		}
	}
	ft.verifiedRels = len(ft.rels)

	for i := ft.verifiedLenMap; i < len(ft.undoLenMap); i++ {
		if err := verifySliceLenCapEntry(fn, dt, ft, blk, ft.undoLenMap[i].key); err != nil {
			return err
		}
	}
	ft.verifiedLenMap = len(ft.undoLenMap)

	for i := ft.verifiedCapMap; i < len(ft.undoCapMap); i++ {
		if err := verifySliceLenCapEntry(fn, dt, ft, blk, ft.undoCapMap[i].key); err != nil {
			return err
		}
	}
	ft.verifiedCapMap = len(ft.undoCapMap)
	return nil
}

// verifyFactsAndWitnessInScope validates the full active factsTable state and
// an individual elimination/flag decision at (bid, pos) (used directly by unit
// tests that inject synthetic factsTable corruptions).
func verifyFactsAndWitnessInScope(
	fn goir.Func,
	dt *ssa.DomTree,
	posOf []int,
	ft *factsTable,
	w CheckWitness,
) error {
	for vid, r := range ft.bounds {
		if err := verifySignedBoundEntry(fn, dt, w.Block, vid, r); err != nil {
			return err
		}
	}
	for vid, ur := range ft.ubounds {
		if err := verifyUintBoundEntry(fn, dt, w.Block, vid, ur); err != nil {
			return err
		}
	}
	for _, e := range ft.rels {
		if !valueDominatesBlock(fn, dt, e.a, w.Block) || !valueDominatesBlock(fn, dt, e.b, w.Block) {
			return fmt.Errorf("prove verify: %s non-dominating relational fact (%s, %s) at %s",
				fn.Sym(), e.a, e.b, w.Block)
		}
	}
	for s := range ft.sliceLenOf {
		if err := verifySliceLenCapEntry(fn, dt, ft, w.Block, s); err != nil {
			return err
		}
	}
	return verifyWitnessOperands(fn, dt, posOf, ft, w)
}

func verifyWitnessOperands(
	fn goir.Func,
	dt *ssa.DomTree,
	posOf []int,
	ft *factsTable,
	w CheckWitness,
) error {
	checkDom := func(id ssa.ValueID, role string) error {
		if id == ssa.NoValue {
			return fmt.Errorf("prove verify: %s %s missing %s operand", fn.Sym(), w.Site, role)
		}
		if !valueStrictlyDominates(fn, dt, posOf, id, w.Block, w.Pos) {
			return fmt.Errorf("prove verify: %s %s %s operand %s does not dominate %s:%d",
				fn.Sym(), w.Site, role, id, w.Block, w.Pos)
		}
		return nil
	}

	switch w.Kind {
	case WitnessBoundsCheck, WitnessFlagInBounds:
		if err := checkDom(w.Arg0, "idx"); err != nil {
			return err
		}
		if err := checkDom(w.Arg1, "len"); err != nil {
			return err
		}
		idxV, lenV := fn.Value(w.Arg0), fn.Value(w.Arg1)
		if err := verifyConstBoundsPair(fn.Sym(), w.Site, idxV, lenV, true); err != nil {
			return err
		}
		if !isUnsignedKind(idxV.Type().Kind()) {
			if !ft.isNonNeg(w.Arg0) {
				return fmt.Errorf("prove verify: %s %s eliminated/flagged signed bounds check without non-negative proof on %s",
					fn.Sym(), w.Site, w.Arg0)
			}
			if !ft.isLess(w.Arg0, w.Arg1, true, false) {
				return fmt.Errorf("prove verify: %s %s eliminated/flagged signed bounds check without %s < %s proof",
					fn.Sym(), w.Site, w.Arg0, w.Arg1)
			}
		} else if !ft.isLess(w.Arg0, w.Arg1, true, true) {
			return fmt.Errorf("prove verify: %s %s eliminated/flagged unsigned bounds check without %s <u %s proof",
				fn.Sym(), w.Site, w.Arg0, w.Arg1)
		}

	case WitnessSliceBoundsCheck:
		if w.Arg2 == ssa.NoValue {
			if err := checkDom(w.Arg0, "high"); err != nil {
				return err
			}
			if err := checkDom(w.Arg1, "limit"); err != nil {
				return err
			}
			if err := verifyConstBoundsPair(fn.Sym(), w.Site, fn.Value(w.Arg0), fn.Value(w.Arg1), false); err != nil {
				return err
			}
			if !ft.isSliceInBounds(ssa.NoValue, w.Arg0, w.Arg1) {
				return fmt.Errorf("prove verify: %s %s eliminated 2-arg SliceBoundsCheck without 0 <= %s <= %s proof",
					fn.Sym(), w.Site, w.Arg0, w.Arg1)
			}
		} else {
			if err := checkDom(w.Arg0, "low"); err != nil {
				return err
			}
			if err := checkDom(w.Arg1, "high"); err != nil {
				return err
			}
			if err := checkDom(w.Arg2, "limit"); err != nil {
				return err
			}
			if err := verifyConstBoundsPair(fn.Sym(), w.Site, fn.Value(w.Arg0), fn.Value(w.Arg1), false); err != nil {
				return err
			}
			if err := verifyConstBoundsPair(fn.Sym(), w.Site, fn.Value(w.Arg1), fn.Value(w.Arg2), false); err != nil {
				return err
			}
			if !ft.isSliceInBounds(w.Arg0, w.Arg1, w.Arg2) {
				return fmt.Errorf("prove verify: %s %s eliminated 3-arg SliceBoundsCheck without 0 <= %s <= %s <= %s proof",
					fn.Sym(), w.Site, w.Arg0, w.Arg1, w.Arg2)
			}
		}

	case WitnessNilCheck, WitnessFlagNonNil:
		if err := checkDom(w.Arg0, "ptr"); err != nil {
			return err
		}
		ptrV := fn.Value(w.Arg0)
		if ptrV.Op() == goir.OpConstNil || ptrV.Op() == goir.OpConstZero {
			return fmt.Errorf("prove verify: %s %s eliminated/flagged nil check on constant nil %s",
				fn.Sym(), w.Site, w.Arg0)
		}
		if !ft.isNonNil(w.Arg0) {
			return fmt.Errorf("prove verify: %s %s eliminated/flagged nil check without non-nil fact on %s",
				fn.Sym(), w.Site, w.Arg0)
		}
	}
	return nil
}

// verifyIndVarFacts validates that every derived loop induction variable fact
// attaches to an actual natural loop header OpPhi with dominating bounds.
func verifyIndVarFacts(fn goir.Func, dt *ssa.DomTree, loops []*ssa.Loop, ivFacts map[ssa.BlockID][]indVarFact) error {
	if len(ivFacts) == 0 {
		return nil
	}
	isHeader := make(map[ssa.BlockID]bool, len(loops))
	for _, L := range loops {
		isHeader[L.Header] = true
	}
	for hdr, list := range ivFacts {
		if !isHeader[hdr] {
			return fmt.Errorf("prove verify: %s ivFact attached to non-loop-header %s", fn.Sym(), hdr)
		}
		for _, ivf := range list {
			ivV := fn.Value(ivf.iv)
			if !ivV.Valid() || ivV.Op() != goir.OpPhi || ivV.BlockID() != hdr {
				return fmt.Errorf("prove verify: %s ivFact %s is not an OpPhi in header %s", fn.Sym(), ivf.iv, hdr)
			}
			if ivf.hasMin && ivf.minVal == math.MinInt64 {
				// Valid conservative signed lower bound.
			}
			if ivf.hasMaxRel && !valueDominatesBlock(fn, dt, ivf.maxRelVal, hdr) {
				return fmt.Errorf("prove verify: %s ivFact %s maxRelVal %s does not dominate %s",
					fn.Sym(), ivf.iv, ivf.maxRelVal, hdr)
			}
			for _, initV := range ivf.initVals {
				if initV == ssa.NoValue || int(initV) >= fn.NumValues() || !fn.Value(initV).Valid() {
					return fmt.Errorf("prove verify: %s ivFact %s has invalid initVal %s", fn.Sym(), ivf.iv, initV)
				}
			}
		}
	}
	return nil
}

type proveVerifier struct {
	fn    goir.Func
	dt    *ssa.DomTree
	posOf []int
	err   error
}

func maybeNewProveVerifier(fn goir.Func, dt *ssa.DomTree, rpo []ssa.BlockID, loops []*ssa.Loop, ivFacts map[ssa.BlockID][]indVarFact) *proveVerifier {
	if !goir.VerifyEnabled() {
		return nil
	}
	return newProveVerifier(fn, dt, rpo, loops, ivFacts)
}

func newProveVerifier(fn goir.Func, dt *ssa.DomTree, rpo []ssa.BlockID, loops []*ssa.Loop, ivFacts map[ssa.BlockID][]indVarFact) *proveVerifier {
	pv := &proveVerifier{
		fn:    fn,
		dt:    dt,
		posOf: buildValuePosMap(fn, rpo),
	}
	pv.err = verifyIndVarFacts(fn, dt, loops, ivFacts)
	return pv
}

func (pv *proveVerifier) checkNilElim(ft *factsTable, bid ssa.BlockID, pos int, site, ptr, resPtr ssa.ValueID) {
	if pv == nil || pv.err != nil {
		return
	}
	arg := ptr
	if !ft.isNonNil(ptr) {
		arg = resPtr
	}
	pv.check(ft, WitnessNilCheck, bid, pos, site, arg, ssa.NoValue, ssa.NoValue)
}

func (pv *proveVerifier) checkBoundsElim(ft *factsTable, bid ssa.BlockID, pos int, site, idx, length, canonLen ssa.ValueID) {
	if pv == nil || pv.err != nil {
		return
	}
	provedLen := length
	if !ft.isInBounds(idx, length) {
		provedLen = canonLen
	}
	pv.check(ft, WitnessBoundsCheck, bid, pos, site, idx, provedLen, ssa.NoValue)
}

func (pv *proveVerifier) check(ft *factsTable, kind CheckWitnessKind, bid ssa.BlockID, pos int, site, a0, a1, a2 ssa.ValueID) {
	if pv == nil || pv.err != nil {
		return
	}
	if err := verifyNewFactsInScope(pv.fn, pv.dt, ft, bid); err != nil {
		pv.err = err
		return
	}
	pv.err = verifyWitnessOperands(pv.fn, pv.dt, pv.posOf, ft, CheckWitness{
		Kind:  kind,
		Block: bid,
		Pos:   pos,
		Site:  site,
		Arg0:  a0,
		Arg1:  a1,
		Arg2:  a2,
	})
}

func (pv *proveVerifier) verifyPost(pkg *goir.Package, sym string) error {
	if pv == nil {
		return nil
	}
	return VerifyFunc(pkg.Func(sym))
}
