// Package escape implements single-pass post-inline escape analysis
// over a mutable working GoIR package, promoting non-escaping allocations to
// stack, Per-G dstack, stack-allocated SwissMaps, or zero-copy read-only views
// (mirroring cmd/compile/internal/escape).
package escape

import (
	"fmt"
	"io"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// Stack promotion safety caps (matching Go's MaxImplicitStackVarSize and
// protecting 512 KiB worker stacks from stack overflow).
const (
	MaxStackObjBytes           int64 = 64 << 10
	MaxFuncStackBytes          int64 = 128 << 10
	DStackMinBytes             int64 = 16 << 10 // Large non-escaping buffers routed to Per-G LIFO dstack
	MaxStackMapHint            int64 = 8        // Single-group SwissMap threshold for stack allocation
	MaxStackMapBytes           int64 = 2048     // Cap combined stack maps.Map header + 8-slot group well under 4 KiB guard page
	MaxStackMapDirectElemBytes int64 = 128      // Match abi.MapMaxKeyBytes / abi.MapMaxElemBytes direct-slot threshold
	MaxCrossSuspendDStackBytes int64 = 512      // Per-G LIFO dstack payload ceiling for cross-suspend non-escaping allocs
)

// Options configures escape analysis diagnostics (-m / -m=2), optimizer
// synthesized-function facts overlay, and cache reuse.
type Options struct {
	Cache      *ssa.Cache
	Debug      int                      // -m diagnostic verbosity (0=off, 1=escapes, 2=reasons)
	DiagWriter io.Writer                // Optional destination for -m diagnostics
	SpecFacts  map[string]ipa.FuncFacts // Optional optimizer overlay for devirtualize $spec.* clones
}

func lookupFuncFacts(pkg *goir.Package, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts, sym string) ipa.FuncFacts {
	if specFacts != nil {
		if ff, ok := specFacts[sym]; ok {
			return ff
		}
	}
	if df, ok := pkg.DerivedFuncFacts(sym); ok {
		return ipa.FuncFactsFromDerived(df)
	}
	return facts.Func(sym)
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

	unboxDeferOnlyClosures(pkg, facts, opts.SpecFacts)
	promoteReadOnlyClosureCaptures(pkg, facts, opts.Cache)

	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		for range 2 {
			changed := false
			if eliminateZeroOnlyAllocs(pkg, fn) {
				fn = pkg.FuncAt(fi)
				changed = true
			}
			if eliminateReadOnlyStructAllocs(pkg, fn) {
				fn = pkg.FuncAt(fi)
				changed = true
			}
			if !changed {
				break
			}
		}
		if sinkColdClosures(pkg, fn, opts.Cache) {
			fn = pkg.FuncAt(fi)
		}
	}

	ov := refinePkgEscape(pkg, facts, opts.SpecFacts)

	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		edits, splitPlans := analyzeFunc(pkg, fn, facts, ov, opts, true)
		rebuilt := false
		if len(splitPlans) > 0 {
			rebuildWithSplitAllocs(pkg, fn, splitPlans)
			fn = pkg.FuncAt(fi)
			rebuilt = true
		}
		if trimNoEscapeAllocLoads(pkg, fn) {
			fn = pkg.FuncAt(fi)
			rebuilt = true
		}
		if rebuilt {
			edits, _ = analyzeFunc(pkg, fn, facts, ov, opts, false)
		}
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
	if goir.VerifyEnabled() {
		if err := VerifySoundness(pkg, facts, opts.SpecFacts); err != nil {
			return err
		}
	}
	return nil
}

