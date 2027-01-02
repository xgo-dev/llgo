package opt

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type mprofHookKind uint8

const (
	mprofHookNone mprofHookKind = iota
	mprofHookReturnFalse
	mprofHookReturnZero
	mprofHookReturnArg0
	mprofHookReturnArg1
	mprofHookElideVoid
)

func mprofHookForSym(sym string) mprofHookKind {
	switch sym {
	case "runtime.gcMProfEnabled", "runtime.gcMProfDirect", "runtime.gcMProfCharge":
		return mprofHookReturnFalse
	case "runtime.gcMProfRate":
		return mprofHookReturnZero
	case "runtime.gcMProfTLABScale":
		return mprofHookReturnArg0
	case "runtime.gcMProfSize":
		return mprofHookReturnArg1
	case "runtime.gcMProfClearTLABCharged", "runtime.gcMProfSample", "runtime.gcMProfSweep":
		return mprofHookElideVoid
	default:
		return mprofHookNone
	}
}

func isMProfQueryStubSym(sym string) bool {
	return sym == "runtime.rtMemProfile" || sym == "runtime.rtPprofMemProfileInternal"
}

func isCandidateDeadMProfFunc(sym string) bool {
	return strings.HasPrefix(sym, "runtime.gcMProf") || sym == "runtime.rtMakePprofMemProfileRecord"
}

func isCandidateDeadMProfGlobal(sym string) bool {
	return strings.HasPrefix(sym, "runtime.gcMProf")
}

// PruneMemProfile rewrites a mutable midend runtime *goir.Package in place
// when closed-world IPA proves memory profiling is unreachable, enabling ONE
// shared L2 runtime GoIR cache entry across plain and pprof builds:
//  1. Stubs runtime.rtMemProfile and runtime.rtPprofMemProfileInternal to
//     return (0, true).
//  2. Folds all direct calls to gcMProf* hooks at every runtime call site and
//     prunes dead constant-condition profiling branches via reachability-aware
//     constant propagation (mini-SCCP) + goir.CFGRewriter.
//  3. Drops all unreferenced runtime.gcMProf* globals and functions (plus
//     runtime.rtMakePprofMemProfileRecord) while keeping runtime.MemProfileRate
//     readable and writable.
func PruneMemProfile(work *goir.Package) error {
	if work == nil || work.PkgPath() != "runtime" {
		return nil
	}

	// 1. Stub runtime query helpers so MemProfile / pprof_memProfileInternal
	//    remain link-valid and break all edges into gcMProf* internals.
	for _, sym := range []string{"runtime.rtMemProfile", "runtime.rtPprofMemProfileInternal"} {
		if fn := work.Func(sym); fn.Valid() && fn.IsDefined() {
			stubMemProfileQueryFunc(work, fn)
		}
	}

	// 2. Fold gcMProf* hook calls and dead profiling branches in every
	//    non-profiler runtime function (zero-cloning untouched functions).
	for fi := range work.NumFuncs() {
		fn := work.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() || isCandidateDeadMProfFunc(fn.Sym()) || isMProfQueryStubSym(fn.Sym()) {
			continue
		}
		if !funcCallsMProfHook(fn) {
			continue
		}
		rewriteMProfCallerFunc(work, fn)
	}

	// 3. Collect all symbols still referenced by surviving non-mprof functions,
	//    globals, and init tasks, then transitively retain any candidate that
	//    still has a live reference (fail-safe against unmodeled hook additions).
	retained := computeRetainedMProfSyms(work)

	work.FilterFuncs(func(f goir.Func) bool {
		sym := f.Sym()
		return !isCandidateDeadMProfFunc(sym) || retained[sym]
	})
	work.FilterGlobals(func(g goir.Global) bool {
		return !isCandidateDeadMProfGlobal(g.Sym) || retained[g.Sym]
	})
	return nil
}

func stubMemProfileQueryFunc(work *goir.Package, fn goir.Func) {
	sig := fn.Sig()
	if !sig.Valid() || sig.NumResults() != 2 ||
		sig.Result(0).Kind() != goir.TypeInt || sig.Result(1).Kind() != goir.TypeBool {
		return
	}
	fb := fn.CloneInto(work)
	fb.ResetCFG()
	b0 := fb.AddBlock()
	fb.InitMem()
	for i := range sig.NumParams() {
		fb.Param(i)
	}
	zero := fb.AddConstInt(b0, sig.Result(0).ID(), 0)
	okTrue := fb.AddConstInt(b0, sig.Result(1).ID(), 1)
	fb.SetBlock(b0, goir.Ret(zero, okTrue))
	work.ReplaceFunc(fb)
}

