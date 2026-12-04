// Derived from llvmorg-22.1.8, llvm/lib/Transforms/IPO/Attributor.cpp.
// SPDX-License-Identifier: Apache-2.0 WITH LLVM-exception

package callgraph

import "github.com/xgo-dev/llvm"

func checkForAllUses(
	v llvm.Value,
	pred func(use llvm.Use, follow *bool) bool,
	exactStoreCopies func(store llvm.Value) ([]llvm.Value, bool),
) bool {
	// LLVM 22 ConstantData has no use list (e.g. ptr null). Globals and
	// empty aggregate constants can also have zero operands but do have uses.
	if v.IsConstant() && v.IsAGlobalValue().IsNil() && v.OperandsCount() == 0 &&
		v.IsAConstantArray().IsNil() && v.IsAConstantStruct().IsNil() && v.IsAConstantVector().IsNil() {
		return false
	}

	var worklist []llvm.Use
	visited := make(map[llvm.Use]bool)
	addUsers := func(value llvm.Value) {
		for u := value.FirstUse(); !u.IsNil(); u = u.NextUse() {
			worklist = append(worklist, u)
		}
	}

	addUsers(v)
	for len(worklist) != 0 {
		last := len(worklist) - 1
		u := worklist[last]
		worklist = worklist[:last]
		user := u.User()
		if !user.IsAPHINode().IsNil() || user.IsAInstruction().IsNil() {
			if visited[u] {
				continue
			}
			visited[u] = true
		}

		// In "store ptr %fn, ptr %slot", only the %fn use can yield copies.
		if exactStoreCopies != nil && !user.IsAStoreInst().IsNil() && u == user.OperandUse(0) {
			if visited[u] {
				continue
			}
			visited[u] = true
			copies, ok := exactStoreCopies(user)
			if ok {
				for _, value := range copies {
					addUsers(value)
				}
				continue
			}
		}

		var follow bool
		if !pred(u, &follow) {
			return false
		}
		if follow {
			addUsers(user)
		}
	}
	return true
}
