package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/sizereport"
)

type ipaCLIFlags struct {
	cliFlags
	why     bool
	funcPat string
	pkgPat  string
	attr    string
	top     int
	all     bool
	format  string
	jsonOut bool
}

func (f *ipaCLIFlags) bind(fs *flag.FlagSet) {
	f.cliFlags.bindWithOutput(fs, false)
	fs.BoolVar(&f.why, "why", false, "print exact causal propagation chains, interface receiver sets, and capability triggers")
	fs.StringVar(&f.funcPat, "func", "", "filter functions by symbol substring or glob pattern")
	fs.StringVar(&f.pkgPat, "pkg", "", "filter functions by package substring or glob pattern")
	fs.StringVar(&f.attr, "attr", "", "filter functions by IPA attribute (MaySuspend|NoSuspend, MaySafepoint|NoSafepoint, MayPanic|NoPanic, MayRecover|NoRecover, MayBareRecover|NoBareRecover, DeferBareRecover|NoDeferBareRecover, MayAlloc|NoAlloc, MayAtomic|NoAtomic, PureLeaf, NoEscape|MayEscape, PkgInternal)")
	fs.IntVar(&f.top, "top", 20, "maximum functions and taint hubs to display (0 for all)")
	fs.BoolVar(&f.all, "all", false, "include all reachable packages instead of only the entry package when no filter is specified")
	fs.StringVar(&f.format, "format", "", "output format: text or json (default: text)")
	fs.BoolVar(&f.jsonOut, "json", false, "shorthand for -format=json")
}

func ipaCommand() cliCommand {
	return cliCommand{
		name:    "ipa",
		usage:   "llgo ipa [-why] [-func pattern] [-pkg pattern] [-attr name] [-top N] [-all] [-format text|json] [-json] [build flags] [packages]",
		summary: "inspect whole-program IPA facts and causal propagation chains",
		long:    "Run whole-program interprocedural analysis (without LLVM codegen) and report function attributes (MaySuspend, MaySafepoint, MayPanic, MayRecover, MayBareRecover, DeferBareRecover, MayAlloc, MayAtomic, PureLeaf, NoEscape, PkgInternal), interface devirtualization receiver sets, and aggregate taint hubs. Pass -why for exact causal propagation chains.",
		run: func(workDir string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
			return runIPA(workDir, args, stdout, stderr)
		},
		bindFlags: func(fs *flag.FlagSet) {
			var fl ipaCLIFlags
			fl.bind(fs)
		},
	}
}

func runIPA(preWorkDir string, args []string, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ipa: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo ipa: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("ipa", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl ipaCLIFlags
	fl.bind(fs)
	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		fmt.Fprintf(stderr, "llgo ipa: %v\n", err)
		return 2
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fl.top < 0 {
		fmt.Fprintf(stderr, "llgo ipa: -top must be >= 0 (got %d)\n", fl.top)
		return 2
	}
	normFmt, err := resolveDiagFormat(fl.format, fl.jsonOut)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ipa: %v\n", err)
		return 2
	}
	taintAttr := "MaySuspend"
	if strings.TrimSpace(fl.attr) != "" {
		canon, _, aerr := ipa.NormalizeDiagAttr(fl.attr)
		if aerr != nil {
			fmt.Fprintf(stderr, "llgo ipa: %v\n", aerr)
			return 2
		}
		switch canon {
		case "MaySuspend", "MaySafepoint", "MayPanic", "MayRecover", "MayBareRecover", "MayAlloc", "MayAtomic":
			taintAttr = canon
		}
	}

	cfg, err := fl.toBuildConfigWithEnv(wd, true, fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ipa: %v\n", err)
		return 1
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"."}
	}
	drv, err := newDriverForBuildConfig(&cfg, fileEnv, wd)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ipa: %v\n", err)
		return 1
	}
	defer drv.Close()

	diag, entryPkg, metrics, err := drv.InspectProgramDiag(context.Background(), cfg, patterns...)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ipa: %v\n", err)
		return 1
	}
	if fl.verbose {
		printMetrics(stderr, metrics)
	}

	view := buildIPADiagView(diag, entryPkg, taintAttr, &fl)
	if err := renderIPAOutput(stdout, view, normFmt); err != nil {
		fmt.Fprintf(stderr, "llgo ipa: %v\n", err)
		return 1
	}
	return 0
}

