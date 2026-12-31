package main

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/internal/sizereport"
)

type sizeTotalView struct {
	Code   uint64 `json:"code"`
	ROData uint64 `json:"rodata"`
	Data   uint64 `json:"data"`
	BSS    uint64 `json:"bss"`
	Flash  uint64 `json:"flash"`
	RAM    uint64 `json:"ram"`
}

type sizeCategoryView struct {
	Category string  `json:"category"`
	Size     uint64  `json:"size"`
	Percent  float64 `json:"percent"`
	Sections int     `json:"sections"`
	Alloc    bool    `json:"alloc"`
}

type sizeSectionView struct {
	Segment  string  `json:"segment,omitempty"`
	Name     string  `json:"name"`
	Category string  `json:"category"`
	Size     uint64  `json:"size"`
	Percent  float64 `json:"percent"`
	Alloc    bool    `json:"alloc"`
}

type sizeBucketView struct {
	Name              string   `json:"name"`
	Code              uint64   `json:"code"`
	ROData            uint64   `json:"rodata"`
	Data              uint64   `json:"data"`
	BSS               uint64   `json:"bss"`
	Flash             uint64   `json:"flash"`
	RAM               uint64   `json:"ram"`
	Percent           float64  `json:"percent"`
	ReachChain        []string `json:"reach_chain,omitempty"`
	FuncCount         int      `json:"func_count,omitempty"`
	SuspendFuncCount  int      `json:"suspend_func_count,omitempty"`
	CoroOverheadBytes uint64   `json:"coro_overhead_bytes,omitempty"`
	RTTIBytes         uint64   `json:"rtti_bytes,omitempty"`
}

type sizeSymbolView struct {
	Name            string   `json:"name"`
	Package         string   `json:"package"`
	Module          string   `json:"module,omitempty"`
	Section         string   `json:"section"`
	Category        string   `json:"category"`
	Size            uint64   `json:"size"`
	Percent         float64  `json:"percent"`
	ReachChain      []string `json:"reach_chain,omitempty"`
	CoroRole        string   `json:"coro_role,omitempty"`
	CoroBase        string   `json:"coro_base,omitempty"`
	CoroPairedBytes uint64   `json:"coro_paired_bytes,omitempty"`
	MaySuspend      bool     `json:"may_suspend,omitempty"`
	SuspendChain    []string `json:"suspend_chain,omitempty"`
	GenericBase     string   `json:"generic_base,omitempty"`
	GenericSiblings int      `json:"generic_siblings,omitempty"`
	MetadataKind    string   `json:"metadata_kind,omitempty"`
	InlinedCallees  []string `json:"inlined_callees,omitempty"`
}

type sizeCoroFuncView struct {
	BaseSymbol   string   `json:"base_symbol"`
	Package      string   `json:"package"`
	BaseBytes    uint64   `json:"base_bytes"`
	ResumeBytes  uint64   `json:"resume_bytes"`
	TotalBytes   uint64   `json:"total_bytes"`
	SplitSyms    []string `json:"split_syms,omitempty"`
	SuspendChain []string `json:"suspend_chain,omitempty"`
}

type sizeCoroWhyView struct {
	TotalSplitBytes uint64             `json:"total_split_bytes"`
	ResumeBytes     uint64             `json:"resume_bytes"`
	SingleBodyBytes uint64             `json:"single_body_bytes"`
	UnwindBytes     uint64             `json:"unwind_bytes"`
	HelperBytes     uint64             `json:"helper_bytes"`
	SplitFuncCount  int                `json:"split_func_count"`
	TextPercent     float64            `json:"text_percent"`
	TopFunctions    []sizeCoroFuncView `json:"top_functions,omitempty"`
	TopSuspendRoots []ipa.TaintHub     `json:"top_suspend_roots,omitempty"`
}

type sizeGenericsWhyView struct {
	TotalBytes    uint64                    `json:"total_bytes"`
	GroupCount    int                       `json:"group_count"`
	InstanceCount int                       `json:"instance_count"`
	TextPercent   float64                   `json:"text_percent"`
	Groups        []sizereport.GenericGroup `json:"groups,omitempty"`
}

