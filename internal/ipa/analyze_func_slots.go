package ipa

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

type resolvedFuncSlot struct {
	closed    bool
	targets   []string
	factories []goir.ParamCallEdge
	mayBeNil  bool
}

type paramFieldFuncRef struct {
	fieldKey      string
	sigKey        string
	fieldIdxPlus1 uint16
	callArgs      goir.ParamCallEdge
}

type paramFieldFuncIndex struct {
	funcFields []map[uint8][]paramFieldFuncRef
	nonParam   [][]goir.FieldFuncCall
}

type funcSlotResolution struct {
	enabled               bool
	globalSlots           map[string]resolvedFuncSlot
	fieldSlots            map[string]resolvedFuncSlot
	globalAddrEdges       map[string][]goir.GlobalAddrCallEdge
	funcWritesStructField []map[string]bool
	funcWritesFieldIdx    []map[int]bool
	globalDisqualified    map[string]bool
	escRes                escapeFactsResult
	funcID                map[string]int
}

func isStructFieldSlotKey(slotKey string) bool {
	return strings.HasPrefix(slotKey, `N("`) || strings.HasPrefix(slotKey, "struct{")
}

func splitGlobalFieldSlot(slotSym string) (baseGlobal string, fieldIdx int, ok bool) {
	if isStructFieldSlotKey(slotSym) {
		return "", -1, false
	}
	hash := strings.LastIndexByte(slotSym, '#')
	if hash <= 0 || hash+1 >= len(slotSym) {
		return "", -1, false
	}
	fi, err := strconv.Atoi(slotSym[hash+1:])
	if err != nil || fi < 0 {
		return "", -1, false
	}
	return slotSym[:hash], fi, true
}

func splitStructFieldKey(fieldKey string) (structKey string, fieldIdx int, ok bool) {
	if !isStructFieldSlotKey(fieldKey) {
		return "", -1, false
	}
	hash := strings.LastIndexByte(fieldKey, '#')
	if hash <= 0 || hash+1 >= len(fieldKey) {
		return "", -1, false
	}
	fi, err := strconv.Atoi(fieldKey[hash+1:])
	if err != nil || fi < 0 {
		return "", -1, false
	}
	return fieldKey[:hash], fi, true
}

