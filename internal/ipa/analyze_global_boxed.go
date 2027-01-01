package ipa

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

func (a *analyzeState) indexPkgSymOwners(pkgPath string, r *goir.ReachSummary) {
	if r == nil {
		return
	}
	seen := make(map[string]bool, len(r.SymbolRefs)+len(r.GlobalBoxedTypeRoots)+len(r.GlobalBoxedTypes))
	add := func(sym string) {
		if sym == "" || seen[sym] {
			return
		}
		seen[sym] = true
		a.symRefsPkg[sym] = append(a.symRefsPkg[sym], pkgPath)
	}
	for sym := range r.SymbolRefs {
		add(sym)
	}
	for sym := range r.GlobalBoxedTypeRoots {
		add(sym)
	}
	for sym := range r.GlobalBoxedTypes {
		add(sym)
	}
}

func (a *analyzeState) recordGlobalBoxedImpls(pkgPath string, s *goir.RawSummary, roots []uint32) {
	if s == nil || len(roots) == 0 || len(s.BoxedTypeNodes) == 0 {
		return
	}
	if a.boxedNodesVisited == nil {
		a.boxedNodesVisited = make(map[string][]bool, len(a.pkgByPath))
	}
	visited := a.boxedNodesVisited[pkgPath]
	if len(visited) < len(s.BoxedTypeNodes) {
		visited = make([]bool, len(s.BoxedTypeNodes))
		a.boxedNodesVisited[pkgPath] = visited
	}
	s.ForEachBoxedTypeRoots(roots, visited, a.recordBoxedImpl)
}

func (a *analyzeState) activateGlobalSym(ownerPkg, sym string) {
	s := a.pkgByPath[ownerPkg]
	if s == nil || s.Reach == nil {
		return
	}
	for _, ref := range s.Reach.SymbolRefs[sym] {
		a.markSymReachableFrom(ownerPkg, ref)
	}
	if s.HasFuncBoxedImpls {
		if roots := s.Reach.GlobalBoxedTypeRoots[sym]; len(roots) > 0 {
			a.recordGlobalBoxedImpls(ownerPkg, s, roots)
		}
	}
	if a.allMTActivated && !a.openMTActivated {
		for _, tk := range s.Reach.GlobalBoxedTypes[sym] {
			a.enqueueVisType(tk)
		}
	}
}

func (a *analyzeState) activateAllPkgGlobalBoxed(pkgPath string, s *goir.RawSummary) {
	if s == nil || s.Reach == nil {
		return
	}
	if s.HasFuncBoxedImpls && len(s.Reach.GlobalBoxedTypeRoots) > 0 {
		syms := make([]string, 0, len(s.Reach.GlobalBoxedTypeRoots))
		for sym := range s.Reach.GlobalBoxedTypeRoots {
			syms = append(syms, sym)
		}
		slices.Sort(syms)
		for _, sym := range syms {
			a.recordGlobalBoxedImpls(pkgPath, s, s.Reach.GlobalBoxedTypeRoots[sym])
		}
	}
	if a.allMTActivated && !a.openMTActivated && len(s.Reach.GlobalBoxedTypes) > 0 {
		syms := make([]string, 0, len(s.Reach.GlobalBoxedTypes))
		for sym := range s.Reach.GlobalBoxedTypes {
			syms = append(syms, sym)
		}
		slices.Sort(syms)
		for _, sym := range syms {
			for _, tk := range s.Reach.GlobalBoxedTypes[sym] {
				a.enqueueVisType(tk)
			}
		}
	}
}

func (a *analyzeState) forEachReachableGlobalBoxedType(pkgPath string, s *goir.RawSummary, scanned map[string]bool, fn func(string)) {
	if s == nil || s.Reach == nil || len(s.Reach.GlobalBoxedTypes) == 0 {
		return
	}
	retainAll := a.effectiveSharedStd[pkgPath] || a.pkgSeedAll[pkgPath]
	syms := make([]string, 0, len(s.Reach.GlobalBoxedTypes))
	for sym := range s.Reach.GlobalBoxedTypes {
		if !retainAll && !a.symReachable[sym] {
			continue
		}
		if scanned != nil {
			if scanned[sym] {
				continue
			}
			scanned[sym] = true
		}
		syms = append(syms, sym)
	}
	slices.Sort(syms)
	for _, sym := range syms {
		for _, tk := range s.Reach.GlobalBoxedTypes[sym] {
			fn(tk)
		}
	}
}
