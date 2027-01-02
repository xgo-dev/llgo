package ipa

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// isPureInitHelperSym reports whether sym names a compiler-outlined pure
// single-var initializer helper (<pkgPath>.init$v<digits>), excluding nested
// closures or thunks such as <pkgPath>.init$v0$func1.
func isPureInitHelperSym(pkgPath, sym string) bool {
	if pkgPath == "" {
		return false
	}
	rest, ok := strings.CutPrefix(sym, pkgPath+".init$v")
	if !ok || len(rest) == 0 {
		return false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

func (a *analyzeState) indexPureInitHelper(stmt goir.InitStmtSummary) {
	if !stmt.Pure || stmt.InitFuncSym == "" {
		return
	}
	if a.pureInitHelpers == nil {
		a.pureInitHelpers = make(map[string]bool)
	}
	a.pureInitHelpers[stmt.InitFuncSym] = true
}

func (a *analyzeState) shouldDeferPureInitHelper(pkgPath, callerSym, callee string) bool {
	if !a.pureInitHelpers[callee] || !isInitFuncSym(pkgPath, callerSym) {
		return false
	}
	return !a.opts.PluginHostOpenWorld && !a.anyMissingReach &&
		!a.pkgSeedAll[pkgPath] && !a.effectiveSharedStd[pkgPath] && !a.requestedSharedStd[pkgPath]
}

func (a *analyzeState) isPrunedPureInitCall(pkgPath, callerSym, callee string) bool {
	return a.shouldDeferPureInitHelper(pkgPath, callerSym, callee) && !a.funcReachable[callee]
}

func (a *analyzeState) markAllReachableInitStmtsLive() {
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		if s := a.pkgByPath[pkgPath]; s != nil && s.Reach != nil {
			for idx := range s.Reach.InitStmts {
				a.markInitStmtLive(pkgPath, idx)
			}
		}
	}
}

// IsPrunedInitHelperCall reports whether a direct call inside pkgPath to sym
// targets a compiler-outlined pure package-var initializer (<pkg>.init$v<N>)
// proven unreachable by IPA and elided to a pure no-op during lowering.
func (p *ProgramFacts) IsPrunedInitHelperCall(pkgPath, sym string) bool {
	if p == nil || pkgPath == "" || p.caps.PluginHostOpenWorld || p.IsSharedStdPkg(pkgPath) {
		return false
	}
	if !isPureInitHelperSym(pkgPath, sym) {
		return false
	}
	return p.HasFunc(sym) && !p.Func(sym).Reachable()
}
