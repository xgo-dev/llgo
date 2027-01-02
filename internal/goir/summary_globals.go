package goir

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// isTrackableGlobalSym reports whether sym names a package-level Go global
// variable in any package (exported or unexported, excluding synthetic RTTI,
// C, runtime, method, and sub-slot symbols).
func isTrackableGlobalSym(sym string) bool {
	if sym == "" || strings.HasPrefix(sym, "(") ||
		strings.HasPrefix(sym, "rtti.") ||
		strings.HasPrefix(sym, "go:") ||
		strings.HasPrefix(sym, "C.") ||
		strings.HasPrefix(sym, "__llgo") {
		return false
	}
	dot := strings.LastIndexByte(sym, '.')
	if dot <= 0 || dot+1 >= len(sym) {
		return false
	}
	rest := sym[dot+1:]
	return !strings.ContainsAny(rest, "./()$[]*#")
}

func isDefinedPkgGlobal(pkgPath, sym string) bool {
	if pkgPath == "" || !strings.HasPrefix(sym, pkgPath+".") {
		return false
	}
	rest := sym[len(pkgPath)+1:]
	return rest != "" && !strings.ContainsAny(rest, "./()$[]*#")
}

// resolveLocalUnexportedIfaceGlobal reports the package-level interface-typed
// global symbol if v is directly loaded from a package-level interface
// variable (possibly converted or type-asserted).
func resolveLocalUnexportedIfaceGlobal(v Value) string {
	for v.Valid() {
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == TypeInterface && v.Arg(0).Type().Kind() == TypeInterface {
				v = v.Arg(0)
				continue
			}
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 && v.Arg(0).Op() == OpTypeAssert {
				v = v.Arg(0)
				continue
			}
		case OpTypeAssert:
			if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == TypeInterface {
				v = v.Arg(0)
				continue
			}
		case OpLoad:
			if v.NumArgs() >= 1 {
				addr := unwrapSimpleCopy(v.Arg(0))
				if addr.Valid() && addr.Op() == OpGlobalAddr {
					t := addr.Type()
					if t.Valid() && t.Kind() == TypePointer && t.Elem().Kind() == TypeInterface {
						if g := addr.SymName(); isTrackableGlobalSym(g) {
							return g
						}
					}
				}
			}
			return ""
		}
		return ""
	}
	return ""
}

func sortAndCompactGlobalFuncCalls(in []GlobalFuncCall) []GlobalFuncCall {
	if len(in) <= 1 {
		return in
	}
	cmpCall := func(a, b GlobalFuncCall) int {
		return cmp.Or(
			cmp.Compare(a.GlobalSym, b.GlobalSym),
			cmp.Compare(a.SigKey, b.SigKey),
			compareParamCallEdge(a.CallArgs, b.CallArgs),
		)
	}
	slices.SortFunc(in, cmpCall)
	return slices.CompactFunc(in, func(a, b GlobalFuncCall) bool { return cmpCall(a, b) == 0 })
}

func sortAndCompactGlobalIfaceCalls(in []GlobalIfaceCall) []GlobalIfaceCall {
	if len(in) <= 1 {
		return in
	}
	cmpCall := func(a, b GlobalIfaceCall) int {
		return cmp.Or(
			cmp.Compare(a.GlobalSym, b.GlobalSym),
			cmp.Compare(a.SlotKey, b.SlotKey),
		)
	}
	slices.SortFunc(in, cmpCall)
	return slices.CompactFunc(in, func(a, b GlobalIfaceCall) bool { return cmpCall(a, b) == 0 })
}

type globalTrackKind uint8

const (
	globalTrackNone globalTrackKind = iota
	globalTrackFunc
	globalTrackIface
	globalTrackFuncArray
	globalTrackFuncSlice
	globalTrackFuncStruct
)

func classifyGlobalElemType(et Type) globalTrackKind {
	if !et.Valid() {
		return globalTrackNone
	}
	switch et.Kind() {
	case TypeFunc:
		return globalTrackFunc
	case TypeInterface:
		return globalTrackIface
	case TypeArray:
		if et.Elem().Kind() == TypeFunc {
			return globalTrackFuncArray
		}
	case TypeSlice:
		if et.Elem().Kind() == TypeFunc {
			return globalTrackFuncSlice
		}
	case TypeStruct:
		if structHasFuncField(et) {
			return globalTrackFuncStruct
		}
	}
	return globalTrackNone
}