func (cr *callResolution) buildFuncSlotResolution() funcSlotResolution {
	a := cr.a
	if a.opts.PluginHostOpenWorld || a.anyMissingReach {
		return funcSlotResolution{}
	}
	reachFuncs := cr.reachFuncs
	funcID := cr.funcID
	escRes := cr.paramMeta.escRes
	numFuncs := len(reachFuncs)

	res := funcSlotResolution{
		enabled:               true,
		globalSlots:           make(map[string]resolvedFuncSlot),
		fieldSlots:            make(map[string]resolvedFuncSlot),
		globalAddrEdges:       make(map[string][]goir.GlobalAddrCallEdge),
		funcWritesStructField: make([]map[string]bool, numFuncs),
		funcWritesFieldIdx:    make([]map[int]bool, numFuncs),
		globalDisqualified:    make(map[string]bool),
		escRes:                escRes,
		funcID:                funcID,
	}

	// 1. Collect global disqualifications, GlobalAddrCallEdges, DataRefs,
	//    direct callers, and local struct-field writes/opens.
	directCallers := make([][]int, numFuncs)
	inDataRefs := make([]bool, numFuncs)
	openField := make(map[string]bool)

	addWriteField := func(uid int, fk string) {
		m := res.funcWritesStructField[uid]
		if m == nil {
			m = make(map[string]bool, 2)
			res.funcWritesStructField[uid] = m
		}
		m[fk] = true
		if _, fi, ok := splitStructFieldKey(fk); ok {
			im := res.funcWritesFieldIdx[uid]
			if im == nil {
				im = make(map[int]bool, 2)
				res.funcWritesFieldIdx[uid] = im
			}
			im[fi] = true
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		for _, g := range fs.WrittenUnexportedGlobals {
			res.globalDisqualified[g] = true
		}
		for _, e := range fs.GlobalAddrCallEdges {
			res.globalAddrEdges[e.GlobalSym] = append(res.globalAddrEdges[e.GlobalSym], e)
		}
		for _, d := range fs.DataRefs {
			if did, ok := funcID[d]; ok {
				inDataRefs[did] = true
			}
		}
		for _, c := range fs.DirectCalls {
			if cid, ok := funcID[c]; ok {
				directCallers[cid] = append(directCallers[cid], uid)
			}
		}
		for _, fk := range fs.OpenStructFuncFields {
			openField[fk] = true
			addWriteField(uid, fk)
		}
		for _, st := range fs.FuncSlotStores {
			if isStructFieldSlotKey(st.SlotKey) {
				addWriteField(uid, st.SlotKey)
			}
		}
	}

	// Disqualify globals referenced by AsmRefs or static pure InitStmts of
	// another reachable global (e.g. `var alias = &purePool` or interpreter
	// var-registration tables taking `&pkg.Var`).
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil || s.Reach == nil {
			continue
		}
		for _, sym := range s.Reach.AsmRefs {
			res.globalDisqualified[sym] = true
		}
		for _, st := range s.Reach.InitStmts {
			if !st.Pure || len(st.Refs) == 0 {
				continue
			}
			anyDefLive := false
			for _, def := range st.Defines {
				if a.symReachable[def] {
					anyDefLive = true
					break
				}
			}
			if !anyDefLive {
				continue
			}
			for _, ref := range st.Refs {
				if slices.Contains(st.Defines, ref) {
					continue
				}
				if _, isFn := a.funcBySym[ref]; !isFn {
					res.globalDisqualified[ref] = true
				}
			}
		}
		for gSym, refs := range s.Reach.SymbolRefs {
			if !a.symReachable[gSym] || !strings.Contains(gSym, ".$") {
				continue
			}
			for _, ref := range refs {
				if ref == gSym {
					continue
				}
				if _, isFn := a.funcBySym[ref]; !isFn {
					res.globalDisqualified[ref] = true
				}
			}
		}
	}

	// 2. Propagate funcWritesStructField backward along DirectCalls to a fixed
	//    point so GlobalAddrCallEdge and parametric receiver checks observe all
	//    transitive field mutations.
	for changed := true; changed; {
		changed = false
		for uid, rec := range reachFuncs {
			for _, c := range rec.fs.DirectCalls {
				cid, ok := funcID[c]
				if !ok || len(res.funcWritesStructField[cid]) == 0 {
					continue
				}
				for fk := range res.funcWritesStructField[cid] {
					if !res.funcWritesStructField[uid][fk] {
						addWriteField(uid, fk)
						changed = true
					}
				}
			}
		}
	}

	// 3. Collect StructFuncFieldMeta across reachable packages and apply the
	//    reflection mutation soundness guard.
	hasReflectSet := a.funcReachable["(reflect.Value).Set"] ||
		a.funcReachable["(reflect.Value).SetZero"] ||
		a.funcReachable["(reflect.Value).SetIterValue"] ||
		a.funcReachable["reflect.Copy"] ||
		a.funcReachable["reflect.Swapper"]
	hasReflectUnsafe := a.funcReachable["reflect.NewAt"] ||
		a.funcReachable["(reflect.Value).UnsafeAddr"] ||
		a.funcReachable["(reflect.Value).UnsafePointer"]
	visTypes, hasVis := a.callGraphVisibleTypes()

	fieldExported := make(map[string]bool)
	fieldHasMeta := make(map[string]bool)
	fieldInitTargets := make(map[string][]string)

	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		if a.effectiveSharedStd[pkgPath] {
			for _, m := range s.StructFuncFields {
				openField[m.FieldKey] = true
			}
			continue
		}
		for _, m := range s.StructFuncFields {
			fieldHasMeta[m.FieldKey] = true
			if m.Exported {
				fieldExported[m.FieldKey] = true
			}
			for _, sym := range m.InitSyms {
				if _, known := a.funcBySym[sym]; !known {
					openField[m.FieldKey] = true
					continue
				}
				if !a.funcReachable[sym] {
					continue
				}
				fieldInitTargets[m.FieldKey] = append(fieldInitTargets[m.FieldKey], sym)
			}
		}
	}
	for fk := range fieldHasMeta {
		if openField[fk] {
			continue
		}
		structKey, _, ok := splitStructFieldKey(fk)
		if !ok {
			openField[fk] = true
			continue
		}
		structVisible := !hasVis || visTypes[structKey] || visTypes["*"+structKey]
		if !structVisible {
			continue
		}
		if fieldExported[fk] {
			if hasReflectSet || hasReflectUnsafe {
				openField[fk] = true
			}
		} else if hasReflectUnsafe {
			openField[fk] = true
		}
	}

	// 4. Resolve FuncStoreParam chains: given (writerUID, paramIdx), trace all
	//    reachable direct callers and ForwardParams edges to collect closed func
	//    targets. Any dynamic call, DataRefs escape, missing ParamCallEdge, or
	//    unknown argument returns ok=false (slot stays open).
	type paramKey struct {
		uid  int
		pIdx uint8
	}
	resolveParamStore := func(startUID int, startParam uint8) (targets []string, mayNil bool, ok bool) {
		if startParam >= 64 {
			return nil, false, false
		}
		queue := []paramKey{{uid: startUID, pIdx: startParam}}
		visited := map[paramKey]bool{{uid: startUID, pIdx: startParam}: true}
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			if cr.paramMeta.dynCalled[cur.uid] || inDataRefs[cur.uid] {
				return nil, false, false
			}
			fnSym := reachFuncs[cur.uid].fs.Sym
			callers := directCallers[cur.uid]
			for _, callerUID := range callers {
				if !cr.paramMeta.paramEdgeCallees[callerUID][cur.uid] {
					return nil, false, false
				}
				matchedEdge := false
				for _, e := range reachFuncs[callerUID].fs.ParamCallEdges {
					if e.Callee != fnSym {
						continue
					}
					matchedEdge = true
					if sa, hasSA := findStaticArgField(e.StaticArgs, cur.pIdx, 0); hasSA {
						sym, okS := cr.paramMeta.resolveStaticSym(sa)
						if !okS {
							return nil, false, false
						}
						if sym == "" {
							mayNil = true
						} else {
							targets = append(targets, sym)
						}
						continue
					}
					if pf, hasFwd := findForwardParam(e.ForwardParams, cur.pIdx, 0); hasFwd {
						next := paramKey{uid: callerUID, pIdx: pf.CallerParam}
						if !visited[next] {
							visited[next] = true
							queue = append(queue, next)
						}
						continue
					}
					return nil, false, false
				}
				if !matchedEdge {
					return nil, false, false
				}
			}
		}
		return targets, mayNil, true
	}

	// 5. Seed global and struct-field slot builders from ImmutableGlobals and
	//    StructFuncFields, then merge all reachable FuncSlotStores.
	type slotAcc struct {
		open      bool
		targets   []string
		factories []goir.ParamCallEdge
		mayBeNil  bool
	}
	gAcc := make(map[string]*slotAcc)
	fAcc := make(map[string]*slotAcc)

	for sym, b := range a.validImmutableGlobals {
		if b.IsIface {
			continue
		}
		if res.globalDisqualified[sym] {
			continue
		}
		if base, _, isSub := splitGlobalFieldSlot(sym); isSub && res.globalDisqualified[base] {
			continue
		}
		acc := &slotAcc{}
		switch b.Kind {
		case goir.ImmutableGlobalNil:
			acc.mayBeNil = true
		case goir.ImmutableGlobalFunc:
			acc.targets = append(acc.targets, b.StaticSym)
		case goir.ImmutableGlobalFuncSet:
			acc.targets = append(acc.targets, b.StaticSyms...)
		case goir.ImmutableGlobalFactory:
			acc.factories = append(acc.factories, b.FactoryEdge)
		}
		gAcc[sym] = acc
	}
	for fk := range fieldHasMeta {
		acc := &slotAcc{open: openField[fk], mayBeNil: true}
		if !acc.open {
			acc.targets = append(acc.targets, fieldInitTargets[fk]...)
		}
		fAcc[fk] = acc
	}

	for uid, rec := range reachFuncs {
		for _, st := range rec.fs.FuncSlotStores {
			var acc *slotAcc
			if isStructFieldSlotKey(st.SlotKey) {
				acc = fAcc[st.SlotKey]
				if acc == nil {
					acc = &slotAcc{open: true}
					fAcc[st.SlotKey] = acc
				}
			} else {
				acc = gAcc[st.SlotKey]
				if acc == nil {
					continue
				}
			}
			if acc.open {
				continue
			}
			switch st.Kind {
			case goir.FuncStoreStatic:
				if st.TargetSym == "" {
					acc.mayBeNil = true
				} else {
					acc.targets = append(acc.targets, st.TargetSym)
				}
			case goir.FuncStoreFactory:
				acc.factories = append(acc.factories, st.FactoryEdge)
			case goir.FuncStoreParam:
				ts, mn, ok := resolveParamStore(uid, st.ParamIdx)
				if !ok {
					acc.open = true
				} else {
					acc.targets = append(acc.targets, ts...)
					if mn {
						acc.mayBeNil = true
					}
				}
			default:
				acc.open = true
			}
		}
	}

	finalizeSlot := func(acc *slotAcc) resolvedFuncSlot {
		if acc == nil || acc.open {
			return resolvedFuncSlot{}
		}
		if len(acc.targets) > 1 {
			slices.Sort(acc.targets)
			acc.targets = slices.Compact(acc.targets)
		}
		return resolvedFuncSlot{
			closed:    true,
			targets:   acc.targets,
			factories: acc.factories,
			mayBeNil:  acc.mayBeNil,
		}
	}
	for sym, acc := range gAcc {
		if sl := finalizeSlot(acc); sl.closed {
			res.globalSlots[sym] = sl
		}
	}
	for fk, acc := range fAcc {
		if sl := finalizeSlot(acc); sl.closed {
			res.fieldSlots[fk] = sl
		}
	}
	return res
}

