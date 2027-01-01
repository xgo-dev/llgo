package goir

import "github.com/xgo-dev/llgo/internal/ssa"

func analyzePkgClosureFactories(
	p *Package,
	raw *RawSummary,
	fnBySym map[string]Func,
	fsIdx map[string]int,
	resolvedIndirect map[string]map[ssa.ValueID]bool,
) {
	for i := range p.NumFuncs() {
		f := p.FuncAt(i)
		if !f.Valid() || !f.IsDefined() {
			continue
		}
		sig := f.Sig()
		if sig.NumResults() != 1 || sig.Result(0).Kind() != TypeFunc {
			continue
		}
		mc, ok := singleReturnedClosure(f)
		if !ok {
			continue
		}
		c1Sym := mc.SymName()
		if c1Sym == "" || c1Sym == f.Sym() {
			continue
		}
		if _, ok := fnBySym[c1Sym]; !ok {
			continue
		}
		if mc.Op() == OpFuncAddr {
			if fIdx, okF := fsIdx[f.Sym()]; okF {
				raw.Funcs[fIdx].FactoryClosureSym = c1Sym
			}
			continue
		}
		hasFuncParam := false
		for pi := range min(sig.NumParams(), 64) {
			if sig.Param(pi).Kind() == TypeFunc {
				hasFuncParam = true
				break
			}
		}
		if !hasFuncParam {
			// Zero-func-param closure factory (e.g. maps.Keys, slices.Values,
			// iter.Seq generators): record FactoryClosureSym directly so callers
			// like slices.Sorted(maps.Keys(m)) resolve the iterator closure.
			if fIdx, okF := fsIdx[f.Sym()]; okF {
				raw.Funcs[fIdx].FactoryClosureSym = c1Sym
			}
			continue
		}

		// Map capture arguments of mc to F's func-typed parameters:
		//   field == -2: direct func-value capture (OpParam(k))
		//   field == -1: single-var pointer cell (*func(...)) stored only with OpParam(k)/nil
		//   field >=  0: struct field index of local alloc stored only with OpParam(k)/nil
		type capBinding struct {
			fieldIdx int // -2 direct value, -1 ptr cell, >=0 struct field
			paramIdx uint8
		}
		capBindings := make(map[int][]capBinding)
		for ci := range mc.NumArgs() {
			arg := mc.Arg(ci)
			if arg.IsMemory() {
				continue
			}
			_, isP, pIdx, _ := resolveLocalFuncVal(arg)
			if isP && sig.Param(pIdx).Kind() == TypeFunc {
				capBindings[ci] = append(capBindings[ci], capBinding{fieldIdx: -2, paramIdx: uint8(pIdx)})
				continue
			}
			// Local struct or pointer-cell allocation initialized from F's func param(s).
			alloc := unwrapSimpleCopy(arg)
			if !alloc.Valid() || (alloc.Op() != OpHeapAlloc && alloc.Op() != OpAlloc) {
				continue
			}
			fields, okAlloc := analyzeLocalAllocFuncFields(f, alloc, mc.ID())
			if !okAlloc || len(fields) == 0 {
				continue
			}
			for fi, pk := range fields {
				capBindings[ci] = append(capBindings[ci], capBinding{fieldIdx: fi, paramIdx: pk})
			}
		}
		if len(capBindings) == 0 {
			continue
		}

		// Validate every tracked capture across C1 and its intra-package sub-closures.
		type workItem struct {
			sym      string
			envField int
			fieldIdx int
			paramIdx uint8
		}
		var queue []workItem
		seen := make(map[workItem]bool)
		for ci, binds := range capBindings {
			for _, b := range binds {
				w := workItem{sym: c1Sym, envField: ci, fieldIdx: b.fieldIdx, paramIdx: b.paramIdx}
				if !seen[w] {
					seen[w] = true
					queue = append(queue, w)
				}
			}
		}

		valid := true
		type resolvedCall struct {
			fnSym    string
			valID    ssa.ValueID
			paramIdx uint8
		}
		var foundCalls []resolvedCall
		for head := 0; head < len(queue) && valid; head++ {
			item := queue[head]
			cf, ok := fnBySym[item.sym]
			if !ok {
				valid = false
				break
			}
			subClosures, calls, okClosure := traceClosureCaptureUse(cf, item.envField, item.fieldIdx, fnBySym)
			if !okClosure {
				valid = false
				break
			}
			for _, vid := range calls {
				foundCalls = append(foundCalls, resolvedCall{fnSym: item.sym, valID: vid, paramIdx: item.paramIdx})
			}
			for _, sc := range subClosures {
				next := workItem{sym: sc.sym, envField: sc.capIdx, fieldIdx: item.fieldIdx, paramIdx: item.paramIdx}
				if !seen[next] {
					seen[next] = true
					queue = append(queue, next)
				}
			}
		}
		if !valid || len(foundCalls) == 0 {
			continue
		}

		fIdx, okF := fsIdx[f.Sym()]
		if !okF {
			continue
		}
		var mask uint64
		for _, rc := range foundCalls {
			if !factoryParamOnlyCaptured(f, int(rc.paramIdx), mc.ID()) {
				continue
			}
			mask |= 1 << rc.paramIdx
			if cIdx, okC := fsIdx[rc.fnSym]; okC {
				raw.Funcs[cIdx].FactoryOwnerSym = f.Sym()
				raw.Funcs[cIdx].FactoryOwnerParamMask |= 1 << rc.paramIdx
			}
			if resolvedIndirect[rc.fnSym] == nil {
				resolvedIndirect[rc.fnSym] = make(map[ssa.ValueID]bool)
			}
			resolvedIndirect[rc.fnSym][rc.valID] = true
		}
		if mask != 0 {
			raw.Funcs[fIdx].FactoryClosureSym = c1Sym
			raw.Funcs[fIdx].FactoryClosureParamMask |= mask
			ps := raw.Funcs[fIdx].ParamCallSigs
			for m := mask; m != 0; {
				for pk := uint8(0); m != 0 && pk < 64; pk++ {
					bit := uint64(1) << pk
					if m&bit == 0 {
						continue
					}
					m &^= bit
					if int(pk) < sig.NumParams() {
						if sk := CanonicalFuncSigKey(sig.Param(int(pk))); sk != "" {
							ps = append(ps, ParamSig{ParamIdx: pk, SigKey: sk})
						}
					}
				}
			}
			raw.Funcs[fIdx].ParamCallSigs = sortAndCompactParamSigs(ps)
		}
	}

	// Propagate zero-func-param closure factories through thin intra-package
	// wrappers (e.g. strings.SplitSeq -> strings.splitSeq).
	for changed := true; changed; {
		changed = false
		for i := range p.NumFuncs() {
			f := p.FuncAt(i)
			if !f.Valid() || !f.IsDefined() {
				continue
			}
			fIdx, okF := fsIdx[f.Sym()]
			if !okF || raw.Funcs[fIdx].FactoryClosureSym != "" {
				continue
			}
			sig := f.Sig()
			if sig.NumResults() != 1 || sig.Result(0).Kind() != TypeFunc {
				continue
			}
			hasFuncParam := false
			for pi := range min(sig.NumParams(), 64) {
				if sig.Param(pi).Kind() == TypeFunc {
					hasFuncParam = true
					break
				}
			}
			if hasFuncParam {
				continue
			}
			calleeSym, ok := singleReturnedCall(f)
			if !ok || calleeSym == "" || calleeSym == f.Sym() {
				continue
			}
			if cIdx, okC := fsIdx[calleeSym]; okC {
				cfs := &raw.Funcs[cIdx]
				if cfs.FactoryClosureSym != "" && cfs.FactoryClosureParamMask == 0 {
					raw.Funcs[fIdx].FactoryClosureSym = cfs.FactoryClosureSym
					changed = true
				}
			}
		}
	}
}