type ipaCountsView struct {
	ReachablePackages  int `json:"reachable_packages"`
	TotalPackages      int `json:"total_packages"`
	ReachableFunctions int `json:"reachable_functions"`
	TotalFunctions     int `json:"total_functions"`
	MaySuspend         int `json:"may_suspend"`
	MaySafepoint       int `json:"may_safepoint"`
	MayPanic           int `json:"may_panic"`
	MayRecover         int `json:"may_recover"`
	MayBareRecover     int `json:"may_bare_recover"`
	DeferBareRecover   int `json:"defer_bare_recover"`
	MayAlloc           int `json:"may_alloc"`
	MayAtomic          int `json:"may_atomic"`
	PureLeaf           int `json:"pure_leaf"`
	NoEscape           int `json:"no_escape"`
	PkgInternal        int `json:"pkg_internal"`
}

type ipaDispatchCounts struct {
	Total         int `json:"total"`
	Monomorphic   int `json:"monomorphic"`
	Bimorphic     int `json:"bimorphic"`
	Polymorphic   int `json:"polymorphic"`
	Delegated     int `json:"delegated"`
	OpenWorld     int `json:"open_world"`
	Unimplemented int `json:"unimplemented"`
}

type ipaFuncView struct {
	Sym               string              `json:"sym"`
	PkgPath           string              `json:"pkg_path"`
	Attrs             []string            `json:"attrs"`
	MaySuspend        bool                `json:"may_suspend"`
	MaySafepoint      bool                `json:"may_safepoint"`
	MayPanic          bool                `json:"may_panic"`
	MayRecover        bool                `json:"may_recover"`
	MayBareRecover    bool                `json:"may_bare_recover"`
	DeferBareRecover  bool                `json:"defer_bare_recover"`
	MayAlloc          bool                `json:"may_alloc"`
	MayAtomic         bool                `json:"may_atomic"`
	PureLeaf          bool                `json:"pure_leaf"`
	NoEscape          bool                `json:"no_escape"`
	PkgInternal       bool                `json:"pkg_internal"`
	PkgInternalReason string              `json:"pkg_internal_reason,omitempty"`
	EscapingParams    []int               `json:"escaping_params,omitempty"`
	ReachChain        []string            `json:"reach_chain,omitempty"`
	SuspendChain      []string            `json:"suspend_chain,omitempty"`
	SafepointChain    []string            `json:"safepoint_chain,omitempty"`
	PanicChain        []string            `json:"panic_chain,omitempty"`
	RecoverChain      []string            `json:"recover_chain,omitempty"`
	BareRecoverChain  []string            `json:"bare_recover_chain,omitempty"`
	AllocChain        []string            `json:"alloc_chain,omitempty"`
	AtomicChain       []string            `json:"atomic_chain,omitempty"`
	IfaceCalls        []ipa.IfaceSlotDiag `json:"iface_calls,omitempty"`
}

type ipaDiagView struct {
	Version        int                 `json:"version"`
	EntryPackage   string              `json:"entry_package"`
	Why            bool                `json:"why"`
	TaintAttr      string              `json:"taint_attr"`
	Summary        ipaCountsView       `json:"summary"`
	Dispatch       ipaDispatchCounts   `json:"dispatch"`
	Caps           ipa.CapsDiag        `json:"caps"`
	TaintRoots     []ipa.TaintHub      `json:"taint_roots,omitempty"`
	TaintHubs      []ipa.TaintHub      `json:"taint_hubs,omitempty"`
	IfaceSlots     []ipa.IfaceSlotDiag `json:"iface_slots,omitempty"`
	Functions      []ipaFuncView       `json:"functions,omitempty"`
	TotalMatched   int                 `json:"total_matched"`
	SelectedFilter string              `json:"selected_filter,omitempty"`
}