func funcCallsMProfHook(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && mprofHookForSym(v.SymName()) != mprofHookNone {
				return true
			}
		}
	}
	return false
}

func mprofHookMatchesCallShape(v goir.Value, hk mprofHookKind) bool {
	switch hk {
	case mprofHookElideVoid:
		return v.IsMemory()
	case mprofHookReturnFalse:
		return v.Type().IsTuple() && v.Type().NumTupleElems() == 2 &&
			v.Type().TupleElem(0).Kind() == goir.TypeBool && v.Type().TupleElem(1).IsMemory()
	case mprofHookReturnZero:
		return v.Type().IsTuple() && v.Type().NumTupleElems() == 2 &&
			isMProfIntKind(v.Type().TupleElem(0).Kind()) && v.Type().TupleElem(1).IsMemory()
	case mprofHookReturnArg0:
		return v.NumArgs() >= 1 && v.Type().IsTuple() && v.Type().NumTupleElems() == 2 &&
			v.Arg(0).Type().ID() == v.Type().TupleElem(0).ID() && v.Type().TupleElem(1).IsMemory()
	case mprofHookReturnArg1:
		return v.NumArgs() >= 2 && v.Type().IsTuple() && v.Type().NumTupleElems() == 2 &&
			v.Arg(1).Type().ID() == v.Type().TupleElem(0).ID() && v.Type().TupleElem(1).IsMemory()
	default:
		return false
	}
}

type mprofLatKind uint8

const (
	mprofLatTop mprofLatKind = iota
	mprofLatConst
	mprofLatBottom
)

type mprofLatVal struct {
	kind mprofLatKind
	val  int64
}

func meetMProfLat(a, b mprofLatVal) mprofLatVal {
	if a.kind == mprofLatTop {
		return b
	}
	if b.kind == mprofLatTop {
		return a
	}
	if a.kind == mprofLatConst && b.kind == mprofLatConst && a.val == b.val {
		return a
	}
	return mprofLatVal{kind: mprofLatBottom}
}

type mprofSCCPPlan struct {
	rpo       []ssa.BlockID
	constVal  []mprofLatVal
	foldedIf  map[ssa.BlockID]int
	hookCalls map[ssa.ValueID]mprofHookKind
}

