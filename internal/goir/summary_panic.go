package goir

import (
	"cmp"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir/summary"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type domCmpKind uint8

const (
	domCmpLE domCmpKind = iota
	domCmpLT
	domCmpEQ
	domCmpNE
)

type domCmpFact struct {
	kind domCmpKind
	lhs  Value
	rhs  Value
}

// summaryPanicDeferTracker collects local panic/nil-check/bounds-check
// precision, non-nil direct-call argument masks, and defer-only call
// partitioning during GoIR FuncSummary construction.
type summaryPanicDeferTracker struct {
	dom                  *ssa.DomTree
	predCount            []int
	nonDeferDirectCalls  map[string]bool
	deferDirectCalls     map[string]bool
	nonDeferIndirectSigs map[string]bool
	deferIndirectSigs    map[string]bool
	nonDeferParamMask    uint64
	deferParamMask       uint64
	nonDeferHasIndirect  bool
	deferHasIndirect     bool
	nonNilCallSeen       map[string]bool
	nonNilCallMasks      map[string]uint64
}

func (t *summaryPanicDeferTracker) ensureDom(f Func) (*ssa.DomTree, []int) {
	if t.dom == nil {
		t.dom = f.DomTree()
	}
	if t.predCount == nil {
		counts := make([]int, f.NumBlocks())
		for _, bid := range t.dom.RPO() {
			b := f.Block(bid)
			for si := range b.NumSuccs() {
				s := b.Succ(si)
				if int(s) >= 0 && int(s) < len(counts) {
					counts[s]++
				}
			}
		}
		t.predCount = counts
	}
	return t.dom, t.predCount
}

func isPointerLikeKind(k TypeKind) bool {
	return k == TypePointer || k == TypeUnsafePtr
}

func unwrapPtrCastVal(v Value) Value {
	for range 8 {
		if !v.Valid() {
			break
		}
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 && isPointerLikeKind(v.Type().Kind()) && isPointerLikeKind(v.Arg(0).Type().Kind()) {
				v = v.Arg(0)
				continue
			}
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
				src := v.Arg(0)
				if src.Op() == OpAlloc || src.Op() == OpHeapAlloc || src.Op() == OpMakeClosure || src.Op() == OpMakeIface {
					v = src
					continue
				}
			}
		}
		break
	}
	return v
}

func isAlwaysNonNilAddr(p *Package, v Value, depth int) bool {
	if !v.Valid() || depth > 8 {
		return false
	}
	base := unwrapPtrCastVal(v)
	switch base.Op() {
	case OpAlloc, OpHeapAlloc, OpClosureEnv, OpMakeClosure:
		return true
	case OpGlobalAddr, OpFuncAddr:
		return !base.HasFlag(FlagExternWeak)
	case OpMakeIface:
		var srcT Type
		if base.AuxType() != 0 && p != nil && p.validTypeID(base.AuxType()) {
			srcT = p.Type(base.AuxType())
		} else if base.NumArgs() >= 1 {
			srcT = base.Arg(0).Type()
		}
		return srcT.Valid() && srcT.Kind() != TypeInterface
	case OpFieldAddr, OpIndexAddr:
		return base.NumArgs() >= 1 && isAlwaysNonNilAddr(p, base.Arg(0), depth+1)
	case OpPtrAdd:
		if base.NumArgs() >= 2 && base.Arg(1).Op() == OpConstInt &&
			base.Arg(1).AuxInt() >= 0 && base.Arg(1).AuxInt() < 4096 {
			return isAlwaysNonNilAddr(p, base.Arg(0), depth+1)
		}
	}
	return false
}

func (t *summaryPanicDeferTracker) isLocalNonNilPtr(p *Package, f Func, blk Block, target Value) bool {
	if !target.Valid() {
		return false
	}
	if isAlwaysNonNilAddr(p, target, 0) {
		return true
	}
	base := unwrapPtrCastVal(target)
	if isLocalNonNilCallTarget(p, f, blk, base, &t.dom, &t.predCount) {
		return true
	}
	if base.ID() != target.ID() {
		return isLocalNonNilCallTarget(p, f, blk, target, &t.dom, &t.predCount)
	}
	return false
}

