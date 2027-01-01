package goir

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// IsTupleWithTrailingMem reports whether t is a multi-element tuple whose last
// element is the linear memory token TypeMem.
func IsTupleWithTrailingMem(t Type) bool {
	return t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMemory()
}

// IsSingleGoPtrKind reports whether t is a primitive single-pointer Go type
// whose SSA representation is a bare physical pointer (*T, unsafe.Pointer,
// map, chan, or non-native Go funcval).
func IsSingleGoPtrKind(t Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case TypePointer, TypeUnsafePtr, TypeMap, TypeChan:
		return true
	case TypeFunc:
		return !t.IsNativeFunc()
	default:
		return false
	}
}

// IsDirectIface reports whether a concrete value of type t is stored directly
// in the single-word data field of an interface value (matching Go's
// cmd/compile/internal/types.IsDirectIface and reflect.ArrayOf/StructOf:
// single-pointer types, non-native Go functions, 1-element arrays thereof,
// and single-field structs whose sole field is direct-iface).
func IsDirectIface(t Type) bool {
	for t.Valid() {
		switch t.Kind() {
		case TypePointer:
			// Pointers to NotInHeap types have PtrBytes == 0 and are stored
			// indirectly in interfaces (matching Go's cmd/compile/internal/types.IsDirectIface).
			return t.HasPointers()
		case TypeUnsafePtr, TypeMap, TypeChan:
			return true
		case TypeFunc:
			return !t.IsNativeFunc()
		case TypeArray:
			if t.ArrayLen() != 1 {
				return false
			}
			t = t.Elem()
		case TypeStruct:
			if t.NumFields() != 1 || t.Field(0).Offset != 0 {
				return false
			}
			ft := t.FieldType(0)
			if t.Size() != ft.Size() {
				return false
			}
			t = ft
		default:
			return false
		}
	}
	return false
}

// OpInlineCost returns the canonical per-instruction inline cost weight shared
// by RawSummary candidate screening and inline cost estimation.
// Returns a negative value for operations that disqualify a function from
// inlining (OpInvalid, OpRecover, OpDeferPush, OpDeferRun, OpCoro*).
func OpInlineCost(op Op) int32 {
	switch op {
	case OpInvalid, OpRecover, OpDeferPush, OpDeferRun, OpCoroAllocFrame, OpCoroSuspend:
		return -1
	case OpInitMem, OpParam, OpSelectN, OpUndef:
		return 0
	case OpCall, OpIfaceCall, OpCallIndirect, OpForeignCall:
		return 5
	case OpGoSpawn, OpChanSelect:
		return 40
	case OpPanic:
		return 1
	case OpAlloc, OpHeapAlloc, OpSliceMake, OpMapMake, OpChanMake, OpMakeClosure, OpMakeIface:
		return 2
	default:
		return 1
	}
}

// IsRuntimeInlineHelper reports whether sym is an audited tiny hot runtime
// helper eligible for selective cross-package inlining.
func IsRuntimeInlineHelper(sym string) bool {
	return rtcontract.IsCrossPkgInlineRuntimeSym(sym)
}

// IsNoReturnTrapSym reports whether sym is a non-returning panic/fatal trap
// entrypoint whose call never returns normally to a caller continuation and
// therefore never creates a coroutine suspension point.
func IsNoReturnTrapSym(sym string) bool {
	return rtcontract.HasAttr(sym, rtcontract.AttrNoReturn)
}

// IsDirectPanicTrapSym reports whether sym is a runtime/EH entrypoint that
// directly initiates Go panic unwinding.
func IsDirectPanicTrapSym(sym string) bool {
	return rtcontract.HasAttr(sym, rtcontract.AttrDirectPanic)
}

// ColdPanicBlocks marks live blocks in fn that unconditionally terminate in a
// panic, noreturn trap, or BlockUnreachable without ever being able to reach a
// BlockRet or enter a cycle. Computed by fixed-point backward induction over
// liveBlks:
//   - Base case: live block with BlockExit, BlockUnreachable, OpPanic, or a
//     direct OpCall to an rtcontract.AttrNoReturn trap/fatal entrypoint.
//   - Inductive step: live block with at least one live successor whose live
//     successors are all marked cold.
//
// Because induction marks a block only after every live successor is already
// marked cold, cycles (including infinite loops) and blocks that can reach any
// BlockRet are guaranteed never to be marked cold.
func ColdPanicBlocks(fn Func, liveBlks []bool) []bool {
	n := fn.NumBlocks()
	cold := make([]bool, n)
	if n == 0 || len(liveBlks) < n {
		return cold
	}
	var queue []ssa.BlockID
	for bi := range n {
		if !liveBlks[bi] {
			continue
		}
		b := fn.BlockAt(bi)
		isBase := b.Kind() == BlockExit || b.Kind() == BlockUnreachable
		if !isBase {
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == OpPanic || (v.Op() == OpCall && rtcontract.HasAttr(v.SymName(), rtcontract.AttrNoReturn)) {
					isBase = true
					break
				}
			}
		}
		if isBase {
			cold[bi] = true
			queue = append(queue, ssa.BlockID(bi))
		}
	}
	for head := 0; head < len(queue); head++ {
		cb := fn.Block(queue[head])
		for pi := range cb.NumPreds() {
			p := cb.Pred(pi)
			if int(p) < 0 || int(p) >= n || !liveBlks[p] || cold[p] {
				continue
			}
			pb := fn.Block(p)
			if pb.Kind() == BlockRet {
				continue
			}
			allCold := false
			for si := range pb.NumSuccs() {
				s := pb.Succ(si)
				if int(s) < 0 || int(s) >= n || !liveBlks[s] {
					continue
				}
				if !cold[s] {
					allCold = false
					break
				}
				allCold = true
			}
			if allCold {
				cold[p] = true
				queue = append(queue, p)
			}
		}
	}
	return cold
}

