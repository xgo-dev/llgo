package ipa

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

type diagTrace struct {
	runtimeSeeds      map[string][]string
	runtimeSeedSeen   map[string]map[string]bool
	mayAtomic         map[string]bool
	atomicProv        *attrProvenance
	pkgInternalReason map[string]string
}

func newDiagTrace() *diagTrace {
	return &diagTrace{
		runtimeSeeds:      make(map[string][]string, 16),
		runtimeSeedSeen:   make(map[string]map[string]bool, 16),
		pkgInternalReason: make(map[string]string),
	}
}

func (d *diagTrace) recordRuntimeSeed(tag, sym string) {
	if d == nil || tag == "" || sym == "" {
		return
	}
	seen := d.runtimeSeedSeen[tag]
	if seen == nil {
		seen = make(map[string]bool)
		d.runtimeSeedSeen[tag] = seen
	}
	if seen[sym] {
		return
	}
	seen[sym] = true
	d.runtimeSeeds[tag] = append(d.runtimeSeeds[tag], sym)
}

func (d *diagTrace) recordPkgInternalReason(sym, reason string) {
	if d == nil || sym == "" || reason == "" {
		return
	}
	d.pkgInternalReason[sym] = reason
}

func (a *analyzeState) recordAtomicDiag(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
	mayAt []bool,
	pairs []revEdgePair,
) {
	numFuncs := len(reachFuncs)
	slotBase := numFuncs
	sigBase := numFuncs + len(calledSlots)
	total := sigBase + len(funcSigIdx.sigs)

	reasons := make([]string, total)
	nextID := make([]int32, total)
	for i := range nextID {
		nextID[i] = -1
	}
	var queue []int
	seed := func(id int, reason string) {
		if id < 0 || id >= total || reasons[id] != "" {
			return
		}
		reasons[id] = reason
		queue = append(queue, id)
	}

	for si, sl := range calledSlots {
		nid := slotBase + si
		targets := a.sortedSlotTargets[sl]
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] && a.anyMissingReach {
			seed(nid, "missing-reach-empty-slot")
		}
		for _, tgt := range targets {
			if _, ok := funcID[tgt]; !ok {
				seed(nid, "unresolved impl "+tgt)
			}
		}
	}
	for gi, sk := range funcSigIdx.sigs {
		if funcSigIdx.unknown[sk] {
			seed(sigBase+gi, "open indirect signature")
		}
	}
	for uid, rec := range reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
			continue
		}
		if rec.pkgPath == "runtime" {
			if isRuntimeSyncPollSym(fs.Sym) {
				seed(uid, "runtime sync poll")
			}
			continue
		}
		switch {
		case fs.HasAtomicOp:
			seed(uid, "local atomic op")
		case fs.HasIndirectCall:
			seed(uid, "unresolved indirect call")
		case fs.FactoryOwnerParamMask != 0:
			seed(uid, "factory callback")
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]
		for _, c := range fs.DirectCalls {
			if c == "" || isPureStdIntrinsic(c) || goir.IsNoReturnTrapSym(c) || isArchSIMDIntrinsic(c) {
				continue
			}
			if _, ok := funcID[c]; !ok {
				seed(uid, "unresolved call "+c)
			}
		}
		if a.isOpenIfaceWorld() || isShared {
			if len(fs.IfaceCallSlots) > 0 {
				seed(uid, "open-world iface call "+fs.IfaceCallSlots[0])
			} else if len(fs.ParamIfaceCalls) > 0 {
				seed(uid, "open-world iface call "+fs.ParamIfaceCalls[0].SlotKey)
			}
		}
		if (!funcSigIdx.enabled || isShared) && len(fs.IndirectCallSigs) > 0 {
			seed(uid, "open indirect call "+fs.IndirectCallSigs[0])
		}
	}
	nodeName := func(nid int) string {
		if nid < slotBase {
			return "fn:" + reachFuncs[nid].fs.Sym
		}
		if nid < sigBase {
			return "slot:" + calledSlots[nid-slotBase]
		}
		return "sig:" + funcSigIdx.sigs[nid-sigBase]
	}
	edgeLabel := func(src int) string {
		if src < slotBase {
			return "calls " + reachFuncs[src].fs.Sym
		}
		if src < sigBase {
			return "iface " + calledSlots[src-slotBase]
		}
		return "indirect " + funcSigIdx.sigs[src-sigBase]
	}

	csr := buildRevCSR(total, pairs)
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		lbl := edgeLabel(cur)
		for _, p32 := range csr.parents(cur) {
			p := int(p32)
			if reasons[p] == "" {
				reasons[p] = lbl
				nextID[p] = int32(cur)
				queue = append(queue, p)
			}
		}
	}
	for id := range total {
		if mayAt[id] && reasons[id] == "" {
			reasons[id] = "conservative atomic"
			queue = append(queue, id)
		}
	}

	mayAtMap := make(map[string]bool, numFuncs)
	prov := &attrProvenance{
		reason: make(map[string]string, len(queue)),
		next:   make(map[string]string, len(queue)),
	}
	for uid, rec := range reachFuncs {
		if mayAt[uid] {
			mayAtMap[rec.fs.Sym] = true
		}
	}
	for _, id := range queue {
		name := nodeName(id)
		prov.reason[name] = reasons[id]
		if nextID[id] >= 0 {
			prov.next[name] = nodeName(int(nextID[id]))
		}
	}
	a.diag.mayAtomic = mayAtMap
	a.diag.atomicProv = prov
}