func nilCheckParamIndex(v Value) (uint8, bool) {
	base := unwrapPtrCastVal(v)
	if base.Valid() && base.Op() == OpParam {
		if idx := base.AuxInt(); idx >= 0 && idx < 64 {
			return uint8(idx), true
		}
	}
	return 0, false
}

func (t *summaryPanicDeferTracker) collectDomCmpFacts(f Func, blk Block) []domCmpFact {
	if f.NumBlocks() <= 1 {
		return nil
	}
	dt, counts := t.ensureDom(f)
	var facts []domCmpFact
	cur := blk.id
	for cur != ssa.NoBlock {
		parent := dt.IDom(cur)
		if parent == ssa.NoBlock || parent == cur {
			break
		}
		if int(cur) >= 0 && int(cur) < len(counts) && counts[cur] == 1 {
			pBlk := f.Block(parent)
			if pBlk.Kind() == BlockIf && pBlk.NumControls() >= 1 && pBlk.NumSuccs() >= 2 {
				isTrue := pBlk.Succ(0) == cur && pBlk.Succ(1) != cur
				isFalse := pBlk.Succ(1) == cur && pBlk.Succ(0) != cur
				if isTrue || isFalse {
					cond := f.Value(pBlk.Control(0))
					for cond.Valid() && cond.Op() == OpNot && cond.NumArgs() == 1 {
						isTrue = !isTrue
						isFalse = !isFalse
						cond = cond.Arg(0)
					}
					if cond.Valid() && cond.NumArgs() == 2 {
						a, b := cond.Arg(0), cond.Arg(1)
						if a.Valid() && b.Valid() && isSignedIntKind(a.Type().Kind()) && isSignedIntKind(b.Type().Kind()) {
							switch cond.Op() {
							case OpCmpLT:
								if isTrue {
									facts = append(facts, domCmpFact{kind: domCmpLT, lhs: a, rhs: b})
								} else {
									facts = append(facts, domCmpFact{kind: domCmpLE, lhs: b, rhs: a})
								}
							case OpCmpLE:
								if isTrue {
									facts = append(facts, domCmpFact{kind: domCmpLE, lhs: a, rhs: b})
								} else {
									facts = append(facts, domCmpFact{kind: domCmpLT, lhs: b, rhs: a})
								}
							case OpCmpGT:
								if isTrue {
									facts = append(facts, domCmpFact{kind: domCmpLT, lhs: b, rhs: a})
								} else {
									facts = append(facts, domCmpFact{kind: domCmpLE, lhs: a, rhs: b})
								}
							case OpCmpGE:
								if isTrue {
									facts = append(facts, domCmpFact{kind: domCmpLE, lhs: b, rhs: a})
								} else {
									facts = append(facts, domCmpFact{kind: domCmpLT, lhs: a, rhs: b})
								}
							case OpCmpEQ:
								if isTrue {
									facts = append(facts, domCmpFact{kind: domCmpEQ, lhs: a, rhs: b})
								} else {
									facts = append(facts, domCmpFact{kind: domCmpNE, lhs: a, rhs: b})
								}
							case OpCmpNE:
								if isTrue {
									facts = append(facts, domCmpFact{kind: domCmpNE, lhs: a, rhs: b})
								} else {
									facts = append(facts, domCmpFact{kind: domCmpEQ, lhs: a, rhs: b})
								}
							}
						}
					}
				}
			}
		}
		cur = parent
	}
	return facts
}

func signedConstVal(v Value) (int64, bool) {
	if !v.Valid() || v.Op() != OpConstInt || !isSignedIntKind(v.Type().Kind()) {
		return 0, false
	}
	return signExtendIntForType(v.AuxInt(), v.Type()), true
}

