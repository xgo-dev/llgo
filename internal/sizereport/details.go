// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package sizereport

import (
	"cmp"
	"slices"
	"strings"
)

// Section and symbol attribution categories.
const (
	CatText   = "text"
	CatROData = "rodata"
	CatPCLN   = "pcln"
	CatRTTI   = "rtti"
	CatUnwind = "unwind"
	CatData   = "data"
	CatBSS    = "bss"
	CatDWARF  = "dwarf"
	CatOther  = "other"
)

// Section describes one binary section across ELF, Mach-O, PE, or WebAssembly.
type Section struct {
	Segment  string `json:"segment,omitempty"`
	Name     string `json:"name"`
	Category string `json:"category"`
	Size     uint64 `json:"size"`
	Alloc    bool   `json:"alloc"`
}

// Symbol describes the attributed byte size of one symbol within a section.
type Symbol struct {
	Name     string `json:"name"`
	Package  string `json:"package"`
	Module   string `json:"module"`
	Section  string `json:"section"`
	Category string `json:"category"`
	Size     uint64 `json:"size"`
}

// SectionCategorySummary aggregates section bytes by logical category.
type SectionCategorySummary struct {
	Category string `json:"category"`
	Size     uint64 `json:"size"`
	Sections int    `json:"sections"`
	Alloc    bool   `json:"alloc"`
}

// GenericInstance describes one monomorphized generic instantiation in the binary.
type GenericInstance struct {
	Symbol   string `json:"symbol"`
	TypeArgs string `json:"type_args"`
	Size     uint64 `json:"size"`
}

// GenericGroup groups monomorphized instantiations sharing the same base symbol.
type GenericGroup struct {
	Base      string            `json:"base"`
	Package   string            `json:"package"`
	Count     int               `json:"count"`
	TotalSize uint64            `json:"total_size"`
	Instances []GenericInstance `json:"instances"`
}

// CoroFuncOverhead tracks coroutine split overhead for one base function.
type CoroFuncOverhead struct {
	BaseSymbol  string   `json:"base_symbol"`
	Package     string   `json:"package"`
	BaseBytes   uint64   `json:"base_bytes"`
	ResumeBytes uint64   `json:"resume_bytes"`
	TotalBytes  uint64   `json:"total_bytes"`
	SplitSyms   []string `json:"split_syms,omitempty"`
}

// CoroSummary aggregates coroutine split code overhead across the binary.
type CoroSummary struct {
	TotalSplitBytes uint64             `json:"total_split_bytes"`
	ResumeBytes     uint64             `json:"resume_bytes"`
	SingleBodyBytes uint64             `json:"single_body_bytes"`
	UnwindBytes     uint64             `json:"unwind_bytes"`
	HelperBytes     uint64             `json:"helper_bytes"`
	SplitFuncCount  int                `json:"split_func_count"`
	Functions       []CoroFuncOverhead `json:"functions,omitempty"`
	HelperSymbols   []Symbol           `json:"helper_symbols,omitempty"`
}

// MetadataSummary aggregates RTTI, PCLN, Unwind, and DWARF bytes.
type MetadataSummary struct {
	RTTISectionBytes uint64 `json:"rtti_section_bytes"`
	RTTISymbolBytes  uint64 `json:"rtti_symbol_bytes"`
	RTTITypeBytes    uint64 `json:"rtti_type_bytes"`
	RTTIGCBytes      uint64 `json:"rtti_gc_bytes"`
	RTTIItabBytes    uint64 `json:"rtti_itab_bytes"`
	RTTIHelperBytes  uint64 `json:"rtti_helper_bytes"`
	PCLNBytes        uint64 `json:"pcln_bytes"`
	UnwindBytes      uint64 `json:"unwind_bytes"`
	DWARFBytes       uint64 `json:"dwarf_bytes"`
}

func classifySectionCategory(name, segment string, kind sectionKind, isDebug bool) string {
	ln := strings.ToLower(name)
	ls := strings.ToLower(segment)
	if isDebug || ls == "__dwarf" || strings.HasPrefix(ln, ".debug") ||
		strings.HasPrefix(ln, ".zdebug") || strings.HasPrefix(ln, "__debug") ||
		strings.HasPrefix(ln, "debug_") {
		return CatDWARF
	}
	if strings.Contains(ln, "llgo_pcln") || ln == ".llgo_pc" || strings.Contains(ln, "pclntab") {
		return CatPCLN
	}
	if strings.Contains(ln, "typelink") || strings.Contains(ln, "itablink") || strings.Contains(ln, "rodata.rtti") {
		return CatRTTI
	}
	if strings.Contains(ln, "unwind") || strings.Contains(ln, "eh_frame") ||
		strings.Contains(ln, "except_tab") || ln == ".pdata" || ln == ".xdata" ||
		strings.Contains(ln, "arm.exidx") || strings.Contains(ln, "arm.extab") {
		return CatUnwind
	}
	switch kind {
	case sectionText:
		return CatText
	case sectionROData:
		return CatROData
	case sectionData:
		return CatData
	case sectionBSS:
		return CatBSS
	default:
		return CatOther
	}
}

