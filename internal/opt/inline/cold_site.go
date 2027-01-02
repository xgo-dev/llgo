package inline

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isBoxingMakeIface(v goir.Value) bool {
	if v.NumArgs() == 0 {
		return false
	}
	dt, ok := v.AuxTypeHandle()
	if !ok || !dt.Valid() {
		dt = v.Arg(0).Type()
	}
	if !dt.Valid() || dt.Kind() == goir.TypeInterface || dt.Size() == 0 || goir.IsDirectIface(dt) {
		return false
	}
	return !goir.IsStaticBoxedConcreteMakeIface(v)
}

func isPureInitHelperSym(pkgPath, sym string) bool {
	if pkgPath == "" {
		return false
	}
	rest, ok := strings.CutPrefix(sym, pkgPath+".init$v")
	if !ok || len(rest) == 0 {
		return false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

// isInitCaller reports whether sym is a non-runtime package initialization
// function (pkg.init, pkg.init#N, pkg.init.*, pkg.init$pN, pkg.init$vN).
// Cold init sites do not inline non-tiny callees even when singleUsePrivate is true.
func isInitCaller(pkgPath, sym string) bool {
	if pkgPath == "" || pkgPath == "runtime" ||
		strings.HasPrefix(pkgPath, "internal/runtime/") ||
		strings.HasPrefix(pkgPath, "runtime/internal/") {
		return false
	}
	if sym == pkgPath+".init" || isPureInitHelperSym(pkgPath, sym) {
		return true
	}
	if rest, ok := strings.CutPrefix(sym, pkgPath+".init"); ok && len(rest) > 0 {
		return rest[0] == '#' || rest[0] == '.' || strings.HasPrefix(rest, "$p")
	}
	return false
}

func isColdStartupOrErrorFunc(pkgPath, sym string) bool {
	if pkgPath == "runtime" || sym == "" {
		return false
	}
	if isInitCaller(pkgPath, sym) || strings.Contains(sym, ".$mapinit.") || strings.Contains(sym, ".$mapfill.") {
		return true
	}
	return strings.HasSuffix(sym, ").Error")
}

// classifyCallerColdBlocks marks non-loop blocks in caller that strictly lead
// to either a panic/trap (ColdPanicBlocks) or a non-nil `error` interface
// return when caller also has a normal nil-error return.
func classifyCallerColdBlocks(fn goir.Func, liveBlks []bool, loopInfo goir.LoopInfo) []bool {
	n := fn.NumBlocks()
	cold := goir.ColdPanicBlocks(fn, liveBlks)
	sig := fn.Sig()
	if n == 0 || !sig.Valid() || sig.NumResults() == 0 {
		return cold
	}
	errIdx := sig.NumResults() - 1
	errT := sig.Result(errIdx)
	if !errT.Valid() || errT.Kind() != goir.TypeInterface ||
		errT.NumMethods() != 1 || errT.Method(0).Name != "Error" {
		return cold
	}

	hasNilErrRet := false
	errCold := make([]bool, n)
	var queue []ssa.BlockID
	for bi := range n {
		if !liveBlks[bi] || loopInfo.IsInLoop(ssa.BlockID(bi)) {
			continue
		}
		b := fn.BlockAt(bi)
		if b.Kind() != goir.BlockRet || b.NumControls() <= errIdx {
			continue
		}
		ev := fn.Value(b.Control(errIdx))
		if ev.Op() == goir.OpConstNil || ev.Op() == goir.OpConstZero {
			hasNilErrRet = true
			continue
		}
		// Require the error return block to not simply be a pass-through Phi
		// merging nil and non-nil error values.
		if ev.Op() == goir.OpPhi {
			continue
		}
		errCold[bi] = true
		queue = append(queue, ssa.BlockID(bi))
	}
	if !hasNilErrRet || len(queue) == 0 {
		return cold
	}
	for head := 0; head < len(queue); head++ {
		cb := fn.Block(queue[head])
		for pi := range cb.NumPreds() {
			p := cb.Pred(pi)
			if int(p) < 0 || int(p) >= n || !liveBlks[p] || loopInfo.IsInLoop(p) || errCold[p] {
				continue
			}
			pb := fn.Block(p)
			if pb.Kind() == goir.BlockRet {
				continue
			}
			allCold := false
			for si := range pb.NumSuccs() {
				s := pb.Succ(si)
				if int(s) < 0 || int(s) >= n || !liveBlks[s] {
					continue
				}
				if !errCold[s] && !cold[s] {
					allCold = false
					break
				}
				allCold = true
			}
			if allCold {
				errCold[p] = true
				queue = append(queue, p)
			}
		}
	}
	for bi := range n {
		if errCold[bi] {
			cold[bi] = true
		}
	}
	return cold
}

// isTailReturnCall reports whether callVal is a tail-return call whose results
// are returned verbatim by BlockRet (with only SelectN plumbing between the
// call and return). Keeping suspending tail calls out-of-line preserves coro
// zero-$resume tail-passthrough, while calls like `once.Do(f); return p` whose
// caller returns values unrelated to callVal are not tail-passthrough sites.
func isTailReturnCall(caller goir.Func, callVal goir.Value) bool {
	b := caller.Block(callVal.BlockID())
	if b.Kind() != goir.BlockRet {
		return false
	}
	seenCall := false
	for vi := range b.NumValues() {
		vid := b.ValueID(vi)
		if vid == callVal.ID() {
			seenCall = true
			continue
		}
		if !seenCall {
			continue
		}
		op := caller.Value(vid).Op()
		if op != goir.OpSelectN && op != goir.OpUndef {
			return false
		}
	}
	if !seenCall {
		return false
	}
	callT := callVal.Type()
	var nCallRes int
	isTuple := false
	if callT.Valid() && !callT.IsMemory() && callT.Kind() != goir.TypeVoid {
		if callT.IsTuple() {
			isTuple = true
			for i := range callT.NumTupleElems() {
				if et := callT.TupleElem(i); et.Valid() && !et.IsMemory() {
					nCallRes++
				}
			}
		} else {
			nCallRes = 1
		}
	}
	if b.NumControls() != nCallRes {
		return false
	}
	if nCallRes == 0 {
		return true
	}
	if !isTuple {
		return b.Control(0) == callVal.ID()
	}
	for ri := range nCallRes {
		cv := caller.Value(b.Control(ri))
		if !cv.Valid() || cv.Op() != goir.OpSelectN || cv.NumArgs() == 0 || cv.ArgID(0) != callVal.ID() || cv.AuxInt() != int64(ri) {
			return false
		}
	}
	return true
}
