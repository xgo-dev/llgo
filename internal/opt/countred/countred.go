// Package countred implements a Stage 4 GoIR loop optimization pass that
// strip-mines innermost counted narrow-memory loops carrying 64-bit 0/1
// counting reductions (`acc += 0|1`) into overflow-free uint8 chunks (chunk=224).
//
// On 64-bit targets Go's `int` is i64, forcing LLVM's LoopVectorize on byte
// scans (e.g. ASCII case conversion with a change counter) to widen <16 x i1>
// predicates into 8 <2 x i64> accumulators. Strip-mining into uint8 chunks
// (max sum 224 <= 255) preserves exact 64-bit results for every input while
// unlocking single-instruction <16 x i8> vector accumulation (sub.16b / psubb)
// with 2x interleaving on ARM64 NEON and x86-64 AVX2.
package countred

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// countChunkSize is a multiple of 32 (matching 2x16B NEON and 32B AVX2) and
// strictly <= 255 so a uint8 chunk counter summing at most +1 per iteration
// can never overflow.
const (
	countChunkSize int64 = 224
	maxBodyVals          = 48
	maxRedDepth          = 4
)

// Options configures the narrow counting-reduction strip-mining pass.
type Options struct {
	Cache *ssa.Cache
}

type countRedTarget struct {
	phiID     ssa.ValueID
	backVal   ssa.ValueID
	origTID   goir.TypeID
	redVals   map[ssa.ValueID]bool // SSA values inside L narrowed to uint8
	addConst1 map[ssa.ValueID]bool // OpAdd(x, 1) values whose const-1 arg becomes uint8(1)
	deltaBool map[ssa.ValueID]bool // OpConvert(bool -> int64) narrowed to OpConvert(bool -> uint8)
}

type countRedPlan struct {
	loop      *ssa.Loop
	header    ssa.BlockID
	bodySucc  ssa.BlockID
	exitSucc  ssa.BlockID
	latch     ssa.BlockID
	ivPhi     ssa.ValueID
	boundVal  ssa.ValueID
	cmpOp     goir.Op // Canonicalized: OpCmpLT (iv < bound) or OpCmpLE (iv <= bound)
	signed    bool
	bits      int
	bodyMemOp bool
	inLoop    map[ssa.BlockID]bool
	targets   []*countRedTarget
	redOwner  map[ssa.ValueID]*countRedTarget
}

type countTypes struct {
	boolTID goir.TypeID
	u8TID   goir.TypeID
	memTID  goir.TypeID
}

func resolveCountTypes(pkg *goir.Package) countTypes {
	t := countTypes{memTID: pkg.MemType()}
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		ty := pkg.Type(id)
		if ty.Name() != "" {
			continue
		}
		switch ty.Kind() {
		case goir.TypeBool:
			if t.boolTID == 0 {
				t.boolTID = id
			}
		case goir.TypeUint8:
			if t.u8TID == 0 {
				t.u8TID = id
			}
		}
	}
	if t.boolTID == 0 {
		t.boolTID = pkg.AddBasicType(goir.TypeBool)
	}
	if t.u8TID == 0 {
		t.u8TID = pkg.AddBasicType(goir.TypeUint8)
	}
	return t
}

// Run analyzes all defined functions in mutable working package pkg and
// strip-mines eligible innermost counted narrow-memory 64-bit counting loops.
func Run(pkg *goir.Package, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("countred: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("countred: expected mutable working package")
	}
	if pkg.WordSize() < 8 {
		return nil
	}

	var ct countTypes
	ctReady := false
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() || !fn.HasLoops() {
			continue
		}
		dt := fn.DomTreeWithCache(opts.Cache)
		rpo := dt.RPO()
		if len(rpo) == 0 {
			continue
		}
		loops := fn.Loops()
		if len(loops) == 0 {
			continue
		}
		irred := goir.FindIrreducibleCycleEntries(fn, dt)
		plans := selectCountRedLoops(pkg, fn, dt, rpo, loops, irred)
		if len(plans) == 0 {
			continue
		}
		if !ctReady {
			ct = resolveCountTypes(pkg)
			ctReady = true
		}
		rewriteCountRedFunc(pkg, fn, dt, rpo, plans, ct)
	}
	return nil
}

