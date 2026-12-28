package ipa

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// FuncAttr identifies a compiler-proven function property queryable and
// assertable by users and CI tooling without altering standard Go syntax.
type FuncAttr uint8

const (
	AttrNoSuspend FuncAttr = iota + 1
	AttrNoAlloc
	AttrNoEscape
	AttrNoPanic
	AttrNoSafepoint
	AttrPureLeaf
)

// String returns the canonical attribute name.
func (a FuncAttr) String() string {
	switch a {
	case AttrNoSuspend:
		return "NoSuspend"
	case AttrNoAlloc:
		return "NoAlloc"
	case AttrNoEscape:
		return "NoEscape"
	case AttrNoPanic:
		return "NoPanic"
	case AttrNoSafepoint:
		return "NoSafepoint"
	case AttrPureLeaf:
		return "PureLeaf"
	default:
		return fmt.Sprintf("FuncAttr(%d)", a)
	}
}

// ParseFuncAttr parses a case-insensitive attribute name (accepting optional
// hyphens or underscores such as "nosuspend", "NoSuspend", or "pure-leaf").
func ParseFuncAttr(raw string) (FuncAttr, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.ReplaceAll(norm, "-", "")
	norm = strings.ReplaceAll(norm, "_", "")
	switch norm {
	case "nosuspend":
		return AttrNoSuspend, nil
	case "noalloc":
		return AttrNoAlloc, nil
	case "noescape":
		return AttrNoEscape, nil
	case "nopanic":
		return AttrNoPanic, nil
	case "nosafepoint":
		return AttrNoSafepoint, nil
	case "pureleaf":
		return AttrPureLeaf, nil
	default:
		return 0, fmt.Errorf("unknown function attribute %q (supported: NoSuspend, NoAlloc, NoEscape, NoPanic, NoSafepoint, PureLeaf)", raw)
	}
}

// FuncAttrExpectation asserts that symbol Sym satisfies every listed attribute.
type FuncAttrExpectation struct {
	Sym   string
	Attrs []FuncAttr
}

// ParseAttrExpectation parses a specification of the form
// "<symbol>=<attr1>,<attr2>,..." (for example "main.hotLoop=NoSuspend,NoAlloc").
func ParseAttrExpectation(spec string) (FuncAttrExpectation, error) {
	spec = strings.TrimSpace(spec)
	eq := strings.IndexByte(spec, '=')
	if eq <= 0 || eq == len(spec)-1 {
		return FuncAttrExpectation{}, fmt.Errorf("invalid attribute assertion %q: expected <symbol>=<attr1>,<attr2>", spec)
	}
	sym := strings.TrimSpace(spec[:eq])
	rhs := strings.TrimSpace(spec[eq+1:])
	if sym == "" || rhs == "" {
		return FuncAttrExpectation{}, fmt.Errorf("invalid attribute assertion %q: expected <symbol>=<attr1>,<attr2>", spec)
	}
	parts := strings.Split(rhs, ",")
	attrs := make([]FuncAttr, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		a, err := ParseFuncAttr(p)
		if err != nil {
			return FuncAttrExpectation{}, fmt.Errorf("assertion for %s: %w", sym, err)
		}
		if !slices.Contains(attrs, a) {
			attrs = append(attrs, a)
		}
	}
	if len(attrs) == 0 {
		return FuncAttrExpectation{}, fmt.Errorf("assertion for %s: at least one attribute is required", sym)
	}
	return FuncAttrExpectation{Sym: sym, Attrs: attrs}, nil
}

// FuncAttrReport summarizes the compiler-proven attributes and violation
// provenance chains for a single analyzed function symbol.
type FuncAttrReport struct {
	Sym            string
	PkgPath        string
	Reachable      bool
	NoSuspend      bool
	NoAlloc        bool
	NoEscape       bool
	NoPanic        bool
	NoSafepoint    bool
	PureLeaf       bool
	ParamCount     int
	EscapingParams []int
	SuspendChain   []string
	AllocChain     []string
	SafepointChain []string
	PanicChain     []string
}