type defGlobalInfo struct {
	kind            globalTrackKind
	storeCount      int
	disqualified    bool
	staticTarget    string
	staticIfaceRecv string
	staticNil       bool
	hasFactory      bool
	factoryEdge     ParamCallEdge
	initStores      []FuncSlotStore
	glob            Global
	elemType        Type
}

// analyzePkgUnexportedGlobals extracts whole-program-ready metadata for
// package-level function, interface, func-slice/array, and func-field struct
// globals across p.
func analyzePkgUnexportedGlobals(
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

	internalBySym := make(map[string]Global)
	for gi := range p.NumGlobals() {
		g := p.Global(gi)
		if g.Internal && g.Sym != "" {
			internalBySym[g.Sym] = g
		}
	}

	usedInternalAddr := make(map[string]bool)
	for i := range p.NumFuncs() {
		f := p.FuncAt(i)
		if !f.Valid() || !f.IsDefined() {
			continue
		}
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				if v.Op() == OpGlobalAddr {
					if _, isInt := internalBySym[v.SymName()]; isInt {
						usedInternalAddr[v.SymName()] = true
					}
				}
			}
		}
	}

	defGlobals := make(map[string]*defGlobalInfo)
	for gi := range p.NumGlobals() {
		g := p.Global(gi)
		if g.Sym == "" || g.External || g.Weak || g.Internal || g.IsTLS() || g.IsGLS() || g.ElemCount != 0 {
			continue
		}
		if !isDefinedPkgGlobal(pkgPath, g.Sym) || asmRefs[g.Sym] || !p.validTypeID(g.TypeID) {
			continue
		}
		gt := p.Type(g.TypeID)
		kind := classifyGlobalElemType(gt)
		if kind == globalTrackNone {
			continue
		}
		defGlobals[g.Sym] = &defGlobalInfo{
			kind:     kind,
			glob:     g,
			elemType: gt,
		}
	}

	// Disqualify any defined global whose address is taken by another static
	// global initializer in p (e.g. `var alias = &purePool`).
	for gi := range p.NumGlobals() {
		g := p.Global(gi)
		for ri := range g.RelocsLen() {
			r := g.Reloc(ri)
			if r.Kind == GlobalRelocAddr && r.Sym != "" && r.Sym != g.Sym {
				if di := defGlobals[r.Sym]; di != nil {
					di.disqualified = true
				}
			}
		}
	}

	// Pass 1: inspect all OpGlobalAddr uses across every defined function in p.
	for i := range p.NumFuncs() {
		f := p.FuncAt(i)
		if !f.Valid() || !f.IsDefined() {
			continue
		}
		analyzeFuncGlobalAddrUses(p, raw, f, fsIdx, pkgPath, defGlobals)
	}

	emitCandidateImmutableGlobals(p, raw, defGlobals, internalBySym, usedInternalAddr)
	analyzeGlobalFuncCalls(p, raw, fnBySym, fsIdx, resolvedIndirect)
}