func selectCountRedLoops(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	loops []*ssa.Loop,
	irred map[ssa.BlockID]bool,
) map[ssa.BlockID]*countRedPlan {
	hasChild := make(map[*ssa.Loop]bool, len(loops))
	for _, L := range loops {
		if L.Parent != nil {
			hasChild[L.Parent] = true
		}
	}
	reachable := make([]bool, fn.NumBlocks())
	rpoPos := make([]int, fn.NumBlocks())
	for idx, b := range rpo {
		reachable[b] = true
		rpoPos[b] = idx
	}

	var usedOutsideDef []bool
	var allUses [][]ssa.ValueID
	var blkCtrlUses [][]ssa.BlockID
	var plans map[ssa.BlockID]*countRedPlan

	for _, L := range loops {
		if irred[L.Header] || hasChild[L] {
			continue
		}
		pl := analyzeCountRedLoop(pkg, fn, dt, L, reachable, rpoPos, irred, &usedOutsideDef, &allUses, &blkCtrlUses)
		if pl == nil {
			continue
		}
		if plans == nil {
			plans = make(map[ssa.BlockID]*countRedPlan, 2)
		}
		plans[L.Header] = pl
	}
	return plans
}

func isScalarOrPtrType(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeBool,
		goir.TypeInt, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeUint, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUintptr,
		goir.TypeFloat32, goir.TypeFloat64,
		goir.TypePointer, goir.TypeUnsafePtr:
		return true
	}
	return false
}

func isUnsignedIntType(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeUint, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUintptr:
		return true
	}
	return false
}

// isNonTrappingPureOp reports whether v is a pure, non-memory GoIR operation
// guaranteed never to panic, fault, or trap on any operand values.
func isNonTrappingPureOp(v goir.Value) bool {
	if v.IsMemory() || goir.IsLocalSafepointValue(v) {
		return false
	}
	switch v.Op() {
	case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
		goir.OpConstNil, goir.OpConstZero, goir.OpGlobalAddr, goir.OpFuncAddr, goir.OpUndef,
		goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
		goir.OpAdd, goir.OpSub, goir.OpMul, goir.OpNeg,
		goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot, goir.OpNot,
		goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE,
		goir.OpSliceMake, goir.OpSliceLen, goir.OpSliceCap, goir.OpSlicePtr,
		goir.OpStringLen, goir.OpStringPtr, goir.OpIfaceData, goir.OpIfaceType,
		goir.OpMakeTuple, goir.OpSelectN:
		return true
	case goir.OpShl, goir.OpShr:
		if v.NumArgs() != 2 {
			return false
		}
		amt := v.Arg(1)
		return isUnsignedIntType(amt.Type()) || (amt.Op() == goir.OpConstInt && amt.AuxInt() >= 0)
	case goir.OpConvert:
		return v.NumArgs() == 1 && isScalarOrPtrType(v.Type()) && isScalarOrPtrType(v.Arg(0).Type())
	}
	return false
}

func isNarrowMemType(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	if goir.IsTupleWithTrailingMem(t) {
		t = t.TupleElem(0)
	}
	switch t.Kind() {
	case goir.TypeUint8, goir.TypeInt8, goir.TypeBool, goir.TypeUint16, goir.TypeInt16:
		return true
	}
	return false
}

func isCountRedSafeOp(v goir.Value) bool {
	switch v.Op() {
	case goir.OpPhi, goir.OpLoad, goir.OpStore:
		return true
	}
	return isNonTrappingPureOp(v)
}

