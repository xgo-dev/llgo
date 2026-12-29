package coro

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func planFrameSafePureCSE(
	fn goir.Func,
	rpo []ssa.BlockID,
	scan funcSuspendScan,
) (map[ssa.ValueID]ssa.ValueID, int) {
	type cseKey struct {
		op      goir.Op
		typeID  goir.TypeID
		auxInt  int64
		auxSym  goir.SymID
		auxType goir.TypeID
		flags   goir.ValueFlags
		nArgs   uint8
		a0      ssa.ValueID
		a1      ssa.ValueID
	}
	const relFlagsMask = goir.FlagInBounds | goir.FlagNonNil

	repl := make(map[ssa.ValueID]ssa.ValueID)
	resolve := func(id ssa.ValueID) ssa.ValueID {
		for {
			next, ok := repl[id]
			if !ok {
				return id
			}
			id = next
		}
	}

	avail := make(map[cseKey]ssa.ValueID, 32)
	for _, bid := range rpo {
		clear(avail)
		b := fn.Block(bid)
		blockSites := scan.sitesByBlock[bid]
		siteCur := 0
		for pos := range b.NumValues() {
			for siteCur < len(blockSites) && scan.sites[blockSites[siteCur]].callPos < pos {
				siteCur++
			}
			if siteCur < len(blockSites) && scan.sites[blockSites[siteCur]].callPos == pos {
				// Never extend any CSE value across a suspend site.
				clear(avail)
				continue
			}

			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if !isStrictlyNoSafepointOp(v) {
				// Never extend pointer-bearing values across GC safepoints
				// (which would inflate ShadowFrame root spills in Stage 6).
				for k, dv := range avail {
					if fn.Value(dv).Type().HasPointers() {
						delete(avail, k)
					}
				}
				continue
			}
			if !isPureNonTrappingOp(v) || v.NumArgs() > 2 {
				continue
			}
			if isUncondRematOp(v.Op()) && v.Op() != goir.OpGlobalAddr && v.Op() != goir.OpFuncAddr {
				continue
			}
			key := cseKey{
				op:      v.Op(),
				typeID:  v.TypeID(),
				auxInt:  v.AuxInt(),
				auxSym:  v.AuxSym(),
				auxType: v.AuxType(),
				flags:   v.Flags() & relFlagsMask,
				nArgs:   uint8(v.NumArgs()),
			}
			if v.NumArgs() >= 1 {
				key.a0 = resolve(v.ArgID(0))
			}
			if v.NumArgs() >= 2 {
				key.a1 = resolve(v.ArgID(1))
			}
			if v.NumArgs() == 2 && (isPureIntKind(v.Type().Kind()) || v.Type().Kind() == goir.TypeBool) {
				switch v.Op() {
				case goir.OpAdd, goir.OpMul, goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpCmpEQ, goir.OpCmpNE:
					if key.a0 > key.a1 {
						key.a0, key.a1 = key.a1, key.a0
					}
				}
			}

			if domVal, ok := avail[key]; ok {
				repl[vid] = domVal
				continue
			}
			avail[key] = vid
		}
	}

	return repl, len(repl)
}

func rebuildCompressedFunc(
	work *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	ap *allocPromoPlan,
	repl []ssa.ValueID,
	live []bool,
) (goir.Func, error) {
	nVals := fn.NumValues()
	rw := newCoroCFGRewriter(work, fn, rpo)
	fb := rw.fb()

	resolve := func(id ssa.ValueID) ssa.ValueID {
		for int(id) < nVals && repl[id] != ssa.NoValue {
			id = repl[id]
		}
		return id
	}
	zeroInB0 := make(map[goir.TypeID]ssa.ValueID)
	rw.lookupFn = func(old ssa.ValueID) (ssa.ValueID, error) {
		r := resolve(old)
		if ap != nil {
			if zt := ap.loadZeroTy[r]; zt != 0 {
				if zv, ok := zeroInB0[zt]; ok {
					return zv, nil
				}
				zv := emitTypedZero(work, fb, 0, zt)
				zeroInB0[zt] = zv
				return zv, nil
			}
		}
		if v := rw.rw.Lookup(r); v != ssa.NoValue {
			return v, nil
		}
		return ssa.NoValue, fmt.Errorf("coro: compress %s missing SSA binding for %s (resolved %s)", fn.Sym(), old, r)
	}
	phiLive := func(vid ssa.ValueID) bool { return live[vid] }

	for _, origB := range rpo {
		ob := fn.Block(origB)
		curBlk, curMem, err := rw.beginBlock(origB, phiLive)
		if err != nil {
			return goir.Func{}, err
		}

		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
				continue
			}
			if ap != nil && ap.elimOp[vid] {
				if v.IsMemory() {
					rw.mapVal(vid, curMem)
				}
				continue
			}
			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && ap != nil && ap.elimOp[v.ArgID(0)] && fn.Value(v.ArgID(0)).Op() == goir.OpAlloc {
				if v.IsMemory() {
					rw.mapVal(vid, curMem)
				}
				continue
			}
			if !live[vid] {
				continue
			}
			if _, curMem, err = rw.clone(curBlk, v, curMem, false, nil); err != nil {
				return goir.Func{}, err
			}
		}

		if err := rw.finishBlock(origB, curBlk, curMem); err != nil {
			return goir.Func{}, err
		}
	}

	rw.finish(func(id ssa.ValueID) ssa.ValueID {
		return rw.rw.Lookup(resolve(id))
	})
	return work.Func(fn.Sym()), nil
}
