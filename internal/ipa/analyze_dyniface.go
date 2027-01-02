package ipa

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// callGraphVisibleTypes returns the monotone transitive closure of all
// statically boxed Go types when no external plugin or direct typelinks scan
// can conjure unboxed compiled named types at runtime. Unlike ProgramFacts.visibleTypes
// (which stays nil under UsesDynamicIfaceMethod so RTTI emission stays open),
// this closure remains sound for bounding reflect.FuncOf / MakeFunc / dynamic
// interface method signatures on unboxed named Go types.
func (a *analyzeState) callGraphVisibleTypes() (map[string]bool, bool) {
	if !a.opts.PluginHostOpenWorld && !a.anyMissingReach && !a.actualDirectTypeLinks && len(a.reflectObtainableTypes) > 0 {
		return a.reflectObtainableTypes, true
	}
	if a.pf.closedTypeDomain && !a.pf.caps.UsesDirectTypeLinks && len(a.pf.visibleTypes) > 0 {
		return a.pf.visibleTypes, true
	}
	if !a.opts.PluginHostOpenWorld && !a.anyMissingReach && !a.actualDirectTypeLinks && len(a.reachableVisibleTypes) > 0 {
		return a.reachableVisibleTypes, true
	}
	return nil, false
}

// isIfaceSlotConstructible reports whether a single bare interface method slot
// (`Name(params)(results)` or `pkg.name(params)(results)`) has every parameter
// and result type constructible from visibleTypes via reflect.FuncOf.
// If any parameter or result references an unboxed package-qualified named Go
// type absent from visibleTypes, runtime dynamic method registration
// (rtReflectAddDynamicMethodOff / reflect.FuncOf) can never synthesize a
// matching abi.Method.Mtyp.
func isIfaceSlotConstructible(bareSlot string, visibleTypes map[string]bool) bool {
	parenIdx := strings.IndexByte(bareSlot, '(')
	if parenIdx <= 0 {
		return true
	}
	paramsStr, rest, ok := splitBalancedParen(bareSlot[parenIdx:])
	if !ok {
		return true
	}
	resStr, trailing, okR := splitBalancedParen(rest)
	if !okR || trailing != "" {
		return true
	}
	for _, item := range splitTopLevelCommas(paramsStr) {
		if !goirSlotTypeConstructible(item, visibleTypes) {
			return false
		}
	}
	for _, item := range splitTopLevelCommas(resStr) {
		if !goirSlotTypeConstructible(item, visibleTypes) {
			return false
		}
	}
	return true
}

// goirSlotTypeConstructible extends sigFragmentConstructible for type strings
// produced by goir.canonicalGoIRTypeName (where nested func types omit the
// leading "func" keyword and vectors use "vec[N]T").
func goirSlotTypeConstructible(frag string, visibleTypes map[string]bool) bool {
	frag = strings.TrimSpace(frag)
	if frag == "" || frag == "any" || frag == "error" || frag[0] == '@' {
		return true
	}
	if strings.HasPrefix(frag, "...") {
		return goirSlotTypeConstructible(frag[3:], visibleTypes)
	}
	if strings.HasPrefix(frag, "*") {
		return goirSlotTypeConstructible(frag[1:], visibleTypes)
	}
	if strings.HasPrefix(frag, "[]") {
		return goirSlotTypeConstructible(frag[2:], visibleTypes)
	}
	if frag[0] == '[' {
		if closeIdx := strings.IndexByte(frag, ']'); closeIdx > 0 {
			return goirSlotTypeConstructible(frag[closeIdx+1:], visibleTypes)
		}
		return true
	}
	if strings.HasPrefix(frag, "<-chan ") {
		return goirSlotTypeConstructible(frag[len("<-chan "):], visibleTypes)
	}
	if strings.HasPrefix(frag, "chan<- ") {
		return goirSlotTypeConstructible(frag[len("chan<- "):], visibleTypes)
	}
	if strings.HasPrefix(frag, "chan ") {
		return goirSlotTypeConstructible(frag[len("chan "):], visibleTypes)
	}
	if strings.HasPrefix(frag, "map[") {
		keyFrag, valFrag, ok := splitBalancedBracket(frag[len("map"):])
		if !ok {
			return true
		}
		return goirSlotTypeConstructible(keyFrag, visibleTypes) && goirSlotTypeConstructible(valFrag, visibleTypes)
	}
	if frag[0] == '(' {
		paramsStr, rest, ok := splitBalancedParen(frag)
		if !ok {
			return true
		}
		resStr, trailing, okR := splitBalancedParen(rest)
		if !okR || trailing != "" {
			return true
		}
		for _, item := range splitTopLevelCommas(paramsStr) {
			if !goirSlotTypeConstructible(item, visibleTypes) {
				return false
			}
		}
		for _, item := range splitTopLevelCommas(resStr) {
			if !goirSlotTypeConstructible(item, visibleTypes) {
				return false
			}
		}
		return true
	}
	if strings.HasPrefix(frag, "struct{") || strings.HasPrefix(frag, "interface{") ||
		strings.HasPrefix(frag, "vec[") || strings.HasPrefix(frag, "vec<") ||
		strings.HasPrefix(frag, "cfunc(") || strings.HasPrefix(frag, "func(") {
		return sigFragmentConstructible(frag, visibleTypes)
	}
	if goir.IsBasicTypeKey(frag) || !strings.ContainsRune(frag, '.') {
		return true
	}
	return sigFragmentConstructible(frag, visibleTypes)
}

