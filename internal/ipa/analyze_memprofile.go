package ipa

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

func isMemProfileSym(sym string) bool {
	switch sym {
	case "runtime.MemProfile",
		"runtime.pprof_memProfileInternal",
		"runtime.memProfileInternal",
		"runtime.rtMemProfile",
		"runtime.rtPprofMemProfileInternal":
		return true
	}
	return strings.HasPrefix(sym, "runtime.gcMProf")
}

func isPanicOnFaultSym(sym string) bool {
	return sym == "runtime/debug.SetPanicOnFault" || sym == "runtime/debug.setPanicOnFault"
}

func isNumCgoCallSym(sym string) bool {
	return sym == "runtime.NumCgoCall"
}

func (a *analyzeState) noteNonRuntimeSymRef(pkgPath, sym string) {
	if pkgPath == "runtime" || sym == "" {
		return
	}
	if isMemProfileSym(sym) {
		a.pf.usesMemProfile = true
	}
	if isPanicOnFaultSym(sym) {
		a.pf.hasPanicOnFault = true
	}
	if isNumCgoCallSym(sym) {
		a.pf.usesNumCgoCall = true
	}
}

func (a *analyzeState) markSymReachableFrom(pkgPath, sym string) {
	a.noteNonRuntimeSymRef(pkgPath, sym)
	a.markSymReachable(sym)
}

func (a *analyzeState) finalizeMemProfileReach() {
	if a.pf.caps.PluginHostOpenWorld || a.anyMissingReach || a.pkgReachable["plugin"] || a.funcReachable["plugin.Open"] {
		a.pf.usesNumCgoCall = true
	}
	if a.pf.usesMemProfile ||
		a.pf.caps.PluginHostOpenWorld ||
		a.anyMissingReach ||
		a.opts.EntryID == "runtime" ||
		a.pkgReachable["plugin"] ||
		a.funcReachable["plugin.Open"] ||
		(len(a.sortedPkgPaths) == 1 && a.sortedPkgPaths[0] == "runtime") {
		a.pf.usesMemProfile = true
	}
	if a.pf.usesMemProfile && a.pf.usesNumCgoCall {
		return
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if pkgPath == "runtime" || !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.Sym == "" || !a.funcReachable[fs.Sym] {
				continue
			}
			if isMemProfileSym(fs.Sym) {
				a.pf.usesMemProfile = true
			}
			if isNumCgoCallSym(fs.Sym) {
				a.pf.usesNumCgoCall = true
			}
			for _, fvt := range fs.FuncValSigs {
				if isMemProfileSym(fvt.TargetSym) {
					a.pf.usesMemProfile = true
				}
				if isNumCgoCallSym(fvt.TargetSym) {
					a.pf.usesNumCgoCall = true
				}
			}
		}
		if s.Reach != nil {
			for gSym, fvts := range s.Reach.GlobalFuncValSigs {
				if !a.symReachable[gSym] {
					continue
				}
				for _, fvt := range fvts {
					if isMemProfileSym(fvt.TargetSym) {
						a.pf.usesMemProfile = true
					}
					if isNumCgoCallSym(fvt.TargetSym) {
						a.pf.usesNumCgoCall = true
					}
				}
			}
		}
		if a.pf.usesMemProfile && a.pf.usesNumCgoCall {
			return
		}
	}
}

func summaryRefsMatchingSym(s *goir.RawSummary, pred func(string) bool) bool {
	if s == nil || s.PkgPath == "runtime" {
		return false
	}
	if s.PkgPath == "plugin" || s.Reach == nil {
		return true
	}
	if slices.ContainsFunc(s.Reach.AsmRefs, pred) {
		return true
	}
	for _, stmt := range s.Reach.InitStmts {
		if slices.ContainsFunc(stmt.Refs, pred) {
			return true
		}
	}
	for _, refs := range s.Reach.SymbolRefs {
		if slices.ContainsFunc(refs, pred) {
			return true
		}
	}
	for _, fvts := range s.Reach.GlobalFuncValSigs {
		for _, fvt := range fvts {
			if pred(fvt.TargetSym) {
				return true
			}
		}
	}
	for i := range s.Funcs {
		fs := &s.Funcs[i]
		if pred(fs.Sym) || slices.ContainsFunc(fs.DirectCalls, pred) || slices.ContainsFunc(fs.DataRefs, pred) {
			return true
		}
		for _, fvt := range fs.FuncValSigs {
			if pred(fvt.TargetSym) {
				return true
			}
		}
	}
	return false
}
