package callgraph

import "github.com/xgo-dev/llvm"

// parameterInputs connects a direct call's argument use to the matching formal.
// A declaration in one module and a definition in another share the node's In edges.
func (g *Graph) parameterInputs(functions []llvm.Value) (map[llvm.Use][]llvm.Value, []llvm.Value) {
	inputs := make(map[llvm.Use][]llvm.Value)
	var unknown []llvm.Value
	for _, fn := range functions {
		if fn.IsDeclaration() {
			continue
		}
		calls := g.Nodes[fn].In
		linkage := fn.Linkage()
		closed := len(calls) != 0 && (linkage == llvm.InternalLinkage || linkage == llvm.PrivateLinkage)
		if closed {
			// Each direct call accounts for exactly one callee use. Passing
			// @fn to register(@fn) adds another use and leaves its callers open.
			n := 0
			for u := fn.FirstUse(); !u.IsNil(); u = u.NextUse() {
				n++
			}
			closed = n == len(calls)
		}
		for i, param := range fn.Params() {
			if param.Type().TypeKind() != llvm.PointerTypeKind || param.FirstUse().IsNil() {
				continue
			}
			hasUnknown := !closed
			for _, call := range calls {
				if i >= call.Site.ArgOperandsCount() {
					hasUnknown = true
					continue
				}
				u := call.Site.OperandUse(i)
				actual := u.UsedValue()
				if actual.Type().TypeKind() != llvm.PointerTypeKind || (actual.IsConstant() && g.Nodes[actual] == nil) {
					// For example, ptr null has no use list in LLVM 22.
					hasUnknown = true
					continue
				}
				inputs[u] = append(inputs[u], param)
			}
			if hasUnknown {
				unknown = append(unknown, param)
			}
		}
	}
	return inputs, unknown
}
