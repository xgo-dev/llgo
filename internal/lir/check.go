package lir

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// Verify enforces Stage 6.5 LIR invariants before Stage 7 backend codegen:
//   - Valid physical type table (sizes, alignments, element/field TypeIDs);
//   - Valid globals (unique symbols, valid non-void TypeIDs, alignment, relocs);
//   - Valid FuncSpecs (unique symbols, valid non-void param/result TypeIDs);
//   - For every defined function: valid BlockKind arity & controls, BlockInvoke
//     normal+unwind successors with OpLandingPad as first non-Phi of unwind target,
//     valid instruction ops/TypeIDs/operand bounds, and ssa.DomTree.VerifySSA.
func (c *CGU) Verify() error {
	if c == nil {
		return fmt.Errorf("lir: nil CGU")
	}

	// 1. Validate physical type table.
	for i := range c.types {
		r := &c.types[i]
		if r.id != TypeID(i) {
			return fmt.Errorf("lir: type[%d] has mismatched id %d", i, r.id)
		}
		if r.size < 0 {
			return fmt.Errorf("lir: type[%d] (%s) has negative size %d", i, r.kind, r.size)
		}
		if r.kind != PhysVoid && (r.align < 1 || r.align&(r.align-1) != 0) {
			return fmt.Errorf("lir: type[%d] (%s) has invalid align %d", i, r.kind, r.align)
		}
		switch r.kind {
		case PhysVoid, PhysI1, PhysI8, PhysI16, PhysI32, PhysI64, PhysF32, PhysF64, PhysPtr:
		case PhysVec, PhysArray:
			if !c.ValidTypeID(r.elemID) || c.types[r.elemID].kind == PhysVoid {
				return fmt.Errorf("lir: type[%d] (%s) has invalid elem TypeID %d", i, r.kind, r.elemID)
			}
			if r.arrayLen < 0 {
				return fmt.Errorf("lir: type[%d] (%s) has negative len %d", i, r.kind, r.arrayLen)
			}
		case PhysStruct:
			for fi, fid := range r.fields {
				if !c.ValidTypeID(fid) || c.types[fid].kind == PhysVoid {
					return fmt.Errorf("lir: struct type[%d] field %d has invalid TypeID %d", i, fi, fid)
				}
			}
		default:
			return fmt.Errorf("lir: type[%d] has unknown PhysKind %d", i, r.kind)
		}
	}

	// Determine target physical pointer width from registered PhysPtr types (default 4B minimum).
	var ptrSize int64 = 4
	for i := range c.types {
		if c.types[i].kind == PhysPtr && c.types[i].size > 0 {
			ptrSize = c.types[i].size
			break
		}
	}

	// 2. Validate globals.
	seenGlobals := make(map[string]bool, len(c.Globals))
	for i := range c.Globals {
		g := &c.Globals[i]
		if g.Sym == "" {
			return fmt.Errorf("lir: global[%d] has empty symbol", i)
		}
		if seenGlobals[g.Sym] {
			return fmt.Errorf("lir: duplicate global symbol %q", g.Sym)
		}
		seenGlobals[g.Sym] = true
		if !c.ValidTypeID(g.TypeID) || c.types[g.TypeID].kind == PhysVoid {
			return fmt.Errorf("lir: global %q references invalid or void TypeID %d", g.Sym, g.TypeID)
		}
		if g.Align < 0 || (g.Align > 0 && g.Align&(g.Align-1) != 0) {
			return fmt.Errorf("lir: global %q has invalid align %d", g.Sym, g.Align)
		}
		objSize := c.types[g.TypeID].size
		if len(g.Data) > 0 && int64(len(g.Data)) > objSize {
			return fmt.Errorf("lir: global %q initializer len %d exceeds type size %d", g.Sym, len(g.Data), objSize)
		}
		for ri, rel := range g.Relocs {
			if rel.Sym == "" {
				return fmt.Errorf("lir: global %q reloc[%d] has empty target sym", g.Sym, ri)
			}
			var relSize int64
			switch rel.Kind {
			case 1: // AbsPtr
				relSize = ptrSize
			case 2: // Rel32
				relSize = 4
			default:
				return fmt.Errorf("lir: global %q reloc[%d] has invalid kind %d", g.Sym, ri, rel.Kind)
			}
			if rel.Offset < 0 || rel.Offset > objSize-relSize {
				return fmt.Errorf("lir: global %q reloc[%d] [%d..%d) exceeds object size %d", g.Sym, ri, rel.Offset, rel.Offset+relSize, objSize)
			}
			if len(g.Data) > 0 && rel.Offset > int64(len(g.Data))-relSize {
				return fmt.Errorf("lir: global %q reloc[%d] [%d..%d) exceeds initializer len %d", g.Sym, ri, rel.Offset, rel.Offset+relSize, len(g.Data))
			}
		}
	}

	// 3. Validate functions.
	seenFuncs := make(map[string]bool, len(c.Funcs))
	for i, f := range c.Funcs {
		if f == nil {
			return fmt.Errorf("lir: Funcs[%d] is nil", i)
		}
		if f.cgu != c {
			return fmt.Errorf("lir: func %q is not bound to owning CGU", f.Spec.Sym)
		}
		if f.Spec.Sym == "" {
			return fmt.Errorf("lir: Funcs[%d] has empty symbol", i)
		}
		if seenFuncs[f.Spec.Sym] {
			return fmt.Errorf("lir: duplicate func symbol %q", f.Spec.Sym)
		}
		seenFuncs[f.Spec.Sym] = true
		if err := checkFunc(f); err != nil {
			return err
		}
	}
	return nil
}