// ComputeInlineCost estimates the instruction/CFG inlining cost of fn over its
// reachable CFG, excluding cold panic/trap/unreachable blocks from the hot-path
// budget. Returns a negative value if fn has no reachable BlockRet, always
// terminates in a panic/trap, or contains an op that must never be inlined.
func ComputeInlineCost(fn Func) int32 {
	if !fn.Valid() || !fn.IsDefined() {
		return -1
	}
	rpo := fn.DomTree().RPO()
	liveBlks := ConstReachableBlocks(fn)
	coldBlks := ColdPanicBlocks(fn, liveBlks)
	if len(coldBlks) > 0 && coldBlks[0] {
		return -1
	}
	isRuntimeNoSplit := fn.IsNoSplit() && fn.SkipCrossPkgInline()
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
		isCold := coldBlks[bid]
		if !isCold && idx > 0 {
			cost += 2
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			op := v.Op()
			c := OpInlineCost(op)
			if c < 0 {
				return -1
			}
			if isCold && op != OpGoSpawn && op != OpChanSelect {
				continue
			}
			switch op {
			case OpNilCheck:
				if v.HasFlag(FlagNonNil) || isRuntimeNoSplit {
					c = 0
				}
			case OpBoundsCheck, OpSliceBoundsCheck:
				if v.HasFlag(FlagInBounds) || isRuntimeNoSplit {
					c = 0
				}
			case OpCall:
				sym := v.SymName()
				if sym == "internal/abi.NoEscape" {
					c = 0
				} else if rtcontract.HasHardwareIntrinsic(sym, nil) {
					c = 1
				}
			}
			cost += c
		}
	}
	if !hasRet {
		return -1
	}
	if fn.HasLoops() {
		cost += 20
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
// width wordSize). Shared by coroutine frame bitmaps and reflectdata GC type
// bitmaps so both use identical pointer-word semantics.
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
			off := baseOffset + t.Field(i).Offset
			if t.HasHostLayout() && off%wordSize != 0 {
				continue
			}
			VisitPtrWords(ft, off, wordSize, visit)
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

// ValueUseIndex holds per-value direct data-argument users, block-control use
// flags, and intra-block instruction positions computed in one pass over rpo.
type ValueUseIndex struct {
	Users      [][]ssa.ValueID
	UsedInCtrl []bool
	ValPos     []int
}

// BuildUseIndex indexes direct data-argument uses, block controls, and
// intra-block value positions over rpo in one linear scan.
func BuildUseIndex(fn Func, rpo []ssa.BlockID) ValueUseIndex {
	nVals := fn.NumValues()
	idx := ValueUseIndex{
		Users:      make([][]ssa.ValueID, nVals),
		UsedInCtrl: make([]bool, nVals),
		ValPos:     make([]int, nVals),
	}
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			idx.ValPos[vid] = vi
			v := fn.Value(vid)
			for ai := range v.NumArgs() {
				if arg := v.ArgID(ai); arg != ssa.NoValue {
					idx.Users[arg] = append(idx.Users[arg], vid)
				}
			}
		}
		for ci := range b.NumControls() {
			if ctrl := b.Control(ci); ctrl != ssa.NoValue {
				idx.UsedInCtrl[ctrl] = true
			}
		}
	}
	return idx
}

// FindAdjacentTupleProjs scans OpSelectN projections immediately following
// defIdx in block b for tupleID, returning slot-0 data projection and trailing
// memory projection ValueIDs (ssa.NoValue when absent).
func FindAdjacentTupleProjs(b Block, defIdx int, tupleID ssa.ValueID) (valID, memID ssa.ValueID) {
	for j := defIdx + 1; j < b.NumValues(); j++ {
		sv := b.Value(j)
		if sv.Op() != OpSelectN || sv.NumArgs() != 1 || sv.ArgID(0) != tupleID {
			break
		}
		if sv.IsMemory() {
			memID = sv.ID()
		} else if sv.AuxInt() == 0 {
			valID = sv.ID()
		}
	}
	return valID, memID
}