func (r *funcSlotResolution) funcWritesField(uid int, fieldKey string) bool {
	if !r.enabled || uid < 0 || uid >= len(r.funcWritesStructField) {
		return true
	}
	return r.funcWritesStructField[uid][fieldKey]
}

// resolveGlobalStructFieldSlot validates a global struct-field slot
// ("pkg.var#fi") against every GlobalAddrCallEdge passing &pkg.var: every
// callee must not escape that parameter and must not transitively write
// fieldKey.
func (r *funcSlotResolution) resolveGlobalStructFieldSlot(slotSym, fieldKey string) resolvedFuncSlot {
	if !r.enabled {
		return resolvedFuncSlot{}
	}
	sl, ok := r.globalSlots[slotSym]
	if !ok || !sl.closed {
		return resolvedFuncSlot{}
	}
	base, fi, isSub := splitGlobalFieldSlot(slotSym)
	if !isSub {
		return sl
	}
	if r.globalDisqualified[base] || r.globalDisqualified[slotSym] {
		return resolvedFuncSlot{}
	}
	for _, e := range r.globalAddrEdges[base] {
		cid, okC := r.funcID[e.Callee]
		if !okC || e.ParamIdx >= 64 {
			return resolvedFuncSlot{}
		}
		if cid >= len(r.escRes.noEsc) || r.escRes.noEsc[cid]&(uint64(1)<<e.ParamIdx) == 0 {
			return resolvedFuncSlot{}
		}
		if fieldKey != "" {
			if r.funcWritesStructField[cid][fieldKey] {
				return resolvedFuncSlot{}
			}
		} else if r.funcWritesFieldIdx[cid][fi] {
			return resolvedFuncSlot{}
		}
	}
	return sl
}