func analyzeCountRedLoop(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	L *ssa.Loop,
	reachable []bool,
	rpoPos []int,
	irred map[ssa.BlockID]bool,
	usedOutsideDef *[]bool,
	allUses *[][]ssa.ValueID,
	blkCtrlUses *[][]ssa.BlockID,
) *countRedPlan {
	if len(L.Latches) != 1 || len(L.Exits) != 1 || L.Exits[0] != L.Header {
		return nil
	}
	h := L.Header
	latch := L.Latches[0]
	if latch == h {
		return nil
	}
	hBlk := fn.Block(h)
	lBlk := fn.Block(latch)
	if hBlk.Kind() != goir.BlockIf || lBlk.Kind() != goir.BlockPlain || lBlk.Succ(0) != h {
		return nil
	}

	inLoop := make(map[ssa.BlockID]bool, len(L.Blocks))
	for _, b := range L.Blocks {
		inLoop[b] = true
	}
	for _, bid := range L.Blocks {
		if !dt.Dominates(h, bid) || irred[bid] {
			return nil
		}
		b := fn.Block(bid)
		if bid != h {
			for pi := range b.NumPreds() {
				if p := b.Pred(pi); reachable[p] && !inLoop[p] {
					return nil
				}
			}
		}
		// Require the loop subgraph minus latch->header to be strictly acyclic
		// in RPO order, rejecting irreducible multi-entry cycles inside the body.
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if !inLoop[s] {
				continue
			}
			if bid == latch && s == h {
				continue
			}
			if rpoPos[s] <= rpoPos[bid] {
				return nil
			}
		}
	}

	yesIn := inLoop[hBlk.Succ(0)]
	noIn := inLoop[hBlk.Succ(1)]
	if yesIn == noIn {
		return nil
	}
	bodySucc, exitSucc := hBlk.Succ(0), hBlk.Succ(1)
	if !yesIn {
		bodySucc, exitSucc = exitSucc, bodySucc
	}

	// Verify header non-Phi ops are strictly non-trapping pure ops and
	// non-invariant ops stay inside H (H_outer only runs once per chunk).
	hInv := make(map[ssa.ValueID]bool)
	hVariant := make(map[ssa.ValueID]bool)
	for vi := range hBlk.NumValues() {
		v := hBlk.Value(vi)
		if v.Op() == goir.OpPhi {
			continue
		}
		if !isNonTrappingPureOp(v) {
			return nil
		}
		inv := true
		for ai := range v.NumArgs() {
			arg := v.Arg(ai)
			if arg.BlockID() == h {
				if !hInv[arg.ID()] {
					inv = false
					break
				}
			} else if !dt.Dominates(arg.BlockID(), h) {
				inv = false
				break
			}
		}
		if inv {
			hInv[v.ID()] = true
		} else {
			hVariant[v.ID()] = true
		}
	}
	if len(hVariant) > 0 {
		if *usedOutsideDef == nil {
			*usedOutsideDef = computeUsedOutsideBlock(fn)
		}
		for vid := range hVariant {
			if (*usedOutsideDef)[vid] {
				return nil
			}
		}
	}

	// Verify loop body is small, side-effect-safe, and touches narrow memory.
	bodyMemOp := false
	hasNarrowMem := false
	bodyVals := 0
	for _, bid := range L.Blocks {
		if bid == h {
			continue
		}
		b := fn.Block(bid)
		if b.Kind() == goir.BlockExit {
			return nil
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if !isCountRedSafeOp(v) {
				return nil
			}
			if v.Op() == goir.OpLoad && isNarrowMemType(v.Type()) {
				hasNarrowMem = true
			} else if v.Op() == goir.OpStore && v.NumArgs() >= 2 && isNarrowMemType(v.Arg(1).Type()) {
				hasNarrowMem = true
			}
			if v.Op() != goir.OpPhi {
				bodyVals++
				if bodyVals > maxBodyVals {
					return nil
				}
				if v.IsMemory() {
					bodyMemOp = true
				}
			}
		}
	}
	if !hasNarrowMem {
		return nil
	}

	// Match counted ascending unit-stride IV comparison `iv < bound` or `iv <= bound`.
	cond := fn.Value(hBlk.Control(0))
	op := cond.Op()
	if !yesIn {
		op = goir.InvertCmpOp(op)
	}
	if cond.NumArgs() != 2 {
		return nil
	}
	isLoopInvariant := func(v goir.Value) bool {
		if v.BlockID() == h {
			return hInv[v.ID()]
		}
		return dt.Dominates(v.BlockID(), h)
	}
	lhs, rhs := cond.Arg(0), cond.Arg(1)
	var ivVal, boundVal goir.Value
	if lhs.Op() == goir.OpPhi && lhs.BlockID() == h && isLoopInvariant(rhs) {
		ivVal, boundVal = lhs, rhs
	} else if rhs.Op() == goir.OpPhi && rhs.BlockID() == h && isLoopInvariant(lhs) {
		ivVal, boundVal = rhs, lhs
		op = goir.SwapCmpOp(op)
	} else {
		return nil
	}
	if op != goir.OpCmpLT && op != goir.OpCmpLE {
		return nil
	}
	signed, bits, isInt := goir.IntTypeProps(pkg, ivVal.Type())
	if !isInt || bits < 32 {
		return nil
	}

	latchPredIdx := -1
	for pi := range hBlk.NumPreds() {
		if hBlk.Pred(pi) == latch {
			latchPredIdx = pi
			break
		}
	}
	if latchPredIdx < 0 {
		return nil
	}
	if st, okStep := goir.ExtractConstStep(ivVal.Arg(latchPredIdx), ivVal.ID(), bits); !okStep || st != 1 {
		return nil
	}

	// Find 64-bit counting reduction Phis in header H (distinct from ivVal).
	if *allUses == nil {
		*allUses, *blkCtrlUses = computeValueUses(fn)
	}
	var targets []*countRedTarget
	var redOwner map[ssa.ValueID]*countRedTarget

	for vi := range hBlk.NumValues() {
		phi := hBlk.Value(vi)
		if phi.Op() != goir.OpPhi {
			break
		}
		if phi.IsMemory() || phi.ID() == ivVal.ID() {
			continue
		}
		_, pBits, pIsInt := goir.IntTypeProps(pkg, phi.Type())
		if !pIsInt || pBits != 64 {
			continue
		}
		backID := phi.ArgID(latchPredIdx)
		if backID == phi.ID() {
			continue
		}
		tgt := matchCountReduction(fn, h, phi, backID, inLoop, *allUses, *blkCtrlUses)
		if tgt == nil {
			continue
		}
		// Ensure distinct reductions do not share narrowed values.
		overlap := false
		for vid := range tgt.redVals {
			if redOwner[vid] != nil {
				overlap = true
				break
			}
		}
		if overlap {
			continue
		}
		if redOwner == nil {
			redOwner = make(map[ssa.ValueID]*countRedTarget, len(tgt.redVals))
		}
		for vid := range tgt.redVals {
			redOwner[vid] = tgt
		}
		targets = append(targets, tgt)
	}
	if len(targets) == 0 {
		return nil
	}

	return &countRedPlan{
		loop:      L,
		header:    h,
		bodySucc:  bodySucc,
		exitSucc:  exitSucc,
		latch:     latch,
		ivPhi:     ivVal.ID(),
		boundVal:  boundVal.ID(),
		cmpOp:     op,
		signed:    signed,
		bits:      bits,
		bodyMemOp: bodyMemOp,
		inLoop:    inLoop,
		targets:   targets,
		redOwner:  redOwner,
	}
}