func samePureIntVal(a, b Value) bool {
	if !a.Valid() || !b.Valid() {
		return false
	}
	if a.ID() == b.ID() {
		return true
	}
	if ka, okA := signedConstVal(a); okA {
		if kb, okB := signedConstVal(b); okB {
			return ka == kb
		}
	}
	if a.Op() != b.Op() || a.NumArgs() != b.NumArgs() {
		return false
	}
	switch a.Op() {
	case OpStringLen, OpSliceLen, OpSliceCap:
		return a.NumArgs() == 1 && a.ArgID(0) == b.ArgID(0)
	case OpConvert:
		return a.NumArgs() == 1 && a.Type().Identical(b.Type()) && samePureIntVal(a.Arg(0), b.Arg(0))
	case OpSub, OpAdd:
		return a.NumArgs() == 2 && samePureIntVal(a.Arg(0), b.Arg(0)) && samePureIntVal(a.Arg(1), b.Arg(1))
	}
	return false
}

func isProvablyNonNeg(v Value, facts []domCmpFact, depth int) bool {
	if !v.Valid() || depth > 4 {
		return false
	}
	if k, ok := signedConstVal(v); ok {
		return k >= 0
	}
	switch v.Op() {
	case OpStringLen, OpSliceLen, OpSliceCap:
		return true
	case OpAnd:
		if v.NumArgs() == 2 {
			if k, ok := signedConstVal(v.Arg(0)); ok && k >= 0 {
				return true
			}
			if k, ok := signedConstVal(v.Arg(1)); ok && k >= 0 {
				return true
			}
		}
	case OpConvert:
		if v.NumArgs() == 1 && isSignedIntKind(v.Type().Kind()) && isUnsignedIntKind(v.Arg(0).Type().Kind()) &&
			v.Arg(0).Type().Size() < v.Type().Size() {
			return true
		}
	case OpSub:
		if v.NumArgs() == 2 && isSignedIntKind(v.Type().Kind()) {
			a, b := v.Arg(0), v.Arg(1)
			if isProvablyNonNeg(b, facts, depth+1) && provesSignedLE(b, a, facts, depth+1) {
				return true
			}
		}
	}
	for _, ft := range facts {
		if samePureIntVal(ft.rhs, v) && (ft.kind == domCmpLE || ft.kind == domCmpLT || ft.kind == domCmpEQ) {
			if k, ok := signedConstVal(ft.lhs); ok && (k >= 0 || (ft.kind == domCmpLT && k == -1)) {
				return true
			}
		}
		if samePureIntVal(ft.lhs, v) && ft.kind == domCmpEQ {
			if k, ok := signedConstVal(ft.rhs); ok && k >= 0 {
				return true
			}
		}
	}
	return false
}

func provesSignedLE(a, b Value, facts []domCmpFact, depth int) bool {
	if !a.Valid() || !b.Valid() || depth > 4 {
		return false
	}
	if samePureIntVal(a, b) {
		return true
	}
	ka, okA := signedConstVal(a)
	kb, okB := signedConstVal(b)
	if okA && okB {
		return ka <= kb
	}
	if okA && ka == 0 && isProvablyNonNeg(b, facts, depth+1) {
		return true
	}
	if a.Op() == OpSub && a.NumArgs() == 2 && samePureIntVal(a.Arg(0), b) && isSignedIntKind(a.Type().Kind()) {
		if isProvablyNonNeg(a.Arg(1), facts, depth+1) && provesSignedLE(a.Arg(1), b, facts, depth+1) {
			return true
		}
	}
	for _, ft := range facts {
		switch ft.kind {
		case domCmpLE, domCmpLT:
			if samePureIntVal(ft.lhs, a) && samePureIntVal(ft.rhs, b) {
				return true
			}
			if okA && samePureIntVal(ft.rhs, b) {
				if kc, okC := signedConstVal(ft.lhs); okC {
					if ft.kind == domCmpLE && ka <= kc {
						return true
					}
					if ft.kind == domCmpLT && (ka <= kc || (kc < (1<<62) && ka <= kc+1)) {
						return true
					}
				}
			}
		case domCmpEQ:
			if (samePureIntVal(ft.lhs, a) && samePureIntVal(ft.rhs, b)) ||
				(samePureIntVal(ft.lhs, b) && samePureIntVal(ft.rhs, a)) {
				return true
			}
			if okA {
				if samePureIntVal(ft.lhs, b) {
					if kc, okC := signedConstVal(ft.rhs); okC && ka <= kc {
						return true
					}
				}
				if samePureIntVal(ft.rhs, b) {
					if kc, okC := signedConstVal(ft.lhs); okC && ka <= kc {
						return true
					}
				}
			}
		}
	}
	return false
}

