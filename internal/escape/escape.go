// Package escape implements Stage 4.3 single-pass post-inline escape analysis
// over a mutable working GoIR package, promoting non-escaping allocations to
// stack, Per-G dstack, stack-allocated SwissMaps, or zero-copy read-only views
// (mirroring cmd/compile/internal/escape).
package escape

import (
	"fmt"
	"io"
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// Stack promotion safety caps (matching Go's MaxImplicitStackVarSize and
// protecting 512 KiB worker stacks from stack overflow).
const (
	MaxStackObjBytes  int64 = 64 << 10
	MaxFuncStackBytes int64 = 128 << 10
	DStackMinBytes    int64 = 16 << 10 // Large non-escaping buffers routed to Per-G LIFO dstack
	MaxStackMapHint   int64 = 8        // Single-group SwissMap threshold for stack allocation
)

// Options configures escape analysis diagnostics (-m / -m=2) and cache reuse.
type Options struct {
	Cache      *ssa.Cache
	Debug      int       // -m diagnostic verbosity (0=off, 1=escapes, 2=reasons)
	DiagWriter io.Writer // Optional destination for -m diagnostics
}

// Run computes post-inline allocation placement, FlagNoScan, FlagDStack, and
// FlagStackMap inside the mutable working package pkg (cloning only modified
// functions via fn.CloneInto(pkg) + pkg.ReplaceFunc). Ownership of Derive/Freeze
// belongs to opt.Run.
func Run(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("escape: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("escape: expected mutable working package from opt.Run")
	}

	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		edits := analyzeFunc(pkg, fn, facts, opts)
		if len(edits) == 0 {
			continue
		}
		fb := fn.CloneInto(pkg)
		for _, ed := range edits {
			v := fb.Value(ed.vid)
			if ed.rewriteOp != goir.OpInvalid && ed.rewriteOp != v.Op() {
				v.Rewrite(ed.rewriteOp, 0, false)
			}
			if ed.newFlags != v.Flags() {
				v.SetFlags(ed.newFlags)
			}
		}
		pkg.ReplaceFunc(fb)
	}
	return nil
}

type valueEdit struct {
	vid       ssa.ValueID
	rewriteOp goir.Op
	newFlags  goir.ValueFlags
}

func isAllocSite(v goir.Value) bool {
	switch v.Op() {
	case goir.OpAlloc, goir.OpHeapAlloc, goir.OpSliceMake, goir.OpMapMake,
		goir.OpMakeClosure, goir.OpMakeIface:
		return true
	case goir.OpConvert:
		return isStringToBytes(v)
	}
	return false
}

func resultDataType(v goir.Value) goir.Type {
	t := v.Type()
	if t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMemory() {
		return t.TupleElem(0)
	}
	return t
}

func isStringToBytes(v goir.Value) bool {
	if v.Op() != goir.OpConvert || v.NumArgs() < 1 {
		return false
	}
	if v.Arg(0).Type().Kind() != goir.TypeString {
		return false
	}
	rt := resultDataType(v)
	return rt.Valid() && rt.Kind() == goir.TypeSlice && rt.Elem().Kind() == goir.TypeUint8
}