// Has reports whether r satisfies attribute a.
func (r *FuncAttrReport) Has(a FuncAttr) bool {
	if r == nil || !r.Reachable {
		return false
	}
	switch a {
	case AttrNoSuspend:
		return r.NoSuspend
	case AttrNoAlloc:
		return r.NoAlloc
	case AttrNoEscape:
		return r.NoEscape
	case AttrNoPanic:
		return r.NoPanic
	case AttrNoSafepoint:
		return r.NoSafepoint
	case AttrPureLeaf:
		return r.PureLeaf
	default:
		return false
	}
}

// Attrs returns the sorted canonical names of all attributes satisfied by r.
func (r *FuncAttrReport) Attrs() []string {
	if r == nil || !r.Reachable {
		return nil
	}
	var out []string
	for _, a := range []FuncAttr{
		AttrNoSuspend, AttrNoAlloc, AttrNoEscape, AttrNoPanic, AttrNoSafepoint, AttrPureLeaf,
	} {
		if r.Has(a) {
			out = append(out, a.String())
		}
	}
	return out
}

// ExplainViolation returns an actionable reason / taint chain explaining why r
// does not satisfy attribute a (or "" if satisfied).
func (r *FuncAttrReport) ExplainViolation(a FuncAttr) string {
	if r == nil {
		return "symbol not found in analyzed program"
	}
	if !r.Reachable {
		return "symbol is unreachable from entry points (cannot verify closed-world facts)"
	}
	if r.Has(a) {
		return ""
	}
	switch a {
	case AttrNoSuspend:
		if len(r.SuspendChain) > 0 {
			return strings.Join(r.SuspendChain, " -> ")
		}
		return "MaySuspend=true"
	case AttrNoAlloc:
		if len(r.AllocChain) > 0 {
			return strings.Join(r.AllocChain, " -> ")
		}
		return "MayAlloc=true"
	case AttrNoEscape:
		if len(r.EscapingParams) > 0 {
			var idxStrs []string
			for _, idx := range r.EscapingParams {
				idxStrs = append(idxStrs, fmt.Sprintf("param#%d", idx))
			}
			return "escaping parameters: " + strings.Join(idxStrs, ", ")
		}
		if r.ParamCount > 64 {
			return fmt.Sprintf("function has %d parameters (>64 escape bitmask limit)", r.ParamCount)
		}
		return "escape summary unknown"
	case AttrNoPanic:
		if len(r.PanicChain) > 0 {
			return strings.Join(r.PanicChain, " -> ")
		}
		return "MayPanic=true"
	case AttrNoSafepoint:
		if len(r.SafepointChain) > 0 {
			return strings.Join(r.SafepointChain, " -> ")
		}
		return "MaySafepoint=true"
	case AttrPureLeaf:
		var reasons []string
		if !r.NoSuspend {
			reasons = append(reasons, "MaySuspend: "+r.ExplainViolation(AttrNoSuspend))
		}
		if !r.NoSafepoint {
			reasons = append(reasons, "MaySafepoint: "+r.ExplainViolation(AttrNoSafepoint))
		}
		if !r.NoAlloc {
			reasons = append(reasons, "MayAlloc: "+r.ExplainViolation(AttrNoAlloc))
		}
		if len(reasons) == 0 {
			reasons = append(reasons, "function is not a pure leaf (non-leaf call, loop poll, or side effect)")
		}
		return strings.Join(reasons, "; ")
	default:
		return "unsupported attribute"
	}
}

// AttrReport contains full function-attribute facts and shortest witness
// provenance chains across all symbols in an analyzed program.
type AttrReport struct {
	Facts *ProgramFacts
	Funcs map[string]*FuncAttrReport
}