func provesSignedLT(a, b Value, facts []domCmpFact) bool {
	if !a.Valid() || !b.Valid() {
		return false
	}
	ka, okA := signedConstVal(a)
	kb, okB := signedConstVal(b)
	if okA && okB {
		return ka < kb
	}
	for _, ft := range facts {
		switch ft.kind {
		case domCmpLT:
			if samePureIntVal(ft.lhs, a) && samePureIntVal(ft.rhs, b) {
				return true
			}
			if okA && samePureIntVal(ft.rhs, b) {
				if kc, okC := signedConstVal(ft.lhs); okC && ka <= kc {
					return true
				}
			}
		case domCmpLE:
			if okA && samePureIntVal(ft.rhs, b) {
				if kc, okC := signedConstVal(ft.lhs); okC && ka < kc {
					return true
				}
			}
		case domCmpEQ:
			if okA {
				if samePureIntVal(ft.lhs, b) {
					if kc, okC := signedConstVal(ft.rhs); okC && ka < kc {
						return true
					}
				}
				if samePureIntVal(ft.rhs, b) {
					if kc, okC := signedConstVal(ft.lhs); okC && ka < kc {
						return true
					}
				}
			}
		case domCmpNE:
			if okA && ka == 0 && isProvablyNonNeg(b, facts, 0) {
				if samePureIntVal(ft.lhs, b) {
					if kc, okC := signedConstVal(ft.rhs); okC && kc == 0 {
						return true
					}
				}
				if samePureIntVal(ft.rhs, b) {
					if kc, okC := signedConstVal(ft.lhs); okC && kc == 0 {
						return true
					}
				}
			}
		}
	}
	return false
}

func (t *summaryPanicDeferTracker) isLocalInBoundsCheck(f Func, blk Block, v Value) bool {
	facts := t.collectDomCmpFacts(f, blk)
	switch v.Op() {
	case OpBoundsCheck:
		if v.NumArgs() < 2 {
			return false
		}
		idx, bound := v.Arg(0), v.Arg(1)
		return isProvablyNonNeg(idx, facts, 0) && provesSignedLT(idx, bound, facts)
	case OpSliceBoundsCheck:
		if v.NumArgs() == 3 {
			low, high, bound := v.Arg(0), v.Arg(1), v.Arg(2)
			return isProvablyNonNeg(low, facts, 0) &&
				provesSignedLE(low, high, facts, 0) &&
				provesSignedLE(high, bound, facts, 0)
		}
		if v.NumArgs() == 4 {
			low, high, maxV, bound := v.Arg(0), v.Arg(1), v.Arg(2), v.Arg(3)
			return isProvablyNonNeg(low, facts, 0) &&
				provesSignedLE(low, high, facts, 0) &&
				provesSignedLE(high, maxV, facts, 0) &&
				provesSignedLE(maxV, bound, facts, 0)
		}
	}
	return false
}

func (t *summaryPanicDeferTracker) checkValuePanicAndNil(p *Package, f Func, blk Block, v Value, fs *FuncSummary) {
	pkgPath := p.PkgPath()
	canNilFault := pkgPath != "runtime" && !f.Sig().IsNativeFunc() && !f.HasFeature(FeatHasDefer)
	switch v.Op() {
	case OpNilCheck:
		if v.HasFlag(FlagNonNil) || (pkgPath == "runtime" && f.IsNoSplit()) {
			return
		}
		if v.NumArgs() > 0 && t.isLocalNonNilPtr(p, f, blk, v.Arg(0)) {
			return
		}
		if canNilFault && valueLocalMayNilFault(v) {
			fs.LocalMayNilFault = true
		}
		if !fs.LocalMayPanic && v.NumArgs() > 0 {
			if pIdx, ok := nilCheckParamIndex(v.Arg(0)); ok {
				fs.LocalNilPanicParamMask |= 1 << uint(pIdx)
				return
			}
		}
		fs.LocalMayPanic = true
		return
	case OpBoundsCheck, OpSliceBoundsCheck:
		if v.HasFlag(FlagInBounds) || (pkgPath == "runtime" && f.IsNoSplit()) {
			return
		}
		if !fs.LocalMayPanic && !t.isLocalInBoundsCheck(f, blk, v) {
			fs.LocalMayPanic = true
		}
		return
	case OpDeferPush:
		if !fs.LocalMayPanic && v.SymName() == "" {
			if v.NumArgs() == 0 || !t.isLocalNonNilPtr(p, f, blk, v.Arg(0)) {
				fs.LocalMayPanic = true
			}
		}
		return
	}
	if !fs.LocalMayPanic && valueLocalMayPanic(p, f, v) {
		fs.LocalMayPanic = true
	}
	if !fs.LocalMayNilFault && canNilFault && valueLocalMayNilFault(v) {
		fs.LocalMayNilFault = true
	}
}

