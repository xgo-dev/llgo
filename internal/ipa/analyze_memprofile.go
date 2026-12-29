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

func summaryUsesNumCgoCall(s *goir.RawSummary) bool {
	if s == nil || s.PkgPath == "runtime" {
		return false
	}
	if s.PkgPath == "plugin" || s.Reach == nil {
		return true
	}
	for _, sym := range s.Reach.AsmRefs {
		if isNumCgoCallSym(sym) {
			return true
		}
	}
	for _, stmt := range s.Reach.InitStmts {
		for _, ref := range stmt.Refs {
			if isNumCgoCallSym(ref) {
				return true
			}
		}
	}
	for _, refs := range s.Reach.SymbolRefs {
		for _, ref := range refs {
			if isNumCgoCallSym(ref) {
				return true
			}
		}
	}
	for _, fvts := range s.Reach.GlobalFuncValSigs {
		for _, fvt := range fvts {
			if isNumCgoCallSym(fvt.TargetSym) {
				return true
			}
		}
	}
	for i := range s.Funcs {
		fs := &s.Funcs[i]
		if isNumCgoCallSym(fs.Sym) ||
			slices.Contains(fs.DirectCalls, "runtime.NumCgoCall") ||
			slices.Contains(fs.DataRefs, "runtime.NumCgoCall") {
			return true
		}
		for _, fvt := range fs.FuncValSigs {
			if isNumCgoCallSym(fvt.TargetSym) {
				return true
			}
		}
	}
	return false
}

func summaryUsesMemProfile(s *goir.RawSummary) bool {
	if s == nil || s.PkgPath == "runtime" {
		return false
	}
	if s.PkgPath == "plugin" || s.Reach == nil {
		return true
	}
	for _, sym := range s.Reach.AsmRefs {
		if isMemProfileSym(sym) {
			return true
		}
	}
	for _, stmt := range s.Reach.InitStmts {
		for _, ref := range stmt.Refs {
			if isMemProfileSym(ref) {
				return true
			}
		}
	}
	for _, refs := range s.Reach.SymbolRefs {
		for _, ref := range refs {
			if isMemProfileSym(ref) {
				return true
			}
		}
	}
	for _, fvts := range s.Reach.GlobalFuncValSigs {
		for _, fvt := range fvts {
			if isMemProfileSym(fvt.TargetSym) {
				return true
			}
		}
	}
	for i := range s.Funcs {
		fs := &s.Funcs[i]
		if isMemProfileSym(fs.Sym) {
			return true
		}
		for _, c := range fs.DirectCalls {
			if isMemProfileSym(c) {
				return true
			}
		}
		for _, r := range fs.DataRefs {
			if isMemProfileSym(r) {
				return true
			}
		}
		for _, fvt := range fs.FuncValSigs {
			if isMemProfileSym(fvt.TargetSym) {
				return true
			}
		}
	}
	return false
}