// matchCountReduction verifies that backID computes phi + (0 or 1) along every
// path inside inLoop, and that no intermediate value in the reduction DAG
// escapes or is observed by any non-reduction op inside inLoop.
func matchCountReduction(
	fn goir.Func,
	hdr ssa.BlockID,
	phi goir.Value,
	backID ssa.ValueID,
	inLoop map[ssa.BlockID]bool,
	uses [][]ssa.ValueID,
	ctrlUses [][]ssa.BlockID,
) *countRedTarget {
	tgt := &countRedTarget{
		phiID:   phi.ID(),
		backVal: backID,
		origTID: phi.TypeID(),
		redVals: map[ssa.ValueID]bool{phi.ID(): true},
	}

	var visit func(vid ssa.ValueID, depth int) bool
	visit = func(vid ssa.ValueID, depth int) bool {
		if depth > maxRedDepth {
			return false
		}
		if vid == phi.ID() {
			return true
		}
		v := fn.Value(vid)
		if !v.Valid() || !inLoop[v.BlockID()] || v.BlockID() == hdr {
			return false
		}
		if tgt.redVals[vid] {
			return true
		}
		switch v.Op() {
		case goir.OpPhi:
			tgt.redVals[vid] = true
			for ai := range v.NumArgs() {
				if !visit(v.ArgID(ai), depth+1) {
					return false
				}
			}
			return true

		case goir.OpAdd:
			if v.NumArgs() != 2 {
				return false
			}
			a0, a1 := v.Arg(0), v.Arg(1)
			var other goir.Value
			if a0.ID() == phi.ID() {
				other = a1
			} else if a1.ID() == phi.ID() {
				other = a0
			} else {
				return false
			}
			if other.Op() == goir.OpConstInt && other.AuxInt() == 1 {
				tgt.redVals[vid] = true
				if tgt.addConst1 == nil {
					tgt.addConst1 = make(map[ssa.ValueID]bool, 2)
				}
				tgt.addConst1[vid] = true
				return true
			}
			if other.Op() == goir.OpConvert && other.NumArgs() == 1 && other.Arg(0).Type().Kind() == goir.TypeBool && inLoop[other.BlockID()] {
				tgt.redVals[vid] = true
				tgt.redVals[other.ID()] = true
				if tgt.deltaBool == nil {
					tgt.deltaBool = make(map[ssa.ValueID]bool, 2)
				}
				tgt.deltaBool[other.ID()] = true
				return true
			}
			return false

		default:
			return false
		}
	}

	if !visit(backID, 0) {
		return nil
	}

	// Verify use isolation:
	//  - Inside inLoop, every use of any value in redVals must itself be in redVals
	//    (and no block control inside inLoop may use a value in redVals).
	//  - Outside inLoop, ONLY phi.ID() may be used (resolved to H_outer's 64-bit phi).
	for vid := range tgt.redVals {
		for _, userID := range uses[vid] {
			userBlk := fn.ValueBlock(userID)
			if inLoop[userBlk] {
				if !tgt.redVals[userID] {
					return nil
				}
			} else if vid != phi.ID() {
				return nil
			}
		}
		for _, cBlk := range ctrlUses[vid] {
			if inLoop[cBlk] || vid != phi.ID() {
				return nil
			}
		}
	}
	return tgt
}

func computeUsedOutsideBlock(fn goir.Func) []bool {
	usedOut := make([]bool, fn.NumValues())
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			for ai := range v.NumArgs() {
				if aid := v.ArgID(ai); aid != ssa.NoValue && fn.ValueBlock(aid) != bid {
					usedOut[aid] = true
				}
			}
		}
		for ci := range b.NumControls() {
			if cid := b.Control(ci); cid != ssa.NoValue && fn.ValueBlock(cid) != bid {
				usedOut[cid] = true
			}
		}
	}
	return usedOut
}

func computeValueUses(fn goir.Func) ([][]ssa.ValueID, [][]ssa.BlockID) {
	nVals := fn.NumValues()
	uses := make([][]ssa.ValueID, nVals)
	ctrl := make([][]ssa.BlockID, nVals)
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			vid := v.ID()
			for ai := range v.NumArgs() {
				if aid := v.ArgID(ai); aid != ssa.NoValue {
					uses[aid] = append(uses[aid], vid)
				}
			}
		}
		for ci := range b.NumControls() {
			if cid := b.Control(ci); cid != ssa.NoValue {
				ctrl[cid] = append(ctrl[cid], bid)
			}
		}
	}
	return uses, ctrl
}