func (t *summaryPanicDeferTracker) recordDirectCallArgs(p *Package, f Func, blk Block, v Value, name string, startArg int) {
	if name == "" {
		return
	}
	if t.nonDeferDirectCalls == nil {
		t.nonDeferDirectCalls = make(map[string]bool, 4)
	}
	t.nonDeferDirectCalls[name] = true
	var mask uint64
	n := min(v.NumArgs(), startArg+64)
	for ai := startArg; ai < n; ai++ {
		arg := v.Arg(ai)
		if arg.IsMemory() {
			continue
		}
		if isPointerLikeKind(arg.Type().Kind()) && t.isLocalNonNilPtr(p, f, blk, arg) {
			mask |= 1 << uint(ai-startArg)
		}
	}
	if t.nonNilCallSeen == nil {
		t.nonNilCallSeen = make(map[string]bool, 4)
		t.nonNilCallMasks = make(map[string]uint64, 4)
	}
	if !t.nonNilCallSeen[name] {
		t.nonNilCallSeen[name] = true
		t.nonNilCallMasks[name] = mask
	} else {
		t.nonNilCallMasks[name] &= mask
	}
}

func (t *summaryPanicDeferTracker) recordDeferDirectCallMask(name string) {
	if name == "" {
		return
	}
	if t.nonNilCallSeen == nil {
		t.nonNilCallSeen = make(map[string]bool, 4)
		t.nonNilCallMasks = make(map[string]uint64, 4)
	}
	t.nonNilCallSeen[name] = true
	t.nonNilCallMasks[name] = 0
}

func isRecoverDeferWrapper(p *Package, sym string) bool {
	if sym == "runtime.gorecover" || sym == "runtime.gorecoverDefer" || sym == "runtime.ehRecoverDirect" {
		return true
	}
	if p == nil || sym == "" {
		return false
	}
	callee := p.Func(sym)
	if !callee.Valid() || !callee.IsDefined() || !callee.IsWrapper() {
		return false
	}
	for bi := range callee.NumBlocks() {
		b := callee.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == OpRecover {
				return true
			}
			if v.Op() == OpCall {
				switch v.SymName() {
				case "runtime.gorecover", "runtime.gorecoverDefer", "runtime.ehRecoverDirect":
					return true
				}
			}
		}
	}
	return false
}