func isAllocCategory(cat string) bool {
	switch cat {
	case CatText, CatROData, CatPCLN, CatRTTI, CatUnwind, CatData, CatBSS:
		return true
	default:
		return false
	}
}

// CanonicalSymbol normalizes platform/linker symbol decoration while preserving
// Go method and generic instantiation syntax.
func CanonicalSymbol(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "(anonymous)"
	}
	if strings.HasPrefix(s, "_") && !strings.HasPrefix(s, "__") {
		s = s[1:]
	}
	if idx := strings.IndexByte(s, '@'); idx > 0 {
		s = s[:idx]
	}
	if idx := strings.Index(s, ".llvm."); idx > 0 {
		s = s[:idx]
	}
	return s
}

// MetadataKind classifies compiler-emitted RTTI / itab symbol names.
func MetadataKind(sym string) (string, bool) {
	s := CanonicalSymbol(sym)
	switch {
	case strings.HasPrefix(s, "rtti.type."):
		return "rtti-type", true
	case strings.HasPrefix(s, "rtti.gcdata."), strings.HasPrefix(s, "rtti.llgo."):
		return "rtti-gc", true
	case strings.HasPrefix(s, "itab."):
		return "itab", true
	case strings.HasPrefix(s, "rtti.eq."), strings.HasPrefix(s, "rtti.thunk."),
		strings.HasPrefix(s, "rtti.promoted."), strings.HasPrefix(s, "rtti."):
		return "rtti-helper", true
	default:
		return "", false
	}
}

