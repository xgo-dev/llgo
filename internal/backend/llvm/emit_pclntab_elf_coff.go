package llvm

import (
	"bytes"
	"debug/dwarf"
	"debug/elf"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
)

type elfGroupRef struct {
	sigName string
	secIdx  int
}

func extractPCLNELFBytes(rawObj []byte, funcMap map[string]cguFuncMeta) ([]*pclnFuncRecord, error) {
	ef, err := elf.NewFile(bytes.NewReader(rawObj))
	if err != nil {
		return nil, fmt.Errorf("pclntab: parse ELF: %w", err)
	}
	defer ef.Close()

	syms, err := ef.Symbols()
	if err != nil {
		return nil, nil
	}

	// Assign synthetic non-overlapping virtual base addresses to each executable
	// section so multi-section (-ffunction-sections) DWARF relocations never alias.
	secBase := make([]uint64, len(ef.Sections))
	curBase := uint64(0x10000)
	for i, sec := range ef.Sections {
		if sec.Flags&elf.SHF_EXECINSTR == 0 {
			continue
		}
		secBase[i] = curBase
		span := max(sec.Size, 16)
		curBase = (curBase + span + 15) &^ 15
	}

	// Map section index -> COMDAT group signature symbol + group section index.
	secGroup := collectELFSectionGroups(ef, syms)

	type secSym struct {
		name   string
		value  uint64
		size   uint64
		symIdx uint32
	}
	bySec := make(map[elf.SectionIndex][]secSym)
	for i, s := range syms {
		if int(s.Section) <= 0 || int(s.Section) >= len(ef.Sections) {
			continue
		}
		if ef.Sections[s.Section].Flags&elf.SHF_EXECINSTR == 0 {
			continue
		}
		if s.Name == "" {
			continue
		}
		// ef.Symbols() omits STN_UNDEF (index 0), so true ELF symtab index is i+1.
		bySec[s.Section] = append(bySec[s.Section], secSym{name: s.Name, value: s.Value, size: s.Size, symIdx: uint32(i + 1)})
	}

	var funcs []*pclnFuncRecord
	for secIdx, list := range bySec {
		slices.SortFunc(list, func(a, b secSym) int {
			if a.value != b.value {
				if a.value < b.value {
					return -1
				}
				return 1
			}
			return strings.Compare(a.name, b.name)
		})
		secSize := ef.Sections[secIdx].Size
		base := secBase[secIdx]
		grp := secGroup[int(secIdx)]
		for i, rs := range list {
			meta, ok := funcMap[rs.name]
			if !ok {
				continue
			}
			sz := rs.size
			if sz == 0 {
				end := secSize
				for j := i + 1; j < len(list); j++ {
					if list[j].value > rs.value {
						end = list[j].value
						break
					}
				}
				if end > rs.value {
					sz = end - rs.value
				}
			}
			funcs = append(funcs, &pclnFuncRecord{
				asmSym:         meta.asmSym,
				origSym:        meta.sym,
				goName:         meta.goName,
				addr:           base + rs.value,
				fnSize:         uint32(sz),
				flags:          meta.flags,
				symIdx:         rs.symIdx,
				funcSecIdx:     int(secIdx),
				elfGroupSecIdx: grp.secIdx,
				elfGroup:       grp.sigName,
			})
		}
	}
	if len(funcs) == 0 {
		return nil, nil
	}
	slices.SortFunc(funcs, func(a, b *pclnFuncRecord) int {
		if a.addr < b.addr {
			return -1
		}
		if a.addr > b.addr {
			return 1
		}
		return 0
	})

	if dw, derr := loadRelocatedELFDWARF(ef, syms, secBase); derr == nil && dw != nil {
		extractDWARFPCLN(dw, funcs)
	}
	return funcs, nil
}