type sizeMetadataWhyView struct {
	sizereport.MetadataSummary
	PCLNExternalBytes uint64        `json:"pcln_external_bytes,omitempty"`
	PCLNEntries       int           `json:"pcln_entries,omitempty"`
	PCLNInlinedSites  int           `json:"pcln_inlined_sites,omitempty"`
	Caps              *ipa.CapsDiag `json:"caps,omitempty"`
}

type sizeWhyView struct {
	Coro     sizeCoroWhyView     `json:"coro"`
	Generics sizeGenericsWhyView `json:"generics"`
	Metadata sizeMetadataWhyView `json:"metadata"`
}

type sizeDiagView struct {
	Version       int                `json:"version"`
	Binary        string             `json:"binary"`
	Format        string             `json:"format"`
	Level         string             `json:"level"`
	EntryPackage  string             `json:"entry_package,omitempty"`
	Why           bool               `json:"why"`
	FileSize      uint64             `json:"file_size"`
	Total         sizeTotalView      `json:"total"`
	Categories    []sizeCategoryView `json:"categories,omitempty"`
	Sections      []sizeSectionView  `json:"sections,omitempty"`
	Packages      []sizeBucketView   `json:"packages,omitempty"`
	TotalPackages int                `json:"total_packages,omitempty"`
	Symbols       []sizeSymbolView   `json:"symbols,omitempty"`
	TotalSymbols  int                `json:"total_symbols,omitempty"`
	BSSSymbols    []sizeSymbolView   `json:"bss_symbols,omitempty"`
	WhyDetails    *sizeWhyView       `json:"why_details,omitempty"`
	Warnings      []string           `json:"warnings,omitempty"`
}