// isIfaceMethodSetConstructible reports whether a runtime-synthesized type
// could satisfy every required method of interface slot sl using reflect.FuncOf
// over visibleTypes. Returning false proves that no dynamic interface method
// registration can implement sl (so sl is sealed to statically boxed types).
func isIfaceMethodSetConstructible(sl string, reqSlots []string, visibleTypes map[string]bool) bool {
	if len(reqSlots) > 1 {
		for _, req := range reqSlots {
			if !isIfaceSlotConstructible(req, visibleTypes) {
				return false
			}
		}
		return true
	}
	return isIfaceSlotConstructible(bareSlotKeyOf(sl), visibleTypes)
}

// computeSealedIfaceSlots computes per-slot closure status under
// UsesDynamicIfaceMethod (without PluginHostOpenWorld or missing Reach):
// true means the slot cannot be implemented by any runtime-synthesized type.
func (a *analyzeState) computeSealedIfaceSlots(calledSlots []string) []bool {
	closed := make([]bool, len(calledSlots))
	if !a.isOpenIfaceWorld() {
		for i := range closed {
			closed[i] = true
		}
		return closed
	}
	if a.opts.PluginHostOpenWorld || a.anyMissingReach {
		return closed
	}
	visTypes, hasVis := a.callGraphVisibleTypes()
	if !hasVis {
		return closed
	}
	for i, sl := range calledSlots {
		if !isIfaceMethodSetConstructible(sl, a.ifaceMethodSets[sl], visTypes) {
			closed[i] = true
			if a.sealedIfaceSlots == nil {
				a.sealedIfaceSlots = make(map[string]bool)
			}
			a.sealedIfaceSlots[sl] = true
		}
	}
	return closed
}

func (cr *callResolution) visitIfaceSlotForRecv(
	ref paramIfaceSlotRef,
	concreteRecv string,
	visit func(kind ifaceTargetKind, id int, label, traceKey string) bool,
) {
	a := cr.a
	bare := bareSlotKeyOf(ref.slotKey)
	rmap := a.liveRecvSlots[concreteRecv]
	if rmap == nil {
		// Concrete types with zero methods (e.g. int, string, bool, plain data
		// structs) are recorded in boxedConcrete when boxed into `any`, and can
		// never satisfy a non-empty interface type assertion (`v.(fmt.Stringer)`).
		if ref.viaTypeAssert && (cr.paramMeta.boxedConcrete[concreteRecv] || cr.paramMeta.boxedConcrete[canonicalRecvToBoxedKey(concreteRecv)]) {
			return
		}
		visit(ifaceTargetUnknown, -1, "iface-unknown-recv:"+concreteRecv, "")
		return
	}
	if reqSlots := a.ifaceMethodSets[ref.slotKey]; len(reqSlots) > 1 {
		for _, req := range reqSlots {
			if _, ok := rmap[req]; !ok {
				if ref.viaTypeAssert {
					return
				}
				visit(ifaceTargetUnknown, -1, "iface-missing-req:"+concreteRecv+"."+req, "")
				return
			}
		}
	}
	tgt, ok := rmap[bare]
	if !ok {
		if ref.viaTypeAssert {
			return
		}
		visit(ifaceTargetUnknown, -1, "iface-missing-method:"+concreteRecv+"."+bare, "")
		return
	}
	if tgt.method != "" {
		tid, okT := cr.funcID[tgt.method]
		if !okT {
			visit(ifaceTargetUnknown, -1, "iface-unindexed:"+tgt.method, "")
			return
		}
		kind := ifaceTargetFunc
		if strings.HasPrefix(concreteRecv, "*") && isValueRecvMethodSym(tgt.method) {
			kind = ifaceTargetFuncWrap
		}
		visit(kind, tid, "iface-cb:"+tgt.method, "fn:"+tgt.method)
		return
	}
	if tgt.embeddedSlot != "" {
		esi, okS := cr.slotID[tgt.embeddedSlot]
		if !okS {
			visit(ifaceTargetUnknown, -1, "iface-unindexed-emb:"+tgt.embeddedSlot, "")
			return
		}
		visit(ifaceTargetSlot, esi, "iface-emb:"+tgt.embeddedSlot, "slot:"+tgt.embeddedSlot)
		return
	}
	visit(ifaceTargetUnknown, -1, "iface-empty-target:"+concreteRecv, "")
}