// factoryParamOnlyCaptured verifies that OpParam(paramIdx) in f does not escape
// anywhere in f other than directly into mcID or into a local allocation whose
// sole escape is mcID (preventing ScopedFuncValSigs from missing side-escapes).
func factoryParamOnlyCaptured(f Func, paramIdx int, mcID ssa.ValueID) bool {
	paramIDs := make(map[ssa.ValueID]bool)
	localAllocs := make(map[ssa.ValueID]bool)
	localFieldPtrs := make(map[ssa.ValueID]bool)
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			switch v.Op() {
			case OpParam:
				if int(v.AuxInt()) == paramIdx {
					paramIDs[v.ID()] = true
				}
			case OpHeapAlloc, OpAlloc:
				localAllocs[v.ID()] = true
			case OpSelectN:
				if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 && localAllocs[v.ArgID(0)] {
					localAllocs[v.ID()] = true
				}
			case OpFieldAddr:
				if v.NumArgs() == 1 && localAllocs[v.ArgID(0)] {
					localFieldPtrs[v.ID()] = true
				}
			}
		}
	}
	if len(paramIDs) == 0 {
		return false
	}
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			for ai := range v.NumArgs() {
				if !paramIDs[v.ArgID(ai)] {
					continue
				}
				switch v.Op() {
				case OpMakeClosure:
					if v.ID() != mcID {
						return false
					}
				case OpStore:
					if ai != 1 || v.NumArgs() < 2 {
						return false
					}
					dst := v.ArgID(0)
					if !localAllocs[dst] && !localFieldPtrs[dst] {
						return false
					}
				case OpCmpEQ, OpCmpNE, OpNilCheck:
				default:
					return false
				}
			}
		}
		for ci := range blk.NumControls() {
			if paramIDs[blk.Control(ci)] {
				return false
			}
		}
	}
	return true
}