func buildMProfSCCPPlan(fn goir.Func) mprofSCCPPlan {
	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	hookCalls := make(map[ssa.ValueID]mprofHookKind)
	for bi := range nBlocks {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall {
				if hk := mprofHookForSym(v.SymName()); hk != mprofHookNone && mprofHookMatchesCallShape(v, hk) {
					hookCalls[v.ID()] = hk
				}
			}
		}
	}

	lat := make([]mprofLatVal, nVals)
	execBlock := make([]bool, nBlocks)
	execEdge := make([][]bool, nBlocks)
	for bi := range nBlocks {
		execEdge[bi] = make([]bool, fn.BlockAt(bi).NumSuccs())
	}

	if nBlocks == 0 {
		return mprofSCCPPlan{constVal: lat, hookCalls: hookCalls}
	}
	execBlock[0] = true

	evalVal := func(b goir.Block, v goir.Value) mprofLatVal {
		if v.IsMemory() {
			return mprofLatVal{kind: mprofLatBottom}
		}
		switch v.Op() {
		case goir.OpConstInt:
			return mprofLatVal{kind: mprofLatConst, val: v.AuxInt()}
		case goir.OpSelectN:
			if v.NumArgs() == 1 && v.AuxInt() == 0 {
				srcID := v.ArgID(0)
				if hk, ok := hookCalls[srcID]; ok {
					switch hk {
					case mprofHookReturnFalse, mprofHookReturnZero:
						return mprofLatVal{kind: mprofLatConst, val: 0}
					case mprofHookReturnArg0:
						return lat[fn.Value(srcID).ArgID(0)]
					case mprofHookReturnArg1:
						return lat[fn.Value(srcID).ArgID(1)]
					}
				}
			}
			return mprofLatVal{kind: mprofLatBottom}
		case goir.OpPhi:
			cur := mprofLatVal{kind: mprofLatTop}
			for pi := range v.NumArgs() {
				if pi >= b.NumPreds() {
					break
				}
				pe := b.PredEdge(pi)
				if !execEdge[pe.Block()][pe.Index()] {
					continue
				}
				cur = meetMProfLat(cur, lat[v.ArgID(pi)])
				if cur.kind == mprofLatBottom {
					break
				}
			}
			return cur
		case goir.OpNot:
			if v.NumArgs() == 1 && v.Type().Kind() == goir.TypeBool {
				arg := lat[v.ArgID(0)]
				if arg.kind == mprofLatConst {
					if arg.val == 0 {
						return mprofLatVal{kind: mprofLatConst, val: 1}
					}
					return mprofLatVal{kind: mprofLatConst, val: 0}
				}
				return arg
			}
			return mprofLatVal{kind: mprofLatBottom}
		case goir.OpAnd:
			if v.NumArgs() == 2 {
				a, bv := lat[v.ArgID(0)], lat[v.ArgID(1)]
				if (a.kind == mprofLatConst && a.val == 0) || (bv.kind == mprofLatConst && bv.val == 0) {
					return mprofLatVal{kind: mprofLatConst, val: 0}
				}
				if a.kind == mprofLatConst && bv.kind == mprofLatConst {
					return mprofLatVal{kind: mprofLatConst, val: a.val & bv.val}
				}
				if a.kind == mprofLatBottom || bv.kind == mprofLatBottom {
					return mprofLatVal{kind: mprofLatBottom}
				}
				return mprofLatVal{kind: mprofLatTop}
			}
			return mprofLatVal{kind: mprofLatBottom}
		case goir.OpOr:
			if v.NumArgs() == 2 {
				a, bv := lat[v.ArgID(0)], lat[v.ArgID(1)]
				if a.kind == mprofLatConst && bv.kind == mprofLatConst {
					return mprofLatVal{kind: mprofLatConst, val: a.val | bv.val}
				}
				if a.kind == mprofLatBottom || bv.kind == mprofLatBottom {
					return mprofLatVal{kind: mprofLatBottom}
				}
				return mprofLatVal{kind: mprofLatTop}
			}
			return mprofLatVal{kind: mprofLatBottom}
		case goir.OpXor:
			if v.NumArgs() == 2 {
				a, bv := lat[v.ArgID(0)], lat[v.ArgID(1)]
				if a.kind == mprofLatConst && bv.kind == mprofLatConst {
					return mprofLatVal{kind: mprofLatConst, val: a.val ^ bv.val}
				}
				if a.kind == mprofLatBottom || bv.kind == mprofLatBottom {
					return mprofLatVal{kind: mprofLatBottom}
				}
				return mprofLatVal{kind: mprofLatTop}
			}
			return mprofLatVal{kind: mprofLatBottom}
		case goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
			if v.NumArgs() == 2 {
				a, bv := lat[v.ArgID(0)], lat[v.ArgID(1)]
				if a.kind == mprofLatConst && bv.kind == mprofLatConst {
					if res, ok := evalMProfConstCmp(v.Op(), v.Arg(0).Type(), a.val, bv.val); ok {
						return mprofLatVal{kind: mprofLatConst, val: res}
					}
					return mprofLatVal{kind: mprofLatBottom}
				}
				if a.kind == mprofLatBottom || bv.kind == mprofLatBottom {
					return mprofLatVal{kind: mprofLatBottom}
				}
				return mprofLatVal{kind: mprofLatTop}
			}
			return mprofLatVal{kind: mprofLatBottom}
		default:
			return mprofLatVal{kind: mprofLatBottom}
		}
	}

	markEdge := func(src ssa.BlockID, slot int) bool {
		if execEdge[src][slot] {
			return false
		}
		execEdge[src][slot] = true
		tgt := fn.Block(src).Succ(slot)
		execBlock[tgt] = true
		return true
	}

	// Monotone fixed point over executable blocks, edges, and value lattice.
	for changed := true; changed; {
		changed = false
		for bi := range nBlocks {
			if !execBlock[bi] {
				continue
			}
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				next := evalVal(b, v)
				if next != lat[v.ID()] {
					lat[v.ID()] = next
					changed = true
				}
			}
			bid := ssa.BlockID(bi)
			if b.Kind() == goir.BlockIf && b.NumControls() == 1 && b.NumSuccs() == 2 {
				c := lat[b.Control(0)]
				switch c.kind {
				case mprofLatConst:
					slot := 1
					if c.val != 0 {
						slot = 0
					}
					if markEdge(bid, slot) {
						changed = true
					}
				case mprofLatBottom:
					if markEdge(bid, 0) {
						changed = true
					}
					if markEdge(bid, 1) {
						changed = true
					}
				}
				continue
			}
			for si := range b.NumSuccs() {
				if markEdge(bid, si) {
					changed = true
				}
			}
		}
	}

	foldedIf := make(map[ssa.BlockID]int)
	for bi := range nBlocks {
		if !execBlock[bi] {
			continue
		}
		b := fn.BlockAt(bi)
		if b.Kind() == goir.BlockIf && b.NumControls() == 1 && b.NumSuccs() == 2 {
			if c := lat[b.Control(0)]; c.kind == mprofLatConst {
				slot := 1
				if c.val != 0 {
					slot = 0
				}
				foldedIf[ssa.BlockID(bi)] = slot
			}
		}
	}

	// Compute iterative DFS reverse postorder over surviving edges from block 0.
	visited := make([]bool, nBlocks)
	post := make([]ssa.BlockID, 0, nBlocks)
	type frame struct {
		bid  ssa.BlockID
		next int
	}
	stack := make([]frame, 0, min(nBlocks, 32))
	visited[0] = true
	stack = append(stack, frame{bid: 0})
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		b := fn.Block(top.bid)
		if slot, folded := foldedIf[top.bid]; folded {
			if top.next == 0 {
				top.next = 1
				succ := b.Succ(slot)
				if !visited[succ] {
					visited[succ] = true
					stack = append(stack, frame{bid: succ})
					continue
				}
			}
		} else if top.next < b.NumSuccs() {
			succ := b.Succ(top.next)
			top.next++
			if !visited[succ] {
				visited[succ] = true
				stack = append(stack, frame{bid: succ})
				continue
			}
			continue
		}
		post = append(post, top.bid)
		stack = stack[:len(stack)-1]
	}

	rpo := make([]ssa.BlockID, len(post))
	for i := range post {
		rpo[i] = post[len(post)-1-i]
	}
	return mprofSCCPPlan{
		rpo:       rpo,
		constVal:  lat,
		foldedIf:  foldedIf,
		hookCalls: hookCalls,
	}
}