func analyzeFuncGlobalAddrUses(
	p *Package,
	raw *RawSummary,
	f Func,
	fsIdx map[string]int,
	pkgPath string,
	defGlobals map[string]*defGlobalInfo,
) {
	sym := f.Sym()
	idx, hasFS := fsIdx[sym]
	isInit := isPkgInitSym(pkgPath, sym)

	type gAddrInfo struct {
		sym      string
		kind     globalTrackKind
		elemType Type
	}
	gAddr := make(map[ssa.ValueID]gAddrInfo)
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			if v.Op() != OpGlobalAddr {
				continue
			}
			g := v.SymName()
			if !isTrackableGlobalSym(g) {
				continue
			}
			t := v.Type()
			var et Type
			if t.Valid() && t.Kind() == TypePointer {
				et = t.Elem()
			}
			gAddr[v.ID()] = gAddrInfo{
				sym:      g,
				kind:     classifyGlobalElemType(et),
				elemType: et,
			}
		}
	}
	if len(gAddr) == 0 {
		return
	}

	type elemPtrInfo struct {
		globalSym string
		slotKey   string
		isFuncFld bool
	}
	sliceVals := make(map[ssa.ValueID]string)
	slicePtrs := make(map[ssa.ValueID]string)
	elemPtrs := make(map[ssa.ValueID]elemPtrInfo)
	appendBack := make(map[ssa.ValueID]string)

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			switch v.Op() {
			case OpLoad:
				if v.NumArgs() >= 1 {
					if ga, ok := gAddr[v.ArgID(0)]; ok && ga.kind == globalTrackFuncSlice {
						sliceVals[v.ID()] = ga.sym
					}
				}
			case OpSliceSub:
				if v.NumArgs() >= 1 {
					if ga, ok := gAddr[v.ArgID(0)]; ok && ga.kind == globalTrackFuncArray {
						sliceVals[v.ID()] = ga.sym
					} else if gs, ok := sliceVals[v.ArgID(0)]; ok {
						sliceVals[v.ID()] = gs
					}
				}
			case OpConvert:
				if v.NumArgs() == 1 && v.Type().Kind() == TypeSlice {
					if gs, ok := sliceVals[v.ArgID(0)]; ok {
						sliceVals[v.ID()] = gs
					}
				}
			case OpSlicePtr:
				if v.NumArgs() >= 1 {
					if gs, ok := sliceVals[v.ArgID(0)]; ok {
						slicePtrs[v.ID()] = gs
					}
				}
			case OpIndexAddr, OpPtrAdd:
				if v.NumArgs() >= 1 {
					a0 := v.ArgID(0)
					if ga, ok := gAddr[a0]; ok && ga.kind == globalTrackFuncArray {
						elemPtrs[v.ID()] = elemPtrInfo{globalSym: ga.sym, slotKey: ga.sym, isFuncFld: true}
					} else if gs, ok := slicePtrs[a0]; ok {
						elemPtrs[v.ID()] = elemPtrInfo{globalSym: gs, slotKey: gs, isFuncFld: true}
					} else if ep, ok := elemPtrs[a0]; ok && ep.isFuncFld && ep.slotKey == ep.globalSym {
						elemPtrs[v.ID()] = ep
					}
				}
			case OpFieldAddr:
				if v.NumArgs() >= 1 && v.AuxInt() >= 0 && v.AuxInt() < 65534 {
					if ga, ok := gAddr[v.ArgID(0)]; ok && ga.kind == globalTrackFuncStruct {
						fi := int(v.AuxInt())
						if fi < ga.elemType.NumFields() && ga.elemType.FieldType(fi).Kind() == TypeFunc {
							elemPtrs[v.ID()] = elemPtrInfo{
								globalSym: ga.sym,
								slotKey:   ga.sym + "#" + strconv.Itoa(fi),
								isFuncFld: true,
							}
						} else {
							elemPtrs[v.ID()] = elemPtrInfo{globalSym: ga.sym}
						}
					}
				}
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				switch v.Op() {
				case OpPhi:
					if _, has := sliceVals[v.ID()]; !has && v.Type().Kind() == TypeSlice {
						for ai := range v.NumArgs() {
							if gs, ok := sliceVals[v.ArgID(ai)]; ok {
								sliceVals[v.ID()] = gs
								changed = true
								break
							}
						}
					}
				case OpSliceSub, OpConvert:
					if _, has := sliceVals[v.ID()]; !has && v.NumArgs() >= 1 && v.Type().Kind() == TypeSlice {
						if gs, ok := sliceVals[v.ArgID(0)]; ok {
							sliceVals[v.ID()] = gs
							changed = true
						}
					}
				case OpSlicePtr:
					if _, has := slicePtrs[v.ID()]; !has && v.NumArgs() >= 1 {
						if gs, ok := sliceVals[v.ArgID(0)]; ok {
							slicePtrs[v.ID()] = gs
							changed = true
						}
					}
				case OpIndexAddr, OpPtrAdd:
					if _, has := elemPtrs[v.ID()]; !has && v.NumArgs() >= 1 {
						if gs, ok := slicePtrs[v.ArgID(0)]; ok {
							elemPtrs[v.ID()] = elemPtrInfo{globalSym: gs, slotKey: gs, isFuncFld: true}
							changed = true
						}
					}
				}
			}
		}
	}
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			if v.Op() == OpSliceAppend && v.AuxInt() == 0 && v.NumArgs() >= 2 {
				if gs, ok := sliceVals[v.ArgID(0)]; ok {
					appendBack[v.ID()] = gs
				}
			} else if v.Op() == OpSelectN && !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
				if gs, ok := appendBack[v.ArgID(0)]; ok {
					appendBack[v.ID()] = gs
				}
			}
		}
	}

	var written map[string]struct{}
	var slotStores []FuncSlotStore
	var globalAddrEdges []GlobalAddrCallEdge
	markWritten := func(g string) {
		if written == nil {
			written = make(map[string]struct{})
		}
		written[g] = struct{}{}
	}

	appendStoredTo := make(map[ssa.ValueID]bool)
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			for ai := range v.NumArgs() {
				aid := v.ArgID(ai)
				if gs, ok := sliceVals[aid]; ok {
					switch v.Op() {
					case OpSliceLen, OpSliceCap, OpSlicePtr, OpSliceSub, OpConvert, OpPhi, OpCmpEQ, OpCmpNE, OpNilCheck:
					case OpSliceAppend:
						if ai == 0 && appendBack[v.ID()] == gs {
							continue
						}
						markWritten(gs)
					default:
						markWritten(gs)
					}
				}
				if gs, ok := slicePtrs[aid]; ok {
					switch v.Op() {
					case OpIndexAddr, OpPtrAdd, OpCmpEQ, OpCmpNE, OpNilCheck:
						if ai != 0 && (v.Op() == OpIndexAddr || v.Op() == OpPtrAdd) {
							markWritten(gs)
						}
					default:
						markWritten(gs)
					}
				}
				if ep, ok := elemPtrs[aid]; ok {
					switch v.Op() {
					case OpLoad:
						if ai != 0 {
							markWritten(ep.globalSym)
						}
					case OpIndexAddr, OpPtrAdd:
						if ai != 0 || !ep.isFuncFld || ep.slotKey != ep.globalSym {
							markWritten(ep.globalSym)
						}
					case OpCmpEQ, OpCmpNE, OpNilCheck:
					case OpStore:
						if ai != 0 || v.NumArgs() < 2 {
							markWritten(ep.globalSym)
							continue
						}
						if !ep.isFuncFld {
							continue
						}
						if st, okSt := buildFuncSlotStore(p, f, ep.slotKey, v.Arg(1), &raw.IfaceMethodSets); okSt {
							slotStores = append(slotStores, st)
						} else {
							markWritten(ep.slotKey)
						}
					default:
						if ep.isFuncFld && ep.slotKey != ep.globalSym {
							markWritten(ep.slotKey)
						} else {
							markWritten(ep.globalSym)
						}
					}
				}
				if gs, ok := appendBack[aid]; ok {
					switch v.Op() {
					case OpSelectN:
						if v.ArgID(0) == aid && (v.IsMemory() || v.AuxInt() == 0) {
							continue
						}
						markWritten(gs)
					case OpStore:
						if ai == 1 && v.NumArgs() >= 2 {
							if ga, okG := gAddr[v.ArgID(0)]; okG && ga.sym == gs {
								appendStoredTo[aid] = true
								continue
							}
						}
						markWritten(gs)
					default:
						markWritten(gs)
					}
				}
			}
		}
		for ci := range blk.NumControls() {
			cid := blk.Control(ci)
			if gs, ok := sliceVals[cid]; ok {
				markWritten(gs)
			}
			if gs, ok := slicePtrs[cid]; ok {
				markWritten(gs)
			}
			if ep, ok := elemPtrs[cid]; ok {
				markWritten(ep.globalSym)
			}
			if gs, ok := appendBack[cid]; ok {
				markWritten(gs)
			}
		}
	}

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			for ai := range v.NumArgs() {
				ga, ok := gAddr[v.ArgID(ai)]
				if !ok {
					continue
				}
				g := ga.sym
				if v.Op() == OpLoad && ai == 0 {
					continue
				}
				switch ga.kind {
				case globalTrackFuncArray:
					if (v.Op() == OpIndexAddr || v.Op() == OpPtrAdd || v.Op() == OpSliceSub) && ai == 0 {
						continue
					}
					if isInit && v.Op() == OpMemZero && ai == 0 {
						continue
					}
					markWritten(g)
				case globalTrackFuncSlice:
					if v.Op() == OpStore && ai == 0 && v.NumArgs() >= 2 {
						sv := v.Arg(1)
						if sv.Op() == OpConstNil || sv.Op() == OpConstZero {
							continue
						}
						if gs, okA := appendBack[sv.ID()]; okA && gs == g && appendStoredTo[sv.ID()] {
							appVal := sv
							if appVal.Op() == OpSelectN && appVal.NumArgs() == 1 {
								appVal = appVal.Arg(0)
							}
							allClosed := true
							for ei := 1; ei < appVal.NumArgs(); ei++ {
								ea := appVal.Arg(ei)
								if ea.IsMemory() {
									continue
								}
								if st, okSt := buildFuncSlotStore(p, f, g, ea, &raw.IfaceMethodSets); okSt {
									slotStores = append(slotStores, st)
								} else {
									allClosed = false
									break
								}
							}
							if allClosed {
								continue
							}
						} else if stores, okSl := extractFreshFuncSliceStores(p, f, g, sv, v.ID(), &raw.IfaceMethodSets); okSl {
							slotStores = append(slotStores, stores...)
							continue
						}
					}
					markWritten(g)
				case globalTrackFuncStruct:
					if v.Op() == OpFieldAddr && ai == 0 {
						continue
					}
					if isInit && v.Op() == OpMemZero && ai == 0 {
						continue
					}
					if v.Op() == OpCall && v.SymName() != "" && ai < 64 {
						globalAddrEdges = append(globalAddrEdges, GlobalAddrCallEdge{
							GlobalSym: g,
							Callee:    v.SymName(),
							ParamIdx:  uint8(ai),
						})
						continue
					}
					if v.Op() == OpCmpEQ || v.Op() == OpCmpNE || v.Op() == OpNilCheck {
						continue
					}
					markWritten(g)
				case globalTrackFunc:
					if isInit {
						if di := defGlobals[g]; di != nil && di.kind == globalTrackFunc {
							recordInitFuncGlobalStore(p, f, g, v, ai, di, &raw.IfaceMethodSets)
							continue
						}
					}
					if v.Op() == OpStore && ai == 0 && v.NumArgs() >= 2 {
						if st, okSt := buildFuncSlotStore(p, f, g, v.Arg(1), &raw.IfaceMethodSets); okSt {
							slotStores = append(slotStores, st)
							continue
						}
					}
					markWritten(g)
				default:
					if isInit {
						if di := defGlobals[g]; di != nil && di.kind == globalTrackIface {
							recordInitIfaceGlobalStore(p, v, ai, di)
							continue
						}
					}
					markWritten(g)
				}
			}
		}
		for ci := range blk.NumControls() {
			if ga, ok := gAddr[blk.Control(ci)]; ok {
				if isInit {
					if di := defGlobals[ga.sym]; di != nil {
						di.disqualified = true
						continue
					}
				}
				markWritten(ga.sym)
			}
		}
	}

	if hasFS {
		if isInit {
			for _, di := range defGlobals {
				if len(di.initStores) > 0 && !di.disqualified {
					slotStores = append(slotStores, di.initStores...)
					di.initStores = nil
				}
			}
		}
		if len(written) > 0 {
			raw.Funcs[idx].WrittenUnexportedGlobals = mergeSortedStrings(raw.Funcs[idx].WrittenUnexportedGlobals, sortedKeys(written))
		}
		if len(slotStores) > 0 {
			raw.Funcs[idx].FuncSlotStores = sortAndCompactFuncSlotStores(append(raw.Funcs[idx].FuncSlotStores, slotStores...))
		}
		if len(globalAddrEdges) > 0 {
			raw.Funcs[idx].GlobalAddrCallEdges = sortAndCompactGlobalAddrEdges(append(raw.Funcs[idx].GlobalAddrCallEdges, globalAddrEdges...))
		}
	}
}