func buildSizeDiagView(
	rep *sizereport.Report,
	displayName, entryPkg, level string,
	fl *sizeCLIFlags,
	diag *ipa.ProgramDiag,
	pclnTab *objpcln.SymbolTable,
) *sizeDiagView {
	inlinedBySym, pclnInlinedSites := indexPCLNInlines(pclnTab)
	symbols := rep.Symbols
	if len(symbols) == 0 && pclnTab != nil && len(pclnTab.Entries) > 0 {
		symbols = synthesizeSymbolsFromPCLN(pclnTab)
	}

	view := &sizeDiagView{
		Version:      1,
		Binary:       displayName,
		Format:       rep.Format,
		Level:        level,
		EntryPackage: entryPkg,
		Why:          fl.why,
		FileSize:     rep.FileSize,
		Total: sizeTotalView{
			Code:   rep.Total.Code,
			ROData: rep.Total.ROData,
			Data:   rep.Total.Data,
			BSS:    rep.Total.BSS,
			Flash:  rep.Total.Flash(),
			RAM:    rep.Total.RAM(),
		},
		Warnings: rep.Warnings,
	}

	denom := rep.FileSize
	if denom == 0 {
		denom = rep.Total.Flash()
	}
	for _, c := range sizereport.SummarizeSections(rep) {
		view.Categories = append(view.Categories, sizeCategoryView{
			Category: c.Category,
			Size:     c.Size,
			Percent:  pctOf(c.Size, denom),
			Sections: c.Sections,
			Alloc:    c.Alloc,
		})
	}
	for i, s := range rep.Sections {
		if fl.top > 0 && i >= max(fl.top, 12) {
			break
		}
		view.Sections = append(view.Sections, sizeSectionView{
			Segment:  s.Segment,
			Name:     s.Name,
			Category: s.Category,
			Size:     s.Size,
			Percent:  pctOf(s.Size, denom),
			Alloc:    s.Alloc,
		})
	}

	coroSummary := sizereport.SummarizeCoro(symbols)
	coroByBase := make(map[string]sizereport.CoroFuncOverhead, len(coroSummary.Functions))
	coroByPkg := make(map[string]uint64)
	for _, cf := range coroSummary.Functions {
		coroByBase[cf.BaseSymbol] = cf
		if cf.Package != "" {
			coroByPkg[cf.Package] += cf.ResumeBytes
		}
	}
	rttiByPkg := make(map[string]uint64)
	for _, s := range symbols {
		if _, ok := sizereport.MetadataKind(s.Name); ok && s.Package != "" {
			rttiByPkg[s.Package] += s.Size
		}
	}

	genGroupsAll := sizereport.GroupGenerics(symbols)
	genCountByBase := make(map[string]int, len(genGroupsAll))
	for _, g := range genGroupsAll {
		genCountByBase[g.Base] = g.Count
	}

	// Build package / module buckets (skipped only when level == full).
	if level != sizereport.LevelFull {
		mods := rep.SortedModules()
		bucketDenom := rep.Total.Flash()
		if bucketDenom == 0 {
			bucketDenom = rep.FileSize
		}
		for _, m := range mods {
			if fl.pkgPat != "" && !matchDiagPattern(m.Name, fl.pkgPat) {
				continue
			}
			view.TotalPackages++
			if fl.top > 0 && len(view.Packages) >= fl.top {
				continue
			}
			bv := sizeBucketView{
				Name:    m.Name,
				Code:    m.Code,
				ROData:  m.ROData,
				Data:    m.Data,
				BSS:     m.BSS,
				Flash:   m.Flash(),
				RAM:     m.RAM(),
				Percent: pctOf(m.Flash(), bucketDenom),
			}
			if fl.why {
				bv.CoroOverheadBytes = coroByPkg[m.Name]
				bv.RTTIBytes = rttiByPkg[m.Name]
				if diag != nil {
					if pd := diag.Pkg(m.Name); pd != nil {
						bv.ReachChain = pd.ReachChain
						bv.FuncCount = pd.FuncCount
						bv.SuspendFuncCount = pd.SuspendCount
					}
				}
			}
			view.Packages = append(view.Packages, bv)
		}
	}

	// Build symbol list with optional -pkg and -sym filtering.
	// Separate zero-fill BSS (RAM) symbols unless the user explicitly filtered by -sym,
	// so Top Symbols highlights code/rodata/data contributors to binary size.
	symDenom := rep.Total.Flash()
	if symDenom == 0 {
		symDenom = rep.FileSize
	}
	bssLimit := minPositive(fl.top, 5)
	if fl.top > 0 && bssLimit > 5 {
		bssLimit = 5
	}
	for _, s := range symbols {
		if fl.pkgPat != "" && !matchDiagPattern(s.Package, fl.pkgPat) && !matchDiagPattern(s.Module, fl.pkgPat) {
			continue
		}
		if fl.symPat != "" && !matchDiagPattern(s.Name, fl.symPat) {
			continue
		}
		if s.Category == sizereport.CatBSS && fl.symPat == "" {
			if len(view.BSSSymbols) < bssLimit {
				bv := sizeSymbolView{
					Name:     s.Name,
					Package:  s.Package,
					Module:   s.Module,
					Section:  s.Section,
					Category: s.Category,
					Size:     s.Size,
					Percent:  pctOf(s.Size, rep.Total.RAM()),
				}
				if fl.why {
					populateSymbolWhy(&bv, diag, coroByBase, genCountByBase, inlinedBySym)
				}
				view.BSSSymbols = append(view.BSSSymbols, bv)
			}
			continue
		}
		view.TotalSymbols++
		if fl.top > 0 && len(view.Symbols) >= fl.top {
			continue
		}
		pctDenom := symDenom
		if s.Category == sizereport.CatBSS {
			pctDenom = rep.Total.RAM()
		}
		sv := sizeSymbolView{
			Name:     s.Name,
			Package:  s.Package,
			Module:   s.Module,
			Section:  s.Section,
			Category: s.Category,
			Size:     s.Size,
			Percent:  pctOf(s.Size, pctDenom),
		}
		if fl.why {
			populateSymbolWhy(&sv, diag, coroByBase, genCountByBase, inlinedBySym)
		}
		view.Symbols = append(view.Symbols, sv)
	}

	if fl.why {
		why := &sizeWhyView{}
		why.Coro = sizeCoroWhyView{
			TotalSplitBytes: coroSummary.TotalSplitBytes,
			ResumeBytes:     coroSummary.ResumeBytes,
			SingleBodyBytes: coroSummary.SingleBodyBytes,
			UnwindBytes:     coroSummary.UnwindBytes,
			HelperBytes:     coroSummary.HelperBytes,
			SplitFuncCount:  coroSummary.SplitFuncCount,
			TextPercent:     pctOf(coroSummary.TotalSplitBytes+coroSummary.HelperBytes, rep.Total.Code),
		}
		for _, cf := range coroSummary.Functions {
			if fl.pkgPat != "" && !matchDiagPattern(cf.Package, fl.pkgPat) {
				continue
			}
			if fl.symPat != "" && !matchDiagPattern(cf.BaseSymbol, fl.symPat) {
				continue
			}
			if fl.top > 0 && len(why.Coro.TopFunctions) >= fl.top {
				break
			}
			entry := sizeCoroFuncView{
				BaseSymbol:  cf.BaseSymbol,
				Package:     cf.Package,
				BaseBytes:   cf.BaseBytes,
				ResumeBytes: cf.ResumeBytes,
				TotalBytes:  cf.TotalBytes,
				SplitSyms:   cf.SplitSyms,
			}
			if diag != nil {
				if fd := diag.Func(cf.BaseSymbol); fd != nil && len(fd.SuspendChain) > 0 {
					entry.SuspendChain = fd.SuspendChain
				}
			}
			why.Coro.TopFunctions = append(why.Coro.TopFunctions, entry)
		}
		if diag != nil {
			roots, _ := diag.TaintHubs("MaySuspend", minPositive(fl.top, 8))
			why.Coro.TopSuspendRoots = roots
		}

		var filteredGen []sizereport.GenericGroup
		var totalGenBytes uint64
		var totalGenInsts int
		for _, g := range genGroupsAll {
			if fl.pkgPat != "" && !matchDiagPattern(g.Package, fl.pkgPat) {
				continue
			}
			if fl.symPat != "" && !matchDiagPattern(g.Base, fl.symPat) {
				continue
			}
			totalGenBytes += g.TotalSize
			totalGenInsts += g.Count
			if fl.top == 0 || len(filteredGen) < fl.top {
				filteredGen = append(filteredGen, g)
			}
		}
		why.Generics = sizeGenericsWhyView{
			TotalBytes:    totalGenBytes,
			GroupCount:    len(genGroupsAll),
			InstanceCount: totalGenInsts,
			TextPercent:   pctOf(totalGenBytes, rep.Total.Code),
			Groups:        filteredGen,
		}

		meta := sizereport.SummarizeMetadata(rep)
		mw := sizeMetadataWhyView{MetadataSummary: meta}
		for _, a := range rep.Artifacts {
			if a.Format == "pclntab" && a.Size > 0 {
				mw.PCLNExternalBytes += uint64(a.Size)
			}
		}
		if pclnTab != nil {
			mw.PCLNEntries = len(pclnTab.Entries)
			mw.PCLNInlinedSites = pclnInlinedSites
		}
		if diag != nil {
			c := diag.Caps
			mw.Caps = &c
		}
		why.Metadata = mw
		view.WhyDetails = why
	}

	return view
}

