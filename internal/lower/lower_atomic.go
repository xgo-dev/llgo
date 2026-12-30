package lower

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func isLocalAllocAddr(v goir.Value) bool {
	for v.Op() == goir.OpSelectN && v.NumArgs() > 0 {
		v = v.Arg(0)
	}
	return v.Op() == goir.OpAlloc
}

func isNativeAtomicScalar(kind lir.PhysKind, size, wordSize int64) bool {
	switch kind {
	case lir.PhysI8, lir.PhysI16, lir.PhysI32, lir.PhysI64, lir.PhysPtr:
	default:
		return false
	}
	return size > 0 && size <= wordSize && (size&(size-1)) == 0
}

// runtimeAtomicLoadOrder reports whether an OpLoad must lower as
// lir.OpAtomicLoad: either (1) provenance-gated FlagRelaxedAtomic spin-reads
// (GOROOT internal/sync.Mutex.state, surviving cross-package inlining and
// coroutine splitting) or (2) Go-bodied internal/runtime/atomic primitives
// relying on hardware TSO / CAS-loop helpers. Emitting genuine LLVM atomic
// loads preserves atomic semantics under optimization/LTO and gives
// ThreadSanitizer (-race) accurate synchronization edges without false races.
func (fl *funcLowerer) runtimeAtomicLoadOrder(v goir.Value, elemT goir.Type, physKind lir.PhysKind) (int64, bool) {
	if fl.pl.opts.Target.IsFreestanding() {
		return 0, false
	}
	if !isNativeAtomicScalar(physKind, elemT.Size(), fl.tl.wordSize) {
		return 0, false
	}
	if v.HasFlag(goir.FlagRelaxedAtomic) {
		if physKind == lir.PhysPtr && fl.pl.opts.Target != nil && slices.Contains(fl.pl.opts.Target.CFlags, "-fsanitize=thread") {
			return lir.AtomicAcquire, true
		}
		return lir.AtomicMonotonic, true
	}
	if fl.pl.pkg.PkgPath() != "internal/runtime/atomic" {
		return 0, false
	}
	if isLocalAllocAddr(v.Arg(0)) {
		return 0, false
	}
	switch fl.goFn.Sym() {
	case "internal/runtime/atomic.Load",
		"internal/runtime/atomic.Load64",
		"internal/runtime/atomic.Loadp",
		"internal/runtime/atomic.Load8",
		"internal/runtime/atomic.Loadint32",
		"internal/runtime/atomic.Loadint64",
		"internal/runtime/atomic.Loaduintptr",
		"internal/runtime/atomic.Loaduint":
		return lir.AtomicSeqCst, true
	case "internal/runtime/atomic.LoadAcq",
		"internal/runtime/atomic.LoadAcq64",
		"internal/runtime/atomic.LoadAcquintptr":
		return lir.AtomicAcquire, true
	case "internal/runtime/atomic.goXchg8",
		"internal/runtime/atomic.Xchg8",
		"internal/runtime/atomic.And32",
		"internal/runtime/atomic.Or32",
		"internal/runtime/atomic.And64",
		"internal/runtime/atomic.Or64",
		"internal/runtime/atomic.Anduintptr",
		"internal/runtime/atomic.Oruintptr",
		"internal/runtime/atomic.Xadd",
		"internal/runtime/atomic.Xchg",
		"internal/runtime/atomic.And",
		"internal/runtime/atomic.Or":
		return lir.AtomicMonotonic, true
	default:
		return 0, false
	}
}

// runtimeAtomicStoreOrder reports whether Go-bodied internal/runtime/atomic
// release-store primitives on TSO architectures (e.g., atomic_s390x.go) must
// lower their scalar pointer stores as lir.OpAtomicStore.
func (fl *funcLowerer) runtimeAtomicStoreOrder(v goir.Value, valT goir.Type, physKind lir.PhysKind) (int64, bool) {
	if fl.pl.pkg.PkgPath() != "internal/runtime/atomic" {
		return 0, false
	}
	if fl.pl.opts.Target.IsFreestanding() {
		return 0, false
	}
	if isLocalAllocAddr(v.Arg(0)) || valT.HasPointers() {
		return 0, false
	}
	if !isNativeAtomicScalar(physKind, valT.Size(), fl.tl.wordSize) {
		return 0, false
	}
	switch fl.goFn.Sym() {
	case "internal/runtime/atomic.StoreRel",
		"internal/runtime/atomic.StoreRel64",
		"internal/runtime/atomic.StoreReluintptr":
		return lir.AtomicRelease, true
	default:
		return 0, false
	}
}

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