// IfaceSlotDiag describes whole-program interface devirtualization and
// suspension/panic facts for one interface method slot.
type IfaceSlotDiag struct {
	SlotKey          string   `json:"slot_key"`
	Dispatch         string   `json:"dispatch"`
	Targets          []string `json:"targets,omitempty"`
	SuspendTargets   []string `json:"suspend_targets,omitempty"`
	NoDevirt         bool     `json:"no_devirt,omitempty"`
	HasEmbeddedDeleg bool     `json:"has_embedded_deleg,omitempty"`
	Delegations      []string `json:"delegations,omitempty"`
	MaySuspend       bool     `json:"may_suspend"`
	MayPanic         bool     `json:"may_panic"`
	MayRecover       bool     `json:"may_recover"`
	EscapeKnown      bool     `json:"escape_known"`
	SuspendChain     []string `json:"suspend_chain,omitempty"`
	Callers          []string `json:"callers,omitempty"`
}

// FuncDiag contains complete IPA attributes, reachability provenance, causal
// attribute chains, and interface call sites for one function symbol.
type FuncDiag struct {
	Sym               string   `json:"sym"`
	PkgPath           string   `json:"pkg_path"`
	Reachable         bool     `json:"reachable"`
	MaySuspend        bool     `json:"may_suspend"`
	BaseMaySuspend    bool     `json:"base_may_suspend"`
	ParamSuspendMask  uint64   `json:"param_suspend_mask,omitempty"`
	MaySafepoint      bool     `json:"may_safepoint"`
	MayPanic          bool     `json:"may_panic"`
	MayRecover        bool     `json:"may_recover"`
	MayAlloc          bool     `json:"may_alloc"`
	MayAtomic         bool     `json:"may_atomic"`
	PureLeaf          bool     `json:"pure_leaf"`
	NoEscape          bool     `json:"no_escape"`
	PkgInternal       bool     `json:"pkg_internal"`
	PkgInternalReason string   `json:"pkg_internal_reason,omitempty"`
	ParamCount        int      `json:"param_count,omitempty"`
	EscapingParams    []int    `json:"escaping_params,omitempty"`
	SuspendSeed       string   `json:"suspend_seed,omitempty"`
	ReachChain        []string `json:"reach_chain,omitempty"`
	SuspendChain      []string `json:"suspend_chain,omitempty"`
	SafepointChain    []string `json:"safepoint_chain,omitempty"`
	PanicChain        []string `json:"panic_chain,omitempty"`
	RecoverChain      []string `json:"recover_chain,omitempty"`
	AllocChain        []string `json:"alloc_chain,omitempty"`
	AtomicChain       []string `json:"atomic_chain,omitempty"`
	IfaceCallSlots    []string `json:"iface_call_slots,omitempty"`
}