func populateSymbolWhy(
	sv *sizeSymbolView,
	diag *ipa.ProgramDiag,
	coroByBase map[string]sizereport.CoroFuncOverhead,
	genCountByBase map[string]int,
	inlinedBySym map[string][]string,
) {
	lookupSym := sv.Name
	if base, role, ok := sizereport.CoroBaseSymbol(sv.Name); ok {
		sv.CoroRole = role
		sv.CoroBase = base
		if cf, found := coroByBase[base]; found {
			sv.CoroPairedBytes = cf.BaseBytes
		}
		lookupSym = base
	} else if cf, found := coroByBase[sv.Name]; found {
		sv.CoroRole = "base"
		sv.CoroPairedBytes = cf.ResumeBytes
	}
	if mk, ok := sizereport.MetadataKind(sv.Name); ok {
		sv.MetadataKind = mk
	}
	if base, _, ok := sizereport.GenericBaseSymbol(sv.Name); ok {
		sv.GenericBase = base
		sv.GenericSiblings = genCountByBase[base]
	}
	if inls := inlinedBySym[sv.Name]; len(inls) > 0 {
		sv.InlinedCallees = inls
	}
	if diag != nil {
		if fd := diag.Func(lookupSym); fd != nil && fd.Reachable {
			sv.ReachChain = fd.ReachChain
			sv.MaySuspend = fd.MaySuspend
			sv.SuspendChain = fd.SuspendChain
		} else if pd := diag.Pkg(sv.Package); pd != nil && len(pd.ReachChain) > 0 {
			sv.ReachChain = pd.ReachChain
		}
	}
}