func rewriteMProfCallerFunc(work *goir.Package, fn goir.Func) {
	plan := buildMProfSCCPPlan(fn)
	rw := goir.NewCFGRewriter(work, fn, plan.rpo)
	fb := rw.Builder()

	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		nb := rw.Block(oldBid)
		rw.EmitPhis(oldBid)

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			oldID := v.ID()

			if elem, ok := rw.ResolveSelectN(v); ok {
				rw.MapValue(oldID, elem)
				continue
			}

			if hk, isHook := plan.hookCalls[oldID]; isHook {
				memIn := rw.Lookup(v.MemoryArg())
				switch hk {
				case mprofHookElideVoid:
					rw.MapValue(oldID, memIn)
				case mprofHookReturnFalse, mprofHookReturnZero:
					c := fb.AddConstInt(nb, v.Type().TupleElem(0).ID(), 0)
					rw.MapTuple(oldID, []ssa.ValueID{c, memIn})
				case mprofHookReturnArg0:
					rw.MapTuple(oldID, []ssa.ValueID{rw.Lookup(v.ArgID(0)), memIn})
				case mprofHookReturnArg1:
					rw.MapTuple(oldID, []ssa.ValueID{rw.Lookup(v.ArgID(1)), memIn})
				}
				continue
			}

			if v.IsPure() && isMProfFoldablePureOp(v.Op()) && plan.constVal[oldID].kind == mprofLatConst {
				k := v.Type().Kind()
				if k == goir.TypeBool || isMProfIntKind(k) {
					c := fb.AddConstInt(nb, v.TypeID(), plan.constVal[oldID].val)
					rw.MapValue(oldID, c)
					continue
				}
			}

			rw.CloneValue(nb, v)
		}

		if slot, folded := plan.foldedIf[oldBid]; folded {
			rw.WireFoldedEdge(oldBid, nb, slot)
			continue
		}
		rw.WireTerminator(oldBid, nb)
	}

	rw.Finish(work, nil, "")
}

