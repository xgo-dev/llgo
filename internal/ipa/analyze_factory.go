package ipa

import (
	"slices"
	"strings"
)

// normalizeReceiverType strips whitespace and optional outer parentheses from a
// concrete FactoryReturnType (e.g. "(*demo.Impl)" -> "*demo.Impl").
func normalizeReceiverType(receiverType string) string {
	typ := strings.TrimSpace(receiverType)
	if strings.HasPrefix(typ, "(") && strings.HasSuffix(typ, ")") && len(typ) > 2 {
		typ = typ[1 : len(typ)-1]
	}
	return typ
}

// parseMethodReceiver extracts the receiver type key and whether it is a
// pointer receiver from a concrete Go/LLGo method symbol without allocating:
//   - "(*pkg.T).M" -> (recv="*pkg.T", isPtr=true, ok=true)
//   - "(pkg.T).M"  -> (recv="pkg.T", isPtr=false, ok=true)
//   - "pkg.T.M"    -> (recv="pkg.T", isPtr=false, ok=true)
func parseMethodReceiver(methodSym string) (recv string, isPtr bool, ok bool) {
	if methodSym == "" {
		return "", false, false
	}
	if methodSym[0] == '(' {
		end := strings.LastIndex(methodSym, ").")
		if end <= 1 {
			return "", false, false
		}
		tail := methodSym[end+2:]
		if tail == "" || strings.ContainsAny(tail, "./()") {
			return "", false, false
		}
		recv = methodSym[1:end]
		return recv, strings.HasPrefix(recv, "*"), true
	}
	lastDot := strings.LastIndexByte(methodSym, '.')
	if lastDot <= 0 || lastDot+1 >= len(methodSym) {
		return "", false, false
	}
	tail := methodSym[lastDot+1:]
	if strings.ContainsAny(tail, "./()") {
		return "", false, false
	}
	recv = methodSym[:lastDot]
	return recv, false, true
}

func (a *analyzeState) buildFactoryMethods() {
	if a.opts.PluginHostOpenWorld || len(a.sortedSlotTargets) == 0 {
		return
	}
	byRetType := make(map[string][]string)
	wantedPromotedBase := make(map[string]bool)
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.Sym == "" || fs.FactoryReturnType == "" || !a.funcReachable[fs.Sym] {
				continue
			}
			rt := normalizeReceiverType(fs.FactoryReturnType)
			if rt == "" {
				continue
			}
			byRetType[rt] = append(byRetType[rt], fs.Sym)
			if strings.HasPrefix(rt, "*") && len(rt) > 1 {
				wantedPromotedBase[rt[1:]] = true
			}
		}
	}
	if len(byRetType) == 0 {
		return
	}

	sortedSlots := make([]string, 0, len(a.sortedSlotTargets))
	for sl := range a.sortedSlotTargets {
		sortedSlots = append(sortedSlots, sl)
	}
	slices.Sort(sortedSlots)

	// Inverted single-pass index over live interface slot targets keyed by
	// receiver type: avoids the |FactoryReturnTypes| x |Slots| Cartesian product
	// and performs zero short-string allocations while scanning targets.
	type slotMatch struct {
		slot   string
		method string
		count  int
	}
	appendMatch := func(m map[string][]slotMatch, key, sl, method string) {
		list := m[key]
		if n := len(list); n > 0 && list[n-1].slot == sl {
			list[n-1].count++
			return
		}
		m[key] = append(m[key], slotMatch{slot: sl, method: method, count: 1})
	}

	exactByRecv := make(map[string][]slotMatch, len(byRetType))
	promotedByBase := make(map[string][]slotMatch, len(wantedPromotedBase))
	for _, sl := range sortedSlots {
		for _, m := range a.sortedSlotTargets[sl] {
			recv, isPtr, ok := parseMethodReceiver(m)
			if !ok {
				continue
			}
			if _, want := byRetType[recv]; want {
				appendMatch(exactByRecv, recv, sl, m)
			}
			if !isPtr && wantedPromotedBase[recv] {
				appendMatch(promotedByBase, recv, sl, m)
			}
		}
	}

	retTypes := make([]string, 0, len(byRetType))
	for rt := range byRetType {
		retTypes = append(retTypes, rt)
	}
	slices.Sort(retTypes)

	factoryMethods := make(map[FactoryKey]string)
	for _, rt := range retTypes {
		callSyms := byRetType[rt]
		exacts := exactByRecv[rt]
		var exactSlots map[string]struct{}
		if strings.HasPrefix(rt, "*") && len(exacts) > 0 && len(promotedByBase[rt[1:]]) > 0 {
			exactSlots = make(map[string]struct{}, len(exacts))
			for _, em := range exacts {
				exactSlots[em.slot] = struct{}{}
			}
		}
		for _, em := range exacts {
			if em.count != 1 {
				continue
			}
			for _, callSym := range callSyms {
				factoryMethods[FactoryKey{CallSym: callSym, SlotKey: em.slot}] = em.method
			}
		}
		if strings.HasPrefix(rt, "*") && len(rt) > 1 {
			for _, pm := range promotedByBase[rt[1:]] {
				if pm.count != 1 {
					continue
				}
				if _, shadowed := exactSlots[pm.slot]; shadowed {
					continue
				}
				for _, callSym := range callSyms {
					factoryMethods[FactoryKey{CallSym: callSym, SlotKey: pm.slot}] = pm.method
				}
			}
		}
	}
	if len(factoryMethods) > 0 {
		a.pf.factoryMethods = factoryMethods
	}
}
