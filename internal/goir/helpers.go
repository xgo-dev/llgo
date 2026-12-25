package goir

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// IsTupleWithTrailingMem reports whether t is a multi-element tuple whose last
// element is the linear memory token TypeMem.
func IsTupleWithTrailingMem(t Type) bool {
	return t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMemory()
}

// OpInlineCost returns the canonical per-instruction inline cost weight shared
// by Stage 2 RawSummary candidate screening and Stage 4 inline cost estimation.
// Returns a negative value for operations that disqualify a function from
// inlining (OpInvalid, OpRecover, OpDeferPush, OpDeferRun, Stage 5 OpCoro*).
func OpInlineCost(op Op) int32 {
	switch op {
	case OpInvalid, OpRecover, OpDeferPush, OpDeferRun, OpCoroAllocFrame, OpCoroSuspend:
		return -1
	case OpInitMem, OpParam, OpSelectN, OpUndef:
		return 0
	case OpCall, OpIfaceCall, OpCallIndirect, OpForeignCall, OpPyCall:
		return 5
	case OpGoSpawn, OpChanSelect, OpPanic:
		return 40
	case OpAlloc, OpHeapAlloc, OpSliceMake, OpMapMake, OpChanMake, OpMakeClosure, OpMakeIface:
		return 2
	default:
		return 1
	}
}

// ComputeInlineCost estimates the instruction/CFG inlining cost of fn over its
// reachable CFG. Returns a negative value if fn has no reachable BlockRet or
// contains an op that must never be inlined.
func ComputeInlineCost(fn Func) int32 {
	if !fn.Valid() || !fn.IsDefined() {
		return -1
	}
	rpo := fn.DomTree().RPO()
	liveBlks := ConstReachableBlocks(fn)
	var cost int32
	hasRet := false
	for idx, bid := range rpo {
		if !liveBlks[bid] {
			continue
		}
		b := fn.Block(bid)
		if b.Kind() == BlockRet {
			hasRet = true
		}
		if idx > 0 {
			cost += 2
		}
		for vi := range b.NumValues() {
			c := OpInlineCost(b.Value(vi).Op())
			if c < 0 {
				return -1
			}
			cost += c
		}
	}
	if !hasRet {
		return -1
	}
	return cost
}

// ConstReachableBlocks marks blocks reachable from entry block 0 while pruning
// statically-dead constant-condition BlockIf edges (e.g. `if race.Enabled`,
// `if goexperiment.*`).
func ConstReachableBlocks(fn Func) []bool {
	n := fn.NumBlocks()
	live := make([]bool, n)
	if n == 0 {
		return live
	}
	live[0] = true
	queue := make([]ssa.BlockID, 1, min(n, 32))
	queue[0] = 0
	for head := 0; head < len(queue); head++ {
		b := fn.Block(queue[head])
		if b.Kind() == BlockIf && b.NumControls() == 1 && b.NumSuccs() == 2 {
			cond := fn.Value(b.Control(0))
			if cond.Op() == OpConstInt {
				target := b.Succ(1)
				if cond.AuxInt() != 0 {
					target = b.Succ(0)
				}
				if !live[target] {
					live[target] = true
					queue = append(queue, target)
				}
				continue
			}
		}
		for i := range b.NumSuccs() {
			s := b.Succ(i)
			if !live[s] {
				live[s] = true
				queue = append(queue, s)
			}
		}
	}
	return live
}

// ConstReachableRPO filters rpo to blocks reachable from entry block 0 after
// folding statically constant BlockIf branches.
func ConstReachableRPO(fn Func, rpo []ssa.BlockID) []ssa.BlockID {
	if fn.NumBlocks() == 0 || len(rpo) == 0 {
		return rpo
	}
	live := ConstReachableBlocks(fn)
	allLive := true
	for _, bid := range rpo {
		if !live[bid] {
			allLive = false
			break
		}
	}
	if allLive {
		return rpo
	}
	out := make([]ssa.BlockID, 0, len(rpo))
	for _, bid := range rpo {
		if live[bid] {
			out = append(out, bid)
		}
	}
	return out
}

