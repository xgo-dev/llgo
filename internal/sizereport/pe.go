// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package sizereport

import (
	"debug/pe"
	"fmt"
)

func collectPESize(path string, pkgs []Package, level string) (*Report, error) {
	return collectPESizeWithDetails(path, pkgs, level, false)
}

func collectPESizeWithDetails(path string, pkgs []Package, level string, includeDetails bool) (*Report, error) {
	f, err := pe.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading PE size: %w", err)
	}
	defer f.Close()
	report := buildPESizeReportWithDetails(path, f, pkgs, level, includeDetails)
	if report == nil || len(report.Modules) == 0 {
		return nil, fmt.Errorf("size report: no allocatable sections found in %s", path)
	}
	return report, nil
}

func peSectionKind(sec *pe.Section) sectionKind {
	flags := sec.Characteristics
	if flags&(pe.IMAGE_SCN_MEM_READ|pe.IMAGE_SCN_MEM_WRITE|pe.IMAGE_SCN_MEM_EXECUTE) == 0 {
		return sectionUnknown
	}
	if flags&pe.IMAGE_SCN_MEM_EXECUTE != 0 {
		return sectionText
	}
	if flags&pe.IMAGE_SCN_MEM_WRITE != 0 {
		return sectionData
	}
	return sectionROData
}

func peSectionSizes(sec *pe.Section) (stored, memory uint64) {
	memory = uint64(sec.VirtualSize)
	if memory == 0 {
		memory = uint64(sec.Size)
	}
	stored = min(uint64(sec.Size), memory)
	if sec.Characteristics&pe.IMAGE_SCN_CNT_UNINITIALIZED_DATA != 0 {
		stored = 0
	}
	return stored, memory
}

// COFF symbols use section-relative offsets but have no ELF-style st_size.
// Reuse the native address-range estimates, with section characteristics for
// classification. Raw alignment padding is excluded; virtual zero-fill is BSS.
func buildPESizeReport(path string, f *pe.File, pkgs []Package, level string) *Report {
	return buildPESizeReportWithDetails(path, f, pkgs, level, false)
}

func buildPESizeReportWithDetails(path string, f *pe.File, pkgs []Package, level string, includeDetails bool) *Report {
	data := &readelfData{sections: make(map[int]*sectionInfo), symbols: make(map[int][]symbolInfo)}
	sizes := make([]struct{ stored, memory uint64 }, len(f.Sections))
	var allSecs []Section
	for i, sec := range f.Sections {
		kind := peSectionKind(sec)
		stored, memory := peSectionSizes(sec)
		if includeDetails {
			secSize := memory
			if secSize == 0 {
				secSize = uint64(sec.Size)
			}
			if secSize > 0 {
				allSecs = append(allSecs, Section{
					Name:     sec.Name,
					Category: classifySectionCategory(sec.Name, "", kind, false),
					Size:     secSize,
					Alloc:    kind != sectionUnknown,
				})
			}
		}
		if kind == sectionUnknown {
			continue
		}
		sizes[i].stored, sizes[i].memory = stored, memory
		base := uint64(sec.VirtualAddress)
		cat := classifySectionCategory(sec.Name, "", kind, false)
		data.sections[i] = &sectionInfo{Name: sec.Name, Category: cat, Address: base, Size: stored, Kind: kind}
		if memory > stored {
			data.sections[i+len(f.Sections)] = &sectionInfo{
				Name: sec.Name, Category: CatBSS, Address: base + stored, Size: memory - stored, Kind: sectionBSS,
			}
		}
	}
	for _, sym := range f.Symbols {
		section := int(sym.SectionNumber) - 1
		if section < 0 || section >= len(f.Sections) || sym.Name == "" {
			continue
		}
		if uint64(sym.Value) >= sizes[section].memory {
			continue
		}
		i := section
		if uint64(sym.Value) >= sizes[section].stored {
			i += len(f.Sections)
		}
		// Symbol values remain relative to the original PE section, even
		// when i selects its synthetic zero-fill section.
		base := uint64(f.Sections[section].VirtualAddress)
		data.symbols[i] = append(data.symbols[i], symbolInfo{Name: sym.Name, Address: base + uint64(sym.Value)})
	}
	report := buildSizeReportWithDetails(path, data, pkgs, level, includeDetails)
	if report != nil && includeDetails {
		report.Sections = sortSections(allSecs)
	}
	return report
}
