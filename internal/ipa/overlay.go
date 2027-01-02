package ipa

import "github.com/xgo-dev/llgo/internal/goir"

// NewEscapeSummary constructs an EscapeSummary from a Stage 2/4 LocalEscape
// mask set (marking Known() == true).
func NewEscapeSummary(local goir.LocalEscape) EscapeSummary {
	return escapeSummaryFromLocal(local)
}

// NewFuncFacts constructs a FuncFacts value for a Stage 4 synthesized function
// (such as a devirtualized higher-order $spec.* clone) so downstream Stage 4
// and Stage 5 passes can consult exact facts without mutating frozen
// ProgramFacts.
func NewFuncFacts(reachable, maySuspend, maySafepoint, pureLeaf bool, esc EscapeSummary) FuncFacts {
	return FuncFacts{
		reachable:         reachable,
		maySuspend:        maySuspend,
		maySafepoint:      maySafepoint || maySuspend,
		mayPanic:          true,
		mayNilFault:       true,
		mayRecover:        true,
		mayBareRecover:    true,
		mayAlloc:          maySafepoint || maySuspend,
		noNormalSafepoint: pureLeaf && !maySafepoint && !maySuspend,
		baseMaySuspend:    maySuspend,
		escape:            esc,
	}
}

// FuncFactsFromDerived converts package-attached Stage 4 DerivedFuncFacts into
// an ipa.FuncFacts view.
func FuncFactsFromDerived(d goir.DerivedFuncFacts) FuncFacts {
	var esc EscapeSummary
	if d.HasEscape {
		esc = escapeSummaryFromLocal(d.Escape)
	}
	return NewFuncFacts(true, d.MaySuspend, d.MaySafepoint, d.IsPureLeaf, esc)
}
