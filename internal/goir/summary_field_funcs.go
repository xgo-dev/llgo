package goir

import (
	"go/token"
	"slices"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// analyzePkgStructFieldFuncs extracts whole-program-ready provenance for:
//  1. Struct-typed function fields (static initializers in StructFuncFields,
//     closed per-function FuncSlotStores, soundness open markers in
//     OpenStructFuncFields, and OpCallIndirect reads in FieldFuncCalls).
//  2. Local non-escaping func slices/arrays ([N]func / []func literals) whose
//     loaded elements are called directly inside the same function.
func analyzePkgStructFieldFuncs(
	p *Package,
	raw *RawSummary,
	fnBySym map[string]Func,
	fsIdx map[string]int,
	resolvedIndirect map[string]map[ssa.ValueID]bool,
) {
	pkgPath := p.PkgPath()
	if pkgPath == "" {
		return
	}

	asmRefs := make(map[string]bool)
	if raw.Reach != nil {
		for _, sym := range raw.Reach.AsmRefs {
			asmRefs[sym] = true
		}
	}

	containsMemo := make(map[TypeID]bool)
	activeMemo := make(map[TypeID]bool)
	hasFuncFld := func(t Type) bool {
		return typeContainsFuncField(t, containsMemo, activeMemo)
	}

	fieldExported := make(map[string]bool)
	fieldInitSyms := make(map[string]map[string]struct{})
	pkgOpenFields := make(map[string]struct{})

	registerTypeFields := func(st Type) {
		if !st.Valid() || st.Kind() != TypeStruct {
			return
		}
		for fi := range st.NumFields() {
			if fk := structFuncFieldKey(st, fi); fk != "" {
				fieldExported[fk] = token.IsExported(st.Field(fi).Name)
			}
		}
	}

	var collectContainedFields func(t Type, dst map[string]struct{}, seen map[TypeID]bool)
	collectContainedFields = func(t Type, dst map[string]struct{}, seen map[TypeID]bool) {
		if !t.Valid() || seen[t.ID()] || !hasFuncFld(t) {
			return
		}
		seen[t.ID()] = true
		switch t.Kind() {
		case TypeArray:
			collectContainedFields(t.Elem(), dst, seen)
		case TypeStruct:
			for fi := range t.NumFields() {
				f := t.Field(fi)
				if f.Name == "" || f.Name == "_" {
					continue
				}
				ft := t.FieldType(fi)
				if ft.Kind() == TypeFunc {
					if fk := structFuncFieldKey(t, fi); fk != "" {
						fieldExported[fk] = token.IsExported(f.Name)
						dst[fk] = struct{}{}
					}
				} else {
					collectContainedFields(ft, dst, seen)
				}
			}
		}
	}

	// Walk all static globals (including Internal backing arrays/structs) to
	// record static func-field initializers into StructFuncFields.
	ws := p.AddrSize()
	var walkStatic func(g Global, baseOff int64, t Type)
	walkStatic = func(g Global, baseOff int64, t Type) {
		if !t.Valid() || !hasFuncFld(t) {
			return
		}
		switch t.Kind() {
		case TypeArray:
			et := t.Elem()
			esz := et.Size()
			for ei := int64(0); ei < t.ArrayLen(); ei++ {
				walkStatic(g, baseOff+ei*esz, et)
			}
		case TypeStruct:
			for fi := range t.NumFields() {
				f := t.Field(fi)
				if f.Name == "" || f.Name == "_" {
					continue
				}
				ft := t.FieldType(fi)
				foff := baseOff + f.Offset
				if ft.Kind() == TypeFunc {
					fk := structFuncFieldKey(t, fi)
					if fk == "" {
						continue
					}
					fieldExported[fk] = token.IsExported(f.Name)
					if !allDataZero(g, foff, foff+ws) {
						pkgOpenFields[fk] = struct{}{}
						continue
					}
					var match *GlobalReloc
					bad := false
					for ri := range g.RelocsLen() {
						r := g.Reloc(ri)
						if r.Offset+ws <= foff || r.Offset >= foff+ws {
							continue
						}
						if match == nil && r.Offset == foff && r.Addend == 0 && r.Kind == GlobalRelocFuncVal && r.Sym != "" {
							rc := r
							match = &rc
						} else {
							bad = true
							break
						}
					}
					if bad {
						pkgOpenFields[fk] = struct{}{}
					} else if match != nil {
						if fieldInitSyms[fk] == nil {
							fieldInitSyms[fk] = make(map[string]struct{})
						}
						fieldInitSyms[fk][match.Sym] = struct{}{}
					}
				} else if hasFuncFld(ft) {
					walkStatic(g, foff, ft)
				}
			}
		}
	}

	for gi := range p.NumGlobals() {
		g := p.Global(gi)
		if g.External || g.IsTLS() || g.IsGLS() || !p.validTypeID(g.TypeID) {
			continue
		}
		gt := p.Type(g.TypeID)
		if !hasFuncFld(gt) {
			continue
		}
		if asmRefs[g.Sym] {
			collectContainedFields(gt, pkgOpenFields, make(map[TypeID]bool))
			continue
		}
		if g.ElemCount > 0 {
			esz := gt.Size()
			for ei := int64(0); ei < g.ElemCount; ei++ {
				walkStatic(g, ei*esz, gt)
			}
		} else {
			walkStatic(g, 0, gt)
		}
	}

	// Mark func fields referenced by IsDecl Go funcs (assembly / external bodies) open.
	for i := range raw.Funcs {
		fs := &raw.Funcs[i]
		if !fs.IsDecl {
			continue
		}
		f := p.Func(fs.Sym)
		if !f.Valid() {
			continue
		}
		sig := f.Sig()
		var open map[string]struct{}
		markType := func(t Type) {
			if !t.Valid() {
				return
			}
			if t.Kind() == TypePointer {
				t = t.Elem()
			}
			if hasFuncFld(t) {
				if open == nil {
					open = make(map[string]struct{})
				}
				collectContainedFields(t, open, make(map[TypeID]bool))
			}
		}
		for pi := range sig.NumParams() {
			markType(sig.Param(pi))
		}
		for ri := range sig.NumResults() {
			markType(sig.Result(ri))
		}
		if len(open) > 0 {
			fs.OpenStructFuncFields = mergeSortedStrings(fs.OpenStructFuncFields, sortedKeys(open))
		}
	}

	// Per-function struct func-field stores, escape/open checks, calls, and
	// local non-escaping func slice/array call resolution.
	for sym, f := range fnBySym {
		idx, ok := fsIdx[sym]
		if !ok {
			continue
		}

		envPtrs := make(map[ssa.ValueID]bool)
		fieldPtrs := make(map[ssa.ValueID]string)
		wholeMutParam := make(map[int]bool)

		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				if v.Op() == OpClosureEnv {
					envPtrs[v.ID()] = true
				}
			}
		}
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				if v.Op() != OpFieldAddr || v.NumArgs() < 1 || v.AuxInt() < 0 {
					continue
				}
				base := v.Arg(0)
				if envPtrs[base.ID()] {
					continue
				}
				bt := base.Type()
				if !bt.Valid() || bt.Kind() != TypePointer || bt.Elem().Kind() != TypeStruct {
					continue
				}
				st := bt.Elem()
				fi := int(v.AuxInt())
				if fk := structFuncFieldKey(st, fi); fk != "" {
					registerTypeFields(st)
					fieldPtrs[v.ID()] = fk
				}
			}
		}

		var open map[string]struct{}
		var slotStores []FuncSlotStore
		markOpen := func(fk string) {
			if open == nil {
				open = make(map[string]struct{})
			}
			open[fk] = struct{}{}
		}
		markTypeOpen := func(t Type) {
			if !t.Valid() || !hasFuncFld(t) {
				return
			}
			if open == nil {
				open = make(map[string]struct{})
			}
			collectContainedFields(t, open, make(map[TypeID]bool))
		}
		// Record a non-tainting field write marker for whole-struct overwrites
		// (e.g. *dst = *src or *dst = Zero) on non-local pointers so IPA's
		// funcWritesStructField accurately disqualifies global struct slots
		// passed to functions that overwrite the entire struct.
		recordWholeStructWrite := func(dst Value) {
			if !dst.Valid() || isFreshLocalAllocPtr(dst) {
				return
			}
			dt := dst.Type()
			if !dt.Valid() || dt.Kind() != TypePointer || !hasFuncFld(dt.Elem()) {
				return
			}
			flds := make(map[string]struct{})
			collectContainedFields(dt.Elem(), flds, make(map[TypeID]bool))
			for fk := range flds {
				slotStores = append(slotStores, FuncSlotStore{SlotKey: fk, Kind: FuncStoreStatic})
			}
		}

		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				switch v.Op() {
				case OpConvert:
					if v.NumArgs() == 1 {
						srcT := v.Arg(0).Type()
						dstT := v.Type()
						if srcT.Valid() && dstT.Valid() && !srcT.Identical(dstT) {
							if srcT.Kind() == TypePointer && hasFuncFld(srcT.Elem()) {
								markTypeOpen(srcT.Elem())
							}
							if dstT.Kind() == TypePointer && hasFuncFld(dstT.Elem()) {
								markTypeOpen(dstT.Elem())
							}
							if hasFuncFld(dstT) {
								markTypeOpen(dstT)
							}
						}
					}
				case OpMemCopy:
					if v.NumArgs() >= 2 {
						dst := v.Arg(0)
						dstT := dst.Type()
						srcT := v.Arg(1).Type()
						if dstT.Valid() && dstT.Kind() == TypePointer && hasFuncFld(dstT.Elem()) {
							if dst.Op() == OpParam {
								wholeMutParam[int(dst.AuxInt())] = true
							}
							if !srcT.Valid() || !srcT.Identical(dstT) {
								markTypeOpen(dstT.Elem())
							} else {
								recordWholeStructWrite(dst)
							}
						}
					}
				case OpMemZero:
					if v.NumArgs() >= 1 {
						dst := v.Arg(0)
						if dst.Op() == OpParam {
							wholeMutParam[int(dst.AuxInt())] = true
						}
						recordWholeStructWrite(dst)
					}
				case OpStore:
					if v.NumArgs() >= 2 {
						dst := v.Arg(0)
						if dst.Op() == OpParam {
							wholeMutParam[int(dst.AuxInt())] = true
						}
						if _, isFldPtr := fieldPtrs[dst.ID()]; !isFldPtr {
							recordWholeStructWrite(dst)
						}
					}
				case OpForeignCall:
					for ai := range v.NumArgs() {
						at := v.Arg(ai).Type()
						if at.Valid() && at.Kind() == TypePointer {
							markTypeOpen(at.Elem())
						}
					}
					rt := v.Type()
					if rt.IsTuple() {
						for ti := range rt.NumTupleElems() {
							et := rt.TupleElem(ti)
							if et.Kind() == TypePointer {
								markTypeOpen(et.Elem())
							} else {
								markTypeOpen(et)
							}
						}
					} else if rt.Kind() == TypePointer {
						markTypeOpen(rt.Elem())
					} else {
						markTypeOpen(rt)
					}
				case OpCall:
					if name := v.SymName(); name != "" {
						if callee := p.Func(name); callee.Valid() && callee.Sig().IsNativeFunc() {
							for ai := range v.NumArgs() {
								at := v.Arg(ai).Type()
								if at.Valid() && at.Kind() == TypePointer {
									markTypeOpen(at.Elem())
								}
							}
						}
					}
				}

				for ai := range v.NumArgs() {
					fk, okF := fieldPtrs[v.ArgID(ai)]
					if !okF {
						continue
					}
					switch v.Op() {
					case OpLoad:
						if ai != 0 {
							markOpen(fk)
						}
					case OpCmpEQ, OpCmpNE, OpNilCheck:
					case OpStore:
						if ai != 0 || v.NumArgs() < 2 {
							markOpen(fk)
							continue
						}
						if st, okSt := buildFuncSlotStore(p, f, fk, v.Arg(1), &raw.IfaceMethodSets); okSt {
							slotStores = append(slotStores, st)
						} else {
							markOpen(fk)
						}
					default:
						markOpen(fk)
					}
				}
			}
			for ci := range blk.NumControls() {
				if fk, okF := fieldPtrs[blk.Control(ci)]; okF {
					markOpen(fk)
				}
			}
		}

		var fieldCalls []FieldFuncCall
		if !rtcontract.IsNonSuspendingRuntimeIndirect(pkgPath, sym) {
			for bi := range f.NumBlocks() {
				blk := f.BlockAt(bi)
				for vi := range blk.NumValues() {
					v := f.Value(blk.ValueID(vi))
					if v.Op() != OpCallIndirect || v.HasFlag(FlagDirectCall) || v.NumArgs() == 0 {
						continue
					}
					if resolvedIndirect[sym][v.ID()] {
						continue
					}
					sk := CanonicalFuncSigKey(v.Arg(0).Type())
					if sk == "" {
						continue
					}
					cv := v.Arg(0)
					for cv.Valid() && cv.Op() == OpConvert && cv.NumArgs() == 1 && cv.Type().Kind() == TypeFunc && cv.Arg(0).Type().Kind() == TypeFunc {
						cv = cv.Arg(0)
					}
					var fk string
					var pIdx uint8
					var fIdxP1 uint16
					switch cv.Op() {
					case OpLoad:
						if cv.NumArgs() >= 1 {
							addr := cv.Arg(0)
							if fKey, okF := fieldPtrs[addr.ID()]; okF {
								fk = fKey
								base := addr.Arg(0)
								if base.Op() == OpParam {
									pi := int(base.AuxInt())
									fi := int(addr.AuxInt())
									if pi >= 0 && pi < 64 && fi >= 0 && fi < 65534 && !wholeMutParam[pi] {
										pIdx = uint8(pi)
										fIdxP1 = uint16(fi + 1)
									}
								}
							}
						}
					case OpSelectN:
						if !cv.IsMemory() && cv.NumArgs() == 1 && cv.AuxInt() >= 0 && cv.AuxInt() < 65534 {
							base := cv.Arg(0)
							if base.Type().Valid() && base.Type().Kind() == TypeStruct {
								fi := int(cv.AuxInt())
								if fKey := structFuncFieldKey(base.Type(), fi); fKey != "" {
									registerTypeFields(base.Type())
									fk = fKey
									if base.Op() == OpParam {
										pi := int(base.AuxInt())
										if pi >= 0 && pi < 64 {
											pIdx = uint8(pi)
											fIdxP1 = uint16(fi + 1)
										}
									}
								}
							}
						}
					}
					if fk == "" {
						continue
					}
					if resolvedIndirect[sym] == nil {
						resolvedIndirect[sym] = make(map[ssa.ValueID]bool)
					}
					resolvedIndirect[sym][v.ID()] = true
					fieldCalls = append(fieldCalls, FieldFuncCall{
						FieldKey:      fk,
						SigKey:        sk,
						ParamIdx:      pIdx,
						FieldIdxPlus1: fIdxP1,
						CallArgs:      buildIndirectCallArgsEdge(p, f, v, sk, &raw.IfaceMethodSets),
					})
				}
			}
			resolveLocalFuncContainers(p, f, &raw.Funcs[idx], resolvedIndirect, &raw.IfaceMethodSets)
		}

		if len(slotStores) > 0 {
			raw.Funcs[idx].FuncSlotStores = sortAndCompactFuncSlotStores(append(raw.Funcs[idx].FuncSlotStores, slotStores...))
		}
		if len(open) > 0 {
			raw.Funcs[idx].OpenStructFuncFields = mergeSortedStrings(raw.Funcs[idx].OpenStructFuncFields, sortedKeys(open))
		}
		if len(fieldCalls) > 0 {
			raw.Funcs[idx].FieldFuncCalls = sortAndCompactFieldFuncCalls(fieldCalls)
		}
	}

	if len(pkgOpenFields) > 0 {
		openList := sortedKeys(pkgOpenFields)
		targetIdx := -1
		for i := range raw.Funcs {
			if isPkgInitSym(pkgPath, raw.Funcs[i].Sym) && !isPureInitHelperSym(pkgPath, raw.Funcs[i].Sym) {
				targetIdx = i
				break
			}
		}
		if targetIdx < 0 && len(raw.Funcs) > 0 {
			targetIdx = 0
		}
		if targetIdx >= 0 {
			raw.Funcs[targetIdx].OpenStructFuncFields = mergeSortedStrings(raw.Funcs[targetIdx].OpenStructFuncFields, openList)
		}
	}
	if len(fieldExported) > 0 {
		keys := make([]string, 0, len(fieldExported))
		for k := range fieldExported {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		metas := make([]StructFuncFieldMeta, 0, len(keys))
		for _, k := range keys {
			metas = append(metas, StructFuncFieldMeta{
				FieldKey: k,
				Exported: fieldExported[k],
				InitSyms: sortedKeys(fieldInitSyms[k]),
			})
		}
		raw.StructFuncFields = metas
	}
}
