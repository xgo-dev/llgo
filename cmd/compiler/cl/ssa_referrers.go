package cl

import "github.com/xgo-dev/llgo/ssa"

// nonDebugReferrers returns the executable users of v. DebugRef is an SSA
// pseudo-instruction and must not change lowering decisions based on use count.
func nonDebugReferrers(v ssa.Value) (refs []ssa.Instruction, available bool) {
	all := v.Referrers()
	if all == nil {
		return nil, false
	}
	for _, ref := range *all {
		if _, ok := ref.(*ssa.DebugRef); !ok {
			refs = append(refs, ref)
		}
	}
	return refs, true
}

// singleNonDebugReferrer returns the sole executable user without allocating.
// Missing referrer information and any other use count return nil.
func singleNonDebugReferrer(v ssa.Value) ssa.Instruction {
	first, count := nonDebugUseCount(v)
	if count == 1 {
		return first
	}
	return nil
}

// nonDebugUseCount distinguishes zero, one and multiple uses without building
// a referrer slice. A negative count denotes missing referrer information.
func nonDebugUseCount(v ssa.Value) (ssa.Instruction, int) {
	all := v.Referrers()
	if all == nil {
		return nil, -1
	}
	var first ssa.Instruction
	for _, ref := range *all {
		if _, debug := ref.(*ssa.DebugRef); debug {
			continue
		}
		if first != nil {
			return first, 2
		}
		first = ref
	}
	if first != nil {
		return first, 1
	}
	return nil, 0
}