func unwrapSimpleCopy(v Value) Value {
	for v.Valid() {
		switch v.Op() {
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
				src := v.Arg(0)
				if src.Op() == OpHeapAlloc || src.Op() == OpAlloc || src.Op() == OpMakeClosure || src.Op() == OpCall {
					v = src
					continue
				}
			}
		case OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == TypeFunc && v.Arg(0).Type().Kind() == TypeFunc {
				v = v.Arg(0)
				continue
			}
		}
		return v
	}
	return v
}

func singleReturnedCall(f Func) (string, bool) {
	var callee string
	found := false
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		if blk.Kind() != BlockRet || blk.NumControls() != 1 {
			continue
		}
		rv := unwrapSimpleCopy(f.Value(blk.Control(0)))
		if !rv.Valid() || rv.Op() != OpCall || rv.SymName() == "" {
			return "", false
		}
		if !found {
			callee = rv.SymName()
			found = true
		} else if rv.SymName() != callee {
			return "", false
		}
	}
	return callee, found
}

func singleReturnedClosure(f Func) (Value, bool) {
	var mc Value
	found := false
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		if blk.Kind() != BlockRet || blk.NumControls() != 1 {
			continue
		}
		rv := unwrapSimpleCopy(f.Value(blk.Control(0)))
		if !rv.Valid() || (rv.Op() != OpMakeClosure && rv.Op() != OpFuncAddr) {
			return Value{}, false
		}
		if !found {
			mc = rv
			found = true
		} else if rv.ID() != mc.ID() {
			return Value{}, false
		}
	}
	return mc, found
}