// FindTupleProjs scans block b for OpSelectN projections of tupleID, returning
// slot-0 data projection and trailing memory projection ValueIDs.
func FindTupleProjs(b Block, tupleID ssa.ValueID) (valID, memID ssa.ValueID) {
	for vi := range b.NumValues() {
		sv := b.Value(vi)
		if sv.Op() == OpSelectN && sv.NumArgs() == 1 && sv.ArgID(0) == tupleID {
			if sv.IsMemory() {
				memID = sv.ID()
			} else if sv.AuxInt() == 0 {
				valID = sv.ID()
			}
		}
	}
	return valID, memID
}

// ResultSlotExclusions returns the set of explicit named-result slot pointers
// (and their underlying OpAlloc/OpHeapAlloc tuple producers) on fn.
func ResultSlotExclusions(fn Func) map[ssa.ValueID]bool {
	excluded := make(map[ssa.ValueID]bool, fn.NumResultSlots()*2)
	for ri := range fn.NumResultSlots() {
		sid := fn.ResultSlot(ri)
		if sid == ssa.NoValue {
			continue
		}
		excluded[sid] = true
		if sv := fn.Value(sid); sv.Op() == OpSelectN && sv.NumArgs() == 1 {
			excluded[sv.ArgID(0)] = true
		}
	}
	return excluded
}

// ComputeBlockInMem computes the unique incoming TypeMem token at entry to
// every reachable block in fn over rpo via forward fixed-point propagation.
func ComputeBlockInMem(fn Func, rpo []ssa.BlockID) []ssa.ValueID {
	nBlocks := fn.NumBlocks()
	if nBlocks == 0 || len(rpo) == 0 {
		return make([]ssa.ValueID, nBlocks)
	}
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}
	memPhi := make([]ssa.ValueID, nBlocks)
	lastMem := make([]ssa.ValueID, nBlocks)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == OpPhi && v.IsMemory() {
				memPhi[bid] = v.ID()
				lastMem[bid] = v.ID()
			} else if v.IsMemory() {
				lastMem[bid] = v.ID()
			}
		}
	}
	inMem := make([]ssa.ValueID, nBlocks)
	outMem := make([]ssa.ValueID, nBlocks)
	outMem[0] = lastMem[0]
	for _, bid := range rpo[1:] {
		if memPhi[bid] != ssa.NoValue {
			inMem[bid] = memPhi[bid]
			outMem[bid] = lastMem[bid]
		}
	}
	for changed := true; changed; {
		changed = false
		for _, bid := range rpo[1:] {
			if memPhi[bid] != ssa.NoValue {
				continue
			}
			blk := fn.Block(bid)
			var m ssa.ValueID
			for pi := range blk.NumPreds() {
				p := blk.Pred(pi)
				if reachable[p] && outMem[p] != ssa.NoValue {
					m = outMem[p]
					break
				}
			}
			if m != inMem[bid] {
				inMem[bid] = m
				changed = true
			}
			nextOut := m
			if lastMem[bid] != ssa.NoValue {
				nextOut = lastMem[bid]
			}
			if nextOut != outMem[bid] {
				outMem[bid] = nextOut
				changed = true
			}
		}
	}
	return inMem
}

// IsPureAddressCompareUintptr reports whether a ptr->uintptr OpConvert vid
// flows exclusively through integer arithmetic into pure comparisons (e.g.
// slices.overlaps address-range checks) without ever escaping to a pointer
// reconstruction, store, call, phi, return, or switch. Shared by GoIR summary
// building and opt/escape analysis so both engines agree identically.
func IsPureAddressCompareUintptr(fn Func, vid ssa.ValueID, users [][]ssa.ValueID) bool {
	return uintptrFlowsOnlyToAllowedUses(nil, fn, vid, users, false)
}

// IsNoEscapeCallOnlyUintptr reports whether a ptr->uintptr OpConvert vid flows
// exclusively through integer arithmetic into pure comparisons or arguments of
// //go:noescape calls, foreign calls, or intrinsics without escaping to a
// pointer reconstruction, store, escaping call, phi, return, or switch.
func IsNoEscapeCallOnlyUintptr(p *Package, fn Func, vid ssa.ValueID, users [][]ssa.ValueID) bool {
	return uintptrFlowsOnlyToAllowedUses(p, fn, vid, users, true)
}

func uintptrFlowsOnlyToAllowedUses(
	p *Package,
	fn Func,
	vid ssa.ValueID,
	users [][]ssa.ValueID,
	allowNoEscapeCalls bool,
) bool {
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
			case OpForeignCall, OpIntrinsic:
				if !allowNoEscapeCalls || !uv.HasFlag(FlagNoEscape) {
					return false
				}
			case OpCall:
				if !allowNoEscapeCalls {
					return false
				}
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
		if !sig.Param(i).HasAnyPointer() {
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
		return srcT.Kind() == TypeString || (srcT.Kind() == TypeSlice && !srcT.Elem().HasAnyPointer())
	}
	return srcT.Kind() == TypePointer && !srcT.Elem().HasAnyPointer()
}
