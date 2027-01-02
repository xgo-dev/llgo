// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package sizereport

import (
	"debug/macho"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// Mach-O section type, attribute, and symbol constants from <mach-o/loader.h>
// and <mach-o/nlist.h>.
const (
	machoSectionTypeMask        = 0x000000ff
	machoSecZerofill            = 0x01 // S_ZEROFILL
	machoSecCStringLiterals     = 0x02 // S_CSTRING_LITERALS
	machoSec4ByteLiterals       = 0x03 // S_4BYTE_LITERALS
	machoSec8ByteLiterals       = 0x04 // S_8BYTE_LITERALS
	machoSecGBZerofill          = 0x0c // S_GB_ZEROFILL
	machoSec16ByteLiterals      = 0x0e // S_16BYTE_LITERALS
	machoSecThreadLocalZerofill = 0x12 // S_THREAD_LOCAL_ZEROFILL

	machoAttrPureInstructions = 0x80000000 // S_ATTR_PURE_INSTRUCTIONS
	machoAttrDebug            = 0x02000000 // S_ATTR_DEBUG
	machoAttrSomeInstructions = 0x00000400 // S_ATTR_SOME_INSTRUCTIONS

	machoNStab = 0xe0 // N_STAB: symbolic debugging entry
	machoNType = 0x0e // N_TYPE mask
	machoNSect = 0x0e // N_SECT: defined in section n_sect
)

func collectMachOSize(path string, pkgs []Package, level string, includeDetails bool) (*Report, error) {
	f, err := macho.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading Mach-O size: %w", err)
	}
	defer f.Close()
	report := buildMachOSizeReport(path, f, pkgs, level, includeDetails)
	if report == nil || len(report.Modules) == 0 {
		return nil, fmt.Errorf("size report: no allocatable sections found in %s", path)
	}
	return report, nil
}

func collectMachOFatSize(path string, pkgs []Package, level string, includeDetails bool) (*Report, error) {
	// Java class files share 0xcafebabe with universal Mach-O, placing a major
	// class version (>= 45) where Mach-O stores nfat_arch.
	if fh, err := os.Open(path); err == nil {
		var hdr [8]byte
		_, rerr := io.ReadFull(fh, hdr[:])
		fh.Close()
		if rerr == nil && binary.BigEndian.Uint32(hdr[4:8]) >= 45 {
			return nil, ErrUnsupportedFormat
		}
	}
	fat, err := macho.OpenFat(path)
	if err != nil {
		if errors.Is(err, macho.ErrNotFat) {
			return nil, ErrUnsupportedFormat
		}
		return nil, fmt.Errorf("reading Mach-O fat size: %w", err)
	}
	defer fat.Close()
	if len(fat.Arches) == 0 {
		return nil, fmt.Errorf("size report: empty universal Mach-O %s", path)
	}
	f := selectFatArch(fat.Arches)
	report := buildMachOSizeReport(path, f, pkgs, level, includeDetails)
	if report == nil || len(report.Modules) == 0 {
		return nil, fmt.Errorf("size report: no allocatable sections found in %s", path)
	}
	return report, nil
}

func selectFatArch(arches []macho.FatArch) *macho.File {
	var want macho.Cpu
	switch runtime.GOARCH {
	case "arm64":
		want = macho.CpuArm64
	case "amd64":
		want = macho.CpuAmd64
	case "386":
		want = macho.Cpu386
	case "arm":
		want = macho.CpuArm
	}
	if want != 0 {
		for _, a := range arches {
			if a.Cpu == want {
				return a.File
			}
		}
	}
	return arches[0].File
}

func machoSectionKind(sec *macho.Section) sectionKind {
	if sec == nil || sec.Seg == "__DWARF" || sec.Flags&machoAttrDebug != 0 {
		return sectionUnknown
	}
	switch sec.Flags & machoSectionTypeMask {
	case machoSecZerofill, machoSecGBZerofill, machoSecThreadLocalZerofill:
		return sectionBSS
	case machoSecCStringLiterals, machoSec4ByteLiterals, machoSec8ByteLiterals, machoSec16ByteLiterals:
		return sectionROData
	}
	if sec.Flags&(machoAttrPureInstructions|machoAttrSomeInstructions) != 0 {
		return sectionText
	}
	if strings.EqualFold(sec.Seg, "__TEXT") {
		ln := strings.ToLower(sec.Name)
		if strings.Contains(ln, "unwind") || strings.Contains(ln, "eh_frame") ||
			strings.Contains(ln, "except_tab") || strings.Contains(ln, "pclntab") ||
			strings.Contains(ln, "llgo_pcln") || strings.Contains(ln, "llgo_ro1") ||
			strings.Contains(ln, "typelink") || strings.Contains(ln, "itablink") {
			return sectionROData
		}
	}
	return classifySection(sec.Name, sec.Seg)
}

func buildMachOSizeReport(path string, f *macho.File, pkgs []Package, level string, includeDetails bool) *Report {
	data := &readelfData{
		sections: make(map[int]*sectionInfo),
		symbols:  make(map[int][]symbolInfo),
	}
	var allSecs []Section
	for i, sec := range f.Sections {
		if sec == nil || sec.Size == 0 {
			continue
		}
		kind := machoSectionKind(sec)
		isDebug := sec.Seg == "__DWARF" || sec.Flags&machoAttrDebug != 0
		cat := classifySectionCategory(sec.Name, sec.Seg, kind, isDebug)
		if includeDetails {
			allSecs = append(allSecs, Section{
				Segment:  sec.Seg,
				Name:     sec.Name,
				Category: cat,
				Size:     sec.Size,
				Alloc:    kind != sectionUnknown,
			})
		}
		if kind == sectionUnknown {
			continue
		}
		data.sections[i] = &sectionInfo{
			Index:    i,
			Name:     sec.Name,
			Segment:  sec.Seg,
			Category: cat,
			Address:  sec.Addr,
			Size:     sec.Size,
			Kind:     kind,
		}
	}
	if includeDetails {
		for _, load := range f.Loads {
			seg, ok := load.(*macho.Segment)
			if !ok || seg.Nsect != 0 || seg.Filesz == 0 || seg.Name == "__PAGEZERO" {
				continue
			}
			allSecs = append(allSecs, Section{
				Segment:  seg.Name,
				Name:     strings.ToLower(seg.Name),
				Category: CatOther,
				Size:     seg.Filesz,
				Alloc:    false,
			})
		}
	}
	if f.Symtab != nil {
		for _, sym := range f.Symtab.Syms {
			if sym.Type&machoNStab != 0 || sym.Type&machoNType != machoNSect {
				continue
			}
			secIdx := int(sym.Sect) - 1
			if secIdx < 0 || data.sections[secIdx] == nil || sym.Name == "" {
				continue
			}
			sec := data.sections[secIdx]
			// Skip linker segment-header markers (such as __mh_execute_header)
			// whose addresses lie outside the section's byte range.
			if sym.Value < sec.Address || sym.Value >= sec.Address+sec.Size {
				continue
			}
			data.symbols[secIdx] = append(data.symbols[secIdx], symbolInfo{
				Name:         sym.Name,
				SectionIndex: secIdx,
				Address:      sym.Value,
			})
		}
	}
	report := buildSizeReportWithDetails(path, data, pkgs, level, includeDetails)
	if report != nil && includeDetails {
		report.Sections = sortSections(allSecs)
	}
	return report
}
