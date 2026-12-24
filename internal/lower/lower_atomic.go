package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func parseGoIRAtomicRMWOp(sym string) (lir.AtomicRMWOp, bool) {
	switch sym {
	case "xchg":
		return lir.RMWXchg, true
	case "add":
		return lir.RMWAdd, true
	case "sub":
		return lir.RMWSub, true
	case "and":
		return lir.RMWAnd, true
	case "nand":
		return lir.RMWNand, true
	case "or":
		return lir.RMWOr, true
	case "xor":
		return lir.RMWXor, true
	case "max":
		return lir.RMWMax, true
	case "min":
		return lir.RMWMin, true
	case "umax":
		return lir.RMWUMax, true
	case "umin":
		return lir.RMWUMin, true
	case "fadd":
		return lir.RMWFAdd, true
	case "fsub":
		return lir.RMWFSub, true
	default:
		return lir.RMWXchg, false
	}
}

func packGoIRAtomicRMW(v goir.Value) int64 {
	raw := v.AuxInt()
	rmwOp, rmwOrd := lir.UnpackAtomicRMW(raw)
	// Preserve pre-packed lir.PackAtomicRMW values unconditionally (using the
	// explicit discriminator bit so OrderUnordered never collides with bare
	// orderings) and also accept legacy untagged non-zero upper-byte orderings.
	if lir.IsPackedAtomicRMW(raw) || rmwOrd != lir.OrderUnordered {
		return lir.PackAtomicRMW(rmwOp, rmwOrd)
	}
	ord := lir.OrderSeqCst
	if raw > 0 && raw <= lir.AtomicSeqCst {
		ord = lir.AtomicOrdering(raw)
	}
	op := lir.RMWXchg
	if v.AuxSym() != 0 {
		if parsed, ok := parseGoIRAtomicRMWOp(v.SymName()); ok {
			op = parsed
		}
	}
	return lir.PackAtomicRMW(op, ord)
}

func (fl *funcLowerer) lowerAtomic(v goir.Value) error {
	ord := v.AuxInt()
	if ord == 0 {
		ord = lir.AtomicSeqCst
	}
	resTypes := fl.dataResultTypes(v)
	args := fl.resolveArgs(v)
	switch {
	case len(args) == 0:
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpFence, fl.tl.voidT, ord, "")
	case len(args) == 1 && len(resTypes) == 1:
		physT, err := fl.tl.lowerSSAType(resTypes[0].ID())
		if err != nil {
			return err
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicLoad, physT, ord, "", args[0])
		if resTypes[0].HasPointers() {
			fl.registerGCRoot(lid, resTypes[0].ID())
		}
		fl.bindSingleOrTuple(v, lid)
	case len(args) == 2 && len(resTypes) == 0:
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicStore, fl.tl.voidT, ord, "", args[0], args[1])
	case len(args) == 2 && len(resTypes) == 1:
		physT, err := fl.tl.lowerSSAType(resTypes[0].ID())
		if err != nil {
			return err
		}
		packed := packGoIRAtomicRMW(v)
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicRMW, physT, packed, "", args[0], args[1])
		if resTypes[0].HasPointers() {
			fl.registerGCRoot(lid, resTypes[0].ID())
		}
		fl.bindSingleOrTuple(v, lid)
	default:
		resT := fl.tl.i1T
		if len(resTypes) == 1 {
			var err error
			resT, err = fl.tl.lowerSSAType(resTypes[0].ID())
			if err != nil {
				return err
			}
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicCmpXchg, resT, ord, "", args...)
		fl.bindSingleOrTuple(v, lid)
	}
	return nil
}
