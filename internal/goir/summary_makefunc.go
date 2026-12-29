package goir

import (
	"go/token"
	"slices"
	"strings"
)

// ComputeSummary computes a fresh canonical *RawSummary directly from p's
// functions, types, globals, and existing Reach metadata (if any).
func ComputeSummary(p *Package) *RawSummary {
	if p == nil {
		return nil
	}
	var existingReach *ReachSummary
	var existingBoxed []IfaceImpl
	var existingBoxedNodes []BoxedTypeNode
	var existingFuncBoxed map[string][]IfaceImpl
	var existingFuncRoots map[string][]uint32
	hasFuncBoxed := false
	if prev := p.summary; prev != nil {
		existingReach = prev.Reach.Clone()
		existingBoxed = slices.Clone(prev.BoxedImpls)
		if len(prev.BoxedTypeNodes) > 0 {
			existingBoxedNodes = make([]BoxedTypeNode, len(prev.BoxedTypeNodes))
			for i, bn := range prev.BoxedTypeNodes {
				existingBoxedNodes[i] = bn.Clone()
			}
		}
		if prev.HasFuncBoxedImpls {
			hasFuncBoxed = true
			existingFuncBoxed = make(map[string][]IfaceImpl, len(prev.Funcs))
			existingFuncRoots = make(map[string][]uint32, len(prev.Funcs))
			for i := range prev.Funcs {
				if len(prev.Funcs[i].BoxedImpls) > 0 {
					existingFuncBoxed[prev.Funcs[i].Sym] = slices.Clone(prev.Funcs[i].BoxedImpls)
				}
				if len(prev.Funcs[i].BoxedTypeRoots) > 0 {
					existingFuncRoots[prev.Funcs[i].Sym] = slices.Clone(prev.Funcs[i].BoxedTypeRoots)
				}
			}
		}
	}
	if existingReach == nil {
		existingReach = &ReachSummary{InitPure: true}
	}

	raw := &RawSummary{
		PkgPath:           p.PkgPath(),
		Reach:             existingReach,
		Funcs:             make([]FuncSummary, 0, p.NumFuncs()),
		BoxedImpls:        existingBoxed,
		BoxedTypeNodes:    existingBoxedNodes,
		HasFuncBoxedImpls: hasFuncBoxed,
	}

	var funcBoxedFn func(sym string) []IfaceImpl
	var funcRootsFn func(sym string) []uint32
	if hasFuncBoxed {
		funcBoxedFn = func(sym string) []IfaceImpl { return existingFuncBoxed[sym] }
		funcRootsFn = func(sym string) []uint32 { return existingFuncRoots[sym] }
	}
	var imports []string
	if raw.Reach != nil {
		imports = raw.Reach.Imports
	}
	finalizeRawSummary(p, raw, defaultInlineCostLimit, imports, funcBoxedFn, funcRootsFn, nil)
	return raw
}

// classifyMakeFuncCalls inspects every direct call/defer/spawn targeting
// reflect.MakeFunc inside f and returns the bitmask for
// FuncSummary.MakeFuncInParamMask:
//   - If an OpCall("reflect.MakeFunc", typ, fn) receives typ directly from
//     realRType.In(constK) where realRType comes from a reflect API guaranteed
//     to return a genuine *reflect.rtype (Value.Type, TypeOf, or TypeFor[...])
//     and 0 <= constK < 63, bit constK is set.
//   - Any other MakeFunc call site (arbitrary reflect.Type, non-constant index,
//     index >= 63, OpDeferPush, or OpGoSpawn) sets MakeFuncGeneralBit.
func classifyMakeFuncCalls(f Func) uint64 {
	var mask uint64
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			switch v.Op() {
			case OpCall:
				if v.SymName() != "reflect.MakeFunc" {
					continue
				}
				if k, ok := resolveRealRTypeInParamIdx(v); ok {
					mask |= uint64(1) << uint(k)
				} else {
					mask |= MakeFuncGeneralBit
				}
			case OpDeferPush, OpGoSpawn:
				if v.SymName() == "reflect.MakeFunc" {
					mask |= MakeFuncGeneralBit
				}
			}
		}
	}
	return mask
}

// resolveRealRTypeInParamIdx checks whether arg 0 of OpCall("reflect.MakeFunc")
// is OpIfaceCall("In(int)(reflect.Type)", rtypeVal, ConstInt(k)) with 0 <= k < 63
// and rtypeVal produced directly by a reflect API guaranteed to return a real
// *reflect.rtype (ruling out user wrapper structs embedding reflect.Type and
// overriding In).
func resolveRealRTypeInParamIdx(callV Value) (int, bool) {
	if callV.NumArgs() < 1 {
		return 0, false
	}
	typV := unwrapSelect0(callV.Arg(0))
	if !typV.Valid() || typV.Op() != OpIfaceCall || typV.NumArgs() < 2 {
		return 0, false
	}
	slot, _ := ifaceCallSlotInfo(typV)
	if slot != "In(int)(reflect.Type)" && !strings.HasPrefix(slot, "In(int)(reflect.Type)#") {
		return 0, false
	}
	recvCall := unwrapSelect0(typV.Arg(0))
	if !recvCall.Valid() || recvCall.Op() != OpCall || !isGenuineReflectTypeCall(recvCall.SymName()) {
		return 0, false
	}
	idxV := unwrapSimpleCopy(typV.Arg(1))
	if !idxV.Valid() || idxV.Op() != OpConstInt {
		return 0, false
	}
	k := idxV.AuxInt()
	if k < 0 || k >= 63 {
		return 0, false
	}
	return int(k), true
}

func unwrapSelect0(v Value) Value {
	for v.Valid() {
		if v.Op() == OpSelectN && !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
			v = v.Arg(0)
			continue
		}
		if v.Op() == OpConvert && v.NumArgs() == 1 && v.Type().Kind() == TypeInterface && v.Arg(0).Type().Kind() == TypeInterface {
			v = v.Arg(0)
			continue
		}
		return v
	}
	return v
}

func isGenuineReflectTypeCall(sym string) bool {
	switch sym {
	case "(reflect.Value).Type", "(*reflect.Value).Type", "reflect.TypeOf":
		return true
	}
	return strings.HasPrefix(sym, "reflect.TypeFor[")
}

// exportedMethodNameForFunc extracts the method name of a defined concrete
// method symbol `(<recv>).<Name>` and reports whether it is exported.
func exportedMethodNameForFunc(sym string) (string, bool) {
	if !strings.HasPrefix(sym, "(") {
		return "", false
	}
	idx := strings.LastIndex(sym, ").")
	if idx <= 1 || idx+2 >= len(sym) {
		return "", false
	}
	mname := sym[idx+2:]
	if mname == "" || strings.ContainsAny(mname, "$./()") {
		return "", false
	}
	return mname, token.IsExported(mname)
}
