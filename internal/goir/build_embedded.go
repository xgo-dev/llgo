package goir

// ptrAccessFlags returns ValueFlags (specifically FlagVolatile) for a memory
// load or store through ptr.
//
// Accesses are marked volatile when:
//  1. ptr traces back to a package-level global variable annotated with
//     //llgo:volatile, OR
//  2. the enclosing function is annotated with //llgo:volatile and ptr does
//     not directly address a compiler-managed local stack slot.
func (fl *funcLowerer) ptrAccessFlags(ptr int) ValueFlags {
	if fl.isVolatileGlobalPtr(ptr) {
		return FlagVolatile
	}
	if fl.policy&PolicyVolatile != 0 && !fl.isLocalSlotPtr(ptr) {
		return FlagVolatile
	}
	return 0
}

func (fl *funcLowerer) isLocalSlotPtr(ptr int) bool {
	seen := 0
	cur := ptr
	for cur > 0 && cur < len(fl.vals) && seen < 16 {
		seen++
		v := fl.vals[cur]
		if v == nil {
			return false
		}
		if v.slotID >= 0 {
			return true
		}
		switch v.op {
		case OpSelectN:
			if len(v.args) == 1 && v.auxInt == 0 {
				parent := fl.vals[v.args[0]]
				if parent != nil && parent.op == OpAlloc && parent.slotID >= 0 {
					return true
				}
			}
			return false
		case OpFieldAddr, OpIndexAddr:
			if len(v.args) > 0 {
				cur = v.args[0]
				continue
			}
			return false
		default:
			return false
		}
	}
	return false
}

func (fl *funcLowerer) isVolatileGlobalPtr(ptr int) bool {
	if len(fl.b.volatileSyms) == 0 {
		return false
	}
	seen := 0
	cur := ptr
	for cur > 0 && cur < len(fl.vals) && seen < 16 {
		seen++
		v := fl.vals[cur]
		if v == nil {
			return false
		}
		switch v.op {
		case OpGlobalAddr:
			if fl.b.pkg.validSymID(v.auxSym) {
				return fl.b.volatileSyms[fl.b.pkg.Symbol(v.auxSym)]
			}
			return false
		case OpFieldAddr, OpIndexAddr, OpPtrAdd, OpConvert:
			if len(v.args) > 0 {
				cur = v.args[0]
				continue
			}
			return false
		default:
			return false
		}
	}
	return false
}