func analyzeFunc(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, opts Options) []valueEdit {
	dt := ssa.BuildDomTreeWithCache(fn, opts.Cache)
	rpo := dt.RPO()

	// Fast check: skip functions with no allocation sites (zero-clone untouched functions).
	var allocSites []ssa.ValueID
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if isAllocSite(fn.Value(vid)) {
				allocSites = append(allocSites, vid)
			}
		}
	}
	if len(allocSites) == 0 {
		return nil
	}

	nVals := fn.NumValues()
	escapes := make([]bool, nVals)
	mutated := make([]bool, nVals)
	// flowsFrom[dst] holds sources `src` such that if dst escapes/mutates, src escapes/mutates.
	flowsFrom := make([][]ssa.ValueID, nVals)
	// flowsTo[src] holds targets `dst` for forward reachability (loop-carried escape detection).
	flowsTo := make([][]ssa.ValueID, nVals)

	addFlow := func(src, dst ssa.ValueID) {
		if src == ssa.NoValue || dst == ssa.NoValue || src == dst {
			return
		}
		flowsFrom[dst] = append(flowsFrom[dst], src)
		flowsTo[src] = append(flowsTo[src], dst)
	}

	// Pre-index OpSelectN projections per call/tuple instruction by slot index.
	type slotProj struct {
		slot int
		vid  ssa.ValueID
	}
	callProjs := make(map[ssa.ValueID][]slotProj)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && !v.IsMemory() {
				src := v.ArgID(0)
				callProjs[src] = append(callProjs[src], slotProj{slot: int(v.AuxInt()), vid: vid})
			}
		}
	}

	// Build loop membership table for loop-carried escape detection.
	loops := dt.Loops(fn)
	blockLoops := make([][]*ssa.Loop, fn.NumBlocks())
	for _, L := range loops {
		for _, bid := range L.Blocks {
			blockLoops[bid] = append(blockLoops[bid], L)
		}
	}

	// resolveStoreRoots finds root base value(s) behind an address derivation chain
	// and reports whether storing through dst automatically escapes to caller/heap.
	resolveStoreRoots := func(dst ssa.ValueID) (roots []ssa.ValueID, sinkEscapes bool) {
		visited := make(map[ssa.ValueID]bool, 4)
		stack := []ssa.ValueID{dst}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if cur == ssa.NoValue || visited[cur] {
				continue
			}
			visited[cur] = true
			cv := fn.Value(cur)
			switch cv.Op() {
			case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
				goir.OpSliceSub, goir.OpSlicePtr, goir.OpStringPtr,
				goir.OpIfaceData, goir.OpTypeAssert, goir.OpClosureEnv:
				if cv.NumArgs() > 0 {
					stack = append(stack, cv.ArgID(0))
				}
			case goir.OpSelectN:
				if cv.NumArgs() > 0 {
					src := cv.Arg(0)
					if isAllocSite(src) || src.Op() == goir.OpSliceSub || src.Op() == goir.OpSliceAppend {
						stack = append(stack, src.ID())
					} else {
						sinkEscapes = true
					}
				}
			case goir.OpPhi:
				for ai := range cv.NumArgs() {
					stack = append(stack, cv.ArgID(ai))
				}
			case goir.OpAlloc, goir.OpHeapAlloc, goir.OpSliceMake, goir.OpMapMake,
				goir.OpMakeClosure, goir.OpMakeIface:
				roots = append(roots, cur)
			case goir.OpConvert:
				if isStringToBytes(cv) {
					roots = append(roots, cur)
				} else if cv.NumArgs() > 0 {
					stack = append(stack, cv.ArgID(0))
				}
			default:
				// OpParam, OpGlobalAddr, OpLoad, OpCall result, etc.: storing into it escapes.
				sinkEscapes = true
			}
		}
		return roots, sinkEscapes
	}

	applyCallEscape := func(callVal goir.Value, es ipa.EscapeSummary) {
		projs := callProjs[callVal.ID()]
		for ai := range callVal.NumArgs() {
			arg := callVal.ArgID(ai)
			if es.ParamEscapes(ai) {
				escapes[arg] = true
			}
			if !es.ParamReadOnly(ai) {
				mutated[arg] = true
			}
			if es.ParamAliasesReturn(ai) {
				if !es.HasExactReturnSlots(ai) {
					// Coarse fallback: param may flow into ANY return slot of this call.
					for _, p := range projs {
						addFlow(arg, p.vid)
					}
				} else {
					// Exact per-return-slot precision.
					for _, p := range projs {
						if es.ParamAliasesReturnSlot(ai, p.slot) {
							addFlow(arg, p.vid)
						}
					}
				}
			}
		}
	}

	// Track store pairs and per-root stored values / pointer loads so loading a
	// pointer back out of a non-escaping local container still propagates escape.
	type storeEdge struct {
		valID ssa.ValueID
		dstID ssa.ValueID
	}
	var storeEdges []storeEdge
	storedIntoRoot := make(map[ssa.ValueID][]ssa.ValueID)
	loadedFromRoot := make(map[ssa.ValueID][]ssa.ValueID)

	recordStore := func(dst, val ssa.ValueID) {
		mutated[dst] = true
		addFlow(val, dst)
		roots, sinkEsc := resolveStoreRoots(dst)
		if sinkEsc {
			escapes[val] = true
		}
		for _, r := range roots {
			addFlow(val, r)
			storeEdges = append(storeEdges, storeEdge{valID: val, dstID: r})
			storedIntoRoot[r] = append(storedIntoRoot[r], val)
		}
	}

	recordLoadFrom := func(ptr, loadedVal ssa.ValueID) {
		if !fn.Value(loadedVal).Type().HasPointers() {
			return
		}
		roots, _ := resolveStoreRoots(ptr)
		for _, r := range roots {
			loadedFromRoot[r] = append(loadedFromRoot[r], loadedVal)
		}
	}

	// Pass 1: Build value-flow edges, direct escape sinks, and mutation sinks.
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)

			switch v.Op() {
			case goir.OpGlobalAddr:
				escapes[vid] = true

			case goir.OpSelectN:
				if v.IsMemory() {
					continue
				}
				if v.NumArgs() == 1 {
					src := v.Arg(0)
					switch src.Op() {
					case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect,
						goir.OpForeignCall, goir.OpPyCall, goir.OpChanRecv:
						// Call return-slot flow is handled by applyCallEscape.
					case goir.OpLoad, goir.OpMapLookup:
						// Reading through a pointer does not make the pointer itself escape,
						// but a pointer loaded out of a local container aliases stored pointers.
						if src.NumArgs() > 0 {
							recordLoadFrom(src.ArgID(0), vid)
						}
					default:
						addFlow(src.ID(), vid)
					}
				}

			case goir.OpLoad, goir.OpMapLookup:
				if !v.Type().IsTuple() && !v.IsMemory() && v.NumArgs() > 0 {
					recordLoadFrom(v.ArgID(0), vid)
				}

			case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
				goir.OpSliceSub, goir.OpSlicePtr, goir.OpStringPtr,
				goir.OpIfaceData, goir.OpTypeAssert, goir.OpClosureEnv:
				if v.NumArgs() > 0 {
					addFlow(v.ArgID(0), vid)
				}

			case goir.OpConvert:
				if v.NumArgs() > 0 {
					src := v.Arg(0)
					dstT := resultDataType(v)
					if dstT.Valid() && dstT.Kind() == goir.TypeUintptr && src.Type().HasPointers() {
						// Converting a pointer to uintptr conservatively escapes.
						escapes[src.ID()] = true
					} else if !isStringToBytes(v) {
						addFlow(src.ID(), vid)
					}
				}

			case goir.OpPhi:
				if !v.IsMemory() {
					for ai := range v.NumArgs() {
						addFlow(v.ArgID(ai), vid)
					}
				}

			case goir.OpMakeTuple, goir.OpMakeClosure, goir.OpMakeIface:
				for ai := range v.NumArgs() {
					addFlow(v.ArgID(ai), vid)
				}

			case goir.OpSliceMake:
				// In 2-arg (ptr, len) or 3-arg (ptr, len, cap) header-wrapping forms,
				// arg0 is an existing backing pointer whose escape/mutation tracks the slice.
				if v.NumArgs() >= 2 {
					arg0K := v.Arg(0).Type().Kind()
					if arg0K == goir.TypePointer || arg0K == goir.TypeUnsafePtr {
						addFlow(v.ArgID(0), vid)
					}
				}

			case goir.OpSliceAppend:
				if v.NumArgs() > 0 {
					mutated[v.ArgID(0)] = true
				}
				for ai := range v.NumArgs() {
					addFlow(v.ArgID(ai), vid)
				}

			case goir.OpStore:
				if v.NumArgs() >= 2 {
					recordStore(v.ArgID(0), v.ArgID(1))
				}

			case goir.OpMemCopy:
				if v.NumArgs() >= 2 {
					dst := v.ArgID(0)
					src := v.ArgID(1)
					mutated[dst] = true
					srcT := fn.Value(src).Type()
					if srcT.Kind() != goir.TypePointer || srcT.Elem().HasPointers() {
						recordStore(dst, src)
					}
				}

			case goir.OpMemZero:
				if v.NumArgs() >= 1 {
					mutated[v.ArgID(0)] = true
				}

			case goir.OpSliceCopy:
				if v.NumArgs() >= 1 {
					dst := v.ArgID(0)
					mutated[dst] = true
					if v.NumArgs() >= 2 {
						src := v.ArgID(1)
						srcT := fn.Value(src).Type()
						// Copying between slices with pointer-bearing elements (e.g. copy([]*T, []*T))
						// transfers stored pointers from src into dst; copying scalar bytes (e.g. string/[]byte) does not.
						if srcT.Kind() != goir.TypeString && (srcT.Kind() != goir.TypeSlice || srcT.Elem().HasPointers()) {
							recordStore(dst, src)
						}
					}
				}

			case goir.OpMapAssign:
				if v.NumArgs() >= 3 {
					m := v.ArgID(0)
					recordStore(m, v.ArgID(1))
					recordStore(m, v.ArgID(2))
				}

			case goir.OpMapDelete, goir.OpMapClear:
				if v.NumArgs() >= 1 {
					mutated[v.ArgID(0)] = true
				}

			case goir.OpChanSend:
				if v.NumArgs() >= 2 {
					escapes[v.ArgID(1)] = true
				}

			case goir.OpChanSelect:
				// Conservatively treat all select case operands (send values, recv buffers) as escaping and mutated.
				for ai := range v.NumArgs() {
					escapes[v.ArgID(ai)] = true
					mutated[v.ArgID(ai)] = true
				}

			case goir.OpAtomic:
				if v.NumArgs() >= 1 {
					dst := v.ArgID(0)
					mutated[dst] = true
					for ai := 1; ai < v.NumArgs(); ai++ {
						if v.Arg(ai).Type().HasPointers() {
							recordStore(dst, v.ArgID(ai))
						}
					}
				}

			case goir.OpGoSpawn, goir.OpDeferPush:
				for ai := range v.NumArgs() {
					escapes[v.ArgID(ai)] = true
					mutated[v.ArgID(ai)] = true
				}

			case goir.OpPanic:
				for ai := range v.NumArgs() {
					escapes[v.ArgID(ai)] = true
				}

			case goir.OpCall:
				calleeSym := v.SymName()
				if callee := pkg.Func(calleeSym); callee.Valid() && callee.HasUintptrEscapes() {
					for ai := range v.NumArgs() {
						escapes[v.ArgID(ai)] = true
						mutated[v.ArgID(ai)] = true
					}
					continue
				}
				es := facts.Func(calleeSym).Escape()
				applyCallEscape(v, es)

			case goir.OpIfaceCall:
				sf := facts.IfaceSlotForPkg(pkg.PkgPath(), v.SymName())
				applyCallEscape(v, sf.Escape())

			case goir.OpCallIndirect, goir.OpForeignCall, goir.OpPyCall:
				for ai := range v.NumArgs() {
					escapes[v.ArgID(ai)] = true
					mutated[v.ArgID(ai)] = true
				}
			}
		}

		// Returned values and panic payloads escape from the function.
		if b.Kind() == goir.BlockRet || b.Kind() == goir.BlockExit {
			for ci := range b.NumControls() {
				escapes[b.Control(ci)] = true
			}
		}
	}

	// Connect stored pointer values to pointer values loaded back from the same local root.
	for root, loads := range loadedFromRoot {
		for _, storedVal := range storedIntoRoot[root] {
			for _, loadedVal := range loads {
				addFlow(storedVal, loadedVal)
			}
		}
	}

	// Pass 2: Loop-carried allocation escape check.
	// An allocation inside a loop L that flows into a loop-header Phi or is stored
	// into an object defined outside L cannot safely reuse a single stack slot.
	if len(loops) > 0 {
		for _, allocID := range allocSites {
			allocBlk := fn.ValueBlock(allocID)
			enclosing := blockLoops[allocBlk]
			if len(enclosing) == 0 {
				continue
			}
			// Forward BFS along flowsTo from allocID.
			seen := make(map[ssa.ValueID]bool)
			queue := []ssa.ValueID{allocID}
			seen[allocID] = true
			loopEsc := false
			for head := 0; head < len(queue) && !loopEsc; head++ {
				cur := queue[head]
				cv := fn.Value(cur)
				if cv.Op() == goir.OpPhi && !cv.IsMemory() {
					for _, L := range enclosing {
						if cv.BlockID() == L.Header {
							loopEsc = true
							break
						}
					}
				}
				for _, nxt := range flowsTo[cur] {
					if !seen[nxt] {
						seen[nxt] = true
						queue = append(queue, nxt)
					}
				}
			}
			if !loopEsc {
				for _, se := range storeEdges {
					if seen[se.valID] {
						dstBlk := fn.ValueBlock(se.dstID)
						for _, L := range enclosing {
							if !L.Contains(dstBlk) {
								loopEsc = true
								break
							}
						}
					}
					if loopEsc {
						break
					}
				}
			}
			if loopEsc {
				escapes[allocID] = true
			}
		}
	}

	// Pass 3: Backward fixed-point propagation for escapes and mutated.
	propagateBackward(escapes, flowsFrom)
	propagateBackward(mutated, flowsFrom)

	// Pass 4: Assign final placement, stack caps (64 KiB single / 128 KiB cumulative),
	// FlagNoScan, FlagDStack, and FlagStackMap in deterministic RPO order.
	var funcStackUsed int64
	var edits []valueEdit

	for _, allocID := range allocSites {
		v := fn.Value(allocID)
		esc := escapes[allocID]
		mut := mutated[allocID]
		origOp := v.Op()
		origFlags := v.Flags()
		newOp := origOp
		newFlags := origFlags

		switch origOp {
		case goir.OpAlloc, goir.OpHeapAlloc:
			objT := allocElemType(pkg, v)
			if !objT.Valid() {
				// Unknown element type/size: conservatively keep on heap and assume pointers.
				newOp = goir.OpHeapAlloc
				newFlags &^= goir.FlagNoScan | goir.FlagDStack
				diagf(opts, "%s: %s escapes to heap (unknown element type)\n", fn.Sym(), allocID)
				break
			}
			objBytes := objT.Size()
			if !objT.HasPointers() {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}

			if !esc && objBytes >= 0 && objBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-objBytes {
				newOp = goir.OpAlloc
				funcStackUsed += objBytes
				if objBytes >= DStackMinBytes {
					newFlags |= goir.FlagDStack
				} else {
					newFlags &^= goir.FlagDStack
				}
				diagf(opts, "%s: %s does not escape (stack %dB)\n", fn.Sym(), allocID, objBytes)
			} else {
				newOp = goir.OpHeapAlloc
				newFlags &^= goir.FlagDStack
				diagf(opts, "%s: %s escapes to heap (%dB)\n", fn.Sym(), allocID, objBytes)
			}

		case goir.OpSliceMake:
			sliceT := resultDataType(v)
			var elemT goir.Type
			if sliceT.Valid() && sliceT.Kind() == goir.TypeSlice {
				elemT = sliceT.Elem()
			} else if v.AuxType() != 0 {
				t := pkg.Type(v.AuxType())
				if t.Kind() == goir.TypeSlice {
					elemT = t.Elem()
				} else {
					elemT = t
				}
			}
			if elemT.Valid() && !elemT.HasPointers() {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}

			promoted := false
			if !esc && elemT.Valid() {
				if capN, ok := sliceMakeConstCap(fn, v); ok {
					elemSize := elemT.Size()
					if capN == 0 || elemSize == 0 || capN <= MaxStackObjBytes/elemSize {
						backingBytes := capN * elemSize
						if backingBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-backingBytes {
							funcStackUsed += backingBytes
							newFlags |= goir.FlagDStack
							promoted = true
							diagf(opts, "%s: %s slice does not escape (stack/dstack %dB)\n", fn.Sym(), allocID, backingBytes)
						}
					}
				}
			}
			if !promoted {
				newFlags &^= goir.FlagDStack
				diagf(opts, "%s: %s slice escapes to heap\n", fn.Sym(), allocID)
			}

		case goir.OpMapMake:
			mapT := resultDataType(v)
			if (!mapT.Valid() || mapT.Kind() != goir.TypeMap) && v.AuxType() != 0 {
				mapT = pkg.Type(v.AuxType())
			}
			if mapT.Valid() && mapT.Kind() == goir.TypeMap && !mapT.Key().HasPointers() && !mapT.Elem().HasPointers() {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}
			promoted := false
			if !esc && mapT.Valid() && mapT.Kind() == goir.TypeMap && isSmallMapHint(fn, v) {
				mapBytes := estimateStackMapBytes(pkg, mapT)
				if mapBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-mapBytes {
					funcStackUsed += mapBytes
					newFlags |= goir.FlagStackMap
					promoted = true
					diagf(opts, "%s: %s small map does not escape (stack map %dB)\n", fn.Sym(), allocID, mapBytes)
				}
			}
			if !promoted {
				newFlags &^= goir.FlagStackMap
			}

		case goir.OpMakeClosure:
			hasPtrs := false
			envBytes := pkg.WordSize()
			for ai := range v.NumArgs() {
				at := v.Arg(ai).Type()
				if at.HasPointers() {
					hasPtrs = true
				}
				if at.Size() > math.MaxInt64-envBytes {
					envBytes = math.MaxInt64
				} else {
					envBytes += at.Size()
				}
			}
			if !hasPtrs {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}
			if !esc && envBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-envBytes {
				funcStackUsed += envBytes
				newFlags |= goir.FlagDStack
			} else {
				newFlags &^= goir.FlagDStack
			}

		case goir.OpMakeIface:
			var concT goir.Type
			if v.AuxType() != 0 {
				concT = pkg.Type(v.AuxType())
			} else if v.NumArgs() > 0 {
				concT = v.Arg(0).Type()
			}
			if concT.Valid() && !concT.HasPointers() {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}
			if !esc && concT.Valid() && concT.Size() <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-concT.Size() {
				funcStackUsed += concT.Size()
				newFlags |= goir.FlagDStack
			} else {
				newFlags &^= goir.FlagDStack
			}

		case goir.OpConvert:
			// string -> []byte conversion: zero-copy when both non-escaping AND read-only!
			newFlags |= goir.FlagNoScan
			if !esc && !mut {
				newFlags |= goir.FlagDStack
				diagf(opts, "%s: %s string-to-bytes does not escape (zero-copy read-only)\n", fn.Sym(), allocID)
			} else {
				newFlags &^= goir.FlagDStack
				diagf(opts, "%s: %s string-to-bytes requires heap copy (esc=%v mut=%v)\n", fn.Sym(), allocID, esc, mut)
			}
		}

		if newOp != origOp || newFlags != origFlags {
			edits = append(edits, valueEdit{
				vid:       allocID,
				rewriteOp: newOp,
				newFlags:  newFlags,
			})
		}
	}

	return edits
}