func analyzeFunc(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, ov *pkgEscapeOverlay, opts Options, allowSplit bool) ([]valueEdit, []allocSplitPlan) {
	// O(1) feature fast-skip: functions without any allocation/convert site skip DomTree/Loops zero-clone.
	if !fn.HasFeature(goir.FeatHasAllocSite) {
		return nil, nil
	}

	dt := fn.DomTreeWithCache(opts.Cache)
	rpo := goir.ConstReachableRPO(fn, dt.RPO())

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
		return nil, nil
	}

	nVals := fn.NumValues()
	escapes := make([]bool, nVals)
	mutated := make([]bool, nVals)
	// flowsFrom[dst] holds sources `src` such that if dst escapes/mutates, src escapes/mutates.
	flowsFrom := make([][]ssa.ValueID, nVals)
	// flowsTo[src] holds targets `dst` for forward reachability (loop-carried escape detection).
	flowsTo := make([][]ssa.ValueID, nVals)
	// aliasFrom[dst] holds deref-0 value/address provenance sources `src` (excluding
	// store-into-container edges) so loads through aliased pointers find stored values.
	aliasFrom := make([][]ssa.ValueID, nVals)

	addFlow := func(src, dst ssa.ValueID) {
		if src == ssa.NoValue || dst == ssa.NoValue || src == dst {
			return
		}
		flowsFrom[dst] = append(flowsFrom[dst], src)
		flowsTo[src] = append(flowsTo[src], dst)
	}

	addAlias := func(src, dst ssa.ValueID) {
		if src == ssa.NoValue || dst == ssa.NoValue || src == dst {
			return
		}
		flowsFrom[dst] = append(flowsFrom[dst], src)
		flowsTo[src] = append(flowsTo[src], dst)
		aliasFrom[dst] = append(aliasFrom[dst], src)
	}

	// Pre-index OpSelectN projections per call/tuple instruction by slot index.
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

	// Build loop membership table only when fn contains natural loops.
	loops := fn.Loops()
	var blockLoops [][]*ssa.Loop
	if len(loops) > 0 {
		blockLoops = buildBlockLoops(fn.NumBlocks(), loops)
	}

	// Track per-source store destination roots (only needed for loop-carried escape)
	// and per-root stored/loaded pointers so loading a pointer back out of a
	// non-escaping local container still propagates escape.
	var storeAdj [][]ssa.ValueID
	if len(loops) > 0 {
		storeAdj = make([][]ssa.ValueID, nVals)
	}
	storedIntoRoot := make(map[ssa.ValueID][]ssa.ValueID)
	var loadSites []loadSite

	recordStore := func(dst, val ssa.ValueID) {
		mutated[dst] = true
		addFlow(val, dst)
		roots, sinkEsc := resolveStoreRoots(fn, dst)
		if sinkEsc {
			escapes[val] = true
		}
		for _, r := range roots {
			addFlow(val, r)
			if storeAdj != nil {
				storeAdj[val] = append(storeAdj[val], r)
			}
			storedIntoRoot[r] = append(storedIntoRoot[r], val)
		}
	}

	recordLoadFrom := func(ptr, loadedVal ssa.ValueID) {
		if ptr == ssa.NoValue || !fn.Value(loadedVal).Type().HasAnyPointer() {
			return
		}
		loadSites = append(loadSites, loadSite{ptr: ptr, loadedVal: loadedVal})
	}

	var lazyUsers [][]ssa.ValueID
	var selectArgs []ssa.ValueID
	var contentEscArgs []ssa.ValueID
	staticDeferNoSusp := facts != nil &&
		!lookupFuncFacts(pkg, facts, opts.SpecFacts, fn.Sym()).MaySuspend() &&
		canUseStaticDeferEscape(fn, rpo)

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
						goir.OpForeignCall, goir.OpChanRecv:
						// Call return-slot flow is handled by applyCallEscapeSummary.
					case goir.OpLoad, goir.OpMapLookup, goir.OpMapIterNext, goir.OpAtomic:
						// Reading through a pointer does not make the pointer itself escape,
						// but a pointer loaded out of a local container aliases stored pointers.
						if src.NumArgs() > 0 {
							recordLoadFrom(src.ArgID(0), vid)
						}
					case goir.OpMakeTuple:
						if idx := int(v.AuxInt()); idx >= 0 && idx < src.NumArgs() {
							addAlias(src.ArgID(idx), vid)
						} else {
							addAlias(src.ID(), vid)
						}
					default:
						addAlias(src.ID(), vid)
					}
				}

			case goir.OpLoad, goir.OpMapLookup:
				if !v.Type().IsTuple() && !v.IsMemory() && v.NumArgs() > 0 {
					recordLoadFrom(v.ArgID(0), vid)
				}

			case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
				goir.OpSliceSub, goir.OpSlicePtr, goir.OpStringPtr,
				goir.OpIfaceData, goir.OpTypeAssert:
				if v.NumArgs() > 0 {
					addAlias(v.ArgID(0), vid)
				}

			case goir.OpConvert:
				if v.NumArgs() > 0 {
					src := v.Arg(0)
					dstT := resultDataType(v)
					if dstT.Valid() && dstT.Kind() == goir.TypeUintptr && src.Type().HasAnyPointer() {
						if lazyUsers == nil {
							lazyUsers = goir.BuildValueUsers(fn)
						}
						if !goir.IsPureAddressCompareUintptr(fn, vid, lazyUsers) {
							if recons, ok := goir.IsPointerArithUintptr(fn, vid, lazyUsers); ok {
								for _, rid := range recons {
									addAlias(src.ID(), rid)
								}
							} else if goir.IsNoEscapeCallOnlyUintptr(pkg, fn, vid, lazyUsers) {
								mutated[src.ID()] = true
							} else {
								escapes[src.ID()] = true
							}
						}
					} else if !isStringToBytes(v) {
						addAlias(src.ID(), vid)
					}
				}

			case goir.OpPhi:
				if !v.IsMemory() {
					for ai := range v.NumArgs() {
						addAlias(v.ArgID(ai), vid)
					}
				}

			case goir.OpMakeTuple:
				for ai := range v.NumArgs() {
					addAlias(v.ArgID(ai), vid)
				}

			case goir.OpMakeIface:
				for ai := range v.NumArgs() {
					argID := v.ArgID(ai)
					addAlias(argID, vid)
					argT := v.Arg(ai).Type()
					if argT.HasAnyPointer() && !isDirectIfaceWordType(argT) {
						storedIntoRoot[vid] = append(storedIntoRoot[vid], argID)
					}
				}

			case goir.OpMakeClosure:
				cSym := v.SymName()
				es := ov.lookupEscape(cSym)
				for ai := range v.NumArgs() {
					capArg := v.ArgID(ai)
					addFlow(capArg, vid)
					mutated[capArg] = true
					if es.EnvFieldEscapes(ai) {
						if ov.isEnvCellNoEscape(cSym, ai) {
							contentEscArgs = append(contentEscArgs, capArg)
						} else {
							escapes[capArg] = true
						}
					} else if ov != nil && ov.envContent != nil && ov.envFieldContentEscapes(cSym, ai) {
						contentEscArgs = append(contentEscArgs, capArg)
					}
				}

			case goir.OpSliceMake:
				// In 2-arg (ptr, len) or 3-arg (ptr, len, cap) header-wrapping forms,
				// arg0 is an existing backing pointer whose escape/mutation tracks the slice.
				if v.NumArgs() >= 2 {
					arg0K := v.Arg(0).Type().Kind()
					if arg0K == goir.TypePointer || arg0K == goir.TypeUnsafePtr {
						addAlias(v.ArgID(0), vid)
					}
				}

			case goir.OpSliceAppend:
				if v.NumArgs() > 0 {
					mutated[v.ArgID(0)] = true
					addAlias(v.ArgID(0), vid)
					elemHasPtrs := true
					if st := v.Arg(0).Type(); st.Kind() == goir.TypeSlice {
						elemHasPtrs = st.Elem().HasAnyPointer()
					}
					if elemHasPtrs {
						baseOp := v.Arg(0).Op()
						baseIsNil := baseOp == goir.OpConstNil || baseOp == goir.OpConstZero
						for ai := 1; ai < v.NumArgs(); ai++ {
							elemID := v.ArgID(ai)
							addFlow(elemID, vid)
							storedIntoRoot[vid] = append(storedIntoRoot[vid], elemID)
							if !baseIsNil {
								recordStore(v.ArgID(0), elemID)
							}
						}
					}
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
					if srcT.Kind() != goir.TypePointer || srcT.Elem().HasAnyPointer() {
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
						if srcT.Kind() != goir.TypeString && (srcT.Kind() != goir.TypeSlice || srcT.Elem().HasAnyPointer()) {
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

			case goir.OpMapIterInit:
				if v.NumArgs() >= 2 {
					mutated[v.ArgID(1)] = true
					addAlias(v.ArgID(1), vid)
					recordStore(v.ArgID(1), v.ArgID(0))
				} else if v.NumArgs() == 1 {
					addAlias(v.ArgID(0), vid)
				}

			case goir.OpChanSend:
				if v.NumArgs() >= 2 {
					escapes[v.ArgID(1)] = true
				}

			case goir.OpChanSelect:
				for ai := range v.NumArgs() {
					arg := v.ArgID(ai)
					mutated[arg] = true
					selectArgs = append(selectArgs, arg)
				}

			case goir.OpAtomic:
				if v.NumArgs() >= 1 {
					dst := v.ArgID(0)
					mutated[dst] = true
					if !v.Type().IsTuple() && !v.IsMemory() {
						recordLoadFrom(dst, vid)
					}
					for ai := 1; ai < v.NumArgs(); ai++ {
						if v.Arg(ai).Type().HasAnyPointer() {
							recordStore(dst, v.ArgID(ai))
						}
					}
				}

			case goir.OpGoSpawn:
				for ai := range v.NumArgs() {
					escapes[v.ArgID(ai)] = true
					mutated[v.ArgID(ai)] = true
				}

			case goir.OpDeferPush:
				if staticDeferNoSusp && applyStaticDeferPushEscape(pkg, fn, v, facts, opts.SpecFacts, escapes, mutated, &contentEscArgs) {
					continue
				}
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
				if calleeSym == "internal/abi.NoEscape" {
					continue
				}
				callee := pkg.Func(calleeSym)
				if callee.Valid() && callee.HasUintptrEscapes() {
					for ai := range v.NumArgs() {
						escapes[v.ArgID(ai)] = true
						mutated[v.ArgID(ai)] = true
					}
					continue
				}
				if isNoEscapeCall(callee, v) {
					es := ov.lookupEscape(calleeSym)
					for ai := range v.NumArgs() {
						if !es.ParamReadOnly(ai) {
							mutated[v.ArgID(ai)] = true
						}
					}
					continue
				}
				applyCallEscapeSummary(v, ov.lookupEscape(calleeSym), callProjs[vid], escapes, mutated, &contentEscArgs, addAlias)

			case goir.OpIfaceCall:
				sf := facts.IfaceSlotForPkg(pkg.PkgPath(), goir.IfaceCallSlotKey(v))
				applyCallEscapeSummary(v, sf.Escape(), callProjs[vid], escapes, mutated, &contentEscArgs, addAlias)

			case goir.OpIntrinsic:
				name := v.SymName()
				if name == "runtime.decoderune" || name == "complex" || name == "real" || name == "imag" {
					continue
				}
				if (name == "unsafe.String" || name == "unsafe.Slice") && v.NumArgs() > 0 {
					addAlias(v.ArgID(0), vid)
					continue
				}
				noEsc := v.HasFlag(goir.FlagNoEscape)
				for ai := range v.NumArgs() {
					mutated[v.ArgID(ai)] = true
					if !noEsc {
						escapes[v.ArgID(ai)] = true
					}
				}

			case goir.OpForeignCall:
				noEsc := v.HasFlag(goir.FlagNoEscape)
				for ai := range v.NumArgs() {
					mutated[v.ArgID(ai)] = true
					if !noEsc {
						escapes[v.ArgID(ai)] = true
					}
				}

			case goir.OpCallIndirect:
				if v.NumArgs() >= 1 {
					if calleeSym, cloID, ok := resolveStaticFuncVal(fn, v.ArgID(0)); ok {
						callee := pkg.Func(calleeSym)
						if !callee.Valid() || !callee.HasUintptrEscapes() {
							es := ov.lookupEscape(calleeSym)
							applyShiftedCallEscapeSummary(v, 1, es, callProjs[vid], escapes, mutated, &contentEscArgs, addAlias)
							if cloID != ssa.NoValue {
								cloV := fn.Value(cloID)
								for ci := range cloV.NumArgs() {
									capArg := cloV.ArgID(ci)
									mutated[capArg] = true
									if es.EnvFieldEscapes(ci) {
										if ov.isEnvCellNoEscape(calleeSym, ci) {
											contentEscArgs = append(contentEscArgs, capArg)
										} else {
											escapes[capArg] = true
										}
									} else if ov != nil && ov.envContent != nil && ov.envFieldContentEscapes(calleeSym, ci) {
										contentEscArgs = append(contentEscArgs, capArg)
									}
								}
							}
							continue
						}
					}
					mutated[v.ArgID(0)] = true
					for _, p := range callProjs[vid] {
						addAlias(v.ArgID(0), p.vid)
					}
				}
				for ai := 1; ai < v.NumArgs(); ai++ {
					escapes[v.ArgID(ai)] = true
					mutated[v.ArgID(ai)] = true
				}

			case goir.OpLLVMIntrinsic:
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

	// Connect stored pointer values to pointer values loaded back from any
	// aliased local root (including across OpTypeAssert, OpMakeIface, and
	// multi-level loads through local pointer containers).
	connectAliasedLoads(nVals, loadSites, storedIntoRoot, aliasFrom, addAlias)
	// OpChanSelect (both non-blocking and blocking) does not retain its cas0
	// descriptor array past runtime.selectgo: blocking selectgo copies every
	// case's channel/value pointer into selectWaitState before suspending.
	// Keep the local cas0 struct non-escaping (stack for non-blocking, Per-G
	// LIFO dstack via FlagCrossSuspend for blocking) while external pointers
	// stored into it (e.g. send payloads) still escape to the heap.
	for _, arg := range selectArgs {
		roots, sinkEsc := resolveStoreRoots(fn, arg)
		if sinkEsc {
			escapes[arg] = true
		}
		for _, r := range roots {
			for _, storedVal := range storedIntoRoot[r] {
				svRoots, svSink := resolveStoreRoots(fn, storedVal)
				if svSink {
					escapes[storedVal] = true
					continue
				}
				for _, sr := range svRoots {
					if sr != r {
						escapes[storedVal] = true
						break
					}
				}
			}
		}
	}

	if len(contentEscArgs) > 0 {
		applyContentEscapeArgs(fn, contentEscArgs, storedIntoRoot, aliasFrom, escapes)
	}
	// Reusable generation-stamped BFS scratch buffers shared by Pass 2 and Pass 2.5.
	var visited []int32
	var visitGen int32
	var bfsQueue []ssa.ValueID

	// Pass 2: Loop-carried allocation escape check.
	// An allocation inside a loop L that flows into a loop-header Phi or is stored
	// into an object defined outside L cannot safely reuse a single stack slot.
	if len(loops) > 0 {
		visited = make([]int32, nVals)
		bfsQueue = make([]ssa.ValueID, 0, 32)
		for _, allocID := range allocSites {
			allocBlk := fn.ValueBlock(allocID)
			enclosing := blockLoops[allocBlk]
			if len(enclosing) == 0 {
				continue
			}
			// Forward BFS along flowsTo from allocID using generation-stamped visited.
			visitGen++
			bfsQueue = bfsQueue[:0]
			visited[allocID] = visitGen
			bfsQueue = append(bfsQueue, allocID)
			loopEsc := false
			for head := 0; head < len(bfsQueue) && !loopEsc; head++ {
				cur := bfsQueue[head]
				cv := fn.Value(cur)
				if cv.Op() == goir.OpPhi && !cv.IsMemory() {
					for _, L := range enclosing {
						if cv.BlockID() == L.Header {
							loopEsc = true
							break
						}
					}
					if loopEsc {
						break
					}
				}
				for _, dstRoot := range storeAdj[cur] {
					dstBlk := fn.ValueBlock(dstRoot)
					for _, L := range enclosing {
						if !L.Contains(dstBlk) {
							loopEsc = true
							break
						}
					}
					if loopEsc {
						break
					}
				}
				if loopEsc {
					break
				}
				for _, nxt := range flowsTo[cur] {
					if visited[nxt] != visitGen {
						visited[nxt] = visitGen
						bfsQueue = append(bfsQueue, nxt)
					}
				}
			}
			if loopEsc {
				escapes[allocID] = true
			}
		}
	}

	// Pass 3: Backward fixed-point propagation for true heap escapes and mutated.
	propagateBackward(escapes, flowsFrom)
	propagateBackward(mutated, flowsFrom)

	// Pass 3.1: Cross-suspend allocation tagging.
	// Separate true heap escape from non-escaping cross-suspend allocations so
	// coroutine lowering can pack the latter into Per-G LIFO dstack frames while keeping
	// inner non-escaping allocs stored into cross-suspend containers eligible.
	crossSusp, noStackBuf := markCrossSuspendAllocs(pkg, fn, rpo, allocSites, flowsTo, facts, opts.SpecFacts, escapes, visited, &visitGen, bfsQueue)
	if crossSusp != nil {
		propagateBackward(crossSusp, flowsFrom)
	}

	// Pass 3.5: Split entry-block OpAllocs forced off native stack (escaping or
	// cross-suspend) when only taken in cold/post-suspend branches.
	if allowSplit {
		splitEsc := combineBoolSlices(escapes, crossSusp)
		if splitPlans := planColdEntryAllocSplits(pkg, fn, dt, blockLoops, allocSites, splitEsc, facts, opts); len(splitPlans) > 0 {
			return nil, splitPlans
		}
	}

	// Pass 4: Assign final placement, stack caps, and allocation flags.
	return assignAllocPlacement(pkg, fn, dt, facts, allocSites, escapes, crossSusp, mutated, noStackBuf, opts), nil
}

func isNoEscapeCall(callee goir.Func, callVal goir.Value) bool {
	if callVal.HasFlag(goir.FlagNoEscape) {
		return true
	}
	return callee.Valid() && callee.Policy()&goir.PolicyNoEscape != 0
}
