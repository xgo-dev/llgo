package main

import (
	"cmp"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/internal/sizereport"
)

// lookupFuncDiag resolves sym against IPA FuncDiag, handling both GoIR method
// naming ("(*pkg.T).M" / "(pkg.T).M") and PCLN GoName formatting
// ("pkg.(*T).M" / "pkg.T.M").
func lookupFuncDiag(diag *ipa.ProgramDiag, sym string) *ipa.FuncDiag {
	if diag == nil || sym == "" {
		return nil
	}
	if fd := diag.Func(sym); fd != nil {
		return fd
	}
	if alt := pclnNameToGoIRSym(sym); alt != "" && alt != sym {
		if fd := diag.Func(alt); fd != nil {
			return fd
		}
	}
	return nil
}

func pclnNameToGoIRSym(name string) string {
	// "pkg.(*T).M" -> "(*pkg.T).M"
	if idx := strings.Index(name, ".(*"); idx > 0 {
		if closeIdx := strings.Index(name[idx+3:], ")."); closeIdx > 0 {
			pkg := name[:idx]
			typ := name[idx+3 : idx+3+closeIdx]
			meth := name[idx+3+closeIdx+2:]
			return "(*" + pkg + "." + typ + ")." + meth
		}
	}
	// "pkg.T.M" -> "(pkg.T).M" (only when last two segments are identifiers after last '/').
	slash := strings.LastIndexByte(name, '/')
	tail := name[slash+1:]
	if br := strings.IndexByte(tail, '['); br >= 0 {
		if end := strings.LastIndexByte(tail, ']'); end > br && end+1 < len(tail) && tail[end+1] == '.' {
			return "(" + name[:slash+1+end+1] + ")" + tail[end+1:]
		}
	}
	firstDot := strings.IndexByte(tail, '.')
	lastDot := strings.LastIndexByte(tail, '.')
	if firstDot > 0 && lastDot > firstDot {
		recv := name[:slash+1+lastDot]
		meth := name[slash+1+lastDot+1:]
		return "(" + recv + ")." + meth
	}
	return ""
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
			callees = slices.Compact(callees)
			out[e.Payload.GoName] = callees
			if alt := pclnNameToGoIRSym(e.Payload.GoName); alt != "" {
				out[alt] = callees
			}
		}
	}
	return out, totalSites
}

// synthesizeSymbolsFromPCLN extracts per-function code symbols from embedded or
// external PCLN records when the binary carries no or stripped native text
// symbols (such as MSVC/lld-link Windows PE binaries or -ldflags=-s builds).
// Because objpcln strips "$resume"/"$sb$resume" from GoName, duplicate GoName
// entries for the same function are disambiguated back into base + resume split
// symbols so coroutine split attribution stays accurate.
func synthesizeSymbolsFromPCLN(st *objpcln.SymbolTable, srPkgs []sizereport.Package, diag *ipa.ProgramDiag) []sizereport.Symbol {
	res := sizereport.NewSymbolResolver(srPkgs)
	byGoName := make(map[string][]objpcln.SymbolEntry, len(st.Entries))
	order := make([]string, 0, len(st.Entries))
	for _, e := range st.Entries {
		if e.Payload == nil || e.Payload.GoName == "" || e.FnSize == 0 {
			continue
		}
		name := sizereport.CanonicalSymbol(e.Payload.GoName)
		if _, exists := byGoName[name]; !exists {
			order = append(order, name)
		}
		byGoName[name] = append(byGoName[name], e)
	}

	out := make([]sizereport.Symbol, 0, len(st.Entries))
	addSym := func(symName string, size uint64) {
		out = append(out, sizereport.Symbol{
			Name:     symName,
			Package:  res.ResolvePackage(symName),
			Module:   res.ResolveModule(symName),
			Section:  "pcln",
			Category: sizereport.CatText,
			Size:     size,
		})
	}
	for _, name := range order {
		entries := byGoName[name]
		if len(entries) == 1 {
			addSym(name, uint64(entries[0].FnSize))
			continue
		}
		var baseSize, sbResumeSize, resumeSize uint64
		maySusp := false
		if fd := lookupFuncDiag(diag, name); fd != nil && fd.MaySuspend {
			maySusp = true
		}
		var nonWrap []objpcln.SymbolEntry
		for _, e := range entries {
			if e.Flags&objpcln.FlagWrapper != 0 {
				sbResumeSize += uint64(e.FnSize)
			} else {
				nonWrap = append(nonWrap, e)
			}
		}
		switch len(nonWrap) {
		case 0:
			// All entries flagged as wrapper: keep as base symbol.
			baseSize = sbResumeSize
			sbResumeSize = 0
		case 1:
			baseSize = uint64(nonWrap[0].FnSize)
		default:
			// Multiple non-wrapper entries with identical GoName: keep largest as
			// base and attribute split sibling(s) to $resume when suspending.
			slices.SortFunc(nonWrap, func(a, b objpcln.SymbolEntry) int {
				return cmp.Compare(b.FnSize, a.FnSize)
			})
			baseSize = uint64(nonWrap[0].FnSize)
			for _, e := range nonWrap[1:] {
				if maySusp || sbResumeSize == 0 {
					resumeSize += uint64(e.FnSize)
				} else {
					baseSize += uint64(e.FnSize)
				}
			}
		}
		if baseSize > 0 {
			addSym(name, baseSize)
		}
		if sbResumeSize > 0 {
			addSym(name+"$sb$resume", sbResumeSize)
		}
		if resumeSize > 0 {
			addSym(name+"$resume", resumeSize)
		}
	}
	slices.SortFunc(out, func(a, b sizereport.Symbol) int {
		return cmp.Or(cmp.Compare(b.Size, a.Size), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// synthesizeModulesFromPCLN reconstructs package or module code buckets from
// embedded/external PCLN entries when the binary has no or stripped native text
// symbols (e.g. MSVC/lld-link PE executables on Windows or -ldflags=-s builds).
func synthesizeModulesFromPCLN(rep *sizereport.Report, syms []sizereport.Symbol, level string) []*sizereport.Module {
	byName := make(map[string]*sizereport.Module, len(rep.Modules)+16)
	for name, m := range rep.Modules {
		if m == nil {
			continue
		}
		cp := *m
		cp.Code = 0
		if cp.ROData > 0 || cp.Data > 0 || cp.BSS > 0 {
			byName[name] = &cp
		}
	}
	var attributedCode uint64
	for _, s := range syms {
		if s.Size == 0 || s.Category != sizereport.CatText {
			continue
		}
		bucket := s.Package
		if level == sizereport.LevelModule && s.Module != "" {
			bucket = s.Module
		}
		if bucket == "" {
			bucket = "(anonymous)"
		}
		m := byName[bucket]
		if m == nil {
			m = &sizereport.Module{Name: bucket}
			byName[bucket] = m
		}
		m.Code += s.Size
		attributedCode += s.Size
	}
	if rep.Total.Code > attributedCode {
		rem := rep.Total.Code - attributedCode
		const unattr = "(unattributed code)"
		m := byName[unattr]
		if m == nil {
			m = &sizereport.Module{Name: unattr}
			byName[unattr] = m
		}
		m.Code += rem
	}
	out := make([]*sizereport.Module, 0, len(byName))
	for _, m := range byName {
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b *sizereport.Module) int {
		return cmp.Or(cmp.Compare(b.Flash(), a.Flash()), cmp.Compare(a.Name, b.Name))
	})
	return out
}