func buildIPADiagView(diag *ipa.ProgramDiag, entryPkg, taintAttr string, fl *ipaCLIFlags) *ipaDiagView {
	view := &ipaDiagView{
		Version:      1,
		EntryPackage: entryPkg,
		Why:          fl.why,
		TaintAttr:    taintAttr,
		Caps:         diag.Caps,
	}

	view.Summary.TotalPackages = len(diag.Pkgs)
	for _, p := range diag.Pkgs {
		if p.Reachable {
			view.Summary.ReachablePackages++
		}
	}

	hasFilter := strings.TrimSpace(fl.funcPat) != "" || strings.TrimSpace(fl.pkgPat) != "" || strings.TrimSpace(fl.attr) != ""
	var matched []*ipa.FuncDiag
	syms := make([]string, 0, len(diag.Funcs))
	for sym := range diag.Funcs {
		syms = append(syms, sym)
	}
	slices.Sort(syms)

	view.Summary.TotalFunctions = len(syms)
	for _, sym := range syms {
		fd := diag.Funcs[sym]
		if !fd.Reachable {
			continue
		}
		view.Summary.ReachableFunctions++
		if fd.MaySuspend {
			view.Summary.MaySuspend++
		}
		if fd.MaySafepoint {
			view.Summary.MaySafepoint++
		}
		if fd.MayPanic {
			view.Summary.MayPanic++
		}
		if fd.MayRecover {
			view.Summary.MayRecover++
		}
		if fd.MayBareRecover {
			view.Summary.MayBareRecover++
		}
		if fd.DeferBareRecover {
			view.Summary.DeferBareRecover++
		}
		if fd.MayAlloc {
			view.Summary.MayAlloc++
		}
		if fd.MayAtomic {
			view.Summary.MayAtomic++
		}
		if fd.PureLeaf {
			view.Summary.PureLeaf++
		}
		if fd.NoEscape {
			view.Summary.NoEscape++
		}
		if fd.PkgInternal {
			view.Summary.PkgInternal++
		}

		if !hasFilter && !fl.all && entryPkg != "" && fd.PkgPath != entryPkg {
			continue
		}
		if fl.pkgPat != "" && !matchDiagPattern(fd.PkgPath, fl.pkgPat) {
			continue
		}
		if fl.funcPat != "" && !matchDiagPattern(fd.Sym, fl.funcPat) {
			continue
		}
		if fl.attr != "" {
			ok, _ := fd.MatchAttr(fl.attr)
			if !ok {
				continue
			}
		}
		matched = append(matched, fd)
	}

	view.TotalMatched = len(matched)
	limit := len(matched)
	if fl.top > 0 && limit > fl.top {
		limit = fl.top
	}
	view.Functions = make([]ipaFuncView, 0, limit)
	for i := range limit {
		fd := matched[i]
		fv := ipaFuncView{
			Sym:              fd.Sym,
			PkgPath:          fd.PkgPath,
			Attrs:            fd.ActiveAttrs(),
			MaySuspend:       fd.MaySuspend,
			MaySafepoint:     fd.MaySafepoint,
			MayPanic:         fd.MayPanic,
			MayRecover:       fd.MayRecover,
			MayBareRecover:   fd.MayBareRecover,
			DeferBareRecover: fd.DeferBareRecover,
			MayAlloc:         fd.MayAlloc,
			MayAtomic:        fd.MayAtomic,
			PureLeaf:         fd.PureLeaf,
			NoEscape:         fd.NoEscape,
			PkgInternal:      fd.PkgInternal,
		}
		if fl.why {
			fv.PkgInternalReason = fd.PkgInternalReason
			fv.EscapingParams = fd.EscapingParams
			fv.ReachChain = fd.ReachChain
			fv.SuspendChain = fd.SuspendChain
			fv.SafepointChain = fd.SafepointChain
			fv.PanicChain = fd.PanicChain
			fv.RecoverChain = fd.RecoverChain
			fv.BareRecoverChain = fd.BareRecoverChain
			fv.AllocChain = fd.AllocChain
			fv.AtomicChain = fd.AtomicChain
			for _, sl := range fd.IfaceCallSlots {
				if sd := diag.IfaceSlots[sl]; sd != nil {
					fv.IfaceCalls = append(fv.IfaceCalls, *sd)
				}
			}
		}
		view.Functions = append(view.Functions, fv)
	}

	// Interface slot summary and top polymorphic / suspending slots.
	var slots []ipa.IfaceSlotDiag
	for _, sd := range diag.IfaceSlots {
		if len(sd.Callers) == 0 {
			continue
		}
		view.Dispatch.Total++
		switch sd.Dispatch {
		case "monomorphic":
			view.Dispatch.Monomorphic++
		case "bimorphic":
			view.Dispatch.Bimorphic++
		case "delegated":
			view.Dispatch.Delegated++
		case "open-world":
			view.Dispatch.OpenWorld++
		case "unimplemented":
			view.Dispatch.Unimplemented++
		default:
			view.Dispatch.Polymorphic++
		}
		slots = append(slots, *sd)
	}
	slices.SortFunc(slots, func(a, b ipa.IfaceSlotDiag) int {
		aSusp, bSusp := 0, 0
		if a.MaySuspend {
			aSusp = 1
		}
		if b.MaySuspend {
			bSusp = 1
		}
		return cmp.Or(
			cmp.Compare(bSusp, aSusp),
			cmp.Compare(len(b.Targets), len(a.Targets)),
			cmp.Compare(len(b.Callers), len(a.Callers)),
			cmp.Compare(a.SlotKey, b.SlotKey),
		)
	})
	if fl.top > 0 && len(slots) > fl.top {
		slots = slots[:fl.top]
	}
	view.IfaceSlots = slots

	view.TaintRoots, view.TaintHubs = diag.TaintHubs(taintAttr, fl.top)
	return view
}