// ExplainFuncAttrs runs whole-program IPA with full provenance tracing across
// MaySuspend, MayAlloc, MaySafepoint, MayPanic, and parameter escape facts.
func ExplainFuncAttrs(summaries []*goir.RawSummary, opts PlanOptions) *AttrReport {
	suspTrace := newMaySuspendTrace()
	at := &attrTraceSet{}
	facts := runAnalyzeFull(summaries, opts, suspTrace, at)
	suspRep := &MaySuspendReport{
		Facts:      facts,
		funcReason: suspTrace.funcReason,
		funcNext:   suspTrace.funcNext,
		slotReason: suspTrace.slotReason,
		slotNext:   suspTrace.slotNext,
		sigReason:  suspTrace.sigReason,
		sigNext:    suspTrace.sigNext,
		funcSeeds:  suspTrace.funcSeeds,
	}

	pkgBySym := make(map[string]string, len(facts.funcs))
	for _, s := range summaries {
		if s == nil {
			continue
		}
		for i := range s.Funcs {
			sym := s.Funcs[i].Sym
			if sym != "" {
				if _, ok := pkgBySym[sym]; !ok {
					pkgBySym[sym] = s.PkgPath
				}
			}
		}
	}

	rep := &AttrReport{
		Facts: facts,
		Funcs: make(map[string]*FuncAttrReport, len(facts.funcs)),
	}
	for sym, ff := range facts.funcs {
		noEsc, escParams := evalNoEscape(ff)
		fr := &FuncAttrReport{
			Sym:            sym,
			PkgPath:        pkgBySym[sym],
			Reachable:      ff.Reachable(),
			NoSuspend:      ff.Reachable() && !ff.MaySuspend(),
			NoAlloc:        ff.Reachable() && !ff.MayAlloc(),
			NoEscape:       noEsc,
			NoPanic:        ff.Reachable() && !ff.MayPanic(),
			NoSafepoint:    ff.Reachable() && !ff.MaySafepoint(),
			PureLeaf:       ff.Reachable() && ff.IsPureLeaf() && !ff.MaySuspend() && !ff.MaySafepoint() && !ff.MayAlloc(),
			ParamCount:     ff.ParamCount(),
			EscapingParams: escParams,
		}
		if ff.Reachable() {
			if ff.MaySuspend() {
				fr.SuspendChain = suspRep.Chain(sym)
			}
			if ff.MayAlloc() {
				fr.AllocChain = at.alloc.chain(sym)
			}
			if ff.MaySafepoint() {
				if spChain := at.safepoint.chain(sym); len(spChain) > 0 {
					fr.SafepointChain = spChain
				} else if ff.MaySuspend() {
					fr.SafepointChain = suspRep.Chain(sym)
				}
			}
			if ff.MayPanic() {
				fr.PanicChain = at.panic.chain(sym)
			}
		}
		rep.Funcs[sym] = fr
	}
	return rep
}

func evalNoEscape(ff FuncFacts) (bool, []int) {
	if !ff.Reachable() {
		return false, nil
	}
	esc := ff.Escape()
	if !esc.Known() {
		return false, nil
	}
	n := ff.ParamCount()
	if n > 64 {
		return false, nil
	}
	var escaping []int
	for i := range n {
		if esc.ParamEscapes(i) {
			escaping = append(escaping, i)
		}
	}
	return len(escaping) == 0, escaping
}