// VisitPtrWords invokes visit(wordIdx) for every pointer-bearing word in a
// value of Go type t laid out starting at byte offset baseOffset (with Go word
// width wordSize). Shared by Stage 5 coroutine frame bitmaps and Stage 6
// reflectdata GC type bitmaps so both use identical pointer-word semantics.
func VisitPtrWords(t Type, baseOffset, wordSize int64, visit func(wordIdx int64)) {
	if !t.Valid() || !t.HasPointers() || wordSize <= 0 {
		return
	}
	switch t.Kind() {
	case TypeUnsafePtr, TypePointer, TypeMap, TypeChan, TypeString, TypeSlice:
		visit(baseOffset / wordSize)
	case TypeFunc:
		if !t.IsNativeFunc() {
			visit(baseOffset / wordSize)
		}
	case TypeInterface:
		// Both type/itab word 0 and data pointer word 1 are marked (matching Go typebits).
		visit(baseOffset / wordSize)
		visit(baseOffset/wordSize + 1)
	case TypeArray:
		elem := t.Elem()
		if !elem.HasPointers() {
			return
		}
		elemSize := elem.Size()
		for i := int64(0); i < t.ArrayLen(); i++ {
			VisitPtrWords(elem, baseOffset+i*elemSize, wordSize, visit)
		}
	case TypeStruct:
		for i := range t.NumFields() {
			ft := t.FieldType(i)
			if !ft.HasPointers() {
				continue
			}
			VisitPtrWords(ft, baseOffset+t.Field(i).Offset, wordSize, visit)
		}
	}
}

// BuildValueUsers constructs the direct data-argument use list for every value in fn.
func BuildValueUsers(fn Func) [][]ssa.ValueID {
	users := make([][]ssa.ValueID, fn.NumValues())
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := fn.Value(vid)
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				if int(arg) < len(users) {
					users[arg] = append(users[arg], vid)
				}
			}
		}
	}
	return users
}

// IsPureAddressCompareUintptr reports whether a ptr->uintptr OpConvert vid
// flows exclusively through integer arithmetic into pure comparisons (e.g.
// slices.overlaps address-range checks) without ever escaping to a pointer
// reconstruction, store, call, phi, return, or switch. Shared by Stage 2
// summary building and Stage 4 escape analysis so both engines agree identically.
func IsPureAddressCompareUintptr(fn Func, vid ssa.ValueID, users [][]ssa.ValueID) bool {
	if int(vid) >= len(users) {
		return false
	}
	seen := make(map[ssa.ValueID]bool, 8)
	queue := []ssa.ValueID{vid}
	seen[vid] = true
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, uid := range users[cur] {
			uv := fn.Value(uid)
			switch uv.Op() {
			case OpCmpEQ, OpCmpNE, OpCmpLT, OpCmpLE, OpCmpGT, OpCmpGE:
				// Pure comparison produces bool; address does not escape.
			case OpAdd, OpSub, OpMul, OpAnd, OpOr, OpXor, OpAndNot, OpShl, OpShr:
				if !seen[uid] {
					seen[uid] = true
					queue = append(queue, uid)
				}
			case OpConvert:
				rt := uv.Type()
				if rt.IsTuple() && rt.NumTupleElems() > 0 {
					rt = rt.TupleElem(0)
				}
				if !rt.Valid() || rt.HasPointers() || rt.Kind() == TypeUnsafePtr || rt.Kind() == TypePointer {
					return false
				}
				if !seen[uid] {
					seen[uid] = true
					queue = append(queue, uid)
				}
			default:
				return false
			}
		}
	}
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		if blk.Kind() == BlockRet || blk.Kind() == BlockExit || blk.Kind() == BlockSwitch {
			for ci := range blk.NumControls() {
				if seen[blk.Control(ci)] {
					return false
				}
			}
		}
	}
	return true
}