func renderIPAOutput(w io.Writer, v *ipaDiagView, format string) error {
	if format == sizereport.FormatJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	var buf bytes.Buffer
	renderIPAText(&buf, v)
	_, err := w.Write(buf.Bytes())
	return err
}

func renderIPAText(w io.Writer, v *ipaDiagView) {
	s := v.Summary
	fmt.Fprintf(w, "llgo ipa: %s (reachable %d/%d funcs across %d/%d pkgs)\n",
		v.EntryPackage, s.ReachableFunctions, s.TotalFunctions, s.ReachablePackages, s.TotalPackages)
	fmt.Fprintf(w, "  attrs: MaySuspend=%d  MaySafepoint=%d  MayPanic=%d  MayRecover=%d  MayBareRecover=%d  DeferBareRecover=%d  MayAlloc=%d  MayAtomic=%d  PureLeaf=%d  NoEscape=%d  PkgInternal=%d\n",
		s.MaySuspend, s.MaySafepoint, s.MayPanic, s.MayRecover, s.MayBareRecover, s.DeferBareRecover, s.MayAlloc, s.MayAtomic, s.PureLeaf, s.NoEscape, s.PkgInternal)
	d := v.Dispatch
	fmt.Fprintf(w, "  iface: called=%d (mono=%d bi=%d poly=%d delegated=%d open=%d unimpl=%d)\n",
		d.Total, d.Monomorphic, d.Bimorphic, d.Polymorphic, d.Delegated, d.OpenWorld, d.Unimplemented)
	fmt.Fprintf(w, "  caps:  closed_type_domain=%v  loop_preempt=%v  needs_all_method_tables=%v  uses_reflect=%v  has_c_callback=%v\n",
		v.Caps.ClosedTypeDomain, v.Caps.LoopPreemptActive, v.Caps.NeedsAllMethodTables, v.Caps.UsesReflect, v.Caps.HasCCallback)
	if v.Why {
		if len(v.Caps.ReflectTriggers) > 0 {
			fmt.Fprintf(w, "    reflect triggers:      %s\n", strings.Join(v.Caps.ReflectTriggers, ", "))
		}
		if len(v.Caps.DynamicIfaceTriggers) > 0 {
			fmt.Fprintf(w, "    dynamic iface triggers: %s\n", strings.Join(v.Caps.DynamicIfaceTriggers, ", "))
		}
		if len(v.Caps.GoSpawnTriggers) > 0 {
			fmt.Fprintf(w, "    gospawn triggers:      %s\n", strings.Join(v.Caps.GoSpawnTriggers, ", "))
		}
	}

	if len(v.TaintRoots) > 0 {
		fmt.Fprintf(w, "\nTop %s Taint Roots:\n", v.TaintAttr)
		for _, r := range v.TaintRoots {
			sample := ""
			if len(r.SampleCallers) > 0 {
				sample = "  e.g. " + strings.Join(r.SampleCallers, ", ")
			}
			fmt.Fprintf(w, "  %4d funcs <- %s [%s]%s\n", r.AffectedCount, r.Node, r.Reason, sample)
		}
	}
	if len(v.TaintHubs) > 0 {
		fmt.Fprintf(w, "\nTop %s Propagation Hubs:\n", v.TaintAttr)
		for _, h := range v.TaintHubs {
			fmt.Fprintf(w, "  %4d funcs <- %s [%s]\n", h.AffectedCount, h.Node, h.Reason)
		}
	}

	if v.Why && len(v.IfaceSlots) > 0 {
		fmt.Fprintln(w, "\nInterface Call Devirtualization:")
		for _, sl := range v.IfaceSlots {
			fmt.Fprintf(w, "  - %s: %s (%d receiver(s), %d caller(s), MaySuspend=%v)\n",
				sl.SlotKey, sl.Dispatch, len(sl.Targets), len(sl.Callers), sl.MaySuspend)
			if len(sl.Targets) > 0 {
				fmt.Fprintf(w, "      receivers: %s\n", formatReceiverList(sl.Targets, sl.SuspendTargets, 6))
			}
			if sl.MaySuspend && len(sl.SuspendChain) > 0 {
				fmt.Fprintf(w, "      suspend:   %s\n", ipa.FormatProvenanceChain(sl.SuspendChain))
			}
		}
	}

	fmt.Fprintf(w, "\nFunctions (showing %d of %d matched):\n", len(v.Functions), v.TotalMatched)
	if len(v.Functions) == 0 {
		fmt.Fprintln(w, "  (none matched)")
		return
	}
	for _, fn := range v.Functions {
		attrStr := "(none)"
		if len(fn.Attrs) > 0 {
			attrStr = strings.Join(fn.Attrs, ",")
		}
		fmt.Fprintf(w, "  %s\t[%s]\n", fn.Sym, attrStr)
		if !v.Why {
			continue
		}
		if len(fn.ReachChain) > 0 {
			fmt.Fprintf(w, "    reach:        %s\n", strings.Join(fn.ReachChain, " -> "))
		}
		if fn.MaySuspend && len(fn.SuspendChain) > 0 {
			fmt.Fprintf(w, "    MaySuspend:   %s\n", ipa.FormatProvenanceChain(fn.SuspendChain))
		}
		if fn.MaySafepoint && len(fn.SafepointChain) > 0 {
			spStr := ipa.FormatProvenanceChain(fn.SafepointChain)
			if !fn.MaySuspend || spStr != ipa.FormatProvenanceChain(fn.SuspendChain) {
				fmt.Fprintf(w, "    MaySafepoint: %s\n", spStr)
			}
		}
		if fn.MayPanic && len(fn.PanicChain) > 0 {
			fmt.Fprintf(w, "    MayPanic:     %s\n", ipa.FormatProvenanceChain(fn.PanicChain))
		}
		if fn.MayRecover && len(fn.RecoverChain) > 0 {
			fmt.Fprintf(w, "    MayRecover:   %s\n", ipa.FormatProvenanceChain(fn.RecoverChain))
		}
		if fn.MayBareRecover && len(fn.BareRecoverChain) > 0 {
			fmt.Fprintf(w, "    MayBareRec:   %s\n", ipa.FormatProvenanceChain(fn.BareRecoverChain))
		}
		if fn.MayAlloc && len(fn.AllocChain) > 0 {
			fmt.Fprintf(w, "    MayAlloc:     %s\n", ipa.FormatProvenanceChain(fn.AllocChain))
		}
		if fn.MayAtomic && len(fn.AtomicChain) > 0 {
			fmt.Fprintf(w, "    MayAtomic:    %s\n", ipa.FormatProvenanceChain(fn.AtomicChain))
		}
		if !fn.NoEscape && len(fn.EscapingParams) > 0 {
			var ps []string
			for _, idx := range fn.EscapingParams {
				ps = append(ps, fmt.Sprintf("param#%d", idx))
			}
			fmt.Fprintf(w, "    Escape:       %s\n", strings.Join(ps, ", "))
		}
		if fn.PkgInternalReason != "" {
			fmt.Fprintf(w, "    PkgInternal:  %v (%s)\n", fn.PkgInternal, fn.PkgInternalReason)
		}
		for _, sl := range fn.IfaceCalls {
			fmt.Fprintf(w, "    iface %s: %s (%d receiver(s): %s)\n",
				sl.SlotKey, sl.Dispatch, len(sl.Targets), formatReceiverList(sl.Targets, sl.SuspendTargets, 5))
		}
	}
	if v.TotalMatched > len(v.Functions) {
		fmt.Fprintf(w, "  ... (%d more; pass -top 0 to show all)\n", v.TotalMatched-len(v.Functions))
	}
}

func formatReceiverList(targets, suspTargets []string, maxShow int) string {
	if len(targets) == 0 {
		return "(none)"
	}
	suspSet := make(map[string]bool, len(suspTargets))
	for _, s := range suspTargets {
		suspSet[s] = true
	}
	limit := min(len(targets), maxShow)
	parts := make([]string, 0, limit+1)
	for i := range limit {
		t := targets[i]
		if suspSet[t] {
			t += " [MaySuspend]"
		}
		parts = append(parts, t)
	}
	if len(targets) > limit {
		parts = append(parts, fmt.Sprintf("+%d more", len(targets)-limit))
	}
	return strings.Join(parts, ", ")
}