func collectELFSectionGroups(ef *elf.File, syms []elf.Symbol) map[int]elfGroupRef {
	groups := make(map[int]elfGroupRef)
	for secIdx, sec := range ef.Sections {
		if sec.Type != elf.SHT_GROUP {
			continue
		}
		// SHT_GROUP sh_info holds the 1-based symbol table index of the group signature.
		symIdx := int(sec.Info) - 1
		if symIdx < 0 || symIdx >= len(syms) {
			continue
		}
		sigName := syms[symIdx].Name
		if sigName == "" {
			continue
		}
		data, err := sec.Data()
		if err != nil || len(data) < 8 {
			continue
		}
		for off := 4; off+4 <= len(data); off += 4 {
			member := int(ef.ByteOrder.Uint32(data[off : off+4]))
			groups[member] = elfGroupRef{sigName: sigName, secIdx: secIdx}
		}
	}
	return groups
}

func loadRelocatedELFDWARF(ef *elf.File, syms []elf.Symbol, secBase []uint64) (*dwarf.Data, error) {
	secData := make(map[string][]byte)
	for _, sec := range ef.Sections {
		if strings.HasPrefix(sec.Name, ".debug_") {
			d, err := sec.Data()
			if err != nil {
				continue
			}
			secData[sec.Name] = slices.Clone(d)
		}
	}
	if len(secData[".debug_info"]) == 0 && len(secData[".debug_line"]) == 0 {
		return nil, nil
	}

	resolveSymAddr := func(symIdx uint32) (uint64, bool) {
		if symIdx == 0 || int(symIdx-1) >= len(syms) {
			return 0, false
		}
		s := syms[symIdx-1]
		if int(s.Section) >= 0 && int(s.Section) < len(secBase) {
			return secBase[s.Section] + s.Value, true
		}
		return s.Value, true
	}

	bo := ef.ByteOrder
	for _, rsec := range ef.Sections {
		if rsec.Type != elf.SHT_RELA && rsec.Type != elf.SHT_REL {
			continue
		}
		tgtIdx := int(rsec.Info)
		if tgtIdx < 0 || tgtIdx >= len(ef.Sections) {
			continue
		}
		tgtName := ef.Sections[tgtIdx].Name
		buf, ok := secData[tgtName]
		if !ok {
			continue
		}
		rdata, err := rsec.Data()
		if err != nil {
			continue
		}
		applyELFDebugRelocs(ef.Class, ef.Machine, bo, rsec.Type == elf.SHT_RELA, rdata, buf, resolveSymAddr)
	}

	dw, err := dwarf.New(
		secData[".debug_abbrev"],
		secData[".debug_aranges"],
		secData[".debug_frame"],
		secData[".debug_info"],
		secData[".debug_line"],
		secData[".debug_pubnames"],
		secData[".debug_ranges"],
		secData[".debug_str"],
	)
	if err != nil {
		return nil, err
	}
	for _, extra := range []string{".debug_addr", ".debug_line_str", ".debug_rnglists", ".debug_str_offsets"} {
		if d := secData[extra]; len(d) > 0 {
			_ = dw.AddSection(extra, d)
		}
	}
	return dw, nil
}

func applyELFDebugRelocs(
	class elf.Class,
	mach elf.Machine,
	bo binary.ByteOrder,
	isRela bool,
	rdata, buf []byte,
	resolveSym func(uint32) (uint64, bool),
) {
	entSz := 16
	if class == elf.ELFCLASS64 {
		if isRela {
			entSz = 24
		} else {
			entSz = 16
		}
	} else if isRela {
		entSz = 12
	} else {
		entSz = 8
	}
	for off := 0; off+entSz <= len(rdata); off += entSz {
		var rOff uint64
		var rSym, rType uint32
		var rAdd int64
		if class == elf.ELFCLASS64 {
			rOff = bo.Uint64(rdata[off : off+8])
			info := bo.Uint64(rdata[off+8 : off+16])
			rSym = uint32(info >> 32)
			rType = uint32(info & 0xffffffff)
			if isRela {
				rAdd = int64(bo.Uint64(rdata[off+16 : off+24]))
			}
		} else {
			rOff = uint64(bo.Uint32(rdata[off : off+4]))
			info := bo.Uint32(rdata[off+4 : off+8])
			rSym = info >> 8
			rType = info & 0xff
			if isRela {
				rAdd = int64(int32(bo.Uint32(rdata[off+8 : off+12])))
			}
		}
		symAddr, ok := resolveSym(rSym)
		if !ok {
			continue
		}
		width := elfAbsRelocWidth(mach, rType)
		if width == 0 || rOff+uint64(width) > uint64(len(buf)) {
			continue
		}
		val := uint64(int64(symAddr) + rAdd)
		if !isRela {
			if width == 8 {
				val += bo.Uint64(buf[rOff : rOff+8])
			} else {
				val += uint64(bo.Uint32(buf[rOff : rOff+4]))
			}
		}
		if width == 8 {
			bo.PutUint64(buf[rOff:rOff+8], val)
		} else {
			bo.PutUint32(buf[rOff:rOff+4], uint32(val))
		}
	}
}