// IsNoEscapeCallOnlyUintptr reports whether a ptr->uintptr OpConvert vid flows
// exclusively through integer arithmetic into pure comparisons or arguments of
// //go:noescape calls, foreign calls, or intrinsics without escaping to a
// pointer reconstruction, store, escaping call, phi, return, or switch.
func IsNoEscapeCallOnlyUintptr(p *Package, fn Func, vid ssa.ValueID, users [][]ssa.ValueID) bool {
	if int(vid) >= len(users) {
		return false
	}
	seen := make(map[ssa.ValueID]bool, 8)
	queue := []ssa.ValueID{vid}
	seen[vid] = true
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, uid := range users[cur] {
			uv := fn.Value(uid)
			switch uv.Op() {
			case OpCmpEQ, OpCmpNE, OpCmpLT, OpCmpLE, OpCmpGT, OpCmpGE:
			case OpForeignCall, OpIntrinsic:
				if !uv.HasFlag(FlagNoEscape) {
					return false
				}
			case OpCall:
				sym := uv.SymName()
				if sym != "internal/abi.NoEscape" {
					if p == nil {
						return false
					}
					if callee := p.Func(sym); !callee.Valid() || callee.Policy()&PolicyNoEscape == 0 {
						return false
					}
				}
			case OpAdd, OpSub, OpMul, OpAnd, OpOr, OpXor, OpAndNot, OpShl, OpShr:
				if !seen[uid] {
					seen[uid] = true
					queue = append(queue, uid)
				}
			case OpConvert:
				rt := uv.Type()
				if rt.IsTuple() && rt.NumTupleElems() > 0 {
					rt = rt.TupleElem(0)
				}
				if !rt.Valid() || rt.HasPointers() || rt.Kind() == TypeUnsafePtr || rt.Kind() == TypePointer {
					return false
				}
				if !seen[uid] {
					seen[uid] = true
					queue = append(queue, uid)
				}
			default:
				return false
			}
		}
	}
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		if blk.Kind() == BlockRet || blk.Kind() == BlockExit || blk.Kind() == BlockSwitch {
			for ci := range blk.NumControls() {
				if seen[blk.Control(ci)] {
					return false
				}
			}
		}
	}
	return true
}

func summarizeDeclEscape(f Func) LocalEscape {
	sig := f.Sig()
	nParams := min(sig.NumParams(), 64)
	if nParams == 0 {
		return LocalEscape{}
	}
	allMask := paramBitMask(nParams)
	var le LocalEscape
	if f.Policy()&PolicyNoEscape != 0 {
		le.NoEscapeParamMask = allMask
	}
	if isReadOnlyNoEscapeDecl(f.Sym()) {
		le.NoEscapeParamMask = allMask
		le.ReadOnlyParamMask = allMask
	}
	// Mark non-pointer parameters as trivially non-escaping & read-only.
	var nonPtrMask uint64
	for i := range nParams {
		if !sig.Param(i).HasPointers() {
			nonPtrMask |= 1 << i
		}
	}
	le.NoEscapeParamMask |= nonPtrMask
	le.ReadOnlyParamMask |= nonPtrMask
	if f.Policy()&PolicyUintptrEscapes != 0 {
		le.NoEscapeParamMask = 0
		le.ReadOnlyParamMask = 0
	}
	return le
}

func paramBitMask(n int) uint64 {
	if n <= 0 {
		return 0
	}
	if n >= 64 {
		return ^uint64(0)
	}
	return (uint64(1) << n) - 1
}

func isExportedTypeName(name string) bool {
	if name == "" {
		return false
	}
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		name = name[dot+1:]
	}
	return len(name) > 0 && name[0] >= 'A' && name[0] <= 'Z'
}

func isReadOnlyNoEscapeDecl(sym string) bool {
	switch sym {
	case "internal/bytealg.Index", "internal/bytealg.IndexString",
		"internal/bytealg.IndexByte", "internal/bytealg.IndexByteString",
		"internal/bytealg.Count", "internal/bytealg.CountString",
		"internal/bytealg.Compare", "internal/bytealg.Equal",
		"internal/bytealg.HashStr", "internal/bytealg.HashStrBytes",
		"internal/bytealg.HashStrRev", "internal/bytealg.HashStrRevBytes":
		return true
	}
	return false
}

func isPureReadOnlyIntrinsic(name string) bool {
	switch name {
	case "runtime.decoderune", "complex", "real", "imag":
		return true
	}
	return false
}

func isScalarCopySource(v Value) bool {
	if v.NumArgs() < 2 {
		return false
	}
	srcT := v.Arg(1).Type()
	if v.Op() == OpSliceCopy {
		return srcT.Kind() == TypeString || (srcT.Kind() == TypeSlice && !srcT.Elem().HasPointers())
	}
	return srcT.Kind() == TypePointer && !srcT.Elem().HasPointers()
}