// PkgDiag summarizes package reachability and IPA metrics for one package.
type PkgDiag struct {
	PkgPath        string   `json:"pkg_path"`
	Reachable      bool     `json:"reachable"`
	ReachableInit  bool     `json:"reachable_init"`
	InitPure       bool     `json:"init_pure"`
	KeepAllSafeStd bool     `json:"keep_all_safe_std,omitempty"`
	ReachChain     []string `json:"reach_chain,omitempty"`
	FuncCount      int      `json:"func_count"`
	SuspendCount   int      `json:"suspend_count"`
}

// CapsDiag exposes whole-program capability flags alongside causal triggers.
type CapsDiag struct {
	ProgramCaps
	NeedsAllMethodTables     bool     `json:"needs_all_method_tables"`
	MethodMetadataObservable bool     `json:"method_metadata_observable"`
	ClosedTypeDomain         bool     `json:"closed_type_domain"`
	LoopPreemptActive        bool     `json:"loop_preempt_active"`
	HasCCallback             bool     `json:"has_c_callback"`
	VisibleTypeCount         int      `json:"visible_type_count"`
	LiveMethodNameCount      int      `json:"live_method_name_count"`
	ReflectTriggers          []string `json:"reflect_triggers,omitempty"`
	MethodMetadataTriggers   []string `json:"method_metadata_triggers,omitempty"`
	DynamicIfaceTriggers     []string `json:"dynamic_iface_triggers,omitempty"`
	TypeLinksTriggers        []string `json:"typelinks_triggers,omitempty"`
	GoSpawnTriggers          []string `json:"gospawn_triggers,omitempty"`
	ConcurrencyTriggers      []string `json:"concurrency_triggers,omitempty"`
}

// TaintHub summarizes a single leaf taint root or intermediate hub node ranked
// by how many reachable functions trace their attribute back to it.
type TaintHub struct {
	Node          string   `json:"node"`
	Kind          string   `json:"kind"`
	Reason        string   `json:"reason,omitempty"`
	AffectedCount int      `json:"affected_count"`
	SampleCallers []string `json:"sample_callers,omitempty"`
}

// ProgramDiag is the complete, lazily computed whole-program IPA explanation
// report powering `llgo ipa --why` and `llgo size --why`.
type ProgramDiag struct {
	Facts      *ProgramFacts
	AttrReport *AttrReport
	Caps       CapsDiag
	Funcs      map[string]*FuncDiag
	Pkgs       map[string]*PkgDiag
	IfaceSlots map[string]*IfaceSlotDiag
}