// VerifyAggregateLimit enforces Stage 6 large-aggregate lowering discipline on
// a verified CGU: aggregates (`PhysArray` / `PhysStruct`) larger than maxBytes
// must be passed and manipulated by address (`PhysPtr`, `ParamByVal`/`ParamSRet`,
// `OpMemcpy`/`OpMemmove`/`OpMemset`, `OpGEP`/`OpFieldPtr`), never materialized
// as by-value SSA values in signatures, loads, stores, phis, selects,
// insert/extract ops, calls, or returns.
func (c *CGU) VerifyAggregateLimit(maxBytes int64) error {
	if c == nil {
		return fmt.Errorf("lir: nil CGU")
	}
	if maxBytes < 0 {
		return fmt.Errorf("lir: negative scalar aggregate limit %d", maxBytes)
	}
	checkType := func(ctx string, tid TypeID) error {
		if !c.ValidTypeID(tid) {
			return fmt.Errorf("lir: %s references invalid TypeID %d", ctx, tid)
		}
		pt := c.Type(tid)
		if pt.IsAggregate() && pt.Size() > maxBytes {
			return fmt.Errorf("lir: %s materializes oversized aggregate %s (%d B > %d B limit); use by-address OpMemcpy/OpMemmove/OpMemset/OpGEP or sret/byval",
				ctx, pt, pt.Size(), maxBytes)
		}
		return nil
	}
	for _, f := range c.Funcs {
		if f == nil {
			continue
		}
		for i, p := range f.Spec.Sig.Params {
			if err := checkType(fmt.Sprintf("%s param[%d]", f.Spec.Sym, i), p.TypeID); err != nil {
				return err
			}
		}
		for i, rt := range f.Spec.Sig.Results {
			if err := checkType(fmt.Sprintf("%s result[%d]", f.Spec.Sym, i), rt); err != nil {
				return err
			}
		}
		for bi := range f.NumBlocks() {
			b := f.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := f.Value(b.ValueID(vi))
				switch v.Op {
				case OpParam, OpConstZero, OpUndef, OpLoad, OpPhi, OpSelect, OpInsertValue, OpSelectN:
					if err := checkType(fmt.Sprintf("%s %s %s %v", f.Spec.Sym, b.BlockID(), v.ID, v.Op), v.TypeID); err != nil {
						return err
					}
					if v.Op == OpSelectN && v.NumArgs() >= 1 {
						arg := f.Value(v.ArgID(0))
						if err := checkType(fmt.Sprintf("%s %s %s OpSelectN arg[0]", f.Spec.Sym, b.BlockID(), v.ID), arg.TypeID); err != nil {
							return err
						}
					}
				case OpStore:
					if v.NumArgs() >= 2 {
						val := f.Value(v.ArgID(1))
						if err := checkType(fmt.Sprintf("%s %s %s OpStore value", f.Spec.Sym, b.BlockID(), v.ID), val.TypeID); err != nil {
							return err
						}
					}
				case OpCall, OpCallIndirect:
					if err := checkType(fmt.Sprintf("%s %s %s %v result", f.Spec.Sym, b.BlockID(), v.ID, v.Op), v.TypeID); err != nil {
						return err
					}
					for ai := range v.NumArgs() {
						arg := f.Value(v.ArgID(ai))
						if err := checkType(fmt.Sprintf("%s %s %s %v arg[%d]", f.Spec.Sym, b.BlockID(), v.ID, v.Op, ai), arg.TypeID); err != nil {
							return err
						}
					}
				}
			}
			if b.Kind() == BlockRet {
				for ci := range b.NumControls() {
					rv := f.Value(b.Control(ci))
					if err := checkType(fmt.Sprintf("%s %s BlockRet control[%d]", f.Spec.Sym, b.BlockID(), ci), rv.TypeID); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func checkFunc(f *Func) error {
	if f == nil {
		return fmt.Errorf("lir: nil Func")
	}
	c := f.cgu
	if c == nil {
		return fmt.Errorf("lir: func %q has nil CGU", f.Spec.Sym)
	}
	for i, p := range f.Spec.Sig.Params {
		if !c.ValidTypeID(p.TypeID) || c.types[p.TypeID].kind == PhysVoid {
			return fmt.Errorf("lir: func %s param[%d] references invalid or void TypeID %d", f.Spec.Sym, i, p.TypeID)
		}
		if p.IsByVal() && p.ByValSize <= 0 {
			return fmt.Errorf("lir: func %s param[%d] ByVal requires positive ByValSize", f.Spec.Sym, i)
		}
	}
	for i, rt := range f.Spec.Sig.Results {
		if !c.ValidTypeID(rt) || c.types[rt].kind == PhysVoid {
			return fmt.Errorf("lir: func %s result[%d] references invalid or void TypeID %d", f.Spec.Sym, i, rt)
		}
	}

	if len(f.blocks) == 0 {
		return nil // External declaration
	}

	nBlocks := len(f.blocks)
	nValues := len(f.values)
	validVal := func(id ssa.ValueID) bool {
		return id != ssa.NoValue && uint64(id) < uint64(nValues)
	}
	isPhysInt := func(k PhysKind) bool {
		return k >= PhysI8 && k <= PhysI64
	}

	type invokeDef struct {
		block  ssa.BlockID
		normal ssa.BlockID
	}
	unwindPreds := make([]int, nBlocks)
	nonUnwindPreds := make([]int, nBlocks)
	invokeDefs := make(map[ssa.ValueID]invokeDef)
	seenParamIdx := make(map[int64]bool, len(f.Spec.Sig.Params))

	for bi := range nBlocks {
		b := &f.blocks[bi]
		bid := ssa.BlockID(bi)

		// Validate every instruction in b before checking block control operands.
		firstNonPhiSeen := false
		for _, vid := range b.values {
			if !validVal(vid) {
				return fmt.Errorf("lir: %s %s contains invalid ValueID %s", f.Spec.Sym, bid, vid)
			}
			v := &f.values[vid]
			if v.Op == OpInvalid {
				return fmt.Errorf("lir: %s %s %s has OpInvalid", f.Spec.Sym, bid, vid)
			}
			if !c.ValidTypeID(v.TypeID) {
				return fmt.Errorf("lir: %s %s %s references invalid TypeID %d", f.Spec.Sym, bid, vid, v.TypeID)
			}
			if uint64(v.argOff)+uint64(v.argLen) > uint64(len(f.args)) {
				return fmt.Errorf("lir: %s %s %s operand slice [%d:%d] out of range", f.Spec.Sym, bid, vid, v.argOff, uint64(v.argOff)+uint64(v.argLen))
			}

			if v.Op == OpPhi {
				if v.NumArgs() != len(b.preds) {
					return fmt.Errorf("lir: %s %s %s OpPhi arg count %d != preds %d", f.Spec.Sym, bid, vid, v.NumArgs(), len(b.preds))
				}
				continue
			}

			if v.Op == OpLandingPad {
				if firstNonPhiSeen {
					return fmt.Errorf("lir: %s %s %s OpLandingPad must be first non-Phi instruction", f.Spec.Sym, bid, vid)
				}
			}
			firstNonPhiSeen = true

			switch v.Op {
			case OpParam:
				if bi != 0 {
					return fmt.Errorf("lir: %s %s %s OpParam must reside in entry block b0", f.Spec.Sym, bid, vid)
				}
				if v.AuxInt < 0 || v.AuxInt >= int64(len(f.Spec.Sig.Params)) {
					return fmt.Errorf("lir: %s %s %s OpParam index %d out of range", f.Spec.Sym, bid, vid, v.AuxInt)
				}
				if seenParamIdx[v.AuxInt] {
					return fmt.Errorf("lir: %s duplicate OpParam index %d", f.Spec.Sym, v.AuxInt)
				}
				seenParamIdx[v.AuxInt] = true
				if want := f.Spec.Sig.Params[v.AuxInt].TypeID; v.TypeID != want {
					return fmt.Errorf("lir: %s %s %s OpParam[%d] TypeID %d != param TypeID %d", f.Spec.Sym, bid, vid, v.AuxInt, v.TypeID, want)
				}
			case OpResume:
				if v.NumArgs() != 1 {
					return fmt.Errorf("lir: %s %s %s OpResume requires 1 exception arg, got %d", f.Spec.Sym, bid, vid, v.NumArgs())
				}
			}
		}

		// Validate BlockKind, successor counts, and control operands.
		switch b.kind {
		case BlockPlain:
			if len(b.controls) != 0 || len(b.succs) != 1 || len(b.swCases) != 0 {
				return fmt.Errorf("lir: %s %s BlockPlain requires 0 controls, 1 succ, 0 cases (got %d/%d/%d)",
					f.Spec.Sym, bid, len(b.controls), len(b.succs), len(b.swCases))
			}
			if uint64(b.succs[0]) < uint64(nBlocks) {
				nonUnwindPreds[b.succs[0]]++
			}
		case BlockIf:
			if len(b.controls) != 1 || len(b.succs) != 2 || len(b.swCases) != 0 {
				return fmt.Errorf("lir: %s %s BlockIf requires 1 control, 2 succs, 0 cases (got %d/%d/%d)",
					f.Spec.Sym, bid, len(b.controls), len(b.succs), len(b.swCases))
			}
			if !validVal(b.controls[0]) || c.types[f.values[b.controls[0]].TypeID].kind != PhysI1 {
				return fmt.Errorf("lir: %s %s BlockIf control %s must have type i1", f.Spec.Sym, bid, b.controls[0])
			}
			for _, s := range b.succs {
				if uint64(s) < uint64(nBlocks) {
					nonUnwindPreds[s]++
				}
			}
		case BlockSwitch:
			if len(b.controls) != 1 || len(b.succs) != 1+len(b.swCases) {
				return fmt.Errorf("lir: %s %s BlockSwitch invalid shape (controls=%d succs=%d cases=%d)",
					f.Spec.Sym, bid, len(b.controls), len(b.succs), len(b.swCases))
			}
			if !validVal(b.controls[0]) || !isPhysInt(c.types[f.values[b.controls[0]].TypeID].kind) {
				return fmt.Errorf("lir: %s %s BlockSwitch tag %s must be integer", f.Spec.Sym, bid, b.controls[0])
			}
			seenCases := make(map[int64]struct{}, len(b.swCases))
			for _, cv := range b.swCases {
				if _, dup := seenCases[cv]; dup {
					return fmt.Errorf("lir: %s %s BlockSwitch duplicate case %d", f.Spec.Sym, bid, cv)
				}
				seenCases[cv] = struct{}{}
			}
			for _, s := range b.succs {
				if uint64(s) < uint64(nBlocks) {
					nonUnwindPreds[s]++
				}
			}
		case BlockInvoke:
			if len(b.succs) != 2 || len(b.swCases) != 0 {
				return fmt.Errorf("lir: %s %s BlockInvoke requires 2 succs [normal, unwind] and 0 cases (got succs=%d cases=%d)",
					f.Spec.Sym, bid, len(b.succs), len(b.swCases))
			}
			if len(b.controls) != 1 || !validVal(b.controls[0]) {
				return fmt.Errorf("lir: %s %s BlockInvoke requires 1 call control value", f.Spec.Sym, bid)
			}
			callVal := &f.values[b.controls[0]]
			if callVal.BlockID != bid || (callVal.Op != OpCall && callVal.Op != OpCallIndirect) {
				return fmt.Errorf("lir: %s %s BlockInvoke control %s must be OpCall/OpCallIndirect in %s",
					f.Spec.Sym, bid, b.controls[0], bid)
			}
			normID, unwindID := b.succs[0], b.succs[1]
			if uint64(normID) >= uint64(nBlocks) || uint64(unwindID) >= uint64(nBlocks) {
				return fmt.Errorf("lir: %s %s BlockInvoke targets (%s, %s) out of range", f.Spec.Sym, bid, normID, unwindID)
			}
			nonUnwindPreds[normID]++
			unwindPreds[unwindID]++
			invokeDefs[b.controls[0]] = invokeDef{block: bid, normal: normID}
		case BlockRet:
			if len(b.succs) != 0 || len(b.swCases) != 0 || len(b.controls) != len(f.Spec.Sig.Results) {
				return fmt.Errorf("lir: %s %s BlockRet invalid return shape (controls=%d want=%d succs=%d)",
					f.Spec.Sym, bid, len(b.controls), len(f.Spec.Sig.Results), len(b.succs))
			}
			for ri, rv := range b.controls {
				if !validVal(rv) || f.values[rv].TypeID != f.Spec.Sig.Results[ri] {
					return fmt.Errorf("lir: %s %s BlockRet result[%d] type mismatch", f.Spec.Sym, bid, ri)
				}
			}
		case BlockUnreachable:
			if len(b.controls) != 0 || len(b.succs) != 0 || len(b.swCases) != 0 {
				return fmt.Errorf("lir: %s %s BlockUnreachable requires 0 controls, 0 succs, 0 cases", f.Spec.Sym, bid)
			}
		default:
			return fmt.Errorf("lir: %s %s missing or invalid BlockKind (%s)", f.Spec.Sym, bid, b.kind)
		}
	}

	// Verify landingpad purity: EVERY incoming edge into a landingpad block MUST be
	// a BlockInvoke unwind edge (no BlockPlain/BlockIf/BlockSwitch/normal-invoke edges),
	// and its first non-Phi instruction MUST be OpLandingPad.
	for bi := range nBlocks {
		b := &f.blocks[bi]
		bid := ssa.BlockID(bi)
		var firstNonPhi Op
		for _, vid := range b.values {
			if op := f.values[vid].Op; op != OpPhi {
				firstNonPhi = op
				break
			}
		}
		if unwindPreds[bi] > 0 {
			if firstNonPhi != OpLandingPad {
				return fmt.Errorf("lir: %s %s is a BlockInvoke unwind target but first non-Phi is %v, want OpLandingPad",
					f.Spec.Sym, bid, firstNonPhi)
			}
			if nonUnwindPreds[bi] > 0 {
				return fmt.Errorf("lir: %s %s landingpad has %d non-unwind incoming edge(s); every pred of a landingpad must be a BlockInvoke unwind edge",
					f.Spec.Sym, bid, nonUnwindPreds[bi])
			}
		} else if firstNonPhi == OpLandingPad {
			return fmt.Errorf("lir: %s %s has OpLandingPad without any BlockInvoke unwind predecessor", f.Spec.Sym, bid)
		}
	}

	dt := f.DomTree()
	if err := dt.VerifySSA(f); err != nil {
		return err
	}

	// Enforce LLVM invoke value dominance: a BlockInvoke's return value is defined
	// ONLY along its normal outgoing edge (inv.block -> inv.normal), never along the
	// unwind edge or inside inv.block itself.
	if len(invokeDefs) > 0 {
		rpo := dt.RPO()
		reachable := make([]bool, nBlocks)
		for _, b := range rpo {
			reachable[b] = true
		}
		// Exact LLVM DominatorTree::dominates(BasicBlockEdge(inv.block, inv.normal), useBlk):
		// Every path from entry to useBlk traverses (inv.block -> inv.normal) iff inv.block is
		// reachable, inv.block != inv.normal, useBlk != inv.block, inv.normal dominates useBlk,
		// and every reachable predecessor of inv.normal is either inv.block or a loop back-edge
		// dominated by inv.normal.
		normalEdgeDominatesBlock := func(inv invokeDef, useBlk ssa.BlockID) bool {
			if !reachable[inv.block] || inv.block == inv.normal || useBlk == inv.block {
				return false
			}
			if !dt.Dominates(inv.normal, useBlk) {
				return false
			}
			for _, p := range f.blocks[inv.normal].preds {
				if !reachable[p] {
					continue
				}
				if p != inv.block && !dt.Dominates(inv.normal, p) {
					return false
				}
			}
			return true
		}

		for _, u := range rpo {
			ub := &f.blocks[u]
			for _, vid := range ub.values {
				v := &f.values[vid]
				if v.Op == OpPhi {
					for k := range v.NumArgs() {
						arg := v.ArgID(k)
						inv, isInv := invokeDefs[arg]
						if !isInv {
							continue
						}
						pred := ub.preds[k]
						if !reachable[pred] {
							continue
						}
						// Valid iff this incoming edge IS the normal edge (inv.block -> inv.normal),
						// OR the normal edge dominates pred.
						if (pred == inv.block && u == inv.normal) || normalEdgeDominatesBlock(inv, pred) {
							continue
						}
						return fmt.Errorf("lir: %s %s OpPhi %s pred[%d]=%s uses invoke result %s not defined on that edge (normal target is %s)",
							f.Spec.Sym, u, vid, k, pred, arg, inv.normal)
					}
					continue
				}
				for k := range v.NumArgs() {
					arg := v.ArgID(k)
					if inv, isInv := invokeDefs[arg]; isInv && !normalEdgeDominatesBlock(inv, u) {
						return fmt.Errorf("lir: %s %s %s uses invoke result %s outside its normal continuation %s",
							f.Spec.Sym, u, vid, arg, inv.normal)
					}
				}
			}
			for ci, ctrl := range ub.controls {
				if ub.kind == BlockInvoke && ci == 0 {
					continue // The invoke terminator itself references its call value.
				}
				if inv, isInv := invokeDefs[ctrl]; isInv && !normalEdgeDominatesBlock(inv, u) {
					return fmt.Errorf("lir: %s %s control[%d] uses invoke result %s outside its normal continuation %s",
						f.Spec.Sym, u, ci, ctrl, inv.normal)
				}
			}
		}
	}
	return nil
}