func isMProfFoldablePureOp(op goir.Op) bool {
	switch op {
	case goir.OpNot, goir.OpAnd, goir.OpOr, goir.OpXor,
		goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
		return true
	default:
		return false
	}
}

func isMProfIntKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeInt, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeUint, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUintptr:
		return true
	default:
		return false
	}
}

func evalMProfConstCmp(op goir.Op, t goir.Type, a, b int64) (int64, bool) {
	if !t.Valid() {
		return 0, false
	}
	boolRes := func(v bool) (int64, bool) {
		if v {
			return 1, true
		}
		return 0, true
	}
	switch t.Kind() {
	case goir.TypeBool:
		ab, bb := a != 0, b != 0
		switch op {
		case goir.OpCmpEQ:
			return boolRes(ab == bb)
		case goir.OpCmpNE:
			return boolRes(ab != bb)
		default:
			return 0, false
		}
	case goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64, goir.TypeInt:
		sa, sb := signExtendMProf(a, t.Size()), signExtendMProf(b, t.Size())
		switch op {
		case goir.OpCmpEQ:
			return boolRes(sa == sb)
		case goir.OpCmpNE:
			return boolRes(sa != sb)
		case goir.OpCmpLT:
			return boolRes(sa < sb)
		case goir.OpCmpLE:
			return boolRes(sa <= sb)
		case goir.OpCmpGT:
			return boolRes(sa > sb)
		case goir.OpCmpGE:
			return boolRes(sa >= sb)
		default:
			return 0, false
		}
	case goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUint, goir.TypeUintptr:
		ua, ub := zeroExtendMProf(a, t.Size()), zeroExtendMProf(b, t.Size())
		switch op {
		case goir.OpCmpEQ:
			return boolRes(ua == ub)
		case goir.OpCmpNE:
			return boolRes(ua != ub)
		case goir.OpCmpLT:
			return boolRes(ua < ub)
		case goir.OpCmpLE:
			return boolRes(ua <= ub)
		case goir.OpCmpGT:
			return boolRes(ua > ub)
		case goir.OpCmpGE:
			return boolRes(ua >= ub)
		default:
			return 0, false
		}
	default:
		return 0, false
	}
}

func signExtendMProf(v, size int64) int64 {
	switch size {
	case 1:
		return int64(int8(v))
	case 2:
		return int64(int16(v))
	case 4:
		return int64(int32(v))
	default:
		return v
	}
}

func zeroExtendMProf(v, size int64) uint64 {
	switch size {
	case 1:
		return uint64(uint8(v))
	case 2:
		return uint64(uint16(v))
	case 4:
		return uint64(uint32(v))
	default:
		return uint64(v)
	}
}

func computeRetainedMProfSyms(work *goir.Package) map[string]bool {
	retained := make(map[string]bool)
	var queue []string
	mark := func(sym string) {
		if sym == "" || retained[sym] {
			return
		}
		if !isCandidateDeadMProfFunc(sym) && !isCandidateDeadMProfGlobal(sym) {
			return
		}
		retained[sym] = true
		queue = append(queue, sym)
	}

	scanFunc := func(fn goir.Func) {
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op().UsesAuxSym() {
					mark(v.SymName())
				}
			}
		}
	}

	candGlobals := make(map[string]goir.Global)
	for i := range work.NumGlobals() {
		g := work.Global(i)
		if isCandidateDeadMProfGlobal(g.Sym) {
			candGlobals[g.Sym] = g
			continue
		}
		for ri := range g.RelocsLen() {
			mark(g.Reloc(ri).Sym)
		}
	}
	for i := range work.NumInitSyms() {
		mark(work.Symbol(work.InitSym(i)))
	}
	for fi := range work.NumFuncs() {
		fn := work.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() || isCandidateDeadMProfFunc(fn.Sym()) {
			continue
		}
		scanFunc(fn)
	}

	// Transitively retain any candidate referenced by another retained candidate.
	for head := 0; head < len(queue); head++ {
		sym := queue[head]
		if fn := work.Func(sym); fn.Valid() && fn.IsDefined() {
			scanFunc(fn)
		}
		if g, ok := candGlobals[sym]; ok {
			for ri := range g.RelocsLen() {
				mark(g.Reloc(ri).Sym)
			}
		}
	}
	return retained
}
