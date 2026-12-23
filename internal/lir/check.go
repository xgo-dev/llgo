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
		for ri, rel := range g.Relocs {
			if rel.Sym == "" {
				return fmt.Errorf("lir: global %q reloc[%d] has empty target sym", g.Sym, ri)
			}
			if rel.Offset < 0 || (len(g.Data) > 0 && rel.Offset > int64(len(g.Data))) {
				return fmt.Errorf("lir: global %q reloc[%d] offset %d out of range", g.Sym, ri, rel.Offset)
			}
			if rel.Kind != 1 && rel.Kind != 2 {
				return fmt.Errorf("lir: global %q reloc[%d] has invalid kind %d", g.Sym, ri, rel.Kind)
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

	unwindTargets := make([]bool, nBlocks)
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
		case BlockIf:
			if len(b.controls) != 1 || len(b.succs) != 2 || len(b.swCases) != 0 {
				return fmt.Errorf("lir: %s %s BlockIf requires 1 control, 2 succs, 0 cases (got %d/%d/%d)",
					f.Spec.Sym, bid, len(b.controls), len(b.succs), len(b.swCases))
			}
			if !validVal(b.controls[0]) || c.types[f.values[b.controls[0]].TypeID].kind != PhysI1 {
				return fmt.Errorf("lir: %s %s BlockIf control %s must have type i1", f.Spec.Sym, bid, b.controls[0])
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
			unwindID := b.succs[1]
			if uint64(unwindID) >= uint64(nBlocks) {
				return fmt.Errorf("lir: %s %s BlockInvoke unwind target %s out of range", f.Spec.Sym, bid, unwindID)
			}
			unwindTargets[unwindID] = true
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

	// Verify every BlockInvoke unwind target begins (first non-Phi) with OpLandingPad,
	// and OpLandingPad only appears in invoke unwind targets.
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
		if unwindTargets[bi] && firstNonPhi != OpLandingPad {
			return fmt.Errorf("lir: %s %s is a BlockInvoke unwind target but first non-Phi is %v, want OpLandingPad",
				f.Spec.Sym, bid, firstNonPhi)
		}
		if !unwindTargets[bi] && firstNonPhi == OpLandingPad {
			return fmt.Errorf("lir: %s %s has OpLandingPad without any BlockInvoke unwind predecessor", f.Spec.Sym, bid)
		}
	}

	return f.DomTree().VerifySSA(f)
}