func (t *summaryPanicDeferTracker) recordDeferPush(
	p *Package,
	sym string,
	v Value,
	fs *FuncSummary,
	directCalls, indirectCallSigs map[string]struct{},
	paramCallSigs *[]ParamSig,
	paramCallEdges *[]ParamCallEdge,
) {
	pkgPath := p.PkgPath()
	fs.HasDefer = true
	fs.RuntimeInit |= UsesPanic
	addDeferTarget := func(target string) {
		directCalls[target] = struct{}{}
		t.recordDeferDirectCallMask(target)
		if isRecoverDeferWrapper(p, target) {
			fs.LocalBareRecover = true
			if t.nonDeferDirectCalls == nil {
				t.nonDeferDirectCalls = make(map[string]bool, 4)
			}
			t.nonDeferDirectCalls[target] = true
			return
		}
		if strings.HasSuffix(target, ".$deferChain") {
			if t.nonDeferDirectCalls == nil {
				t.nonDeferDirectCalls = make(map[string]bool, 4)
			}
			t.nonDeferDirectCalls[target] = true
			return
		}
		if t.deferDirectCalls == nil {
			t.deferDirectCalls = make(map[string]bool, 2)
		}
		t.deferDirectCalls[target] = true
	}
	if name := v.SymName(); name != "" {
		addDeferTarget(name)
		summary.RecordReflectTypeCapRef(sym, name, fs)
		if pkgPath != "runtime" && summary.IsDynamicIfaceMethodSym(name) {
			fs.UsesDynamicIfaceMethod = true
			fs.RuntimeInit |= UsesPanic | UsesAlloc
		}
		for ai := 1; ai < v.NumArgs(); ai++ {
			if !v.Arg(ai).IsMemory() {
				at := v.Arg(ai).Type()
				ak := at.Kind()
				if ak == TypeFunc || ak == TypeInterface ||
					(ak == TypeSlice && at.Elem().Kind() == TypeInterface) ||
					(ak == TypePointer && (structHasIfaceField(at.Elem()) || structHasFuncField(at.Elem()))) ||
					(ak == TypeStruct && structHasFuncField(at)) {
					*paramCallEdges = append(*paramCallEdges, ParamCallEdge{Callee: name})
					break
				}
			}
		}
		return
	}
	if v.NumArgs() > 0 {
		calleeSym, isParam, pIdx, isNil := resolveLocalFuncVal(v.Arg(0))
		if calleeSym != "" {
			addDeferTarget(calleeSym)
		} else if isNil {
			// Deferring literal nil panics without suspending.
		} else if sk := CanonicalFuncSigKey(v.Arg(0).Type()); sk != "" {
			if isParam {
				fs.ParamCallMask |= 1 << uint(pIdx)
				fs.ParamInvokeIncompleteMask |= 1 << uint(pIdx)
				t.deferParamMask |= 1 << uint(pIdx)
				*paramCallSigs = append(*paramCallSigs, ParamSig{ParamIdx: uint8(pIdx), SigKey: sk})
			} else {
				indirectCallSigs[sk] = struct{}{}
				if t.deferIndirectSigs == nil {
					t.deferIndirectSigs = make(map[string]bool, 2)
				}
				t.deferIndirectSigs[sk] = true
			}
		} else {
			fs.HasIndirectCall = true
			t.deferHasIndirect = true
		}
		return
	}
	fs.HasIndirectCall = true
	t.deferHasIndirect = true
}

func (t *summaryPanicDeferTracker) finalize(fs *FuncSummary) {
	if len(t.deferDirectCalls) > 0 {
		var only []string
		for c := range t.deferDirectCalls {
			if !t.nonDeferDirectCalls[c] {
				only = append(only, c)
			}
		}
		if len(only) > 0 {
			slices.Sort(only)
			fs.DeferOnlyDirectCalls = only
		}
	}
	if len(t.deferIndirectSigs) > 0 {
		var only []string
		for sk := range t.deferIndirectSigs {
			if !t.nonDeferIndirectSigs[sk] {
				only = append(only, sk)
			}
		}
		if len(only) > 0 {
			slices.Sort(only)
			fs.DeferOnlyIndirectSigs = only
		}
	}
	fs.DeferOnlyParamMask = t.deferParamMask &^ t.nonDeferParamMask
	fs.DeferOnlyHasIndirectCall = t.deferHasIndirect && !t.nonDeferHasIndirect
	if fs.LocalMayPanic {
		fs.LocalNilPanicParamMask = 0
	}
	if !fs.LocalMayPanic && len(t.nonNilCallMasks) > 0 {
		var out []NonNilCallArgs
		for callee, mask := range t.nonNilCallMasks {
			if mask != 0 {
				out = append(out, NonNilCallArgs{Callee: callee, NonNilArgMask: mask})
			}
		}
		if len(out) > 0 {
			slices.SortFunc(out, func(a, b NonNilCallArgs) int {
				return cmp.Compare(a.Callee, b.Callee)
			})
			fs.NonNilDirectCalls = out
		}
	}
}