func indexPCLNInlines(st *objpcln.SymbolTable) (map[string][]string, int) {
	if st == nil || len(st.Entries) == 0 {
		return nil, 0
	}
	out := make(map[string][]string)
	totalSites := 0
	for _, e := range st.Entries {
		if e.Payload == nil || e.Payload.GoName == "" {
			continue
		}
		totalSites += len(e.Payload.InlRanges)
		if len(e.Payload.InlNames) == 0 {
			continue
		}
		var callees []string
		for _, n := range e.Payload.InlNames {
			if n != "" && n != e.Payload.GoName {
				callees = append(callees, n)
			}
		}
		if len(callees) > 0 {
			slices.Sort(callees)
			out[e.Payload.GoName] = slices.Compact(callees)
		}
	}
	return out, totalSites
}

func synthesizeSymbolsFromPCLN(st *objpcln.SymbolTable) []sizereport.Symbol {
	out := make([]sizereport.Symbol, 0, len(st.Entries))
	for _, e := range st.Entries {
		if e.Payload == nil || e.Payload.GoName == "" || e.FnSize == 0 {
			continue
		}
		name := sizereport.CanonicalSymbol(e.Payload.GoName)
		pkg := pkgFromSymFallback(name)
		out = append(out, sizereport.Symbol{
			Name:     name,
			Package:  pkg,
			Module:   pkg,
			Section:  "pcln",
			Category: sizereport.CatText,
			Size:     uint64(e.FnSize),
		})
	}
	return out
}

func pkgFromSymFallback(sym string) string {
	s := sym
	if strings.HasPrefix(s, "(") {
		if end := strings.Index(s, ")."); end > 1 {
			s = strings.TrimPrefix(s[1:end], "*")
		}
	}
	if br := strings.IndexByte(s, '['); br > 0 {
		s = s[:br]
	}
	if dot := strings.LastIndexByte(s, '.'); dot > 0 {
		return s[:dot]
	}
	return s
}

func pctOf(part, total uint64) float64 {
	if total == 0 || part == 0 {
		return 0
	}
	return float64(part) * 100 / float64(total)
}

func minPositive(v, fallback int) int {
	if v > 0 {
		return v
	}
	return fallback
}

func matchDiagPattern(value, pattern string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" {
		return true
	}
	lv := strings.ToLower(value)
	lp := strings.ToLower(p)
	if strings.ContainsAny(lp, "*?") {
		return wildcardMatch(lp, lv)
	}
	return strings.Contains(lv, lp)
}

func wildcardMatch(pattern, s string) bool {
	px, sx := 0, 0
	starIdx, matchIdx := -1, 0
	for sx < len(s) {
		if px < len(pattern) && (pattern[px] == '?' || pattern[px] == s[sx]) {
			px++
			sx++
		} else if px < len(pattern) && pattern[px] == '*' {
			starIdx = px
			matchIdx = sx
			px++
		} else if starIdx >= 0 {
			px = starIdx + 1
			matchIdx++
			sx = matchIdx
		} else {
			return false
		}
	}
	for px < len(pattern) && pattern[px] == '*' {
		px++
	}
	return px == len(pattern)
}