func (r *funcSlotResolution) resolveGlobalSlot(slotSym string) resolvedFuncSlot {
	if !r.enabled {
		return resolvedFuncSlot{}
	}
	if _, _, isSub := splitGlobalFieldSlot(slotSym); isSub {
		return r.resolveGlobalStructFieldSlot(slotSym, "")
	}
	if r.globalDisqualified[slotSym] {
		return resolvedFuncSlot{}
	}
	return r.globalSlots[slotSym]
}

func (r *funcSlotResolution) resolveFieldSlot(fieldKey string) resolvedFuncSlot {
	if !r.enabled {
		return resolvedFuncSlot{}
	}
	return r.fieldSlots[fieldKey]
}

func (cr *callResolution) paramFuncFieldSound(uid int, pIdx uint8, fieldKey string) bool {
	if pIdx >= 64 {
		return false
	}
	if !cr.paramMeta.paramNoEscape(uid, pIdx) {
		return false
	}
	return !cr.funcSlots.funcWritesField(uid, fieldKey)
}

func (cr *callResolution) buildParamFieldFuncIndex() paramFieldFuncIndex {
	a := cr.a
	reachFuncs := cr.reachFuncs
	funcID := cr.funcID
	numFuncs := len(reachFuncs)
	idx := paramFieldFuncIndex{
		funcFields: make([]map[uint8][]paramFieldFuncRef, numFuncs),
		nonParam:   make([][]goir.FieldFuncCall, numFuncs),
	}

	addRef := func(uid int, pIdx uint8, ref paramFieldFuncRef) bool {
		if ref.fieldKey == "" || pIdx >= 64 {
			return false
		}
		m := idx.funcFields[uid]
		if m == nil {
			m = make(map[uint8][]paramFieldFuncRef)
			idx.funcFields[uid] = m
		}
		for _, prev := range m[pIdx] {
			if prev.fieldKey == ref.fieldKey &&
				prev.sigKey == ref.sigKey &&
				prev.fieldIdxPlus1 == ref.fieldIdxPlus1 &&
				prev.callArgs.Callee == ref.callArgs.Callee {
				return false
			}
		}
		m[pIdx] = append(m[pIdx], ref)
		return true
	}

	for uid, rec := range reachFuncs {
		if len(rec.fs.FieldFuncCalls) == 0 {
			continue
		}
		allowParam := cr.funcSlots.enabled && cr.funcSigIdx.enabled &&
			!a.effectiveSharedStd[rec.pkgPath] && rec.pkgPath != "runtime" &&
			!a.opts.PluginHostOpenWorld && !a.anyMissingReach
		for _, ffc := range rec.fs.FieldFuncCalls {
			if allowParam && ffc.FieldIdxPlus1 != 0 && ffc.ParamIdx < 64 &&
				cr.paramFuncFieldSound(uid, ffc.ParamIdx, ffc.FieldKey) {
				addRef(uid, ffc.ParamIdx, paramFieldFuncRef{
					fieldKey:      ffc.FieldKey,
					sigKey:        ffc.SigKey,
					fieldIdxPlus1: ffc.FieldIdxPlus1,
					callArgs:      ffc.CallArgs,
				})
			} else {
				idx.nonParam[uid] = append(idx.nonParam[uid], ffc)
			}
		}
	}

	propagateEdge := func(uid, cid int, e goir.ParamCallEdge) bool {
		if len(idx.funcFields[cid]) == 0 {
			return false
		}
		edgeChanged := false
		for _, pf := range e.ForwardParams {
			if pf.ViaSliceElem || pf.CallerParam >= 64 || pf.CalleeParam >= 64 {
				continue
			}
			refs := idx.funcFields[cid][pf.CalleeParam]
			if len(refs) == 0 {
				continue
			}
			for _, ref := range refs {
				if _, hasSA := findStaticArgField(e.StaticArgs, pf.CalleeParam, ref.fieldIdxPlus1); hasSA {
					continue
				}
				var nextFP1 uint16
				if pf.CalleeFieldP1 == 0 && pf.FieldIdxPlus1 == 0 && ref.fieldIdxPlus1 != 0 {
					// Whole-struct pointer/value forwarding (`wrapper(p)` -> `p.Get()`).
					if !cr.paramFuncFieldSound(uid, pf.CallerParam, ref.fieldKey) {
						continue
					}
					nextFP1 = ref.fieldIdxPlus1
				} else if pf.CalleeFieldP1 == ref.fieldIdxPlus1 {
					if pf.FieldIdxPlus1 != 0 && !cr.paramFuncFieldSound(uid, pf.CallerParam, ref.fieldKey) {
						continue
					}
					nextFP1 = pf.FieldIdxPlus1
				} else {
					continue
				}
				prop := paramFieldFuncRef{
					fieldKey:      ref.fieldKey,
					sigKey:        ref.sigKey,
					fieldIdxPlus1: nextFP1,
					callArgs:      ref.callArgs,
				}
				if addRef(uid, pf.CallerParam, prop) {
					edgeChanged = true
				}
			}
		}
		return edgeChanged
	}

	for changed := true; changed; {
		changed = false
		for uid, rec := range reachFuncs {
			if !cr.funcSlots.enabled || a.effectiveSharedStd[rec.pkgPath] || rec.pkgPath == "runtime" {
				continue
			}
			for _, e := range rec.fs.ParamCallEdges {
				if cid, ok := funcID[e.Callee]; ok && propagateEdge(uid, cid, e) {
					changed = true
				}
			}
		}
	}

	for _, m := range idx.funcFields {
		for pIdx, refs := range m {
			slices.SortFunc(refs, func(x, y paramFieldFuncRef) int {
				return cmp.Or(
					cmp.Compare(x.fieldIdxPlus1, y.fieldIdxPlus1),
					cmp.Compare(x.fieldKey, y.fieldKey),
					cmp.Compare(x.sigKey, y.sigKey),
				)
			})
			m[pIdx] = refs
		}
	}
	return idx
}

func findStaticArgField(args []goir.ParamStaticArg, paramIdx uint8, fieldIdxPlus1 uint16) (goir.ParamStaticArg, bool) {
	for _, sa := range args {
		if sa.ParamIdx == paramIdx && sa.FieldIdxPlus1 == fieldIdxPlus1 {
			return sa, true
		}
	}
	return goir.ParamStaticArg{}, false
}

func findStructFieldForwardParam(fwds []goir.ParamForward, calleeParam uint8, fieldIdxPlus1 uint16) (goir.ParamForward, bool) {
	for _, pf := range fwds {
		if pf.CalleeParam != calleeParam || pf.ViaSliceElem {
			continue
		}
		if pf.CalleeFieldP1 == fieldIdxPlus1 {
			return pf, true
		}
		if fieldIdxPlus1 != 0 && pf.CalleeFieldP1 == 0 && pf.FieldIdxPlus1 == 0 {
			return pf, true
		}
	}
	return goir.ParamForward{}, false
}