// ExplainProgram runs whole-program IPA with full provenance tracing across
// reachability, MaySuspend, MaySafepoint, MayPanic, MayRecover, MayAlloc,
// MayAtomic, PkgInternal, escape facts, interface devirtualization, and
// capability triggers.
func ExplainProgram(summaries []*goir.RawSummary, opts PlanOptions) *ProgramDiag {
	suspTrace := newMaySuspendTrace()
	at := &attrTraceSet{}
	dt := newDiagTrace()
	a := runAnalyzeState(summaries, opts, suspTrace, at, dt)
	attrRep := buildAttrReport(a, summaries, suspTrace, at)
	rp, caps := a.buildReachAndCapsDiag()

	pd := &ProgramDiag{
		Facts:      a.pf,
		AttrReport: attrRep,
		Caps:       caps,
		Funcs:      make(map[string]*FuncDiag, len(a.pf.funcs)),
		Pkgs:       make(map[string]*PkgDiag, len(a.sortedPkgPaths)),
		IfaceSlots: make(map[string]*IfaceSlotDiag, len(a.pf.ifaceSlots)),
	}

	slotCallers := make(map[string][]string)
	for sym, ff := range a.pf.funcs {
		fr := attrRep.Funcs[sym]
		pkgPath := ""
		if fr != nil {
			pkgPath = fr.PkgPath
		}
		fd := &FuncDiag{
			Sym:               sym,
			PkgPath:           pkgPath,
			Reachable:         ff.Reachable(),
			MaySuspend:        ff.Reachable() && ff.MaySuspend(),
			BaseMaySuspend:    ff.Reachable() && ff.BaseMaySuspend(),
			ParamSuspendMask:  ff.ParamSuspendMask(),
			MaySafepoint:      ff.Reachable() && ff.MaySafepoint(),
			MayPanic:          ff.Reachable() && ff.MayPanic(),
			MayRecover:        ff.Reachable() && ff.MayRecover(),
			MayAlloc:          ff.Reachable() && ff.MayAlloc(),
			MayAtomic:         ff.Reachable() && dt.mayAtomic[sym],
			PureLeaf:          ff.Reachable() && ff.IsPureLeaf() && !ff.MaySuspend() && !ff.MaySafepoint() && !ff.MayAlloc(),
			PkgInternal:       ff.Reachable() && ff.PkgInternal(),
			PkgInternalReason: dt.pkgInternalReason[sym],
			ParamCount:        ff.ParamCount(),
			SuspendSeed:       suspTrace.funcSeeds[sym],
		}
		if fr != nil {
			fd.NoEscape = fr.NoEscape
			fd.EscapingParams = fr.EscapingParams
			fd.SuspendChain = fr.SuspendChain
			fd.SafepointChain = fr.SafepointChain
			fd.PanicChain = fr.PanicChain
			fd.RecoverChain = fr.RecoverChain
			fd.AllocChain = fr.AllocChain
		}
		if ff.Reachable() {
			fd.ReachChain = rp.chain("fn:" + sym)
			if fd.MayAtomic && dt.atomicProv != nil {
				fd.AtomicChain = dt.atomicProv.chain(sym)
			}
			if rec, ok := a.funcBySym[sym]; ok && rec.fs != nil {
				slots := collectFuncIfaceSlots(rec.fs)
				fd.IfaceCallSlots = slots
				for _, sl := range slots {
					slotCallers[sl] = append(slotCallers[sl], sym)
				}
			}
		}
		pd.Funcs[sym] = fd
	}

	for _, pkgPath := range a.sortedPkgPaths {
		pkf, _ := a.pf.PkgFacts(pkgPath)
		p := &PkgDiag{
			PkgPath:        pkgPath,
			Reachable:      pkf.Reachable,
			ReachableInit:  pkf.ReachableInit,
			InitPure:       pkf.InitPure,
			KeepAllSafeStd: pkf.KeepAllSafeStd,
		}
		if pkf.Reachable {
			p.ReachChain = rp.chain("pkg:" + pkgPath)
		}
		pd.Pkgs[pkgPath] = p
	}
	for _, fd := range pd.Funcs {
		if !fd.Reachable || fd.PkgPath == "" {
			continue
		}
		if p := pd.Pkgs[fd.PkgPath]; p != nil {
			p.FuncCount++
			if fd.MaySuspend {
				p.SuspendCount++
			}
		}
	}

	slotKeys := make(map[string]struct{}, len(a.pf.ifaceSlots)+len(a.slotCalled)+len(a.sortedSlotTargets))
	for sl := range a.pf.ifaceSlots {
		slotKeys[sl] = struct{}{}
	}
	for sl := range a.slotCalled {
		slotKeys[sl] = struct{}{}
	}
	for sl := range a.sortedSlotTargets {
		slotKeys[sl] = struct{}{}
	}
	suspRep := &MaySuspendReport{
		Facts:      a.pf,
		funcReason: suspTrace.funcReason,
		funcNext:   suspTrace.funcNext,
		slotReason: suspTrace.slotReason,
		slotNext:   suspTrace.slotNext,
		sigReason:  suspTrace.sigReason,
		sigNext:    suspTrace.sigNext,
		funcSeeds:  suspTrace.funcSeeds,
	}
	for sl := range slotKeys {
		sf := a.pf.IfaceSlot(sl)
		targets := slices.Clone(a.sortedSlotTargets[sl])
		var suspTargets []string
		for _, tgt := range targets {
			if a.pf.Func(tgt).MaySuspend() {
				suspTargets = append(suspTargets, tgt)
			}
		}
		var delegs []string
		if dset := a.slotDelegations[sl]; len(dset) > 0 {
			for emb := range dset {
				delegs = append(delegs, emb)
			}
			slices.Sort(delegs)
		}
		callers := slotCallers[sl]
		slices.Sort(callers)
		callers = slices.Compact(callers)

		dispatch := classifySlotDispatch(a.isOpenIfaceWorld(), a.slotNoDevirt[sl], a.slotHasEmbeddedDeleg[sl], targets)
		sd := &IfaceSlotDiag{
			SlotKey:          sl,
			Dispatch:         dispatch,
			Targets:          targets,
			SuspendTargets:   suspTargets,
			NoDevirt:         a.slotNoDevirt[sl],
			HasEmbeddedDeleg: a.slotHasEmbeddedDeleg[sl],
			Delegations:      delegs,
			MaySuspend:       sf.MaySuspend(),
			MayPanic:         sf.MayPanic(),
			MayRecover:       sf.MayRecover(),
			EscapeKnown:      sf.Escape().Known(),
			Callers:          callers,
		}
		if sf.MaySuspend() {
			sd.SuspendChain = slotSuspendChain(suspRep, sl)
		}
		pd.IfaceSlots[sl] = sd
	}

	return pd
}