// CoroBaseSymbol recognizes LLGo coroutine-split symbols ($resume, $sb$resume,
// $resumeUnwind, $deferUnwind) and returns the original Go symbol and role.
func CoroBaseSymbol(sym string) (base, role string, ok bool) {
	s := CanonicalSymbol(sym)
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && !strings.Contains(s, ").") {
		return "", "", false
	}
	stripCollision := func(prefix string) string {
		if idx := strings.LastIndex(prefix, "$c"); idx > 0 && idx+2 < len(prefix) {
			allDigits := true
			for i := idx + 2; i < len(prefix); i++ {
				if prefix[i] < '0' || prefix[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return prefix[:idx]
			}
		}
		return prefix
	}
	switch {
	case strings.HasSuffix(s, "$sb$resume"):
		base = stripCollision(strings.TrimSuffix(s, "$sb$resume"))
		if strings.HasSuffix(base, "$deferUnwind") {
			return strings.TrimSuffix(base, "$deferUnwind"), "defer-unwind-resume", true
		}
		return base, "single-body-resume", true
	case strings.HasSuffix(s, "$resume"):
		base = stripCollision(strings.TrimSuffix(s, "$resume"))
		if strings.HasSuffix(base, "$deferUnwind") {
			return strings.TrimSuffix(base, "$deferUnwind"), "defer-unwind-resume", true
		}
		return base, "resume", true
	case strings.HasSuffix(s, "$resumeUnwind"):
		return stripCollision(strings.TrimSuffix(s, "$resumeUnwind")), "resume-unwind", true
	case strings.HasSuffix(s, "$deferUnwind"):
		return stripCollision(strings.TrimSuffix(s, "$deferUnwind")), "defer-unwind", true
	default:
		return "", "", false
	}
}

// IsCoroRuntimeHelper reports whether sym is a compiler/runtime coroutine frame
// helper (such as __llgo.coro.ensureFrame or runtime.coro* helpers).
func IsCoroRuntimeHelper(sym string) bool {
	s := CanonicalSymbol(sym)
	return strings.HasPrefix(s, "__llgo.coro.") ||
		strings.HasPrefix(s, "runtime.coro") ||
		strings.HasPrefix(s, "runtime.rtCoro") ||
		strings.Contains(s, "ensureFrame")
}

// GenericBaseSymbol extracts the generic template base and type argument list
// from a monomorphized Go symbol (handling nested brackets, generic receivers,
// and coroutine-split suffixes).
func GenericBaseSymbol(sym string) (base, typeArgs string, ok bool) {
	s := CanonicalSymbol(sym)
	if baseCoro, _, isCoro := CoroBaseSymbol(s); isCoro {
		s = baseCoro
	}
	if strings.HasPrefix(s, "rtti.") || strings.HasPrefix(s, "itab.") || strings.HasPrefix(s, "(unknown ") || strings.HasPrefix(s, "(padding ") {
		return "", "", false
	}
	for i := 1; i < len(s); i++ {
		if s[i] != '[' || !isIdentChar(s[i-1]) {
			continue
		}
		depth := 0
		end := -1
		for j := i; j < len(s); j++ {
			switch s[j] {
			case '[':
				depth++
			case ']':
				depth--
				if depth == 0 {
					end = j
				}
			}
			if end >= 0 {
				break
			}
		}
		if end <= i+1 {
			continue
		}
		return s[:i] + "[...]" + s[end+1:], s[i+1 : end], true
	}
	return "", "", false
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// SummarizeSections groups binary sections by logical category.
func SummarizeSections(r *Report) []SectionCategorySummary {
	if r == nil || len(r.Sections) == 0 {
		return nil
	}
	byCat := make(map[string]*SectionCategorySummary, 8)
	for _, sec := range r.Sections {
		if sec.Size == 0 {
			continue
		}
		cur, ok := byCat[sec.Category]
		if !ok {
			cur = &SectionCategorySummary{Category: sec.Category, Alloc: sec.Alloc}
			byCat[sec.Category] = cur
		}
		cur.Size += sec.Size
		cur.Sections++
		if sec.Alloc {
			cur.Alloc = true
		}
	}
	out := make([]SectionCategorySummary, 0, len(byCat))
	for _, v := range byCat {
		out = append(out, *v)
	}
	slices.SortFunc(out, func(a, b SectionCategorySummary) int {
		return cmp.Or(cmp.Compare(b.Size, a.Size), cmp.Compare(a.Category, b.Category))
	})
	return out
}

// GroupGenerics aggregates monomorphized code instantiations sharing the same
// generic base template, ordered by descending total byte size.
func GroupGenerics(syms []Symbol) []GenericGroup {
	type instAcc struct {
		typeArgs string
		size     uint64
	}
	type grpAcc struct {
		base    string
		pkg     string
		total   uint64
		instMap map[string]*instAcc
	}
	groups := make(map[string]*grpAcc)
	for _, s := range syms {
		if s.Size == 0 || s.Category != CatText {
			continue
		}
		base, typeArgs, ok := GenericBaseSymbol(s.Name)
		if !ok {
			continue
		}
		instSym := s.Name
		if coroBase, _, isCoro := CoroBaseSymbol(instSym); isCoro {
			instSym = coroBase
		}
		g, exists := groups[base]
		if !exists {
			g = &grpAcc{base: base, pkg: s.Package, instMap: make(map[string]*instAcc)}
			groups[base] = g
		}
		g.total += s.Size
		ia, iok := g.instMap[instSym]
		if !iok {
			ia = &instAcc{typeArgs: typeArgs}
			g.instMap[instSym] = ia
		}
		ia.size += s.Size
	}
	out := make([]GenericGroup, 0, len(groups))
	for _, g := range groups {
		insts := make([]GenericInstance, 0, len(g.instMap))
		for sym, ia := range g.instMap {
			insts = append(insts, GenericInstance{Symbol: sym, TypeArgs: ia.typeArgs, Size: ia.size})
		}
		slices.SortFunc(insts, func(a, b GenericInstance) int {
			return cmp.Or(cmp.Compare(b.Size, a.Size), cmp.Compare(a.Symbol, b.Symbol))
		})
		out = append(out, GenericGroup{
			Base:      g.base,
			Package:   g.pkg,
			Count:     len(insts),
			TotalSize: g.total,
			Instances: insts,
		})
	}
	slices.SortFunc(out, func(a, b GenericGroup) int {
		return cmp.Or(cmp.Compare(b.TotalSize, a.TotalSize), cmp.Compare(b.Count, a.Count), cmp.Compare(a.Base, b.Base))
	})
	return out
}

// SummarizeCoro computes coroutine-split code overhead across all symbols.
func SummarizeCoro(syms []Symbol) CoroSummary {
	var out CoroSummary
	byBase := make(map[string]*CoroFuncOverhead)
	codeBySym := make(map[string]uint64)
	pkgBySym := make(map[string]string)

	for _, s := range syms {
		if s.Size == 0 || s.Category != CatText {
			continue
		}
		if IsCoroRuntimeHelper(s.Name) {
			out.HelperBytes += s.Size
			out.HelperSymbols = append(out.HelperSymbols, s)
		}
		if base, role, ok := CoroBaseSymbol(s.Name); ok {
			entry, exists := byBase[base]
			if !exists {
				entry = &CoroFuncOverhead{BaseSymbol: base, Package: s.Package}
				byBase[base] = entry
			}
			entry.ResumeBytes += s.Size
			entry.SplitSyms = append(entry.SplitSyms, s.Name)
			out.TotalSplitBytes += s.Size
			switch role {
			case "single-body-resume":
				out.SingleBodyBytes += s.Size
			case "resume":
				out.ResumeBytes += s.Size
			default:
				out.UnwindBytes += s.Size
			}
			continue
		}
		codeBySym[s.Name] += s.Size
		if pkgBySym[s.Name] == "" {
			pkgBySym[s.Name] = s.Package
		}
	}

	funcs := make([]CoroFuncOverhead, 0, len(byBase))
	for base, entry := range byBase {
		entry.BaseBytes = codeBySym[base]
		if entry.Package == "" {
			entry.Package = pkgBySym[base]
		}
		entry.TotalBytes = entry.BaseBytes + entry.ResumeBytes
		slices.Sort(entry.SplitSyms)
		funcs = append(funcs, *entry)
	}
	slices.SortFunc(funcs, func(a, b CoroFuncOverhead) int {
		return cmp.Or(cmp.Compare(b.ResumeBytes, a.ResumeBytes), cmp.Compare(b.TotalBytes, a.TotalBytes), cmp.Compare(a.BaseSymbol, b.BaseSymbol))
	})
	slices.SortFunc(out.HelperSymbols, func(a, b Symbol) int {
		return cmp.Or(cmp.Compare(b.Size, a.Size), cmp.Compare(a.Name, b.Name))
	})
	out.SplitFuncCount = len(funcs)
	out.Functions = funcs
	return out
}

// SummarizeMetadata aggregates RTTI, PCLN, Unwind, and DWARF footprint from
// both binary sections and attributed RTTI/itab symbols.
func SummarizeMetadata(r *Report) MetadataSummary {
	var m MetadataSummary
	if r == nil {
		return m
	}
	for _, sec := range r.Sections {
		switch sec.Category {
		case CatRTTI:
			m.RTTISectionBytes += sec.Size
		case CatPCLN:
			m.PCLNBytes += sec.Size
		case CatUnwind:
			m.UnwindBytes += sec.Size
		case CatDWARF:
			m.DWARFBytes += sec.Size
		}
	}
	for _, s := range r.Symbols {
		kind, ok := MetadataKind(s.Name)
		if !ok {
			continue
		}
		m.RTTISymbolBytes += s.Size
		switch kind {
		case "rtti-type":
			m.RTTITypeBytes += s.Size
		case "rtti-gc":
			m.RTTIGCBytes += s.Size
		case "itab":
			m.RTTIItabBytes += s.Size
		default:
			m.RTTIHelperBytes += s.Size
		}
	}
	return m
}

type symAccumKey struct {
	name     string
	section  string
	category string
}

type symAccumulator struct {
	res   *nameResolver
	items map[symAccumKey]*Symbol
}

func newSymAccumulator(res *nameResolver) *symAccumulator {
	return &symAccumulator{
		res:   res,
		items: make(map[symAccumKey]*Symbol),
	}
}

func (a *symAccumulator) add(rawName, section, category string, size uint64) {
	if a == nil || size == 0 {
		return
	}
	name := CanonicalSymbol(rawName)
	k := symAccumKey{name: name, section: section, category: category}
	s, ok := a.items[k]
	if !ok {
		pkg := a.res.resolvePackage(rawName)
		mod := a.res.resolveModule(rawName)
		if kind, isMeta := MetadataKind(name); isMeta && (pkg == "" || strings.HasPrefix(pkg, "rtti.") || strings.HasPrefix(pkg, "itab.")) {
			pkg = kind
			if mod == "" || strings.HasPrefix(mod, "rtti.") || strings.HasPrefix(mod, "itab.") {
				mod = kind
			}
		}
		s = &Symbol{
			Name:     name,
			Package:  pkg,
			Module:   mod,
			Section:  section,
			Category: category,
		}
		a.items[k] = s
	}
	s.Size += size
}

func (a *symAccumulator) sorted() []Symbol {
	if a == nil || len(a.items) == 0 {
		return nil
	}
	out := make([]Symbol, 0, len(a.items))
	for _, s := range a.items {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(x, y Symbol) int {
		return cmp.Or(cmp.Compare(y.Size, x.Size), cmp.Compare(x.Name, y.Name), cmp.Compare(x.Section, y.Section))
	})
	return out
}

func sortSections(secs []Section) []Section {
	if len(secs) <= 1 {
		return secs
	}
	slices.SortFunc(secs, func(a, b Section) int {
		return cmp.Or(cmp.Compare(b.Size, a.Size), cmp.Compare(a.Segment, b.Segment), cmp.Compare(a.Name, b.Name))
	})
	return secs
}