func elfAbsRelocWidth(mach elf.Machine, rType uint32) int {
	switch mach {
	case elf.EM_X86_64:
		switch elf.R_X86_64(rType) {
		case elf.R_X86_64_64:
			return 8
		case elf.R_X86_64_32, elf.R_X86_64_32S:
			return 4
		}
	case elf.EM_AARCH64:
		switch elf.R_AARCH64(rType) {
		case elf.R_AARCH64_ABS64:
			return 8
		case elf.R_AARCH64_ABS32:
			return 4
		}
	case elf.EM_386:
		if elf.R_386(rType) == elf.R_386_32 {
			return 4
		}
	case elf.EM_ARM:
		if elf.R_ARM(rType) == elf.R_ARM_ABS32 {
			return 4
		}
	case elf.EM_RISCV:
		switch elf.R_RISCV(rType) {
		case elf.R_RISCV_64:
			return 8
		case elf.R_RISCV_32:
			return 4
		}
	}
	return 0
}

func extractPCLNCOFFBytes(rawObj []byte, funcMap map[string]cguFuncMeta) ([]*pclnFuncRecord, error) {
	pf, err := pe.NewFile(bytes.NewReader(rawObj))
	if err != nil {
		return nil, fmt.Errorf("pclntab: parse COFF: %w", err)
	}
	defer pf.Close()

	const (
		imageScnMemExecute = 0x20000000
		imageScnLnkComdat  = 0x00001000
	)
	secBase := make([]uint64, len(pf.Sections))
	curBase := uint64(0x10000)
	for i, sec := range pf.Sections {
		if sec.Characteristics&imageScnMemExecute == 0 && !strings.HasPrefix(sec.Name, ".text") {
			continue
		}
		secBase[i] = curBase
		span := max(uint64(sec.Size), 16)
		curBase = (curBase + span + 15) &^ 15
	}

	type secSym struct {
		name   string
		value  uint64
		symIdx uint32
	}
	bySec := make(map[int][]secSym)
	for i := 0; i < len(pf.COFFSymbols); {
		cs := pf.COFFSymbols[i]
		secIdx := int(cs.SectionNumber) - 1
		if secIdx >= 0 && secIdx < len(pf.Sections) && secBase[secIdx] != 0 {
			if name, nerr := cs.FullName(pf.StringTable); nerr == nil && name != "" {
				bySec[secIdx] = append(bySec[secIdx], secSym{
					name:   name,
					value:  uint64(cs.Value),
					symIdx: uint32(i),
				})
			}
		}
		i += 1 + int(cs.NumberOfAuxSymbols)
	}

	var funcs []*pclnFuncRecord
	for secIdx, list := range bySec {
		slices.SortFunc(list, func(a, b secSym) int {
			if a.value != b.value {
				if a.value < b.value {
					return -1
				}
				return 1
			}
			return strings.Compare(a.name, b.name)
		})
		sec := pf.Sections[secIdx]
		isComdat := sec.Characteristics&imageScnLnkComdat != 0
		base := secBase[secIdx]
		for i, rs := range list {
			meta, ok := funcMap[rs.name]
			if !ok {
				continue
			}
			end := uint64(sec.Size)
			for j := i + 1; j < len(list); j++ {
				if list[j].value > rs.value {
					end = list[j].value
					break
				}
			}
			var sz uint32
			if end > rs.value {
				sz = uint32(end - rs.value)
			}
			funcs = append(funcs, &pclnFuncRecord{
				asmSym:     meta.asmSym,
				origSym:    meta.sym,
				goName:     meta.goName,
				addr:       base + rs.value,
				fnSize:     sz,
				flags:      meta.flags,
				symIdx:     rs.symIdx,
				funcSecIdx: secIdx + 1, // 1-based COFF section number
				isCOMDAT:   isComdat,
			})
		}
	}
	if len(funcs) == 0 {
		return nil, nil
	}
	slices.SortFunc(funcs, func(a, b *pclnFuncRecord) int {
		if a.addr < b.addr {
			return -1
		}
		if a.addr > b.addr {
			return 1
		}
		return 0
	})

	if dw, derr := loadRelocatedCOFFDWARF(pf, secBase); derr == nil && dw != nil {
		extractDWARFPCLN(dw, funcs)
	}
	return funcs, nil
}