// analyzeLocalAllocFuncFields verifies that alloc in f only escapes as a
// capture of mcID and returns fieldIdx -> paramIdx for every func-typed field
// (or fieldIdx == -1 for a *func cell) initialized solely from a param of f.
func analyzeLocalAllocFuncFields(f Func, alloc Value, mcID ssa.ValueID) (map[int]uint8, bool) {
	allocID := alloc.ID()
	aliases := map[ssa.ValueID]bool{allocID: true}
	fieldPtrs := make(map[ssa.ValueID]int)
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			switch v.Op() {
			case OpSelectN:
				if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 && aliases[v.ArgID(0)] {
					aliases[v.ID()] = true
				}
			case OpFieldAddr:
				if v.NumArgs() == 1 && aliases[v.ArgID(0)] {
					fieldPtrs[v.ID()] = int(v.AuxInt())
				}
			}
		}
	}

	fieldParam := make(map[int]uint8)
	badField := make(map[int]bool)
	recordStore := func(fi int, val Value) {
		_, isP, pIdx, isNil := resolveLocalFuncVal(val)
		if isNil {
			return
		}
		if !isP || f.Sig().Param(pIdx).Kind() != TypeFunc {
			badField[fi] = true
			return
		}
		if prev, exists := fieldParam[fi]; exists && prev != uint8(pIdx) {
			badField[fi] = true
			return
		}
		fieldParam[fi] = uint8(pIdx)
	}

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			if v.Op() == OpSelectN && (aliases[v.ID()] || v.IsMemory()) {
				continue
			}
			if v.Op() == OpFieldAddr && v.NumArgs() == 1 && aliases[v.ArgID(0)] {
				continue
			}
			for ai := range v.NumArgs() {
				aid := v.ArgID(ai)
				if aliases[aid] {
					switch v.Op() {
					case OpMakeClosure:
						if v.ID() != mcID {
							return nil, false
						}
					case OpLoad:
						if v.ID() == mcID {
							continue
						}
						return nil, false
					case OpStore:
						if ai == 0 && v.NumArgs() >= 2 {
							srcVal := v.Arg(1)
							// Whole-struct initialization copy: `v12 = Load(tmpAlloc); Store(dst, v12)`.
							if srcVal.Op() == OpLoad && srcVal.NumArgs() >= 1 {
								srcAlloc := unwrapSimpleCopy(srcVal.Arg(0))
								if srcAlloc.Valid() && (srcAlloc.Op() == OpAlloc || srcAlloc.Op() == OpHeapAlloc) && srcAlloc.ID() != allocID {
									srcFields, okSrc := analyzeLocalAllocFuncFields(f, srcAlloc, srcVal.ID())
									if okSrc {
										for fi, pk := range srcFields {
											if prev, exists := fieldParam[fi]; exists && prev != pk {
												badField[fi] = true
											} else {
												fieldParam[fi] = pk
											}
										}
										continue
									}
								}
							}
							recordStore(-1, srcVal)
						} else {
							return nil, false
						}
					case OpMemCopy:
						if v.ID() == mcID {
							continue
						}
						// Composite literal copy `dst = tmp` where tmp is a local OpAlloc.
						if ai == 0 && v.NumArgs() >= 2 {
							srcAlloc := unwrapSimpleCopy(v.Arg(1))
							if srcAlloc.Valid() && (srcAlloc.Op() == OpAlloc || srcAlloc.Op() == OpHeapAlloc) && srcAlloc.ID() != allocID {
								srcFields, okSrc := analyzeLocalAllocFuncFields(f, srcAlloc, v.ID())
								if okSrc {
									for fi, pk := range srcFields {
										if prev, exists := fieldParam[fi]; exists && prev != pk {
											badField[fi] = true
										} else {
											fieldParam[fi] = pk
										}
									}
									continue
								}
							}
						}
						return nil, false
					case OpMemZero:
						// Zero initialization is equivalent to storing nil.
					default:
						return nil, false
					}
				} else if fi, ok := fieldPtrs[aid]; ok {
					switch v.Op() {
					case OpStore:
						if ai == 0 && v.NumArgs() >= 2 {
							recordStore(fi, v.Arg(1))
						} else {
							badField[fi] = true
						}
					case OpLoad, OpMemZero:
						// Safe read or zero-init of field.
					default:
						badField[fi] = true
					}
				}
			}
		}
		for ci := range blk.NumControls() {
			cid := blk.Control(ci)
			if aliases[cid] {
				return nil, false
			}
			if fi, ok := fieldPtrs[cid]; ok {
				badField[fi] = true
			}
		}
	}
	for fi := range badField {
		delete(fieldParam, fi)
	}
	return fieldParam, len(fieldParam) > 0
}

type subClosureCapture struct {
	sym    string
	capIdx int
}