// Assert checks every expectation against r, returning a combined diagnostic
// listing every violation along with its exact shortest propagation chain.
func (r *AttrReport) Assert(expectations []FuncAttrExpectation) error {
	if len(expectations) == 0 {
		return nil
	}
	var failures []string
	for _, exp := range expectations {
		fr := r.Funcs[exp.Sym]
		if fr == nil {
			failures = append(failures, fmt.Sprintf("%s: symbol not found in analyzed program", exp.Sym))
			continue
		}
		for _, a := range exp.Attrs {
			if fr.Has(a) {
				continue
			}
			failures = append(failures, fmt.Sprintf("%s failed %s: %s", exp.Sym, a, fr.ExplainViolation(a)))
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("attribute assertion failed (%d violation(s)):\n  %s", len(failures), strings.Join(failures, "\n  "))
}

// AssertFuncAttrs verifies every expectation directly against facts without
// requiring full provenance replay. For taint-chain diagnostics, use
// ExplainFuncAttrs(summaries, opts).Assert(expectations).
func AssertFuncAttrs(facts *ProgramFacts, expectations []FuncAttrExpectation) error {
	if len(expectations) == 0 {
		return nil
	}
	if facts == nil {
		return fmt.Errorf("attribute assertion failed: nil ProgramFacts")
	}
	var failures []string
	for _, exp := range expectations {
		ff, ok := facts.funcs[exp.Sym]
		if !ok {
			failures = append(failures, fmt.Sprintf("%s: symbol not found in ProgramFacts", exp.Sym))
			continue
		}
		if !ff.Reachable() {
			failures = append(failures, fmt.Sprintf("%s: symbol is unreachable from entry points", exp.Sym))
			continue
		}
		noEsc, escParams := evalNoEscape(ff)
		for _, a := range exp.Attrs {
			switch a {
			case AttrNoSuspend:
				if ff.MaySuspend() {
					failures = append(failures, fmt.Sprintf("%s failed NoSuspend: MaySuspend=true", exp.Sym))
				}
			case AttrNoAlloc:
				if ff.MayAlloc() {
					failures = append(failures, fmt.Sprintf("%s failed NoAlloc: MayAlloc=true", exp.Sym))
				}
			case AttrNoEscape:
				if !noEsc {
					failures = append(failures, fmt.Sprintf("%s failed NoEscape: escaping params=%v", exp.Sym, escParams))
				}
			case AttrNoPanic:
				if ff.MayPanic() {
					failures = append(failures, fmt.Sprintf("%s failed NoPanic: MayPanic=true", exp.Sym))
				}
			case AttrNoSafepoint:
				if ff.MaySafepoint() {
					failures = append(failures, fmt.Sprintf("%s failed NoSafepoint: MaySafepoint=true", exp.Sym))
				}
			case AttrPureLeaf:
				if !ff.IsPureLeaf() || ff.MaySuspend() || ff.MaySafepoint() || ff.MayAlloc() {
					failures = append(failures, fmt.Sprintf("%s failed PureLeaf: IsPureLeaf=%v MaySuspend=%v MaySafepoint=%v MayAlloc=%v",
						exp.Sym, ff.IsPureLeaf(), ff.MaySuspend(), ff.MaySafepoint(), ff.MayAlloc()))
				}
			}
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("attribute assertion failed (%d violation(s)):\n  %s", len(failures), strings.Join(failures, "\n  "))
}

// Format renders a deterministic human- and CI-readable summary of analyzed
// function attributes. When pkgFilter is non-empty, only functions belonging to
// listed package paths are printed.
func (r *AttrReport) Format(pkgFilter map[string]bool, verbose bool) string {
	if r == nil || len(r.Funcs) == 0 {
		return ""
	}
	syms := make([]string, 0, len(r.Funcs))
	for sym, fr := range r.Funcs {
		if !fr.Reachable {
			continue
		}
		if len(pkgFilter) > 0 && !pkgFilter[fr.PkgPath] {
			continue
		}
		syms = append(syms, sym)
	}
	slices.Sort(syms)
	var b strings.Builder
	for _, sym := range syms {
		fr := r.Funcs[sym]
		attrs := fr.Attrs()
		attrStr := "(none)"
		if len(attrs) > 0 {
			attrStr = strings.Join(attrs, ",")
		}
		fmt.Fprintf(&b, "%s\t[%s]\n", sym, attrStr)
		if verbose {
			if !fr.NoSuspend && len(fr.SuspendChain) > 0 {
				fmt.Fprintf(&b, "  may_suspend: %s\n", strings.Join(fr.SuspendChain, " -> "))
			}
			if !fr.NoAlloc && len(fr.AllocChain) > 0 {
				fmt.Fprintf(&b, "  may_alloc: %s\n", strings.Join(fr.AllocChain, " -> "))
			}
			if !fr.NoEscape {
				fmt.Fprintf(&b, "  escapes: %s\n", fr.ExplainViolation(AttrNoEscape))
			}
			if !fr.NoSafepoint && len(fr.SafepointChain) > 0 {
				fmt.Fprintf(&b, "  may_safepoint: %s\n", strings.Join(fr.SafepointChain, " -> "))
			}
			if !fr.NoPanic && len(fr.PanicChain) > 0 {
				fmt.Fprintf(&b, "  may_panic: %s\n", strings.Join(fr.PanicChain, " -> "))
			}
		}
	}
	return b.String()
}

type attrTraceKind uint8

const (
	attrTraceAlloc attrTraceKind = iota + 1
	attrTraceSafepoint
	attrTracePanic
)

type attrProvenance struct {
	reason map[string]string
	next   map[string]string
}

func (p *attrProvenance) chain(sym string) []string {
	if p == nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool, 8)
	cur := "fn:" + sym
	for len(out) < 32 && cur != "" && !seen[cur] {
		seen[cur] = true
		reason := p.reason[cur]
		if reason == "" {
			break
		}
		out = append(out, cur+" ["+reason+"]")
		cur = p.next[cur]
	}
	return out
}

type attrTraceSet struct {
	alloc     *attrProvenance
	safepoint *attrProvenance
	panic     *attrProvenance
}

func (a *analyzeState) recordAttrProvenance(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	funcSigIdx closedFuncSigIndex,
) {
	a.attrTrace.alloc = a.traceSafepointFamily(reachFuncs, funcID, calledSlots, funcSigIdx, attrTraceAlloc)
	a.attrTrace.safepoint = a.traceSafepointFamily(reachFuncs, funcID, calledSlots, funcSigIdx, attrTraceSafepoint)
	a.attrTrace.panic = a.traceSafepointFamily(reachFuncs, funcID, calledSlots, funcSigIdx, attrTracePanic)
}

// traceSafepointFamily computes exact shortest-path provenance for MayAlloc,
// MaySafepoint, or MayPanic over the same call/slot/indirect graph used by
// solveSafepointAndPanic.
func (a *analyzeState) traceSafepointFamily(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	funcSigIdx closedFuncSigIndex,
	kind attrTraceKind,
) *attrProvenance {
	facts := a.pf

	prov := &attrProvenance{
		reason: make(map[string]string),
		next:   make(map[string]string),
	}
	type revEdge struct {
		parent string
		label  string
	}
	rev := make(map[string][]revEdge)
	var queue []string
	seed := func(node, why string) {
		if _, ok := prov.reason[node]; !ok {
			prov.reason[node] = why
			queue = append(queue, node)
		}
	}

	// Seed interface slots & record reverse edges.
	for _, sl := range calledSlots {
		snode := "slot:" + sl
		targets := a.sortedSlotTargets[sl]
		if a.slotHasEmbeddedDeleg[sl] {
			seed(snode, "embedded interface delegation")
		} else if len(targets) == 0 {
			seed(snode, "no closed-world concrete target")
		}
		for _, tgt := range targets {
			if _, ok := funcID[tgt]; ok {
				rev["fn:"+tgt] = append(rev["fn:"+tgt], revEdge{parent: snode, label: "impl " + tgt})
			} else {
				seed(snode, "unresolved impl "+tgt)
			}
		}
		for emb := range a.slotDelegations[sl] {
			rev["slot:"+emb] = append(rev["slot:"+emb], revEdge{parent: snode, label: "delegates to " + emb})
		}
	}

	// Seed indirect signatures & record reverse edges.
	for _, sk := range funcSigIdx.sigs {
		gnode := "sig:" + sk
		if kind == attrTraceSafepoint {
			seed(gnode, "indirect function call")
		} else if funcSigIdx.unknown[sk] {
			seed(gnode, "open indirect signature")
		} else {
			for _, tid := range funcSigIdx.targets[sk] {
				tgt := reachFuncs[tid].fs.Sym
				rev["fn:"+tgt] = append(rev["fn:"+tgt], revEdge{parent: gnode, label: "target " + tgt})
			}
		}
	}

	// Seed direct local causes & record function reverse edges.
	for _, rec := range reachFuncs {
		fs := rec.fs
		fnode := "fn:" + fs.Sym
		if isPureStdIntrinsic(fs.Sym) {
			continue
		}
		if fs.IsDecl && isArchSIMDIntrinsic(fs.Sym) {
			if kind == attrTracePanic && isArchSIMDMayPanic(fs.Sym) {
				seed(fnode, "SIMD intrinsic trap")
			}
			continue
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]
		s := a.pkgByPath[rec.pkgPath]
		switch kind {
		case attrTraceAlloc:
			if fs.LocalAlloc {
				seed(fnode, "local heap allocation")
			}
		case attrTraceSafepoint:
			if fs.LocalSafepoint {
				seed(fnode, "local GC safepoint")
			} else if fs.LocalSuspend {
				seed(fnode, "local suspend point")
			} else if facts.loopPreemptActive && !fs.IsDecl && fs.HasLoop &&
				!fs.SuppressLoopPreempt && !a.pkgSuppressLoopPreempt[rec.pkgPath] {
				seed(fnode, "loop preemption poll")
			}
		case attrTracePanic:
			if fs.LocalMayPanic {
				seed(fnode, "local panic/trap/check")
			} else if s == nil || s.Reach == nil {
				seed(fnode, "missing package reach summary")
			}
		}
		if fs.HasIndirectCall {
			seed(fnode, "unresolved indirect call")
		} else if fs.ParamCallMask != 0 {
			seed(fnode, "calls callback parameter")
		} else if len(fs.ParamIfaceCalls) > 0 {
			seed(fnode, "calls interface parameter")
		} else if len(fs.FactoryClosureCalls) > 0 || fs.FactoryOwnerParamMask != 0 {
			seed(fnode, "calls factory closure")
		} else if len(fs.GlobalFuncCalls) > 0 {
			seed(fnode, "calls mutable global func")
		}

		for _, c := range fs.DirectCalls {
			if c == "" || isPureStdIntrinsic(c) {
				continue
			}
			if goir.IsNoReturnTrapSym(c) {
				if kind == attrTraceSafepoint {
					seed(fnode, "trap call "+c)
				} else if kind == attrTracePanic && goir.IsDirectPanicTrapSym(c) {
					seed(fnode, "direct panic trap "+c)
				}
				continue
			}
			if _, ok := funcID[c]; ok {
				rev["fn:"+c] = append(rev["fn:"+c], revEdge{parent: fnode, label: "calls " + c})
			} else if isArchSIMDIntrinsic(c) {
				if kind == attrTracePanic && isArchSIMDMayPanic(c) {
					seed(fnode, "SIMD intrinsic trap "+c)
				}
			} else {
				seed(fnode, "unresolved call "+c)
			}
		}
		for _, sl := range fs.IfaceCallSlots {
			if sl == "" {
				continue
			}
			if a.opts.PluginHostOpenWorld || isShared {
				seed(fnode, "open-world iface call "+sl)
			} else {
				rev["slot:"+sl] = append(rev["slot:"+sl], revEdge{parent: fnode, label: "iface call " + sl})
			}
		}
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" {
				continue
			}
			if isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
				if kind != attrTraceAlloc {
					seed(fnode, "runtime indirect hook "+sk)
				}
				continue
			}
			if !funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" {
				seed(fnode, "open indirect call "+sk)
			} else {
				rev["sig:"+sk] = append(rev["sig:"+sk], revEdge{parent: fnode, label: "indirect call " + sk})
			}
		}
	}

	// Shortest-path BFS from local seeds outward to callers.
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, e := range rev[cur] {
			if _, ok := prov.reason[e.parent]; !ok {
				prov.reason[e.parent] = e.label
				prov.next[e.parent] = cur
				queue = append(queue, e.parent)
			}
		}
	}
	return prov
}
