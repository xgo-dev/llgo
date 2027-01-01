package ipa

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// MaySuspendReport records the exact shortest-path provenance for every
// reachable MaySuspend=true function, interface slot, and indirect-call
// signature produced by Analyze.
type MaySuspendReport struct {
	Facts      *ProgramFacts
	funcReason map[string]string
	funcNext   map[string]string // edge label -> next node key ("fn:...", "slot:...", "sig:...")
	slotReason map[string]string
	slotNext   map[string]string
	sigReason  map[string]string
	sigNext    map[string]string
	funcSeeds  map[string]string // direct local seed reason (non-empty only for seed functions)
}

type maySuspendTrace struct {
	funcReason map[string]string
	funcNext   map[string]string
	slotReason map[string]string
	slotNext   map[string]string
	sigReason  map[string]string
	sigNext    map[string]string
	funcSeeds  map[string]string
}

func newMaySuspendTrace() *maySuspendTrace {
	return &maySuspendTrace{
		funcReason: make(map[string]string),
		funcNext:   make(map[string]string),
		slotReason: make(map[string]string),
		slotNext:   make(map[string]string),
		sigReason:  make(map[string]string),
		sigNext:    make(map[string]string),
		funcSeeds:  make(map[string]string),
	}
}

func (t *maySuspendTrace) recordFuncSeed(sym, reason string) {
	if t == nil || sym == "" {
		return
	}
	if _, ok := t.funcReason[sym]; !ok {
		t.funcReason[sym] = reason
		t.funcSeeds[sym] = reason
	}
}

func (t *maySuspendTrace) recordFuncEdge(sym, reason, nextNode string) {
	if t == nil || sym == "" {
		return
	}
	if _, ok := t.funcReason[sym]; !ok {
		t.funcReason[sym] = reason
		t.funcNext[sym] = nextNode
	}
}

func (t *maySuspendTrace) recordSlotEdge(slot, reason, nextNode string) {
	if t == nil || slot == "" {
		return
	}
	if _, ok := t.slotReason[slot]; !ok {
		t.slotReason[slot] = reason
		t.slotNext[slot] = nextNode
	}
}

func (t *maySuspendTrace) recordSigEdge(sig, reason, nextNode string) {
	if t == nil || sig == "" {
		return
	}
	if _, ok := t.sigReason[sig]; !ok {
		t.sigReason[sig] = reason
		t.sigNext[sig] = nextNode
	}
}

// ExplainMaySuspend runs the exact Analyze fixed point with provenance tracing
// enabled and returns a MaySuspendReport explaining why each reachable symbol,
// interface slot, or indirect-call signature was classified MaySuspend=true.
func ExplainMaySuspend(summaries []*goir.RawSummary, opts PlanOptions) *MaySuspendReport {
	tr := newMaySuspendTrace()
	pf := runAnalyzeState(summaries, opts, tr, nil, nil).pf
	return &MaySuspendReport{
		Facts:      pf,
		funcReason: tr.funcReason,
		funcNext:   tr.funcNext,
		slotReason: tr.slotReason,
		slotNext:   tr.slotNext,
		sigReason:  tr.sigReason,
		sigNext:    tr.sigNext,
		funcSeeds:  tr.funcSeeds,
	}
}

// Reason returns the immediate MaySuspend cause for sym (or "" if non-suspending).
func (r *MaySuspendReport) Reason(sym string) string {
	if r == nil {
		return ""
	}
	return r.funcReason[sym]
}

// SeedReason returns the direct local seed reason if sym is a direct seed.
func (r *MaySuspendReport) SeedReason(sym string) string {
	if r == nil {
		return ""
	}
	return r.funcSeeds[sym]
}

// SlotReason returns the immediate MaySuspend cause for an interface slot.
func (r *MaySuspendReport) SlotReason(slot string) string {
	if r == nil {
		return ""
	}
	return r.slotReason[slot]
}

// SigReason returns the immediate MaySuspend cause for an indirect-call signature.
func (r *MaySuspendReport) SigReason(sig string) string {
	if r == nil {
		return ""
	}
	return r.sigReason[sig]
}

// Chain returns the shortest witness path explaining why sym is MaySuspend=true.
func (r *MaySuspendReport) Chain(sym string) []string {
	if r == nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool, 8)
	cur := "fn:" + sym
	for len(out) < 32 && cur != "" && !seen[cur] {
		seen[cur] = true
		var reason, next string
		switch {
		case strings.HasPrefix(cur, "fn:"):
			k := cur[3:]
			reason = r.funcReason[k]
			next = r.funcNext[k]
		case strings.HasPrefix(cur, "slot:"):
			k := cur[5:]
			reason = r.slotReason[k]
			next = r.slotNext[k]
		case strings.HasPrefix(cur, "sig:"):
			k := cur[4:]
			reason = r.sigReason[k]
			next = r.sigNext[k]
		}
		if reason == "" {
			break
		}
		out = append(out, cur+" ["+reason+"]")
		cur = next
	}
	return out
}

// ReachableMaySuspend returns the sorted list of all reachable functions with
// MaySuspend() == true.
func (r *MaySuspendReport) ReachableMaySuspend() []string {
	if r == nil || r.Facts == nil {
		return nil
	}
	r.Facts.ensureDetails()
	var out []string
	for sym, ff := range r.Facts.funcs {
		if ff.Reachable() && ff.MaySuspend() {
			out = append(out, sym)
		}
	}
	slices.Sort(out)
	return out
}