// traceClosureCaptureUse validates every use of env field envField (and struct
// field fieldIdx when fieldIdx >= 0, or direct cell/value when < 0) inside
// closure cf, returning any intra-package sub-closures that re-capture it and
// any OpCallIndirect/OpDeferPush ValueIDs that invoke the captured function.
func traceClosureCaptureUse(cf Func, envField, fieldIdx int, fnBySym map[string]Func) ([]subClosureCapture, []ssa.ValueID, bool) {
	envIDs := make(map[ssa.ValueID]bool)
	envFieldPtrs := make(map[ssa.ValueID]bool)
	capVals := make(map[ssa.ValueID]bool)
	trackedFieldPtrs := make(map[ssa.ValueID]bool)
	loadedStructs := make(map[ssa.ValueID]bool)
	funcVals := make(map[ssa.ValueID]bool)

	for bi := range cf.NumBlocks() {
		blk := cf.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := cf.Value(blk.ValueID(vi))
			switch v.Op() {
			case OpClosureEnv:
				envIDs[v.ID()] = true
			case OpFieldAddr:
				if v.NumArgs() == 1 {
					src := v.ArgID(0)
					if envIDs[src] && int(v.AuxInt()) == envField {
						envFieldPtrs[v.ID()] = true
					}
					if fieldIdx >= 0 && capVals[src] && int(v.AuxInt()) == fieldIdx {
						trackedFieldPtrs[v.ID()] = true
					}
				}
			case OpLoad:
				if v.NumArgs() >= 1 {
					src := v.ArgID(0)
					if envFieldPtrs[src] {
						if fieldIdx == -2 {
							funcVals[v.ID()] = true
						} else {
							capVals[v.ID()] = true
						}
					} else if fieldIdx == -1 && capVals[src] {
						funcVals[v.ID()] = true
					} else if fieldIdx >= 0 && trackedFieldPtrs[src] {
						funcVals[v.ID()] = true
					} else if fieldIdx >= 0 && capVals[src] {
						loadedStructs[v.ID()] = true
					}
				}
			case OpSelectN:
				if fieldIdx >= 0 && !v.IsMemory() && v.NumArgs() == 1 && loadedStructs[v.ArgID(0)] && int(v.AuxInt()) == fieldIdx {
					funcVals[v.ID()] = true
				}
			}
		}
	}

	var subs []subClosureCapture
	var calls []ssa.ValueID
	for bi := range cf.NumBlocks() {
		blk := cf.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := cf.Value(blk.ValueID(vi))
			for ai := range v.NumArgs() {
				aid := v.ArgID(ai)
				if envFieldPtrs[aid] {
					if v.Op() == OpLoad && ai == 0 {
						continue
					}
					return nil, nil, false
				}
				if loadedStructs[aid] {
					if v.Op() == OpSelectN && ai == 0 {
						continue
					}
					return nil, nil, false
				}
				if capVals[aid] {
					switch v.Op() {
					case OpFieldAddr:
						if fieldIdx >= 0 && ai == 0 {
							continue
						}
						return nil, nil, false
					case OpLoad:
						if (fieldIdx == -1 || fieldIdx >= 0) && ai == 0 {
							continue
						}
						return nil, nil, false
					case OpStore:
						if fieldIdx == -1 && ai == 0 && v.NumArgs() >= 2 {
							_, _, _, isNil := resolveLocalFuncVal(v.Arg(1))
							if isNil {
								continue
							}
						}
						return nil, nil, false
					case OpMakeClosure:
						sym := v.SymName()
						if sym != "" {
							if _, ok := fnBySym[sym]; ok {
								subs = append(subs, subClosureCapture{sym: sym, capIdx: ai})
								continue
							}
						}
						return nil, nil, false
					case OpNilCheck:
						continue
					default:
						return nil, nil, false
					}
				}
				if trackedFieldPtrs[aid] {
					switch v.Op() {
					case OpLoad:
						if ai == 0 {
							continue
						}
						return nil, nil, false
					case OpStore:
						if ai == 0 && v.NumArgs() >= 2 {
							_, _, _, isNil := resolveLocalFuncVal(v.Arg(1))
							if isNil {
								continue
							}
						}
						return nil, nil, false
					default:
						return nil, nil, false
					}
				}
				if funcVals[aid] {
					switch v.Op() {
					case OpCallIndirect:
						if ai == 0 {
							calls = append(calls, v.ID())
							continue
						}
						return nil, nil, false
					case OpDeferPush:
						if ai == 0 && v.SymName() == "" {
							calls = append(calls, v.ID())
							continue
						}
						return nil, nil, false
					case OpMakeClosure:
						if fieldIdx == -2 {
							sym := v.SymName()
							if sym != "" {
								if _, ok := fnBySym[sym]; ok {
									subs = append(subs, subClosureCapture{sym: sym, capIdx: ai})
									continue
								}
							}
						}
						return nil, nil, false
					case OpCmpEQ, OpCmpNE, OpNilCheck:
						continue
					default:
						return nil, nil, false
					}
				}
			}
		}
		for ci := range blk.NumControls() {
			cid := blk.Control(ci)
			if envFieldPtrs[cid] || capVals[cid] || trackedFieldPtrs[cid] || loadedStructs[cid] || funcVals[cid] {
				return nil, nil, false
			}
		}
	}
	return subs, calls, true
}

// analyzePkgImmutableFuncGlobals resolves indirect calls through unexported
// package-level function variables initialized once in init() to either a
// static function/closure or a closure-factory call (such as sync.OnceFunc(f)).