func loadRelocatedCOFFDWARF(pf *pe.File, secBase []uint64) (*dwarf.Data, error) {
	secData := make(map[string][]byte)
	for _, sec := range pf.Sections {
		if !strings.HasPrefix(sec.Name, ".debug_") {
			continue
		}
		d, err := sec.Data()
		if err != nil {
			continue
		}
		cp := slices.Clone(d)
		for _, rel := range sec.Relocs {
			idx := int(rel.SymbolTableIndex)
			if idx < 0 || idx >= len(pf.COFFSymbols) {
				continue
			}
			cs := pf.COFFSymbols[idx]
			secIdx := int(cs.SectionNumber) - 1
			if secIdx < 0 || secIdx >= len(secBase) {
				continue
			}
			targetAddr := secBase[secIdx] + uint64(cs.Value)
			off := uint64(rel.VirtualAddress)
			switch pf.FileHeader.Machine {
			case pe.IMAGE_FILE_MACHINE_AMD64:
				switch rel.Type {
				case 1: // IMAGE_REL_AMD64_ADDR64
					if off+8 <= uint64(len(cp)) {
						cur := binary.LittleEndian.Uint64(cp[off : off+8])
						binary.LittleEndian.PutUint64(cp[off:off+8], cur+targetAddr)
					}
				case 2, 11: // ADDR32, SECREL
					if off+4 <= uint64(len(cp)) {
						cur := binary.LittleEndian.Uint32(cp[off : off+4])
						if rel.Type == 11 {
							binary.LittleEndian.PutUint32(cp[off:off+4], cur+cs.Value)
						} else {
							binary.LittleEndian.PutUint32(cp[off:off+4], cur+uint32(targetAddr))
						}
					}
				}
			case pe.IMAGE_FILE_MACHINE_ARM64:
				switch rel.Type {
				case 14: // IMAGE_REL_ARM64_ADDR64
					if off+8 <= uint64(len(cp)) {
						cur := binary.LittleEndian.Uint64(cp[off : off+8])
						binary.LittleEndian.PutUint64(cp[off:off+8], cur+targetAddr)
					}
				case 1, 8: // ADDR32, SECREL
					if off+4 <= uint64(len(cp)) {
						cur := binary.LittleEndian.Uint32(cp[off : off+4])
						if rel.Type == 8 {
							binary.LittleEndian.PutUint32(cp[off:off+4], cur+cs.Value)
						} else {
							binary.LittleEndian.PutUint32(cp[off:off+4], cur+uint32(targetAddr))
						}
					}
				}
			}
		}
		secData[sec.Name] = cp
	}
	if len(secData[".debug_info"]) == 0 && len(secData[".debug_line"]) == 0 {
		return nil, nil
	}
	return dwarf.New(
		secData[".debug_abbrev"],
		secData[".debug_aranges"],
		secData[".debug_frame"],
		secData[".debug_info"],
		secData[".debug_line"],
		secData[".debug_pubnames"],
		secData[".debug_ranges"],
		secData[".debug_str"],
	)
}
