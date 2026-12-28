package goir

import (
	"go/token"
	"strings"
)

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
