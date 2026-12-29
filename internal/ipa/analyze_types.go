package ipa

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// analyzeTypeDomain solves the closed-world reflect-visibility and interface
// type-domain fixed point after reachability and method-liveness drain.
//
// Soundness contract:
//   - Under PluginHostOpenWorld or missing Reach metadata, closedTypeDomain is
//     false and NeedsTypeLinks / UsesDirectTypeLinks / UsesReflectTypeSynth
//     stay conservatively enabled.
//   - In a closed world, visibleTypes is the monotone transitive closure of all
//     concrete types boxed by OpMakeIface / OpPanic in reachable functions,
//     propagated across structural TypeChildren (fields, elements, keys,
//     params, results, interface method signatures), observable concrete
//     MethodTypeChildren (methods retained in UncommonType), and T -> *T when
//     dynamic pointer synthesis (PointerTo / New / Addr) is reachable.
func (a *analyzeState) analyzeTypeDomain() {
	openWorld := a.isOpenIfaceWorld() || a.anyMissingReach
	if openWorld {
		a.pf.closedTypeDomain = false
		a.pf.caps.NeedsTypeLinks = true
		a.pf.caps.UsesDirectTypeLinks = true
		a.pf.caps.UsesReflectTypeSynth = true
	} else {
		// Belt-and-suspenders scan over reachable non-runtime-seeded function symbols
		// so indirect reachability of reflect type constructors / typelinks never
		// escapes per-callsite flag recording, while uncalled runtime linkname defs
		// (such as runtime's reflect.compiledTypelinks/reflect.typelinks) do not
		// falsely enable typelinks when nothing calls them.
		for sym := range a.funcReachable {
			if rec, ok := a.funcBySym[sym]; ok && a.pkgSeedAll[rec.pkgPath] {
				continue
			}
			if goir.IsReflectTypeLinksSym(sym) {
				a.pf.caps.NeedsTypeLinks = true
			}
			if goir.IsReflectStructOfSym(sym) {
				a.pf.caps.UsesStructOf = true
				a.pf.caps.NeedsTypeLinks = true
			}
			if goir.IsReflectTypeSynthSym(sym) {
				a.pf.caps.UsesReflectTypeSynth = true
			}
		}
		if a.pf.caps.UsesStructOf || a.pf.caps.UsesDirectTypeLinks {
			a.pf.caps.NeedsTypeLinks = true
		}
		if a.pf.caps.NeedsTypeLinks {
			a.pf.caps.UsesReflectTypeSynth = true
		}

		a.pf.closedTypeDomain = true
	}

	// Merge structural TypeChildren and concrete MethodTypeChildren across all
	// indexed summaries and cache them on analyzeState for reuse in
	// hasActiveGoSpawn.
	typeChildren := make(map[string][]string)
	methodEdgesByRecv := make(map[string][]goir.MethodTypeEdge)
	methodRecvPkg := make(map[string]string)
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		for parent, children := range s.TypeChildren {
			if len(children) > 0 {
				typeChildren[parent] = append(typeChildren[parent], children...)
			}
		}
		for _, edge := range s.MethodTypeChildren {
			if edge.Receiver != "" && (len(edge.Types) > 0 || edge.MethodKey != "") {
				methodEdgesByRecv[edge.Receiver] = append(methodEdgesByRecv[edge.Receiver], edge)
				if _, exists := methodRecvPkg[edge.Receiver]; !exists {
					methodRecvPkg[edge.Receiver] = pkgPath
				}
			}
		}
	}
	a.typeChildren = typeChildren
	a.methodEdgesByRecv = methodEdgesByRecv

	visible := make(map[string]bool)
	var queue []string
	enqueue := func(tk string) {
		if tk == "" || tk == "invalid" || visible[tk] {
			return
		}
		visible[tk] = true
		queue = append(queue, tk)
	}
	scannedFuncs := make(map[string]bool)
	seedReachableBoxed := func() {
		for _, pkgPath := range a.sortedPkgPaths {
			s := a.pkgByPath[pkgPath]
			if s == nil || !a.pkgReachable[pkgPath] {
				continue
			}
			for i := range s.Funcs {
				fs := &s.Funcs[i]
				if fs.Sym == "" || !a.funcReachable[fs.Sym] || scannedFuncs[fs.Sym] {
					continue
				}
				scannedFuncs[fs.Sym] = true
				for _, tk := range fs.BoxedTypes {
					enqueue(tk)
				}
			}
		}
	}

	allMethodMeta := a.pf.caps.MethodMetadataObservable()
	canSynthesizePtr := a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks
	discoveredNewPkg := false
	markMethodOwner := func(recvKey string) {
		if ownerPkg := methodRecvPkg[recvKey]; ownerPkg != "" && !a.pkgReachable[ownerPkg] {
			a.markPkgReachable(ownerPkg)
			discoveredNewPkg = true
		}
	}
	seedReachableBoxed()
	for head := 0; ; {
		for ; head < len(queue); head++ {
			a.expandVisibleType(queue[head], allMethodMeta, canSynthesizePtr, enqueue, markMethodOwner)
		}
		if !discoveredNewPkg {
			break
		}
		discoveredNewPkg = false
		a.drainWorklists()
		a.finalizeSortedSlotTargets()
		allMethodMeta = a.pf.caps.MethodMetadataObservable()
		seedReachableBoxed()
	}

	if !openWorld && len(visible) > 0 {
		a.pf.visibleTypes = visible
	}
}

func (a *analyzeState) expandVisibleType(tk string, allMethodMeta, canSynthesizePtr bool, enqueue func(string), markMethodOwner func(string)) {
	for _, ch := range a.typeChildren[tk] {
		enqueue(ch)
	}
	for _, edge := range a.methodEdgesByRecv[tk] {
		if allMethodMeta || a.liveMethodNames[edge.MethodKey] {
			if markMethodOwner != nil {
				markMethodOwner(tk)
			}
			for _, mt := range edge.Types {
				enqueue(mt)
			}
		}
	}
	if canSynthesizePtr && !strings.HasPrefix(tk, "*") {
		ptrKey := "*" + tk
		for _, edge := range a.methodEdgesByRecv[ptrKey] {
			if allMethodMeta || a.liveMethodNames[edge.MethodKey] {
				if markMethodOwner != nil {
					markMethodOwner(ptrKey)
				}
				enqueue(ptrKey)
				break
			}
		}
	}
}