func propagateBackward(marked []bool, flowsFrom [][]ssa.ValueID) {
	queue := make([]ssa.ValueID, 0, 16)
	for i, m := range marked {
		if m {
			queue = append(queue, ssa.ValueID(i))
		}
	}
	for head := 0; head < len(queue); head++ {
		dst := queue[head]
		for _, src := range flowsFrom[dst] {
			if !marked[src] {
				marked[src] = true
				queue = append(queue, src)
			}
		}
	}
}

func allocElemType(pkg *goir.Package, v goir.Value) goir.Type {
	if v.AuxType() != 0 {
		return pkg.Type(v.AuxType())
	}
	rt := resultDataType(v)
	if rt.Valid() && rt.Kind() == goir.TypePointer {
		return rt.Elem()
	}
	return goir.Type{}
}

// sliceMakeConstCap extracts the constant backing-array capacity from an
// OpSliceMake instruction under both supported GoIR operand layouts:
//   - 1-arg allocating form: OpSliceMake(len)          -> cap = Arg(0)
//   - 2-arg allocating form: OpSliceMake(len, cap)     -> cap = Arg(1)
//     (or 2-arg header form OpSliceMake(ptr, len)      -> cap = Arg(1))
//   - 3-arg cmd/compile form: OpSliceMake(ptr, len, cap) -> cap = Arg(2)
func sliceMakeConstCap(fn goir.Func, v goir.Value) (int64, bool) {
	var lenArg, capArg goir.Value
	switch v.NumArgs() {
	case 1:
		capArg = v.Arg(0)
	case 2:
		if k := v.Arg(0).Type().Kind(); k != goir.TypePointer && k != goir.TypeUnsafePtr {
			lenArg = v.Arg(0)
		}
		capArg = v.Arg(1)
	case 3:
		lenArg = v.Arg(1)
		capArg = v.Arg(2)
	default:
		return 0, false
	}
	if capArg.Op() != goir.OpConstInt || capArg.AuxInt() < 0 {
		return 0, false
	}
	capN := capArg.AuxInt()
	if lenArg.Valid() && lenArg.Op() == goir.OpConstInt && lenArg.AuxInt() > capN {
		return 0, false
	}
	return capN, true
}

func isSmallMapHint(fn goir.Func, v goir.Value) bool {
	if v.NumArgs() == 0 {
		return true
	}
	hint := v.Arg(0)
	return hint.Op() == goir.OpConstInt && hint.AuxInt() >= 0 && hint.AuxInt() <= MaxStackMapHint
}

func estimateStackMapBytes(pkg *goir.Package, mapT goir.Type) int64 {
	ks := mapT.Key().Size()
	es := mapT.Elem().Size()
	if ks > MaxStackObjBytes/MaxStackMapHint || es > MaxStackObjBytes/MaxStackMapHint {
		return MaxStackObjBytes + 1
	}
	entryBytes := MaxStackMapHint * (ks + es)
	headerBytes := 16 + 4*pkg.WordSize()
	total := entryBytes + headerBytes
	if total < 64 {
		total = 64
	}
	return total
}

func diagf(opts Options, format string, args ...any) {
	if opts.Debug > 0 && opts.DiagWriter != nil {
		fmt.Fprintf(opts.DiagWriter, format, args...)
	}
}