func collectFuncIfaceSlots(fs *goir.FuncSummary) []string {
	total := len(fs.IfaceCallSlots) + len(fs.ParamIfaceCalls) + len(fs.GlobalIfaceCalls)
	if total == 0 {
		return nil
	}
	out := make([]string, 0, total)
	for _, sl := range fs.IfaceCallSlots {
		if sl != "" {
			out = append(out, sl)
		}
	}
	for _, pic := range fs.ParamIfaceCalls {
		if pic.SlotKey != "" {
			out = append(out, pic.SlotKey)
		}
	}
	for _, gic := range fs.GlobalIfaceCalls {
		if gic.SlotKey != "" {
			out = append(out, gic.SlotKey)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func classifySlotDispatch(openWorld, noDevirt, hasDeleg bool, targets []string) string {
	switch {
	case openWorld:
		return "open-world"
	case hasDeleg:
		return "delegated"
	case len(targets) == 0:
		return "unimplemented"
	case noDevirt:
		return "polymorphic-no-devirt"
	case len(targets) == 1:
		return "monomorphic"
	case len(targets) == 2:
		return "bimorphic"
	default:
		return "polymorphic"
	}
}

func slotSuspendChain(r *MaySuspendReport, slot string) []string {
	if r == nil || slot == "" {
		return nil
	}
	var out []string
	seen := make(map[string]bool, 8)
	cur := "slot:" + slot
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

// Func returns the FuncDiag for sym, or nil if unknown.
func (d *ProgramDiag) Func(sym string) *FuncDiag {
	if d == nil {
		return nil
	}
	return d.Funcs[sym]
}

// Pkg returns the PkgDiag for pkgPath, or nil if unknown.
func (d *ProgramDiag) Pkg(pkgPath string) *PkgDiag {
	if d == nil {
		return nil
	}
	return d.Pkgs[pkgPath]
}
