package objpcln

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
)

const (
	elfSHFLinkOrder   elf.SectionFlag = 0x80
	elfSHFExclude     elf.SectionFlag = 0x80000000
	elfSHTLLVMAddrSig elf.SectionType = 0x6fff4c03
)

func elfPCRel32RelocType(mach elf.Machine) (rType uint32, useRela bool, ok bool) {
	switch mach {
	case elf.EM_X86_64:
		return uint32(elf.R_X86_64_PC32), true, true
	case elf.EM_AARCH64:
		return uint32(elf.R_AARCH64_PREL32), true, true
	case elf.EM_386:
		return uint32(elf.R_386_PC32), false, true
	case elf.EM_ARM:
		return uint32(elf.R_ARM_REL32), false, true
	case elf.EM_RISCV:
		return uint32(elf.R_RISCV_32_PCREL), true, true
	default:
		return 0, false, false
	}
}

func isStrippableELFDebugSection(name string) bool {
	return strings.HasPrefix(name, ".debug_") && name != ".debug_frame"
}

// PatchELF mutates a 32-bit or 64-bit ELF relocatable object in memory:
// optionally strips .debug_* sections (keeping .debug_frame unwind CFI),
// compacts dropped-section symbols out of .symtab and SHT_SYMTAB_SHNDX while
// remapping kept relocations, SHT_GROUP, and SHT_LLVM_ADDRSIG symbol indices,
// allocates a dedicated .shstrtab if e_shstrndx shared .strtab, and appends
// per-function dead-strippable read-only .rodata.llgo_pcln.<i>, llgo_pcln
// (12-byte PC-relative SHF_LINK_ORDER entries, zero dynamic relocations),
// and relocation sections.
func PatchELF(rawObj []byte, funcs []*FuncRecord, stripDWARF bool) ([]byte, error) {
	ef, err := elf.NewFile(bytes.NewReader(rawObj))
	if err != nil {
		return nil, fmt.Errorf("objpcln: parse ELF for patch: %w", err)
	}
	defer ef.Close()

	is64 := ef.Class == elf.ELFCLASS64
	bo := ef.ByteOrder
	ptrSize := uint64(4)
	if is64 {
		ptrSize = 8
	}
	pcRel32Type, useRela, okRel32 := elfPCRel32RelocType(ef.Machine)
	if !okRel32 {
		return nil, fmt.Errorf("objpcln: unsupported ELF PC-relative machine %v", ef.Machine)
	}

	var (
		elfIdent   [16]byte
		elfVersion uint32
		elfFlags   uint32
		oldShstr   int
	)
	if is64 {
		var h elf.Header64
		if err := binary.Read(bytes.NewReader(rawObj), bo, &h); err != nil {
			return nil, err
		}
		elfIdent, elfVersion, elfFlags, oldShstr = h.Ident, h.Version, h.Flags, int(h.Shstrndx)
	} else {
		var h elf.Header32
		if err := binary.Read(bytes.NewReader(rawObj), bo, &h); err != nil {
			return nil, err
		}
		elfIdent, elfVersion, elfFlags, oldShstr = h.Ident, h.Version, h.Flags, int(h.Shstrndx)
	}
	if oldShstr == int(elf.SHN_XINDEX) && len(ef.Sections) > 0 {
		oldShstr = int(ef.Sections[0].Link)
	}

	drop := make([]bool, len(ef.Sections))
	if stripDWARF {
		for i := 1; i < len(ef.Sections); i++ {
			if isStrippableELFDebugSection(ef.Sections[i].Name) {
				drop[i] = true
			}
		}
		for i := 1; i < len(ef.Sections); i++ {
			s := ef.Sections[i]
			if (s.Type == elf.SHT_RELA || s.Type == elf.SHT_REL) && int(s.Info) < len(drop) && drop[s.Info] {
				drop[i] = true
			}
		}
	}

	type secEntry struct {
		name      string
		typ       elf.SectionType
		flags     elf.SectionFlag
		addr      uint64
		link      uint32
		info      uint32
		addralign uint64
		entsize   uint64
		data      []byte
		oldIdx    int
	}

	secMap := make([]int, len(ef.Sections))
	newSecs := []secEntry{{typ: elf.SHT_NULL}}
	oldSymtabIdx, newSymtabIdx, newShndxIdx, newShstrIdx, addrSigIdx := -1, -1, -1, -1, -1

	for i := 1; i < len(ef.Sections); i++ {
		if drop[i] {
			continue
		}
		s := ef.Sections[i]
		var data []byte
		if s.Type != elf.SHT_NOBITS && s.Size > 0 {
			d, derr := s.Data()
			if derr != nil {
				return nil, fmt.Errorf("objpcln: read ELF section %s: %w", s.Name, derr)
			}
			data = slices.Clone(d)
		}
		ni := len(newSecs)
		secMap[i] = ni
		newSecs = append(newSecs, secEntry{
			name: s.Name, typ: s.Type, flags: s.Flags, addr: s.Addr,
			link: s.Link, info: s.Info, addralign: s.Addralign, entsize: s.Entsize,
			data: data, oldIdx: i,
		})
		switch s.Type {
		case elf.SHT_SYMTAB:
			oldSymtabIdx, newSymtabIdx = i, ni
		case elf.SHT_SYMTAB_SHNDX:
			newShndxIdx = ni
		case elfSHTLLVMAddrSig:
			if addrSigIdx < 0 {
				addrSigIdx = ni
			}
		}
		if i == oldShstr {
			newShstrIdx = ni
		}
	}
	if newSymtabIdx < 0 || newShstrIdx < 0 {
		return nil, fmt.Errorf("objpcln: ELF missing SHT_SYMTAB or shstrtab")
	}

	for i := 1; i < len(newSecs); i++ {
		se := &newSecs[i]
		if se.link > 0 && int(se.link) < len(secMap) {
			se.link = uint32(secMap[se.link])
		}
		if se.typ == elf.SHT_RELA || se.typ == elf.SHT_REL || (se.flags&elf.SHF_INFO_LINK != 0) {
			if se.info > 0 && int(se.info) < len(secMap) {
				se.info = uint32(secMap[se.info])
			}
		}
		if se.typ == elf.SHT_GROUP && len(se.data) >= 4 {
			var filtered bytes.Buffer
			filtered.Write(se.data[:4])
			for off := 4; off+4 <= len(se.data); off += 4 {
				m := int(bo.Uint32(se.data[off : off+4]))
				if m > 0 && m < len(secMap) && secMap[m] > 0 {
					var b [4]byte
					bo.PutUint32(b[:], uint32(secMap[m]))
					filtered.Write(b[:])
				}
			}
			se.data = filtered.Bytes()
		}
	}

	symEntSz := 16
	if is64 {
		symEntSz = 24
	}
	symData := newSecs[newSymtabIdx].data
	if len(symData)%symEntSz != 0 {
		return nil, fmt.Errorf("objpcln: misaligned ELF symtab size %d", len(symData))
	}
	origSymCount := len(symData) / symEntSz
	if origSymCount < 1 {
		return nil, fmt.Errorf("objpcln: empty ELF SHT_SYMTAB")
	}
	insertAt := int(newSecs[newSymtabIdx].info)
	if insertAt < 1 || insertAt > origSymCount {
		insertAt = origSymCount
	}

	var origShndx []uint32
	if newShndxIdx >= 0 {
		rawShndx := newSecs[newShndxIdx].data
		origShndx = make([]uint32, origSymCount)
		for i := 0; i < origSymCount && i*4+4 <= len(rawShndx); i++ {
			origShndx[i] = bo.Uint32(rawShndx[i*4 : i*4+4])
		}
	}

	keepSym := make([]bool, origSymCount)
	keepSym[0] = true
	keptShndx := make([]uint32, origSymCount)
	keptLocalCount := 1
	droppedCount := 0
	shndxDirty := false
	hasExtendedKeptSym := false
	for i := 1; i < origSymCount; i++ {
		off := i * symEntSz
		shndxOff := off + 14
		if is64 {
			shndxOff = off + 6
		}
		shndx := bo.Uint16(symData[shndxOff : shndxOff+2])
		origSec := -1
		if shndx < uint16(elf.SHN_LORESERVE) {
			origSec = int(shndx)
		} else if shndx == uint16(elf.SHN_XINDEX) && i < len(origShndx) {
			origSec = int(origShndx[i])
		}
		if origSec > 0 && origSec < len(drop) && drop[origSec] {
			droppedCount++
			continue
		}
		keepSym[i] = true
		if i < insertAt {
			keptLocalCount++
		}
		if origSec > 0 && origSec < len(secMap) {
			mapped := secMap[origSec]
			keptShndx[i] = uint32(mapped)
			if mapped != origSec {
				shndxDirty = true
			}
			if mapped >= int(elf.SHN_LORESERVE) {
				hasExtendedKeptSym = true
				shndxDirty = true
				bo.PutUint16(symData[shndxOff:shndxOff+2], uint16(elf.SHN_XINDEX))
			} else {
				bo.PutUint16(symData[shndxOff:shndxOff+2], uint16(mapped))
			}
		} else if shndx == uint16(elf.SHN_XINDEX) && i < len(origShndx) {
			keptShndx[i] = origShndx[i]
		} else if shndx < uint16(elf.SHN_LORESERVE) {
			keptShndx[i] = uint32(shndx)
		}
	}

	sortedFuncs := slices.Clone(funcs)
	slices.SortFunc(sortedFuncs, func(a, b *FuncRecord) int {
		if a.Addr != b.Addr {
			if a.Addr < b.Addr {
				return -1
			}
			return 1
		}
		if a.SymIdx < b.SymIdx {
			return -1
		}
		if a.SymIdx > b.SymIdx {
			return 1
		}
		return 0
	})

	var (
		batch        CompactBatch
		strSymCount  uint32
		poolSymCount uint32
		extraSecSyms []int
	)
	if len(sortedFuncs) > 0 {
		batch = EncodeCompactBatch(sortedFuncs)
		if batch.Pool != nil && batch.Pool.Root != "" {
			strSymCount = 1
		}
		if batch.Pool != nil && len(batch.Pool.Bytes) > 0 {
			poolSymCount = 1
		}
		hasSecLocalSym := make(map[int]bool)
		for i := 1; i < insertAt; i++ {
			if !keepSym[i] || keptShndx[i] == 0 {
				continue
			}
			if info, _, _, ok := readELFSymMeta(is64, bo, symData, uint32(i)); ok &&
				elf.ST_BIND(info) == elf.STB_LOCAL && elf.ST_TYPE(info) == elf.STT_SECTION {
				hasSecLocalSym[int(keptShndx[i])] = true
			}
		}
		needSecSym := make(map[int]bool)
		for _, f := range sortedFuncs {
			if f.FuncSecIdx <= 0 || f.FuncSecIdx >= len(secMap) {
				continue
			}
			funcSecNew := secMap[f.FuncSecIdx]
			if funcSecNew <= 0 || hasSecLocalSym[funcSecNew] || needSecSym[funcSecNew] {
				continue
			}
			if info, other, _, ok := readELFSymMeta(is64, bo, symData, f.SymIdx); ok && isELFPreemptibleSym(info, other) {
				needSecSym[funcSecNew] = true
				extraSecSyms = append(extraSecSyms, funcSecNew)
			}
		}
	}

	auxLocalCount := strSymCount + poolSymCount
	newLocalCount := uint32(len(sortedFuncs)) + auxLocalCount + uint32(len(extraSecSyms))
	symMap := make([]uint32, origSymCount)
	nextLocal := uint32(1)
	nextGlobal := uint32(keptLocalCount) + newLocalCount
	for i := 1; i < origSymCount; i++ {
		if !keepSym[i] {
			continue
		}
		if i < insertAt {
			symMap[i] = nextLocal
			nextLocal++
		} else {
			symMap[i] = nextGlobal
			nextGlobal++
		}
	}
	remapSym := func(idx uint32) (uint32, error) {
		if idx == 0 {
			return 0, nil
		}
		if int(idx) >= len(symMap) {
			return 0, fmt.Errorf("objpcln: ELF symbol index %d out of range [0,%d)", idx, len(symMap))
		}
		mapped := symMap[idx]
		if mapped == 0 {
			return 0, fmt.Errorf("objpcln: kept ELF reference targets dropped symbol %d", idx)
		}
		return mapped, nil
	}

	if droppedCount > 0 || newLocalCount > 0 {
		for i := 1; i < len(newSecs); i++ {
			se := &newSecs[i]
			if se.typ == elf.SHT_GROUP {
				remapped, rerr := remapSym(se.info)
				if rerr != nil {
					return nil, fmt.Errorf("objpcln: remap SHT_GROUP %q signature: %w", se.name, rerr)
				}
				se.info = remapped
				continue
			}
			if se.typ == elfSHTLLVMAddrSig {
				if se.link != uint32(newSymtabIdx) && oldSymtabIdx >= 0 {
					continue
				}
				remapped, rerr := remapELFAddrSigSyms(se.data, symMap)
				if rerr != nil {
					return nil, fmt.Errorf("objpcln: remap %q: %w", se.name, rerr)
				}
				se.data = remapped
				continue
			}
			if se.typ != elf.SHT_RELA && se.typ != elf.SHT_REL {
				continue
			}
			if se.link != uint32(newSymtabIdx) && oldSymtabIdx >= 0 {
				continue
			}
			if rerr := remapELFRelocSyms(is64, bo, se.typ == elf.SHT_RELA, se.data, remapSym); rerr != nil {
				return nil, fmt.Errorf("objpcln: remap relocations in %q: %w", se.name, rerr)
			}
		}
	}

	newSymBytes := make([]byte, int(newLocalCount)*symEntSz)
	var newShndxEntries []uint32
	needExtendedShndx := newShndxIdx >= 0 || hasExtendedKeptSym || len(newSecs)+len(sortedFuncs)*4+2 >= int(elf.SHN_LORESERVE)
	if needExtendedShndx {
		newShndxEntries = make([]uint32, int(newLocalCount))
	}

	relType := elf.SHT_REL
	relPrefix := ".rel."
	relEntSz := uint64(8)
	if useRela {
		relType = elf.SHT_RELA
		relPrefix = ".rela."
		if is64 {
			relEntSz = 24
		} else {
			relEntSz = 12
		}
	} else if is64 {
		relEntSz = 16
	}

	writeLocalSecSym := func(slot int, secIdx int) uint32 {
		symOff := slot * symEntSz
		shndxVal := uint16(secIdx)
		if secIdx >= int(elf.SHN_LORESERVE) {
			shndxVal = uint16(elf.SHN_XINDEX)
		}
		if needExtendedShndx {
			newShndxEntries[slot] = uint32(secIdx)
		}
		if is64 {
			newSymBytes[symOff+4] = elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION)
			bo.PutUint16(newSymBytes[symOff+6:symOff+8], shndxVal)
		} else {
			newSymBytes[symOff+12] = elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION)
			bo.PutUint16(newSymBytes[symOff+14:symOff+16], shndxVal)
		}
		return uint32(keptLocalCount + slot)
	}

	var strSecSymIdx uint32
	var poolSecSymIdx uint32
	nextAuxSlot := 0
	if strSymCount > 0 {
		strData := append([]byte(batch.Pool.Root), 0)
		strFlags := elf.SHF_ALLOC
		var strEntSz uint64
		if useRela {
			strFlags |= elf.SHF_MERGE | elf.SHF_STRINGS
			strEntSz = 1
		}
		strSecIdx := len(newSecs)
		newSecs = append(newSecs, secEntry{
			name: ".rodata.llgo_pcln_str", typ: elf.SHT_PROGBITS,
			flags: strFlags, addralign: 1, entsize: strEntSz, data: strData,
		})
		strSecSymIdx = writeLocalSecSym(nextAuxSlot, strSecIdx)
		nextAuxSlot++
	}
	if poolSymCount > 0 {
		poolSecIdx := len(newSecs)
		newSecs = append(newSecs, secEntry{
			name: ".rodata.llgo_pcln_pool", typ: elf.SHT_PROGBITS,
			flags: elf.SHF_ALLOC, addralign: 1, data: slices.Clone(batch.Pool.Bytes),
		})
		poolSecSymIdx = writeLocalSecSym(nextAuxSlot, poolSecIdx)
		nextAuxSlot++
		if strSymCount > 0 {
			poolRelData := make([]byte, int(relEntSz))
			writeELFRelocAddend(is64, bo, useRela, poolRelData, 0, strSecSymIdx, pcRel32Type, 0)
			newSecs = append(newSecs, secEntry{
				name: relPrefix + "rodata.llgo_pcln_pool", typ: relType,
				flags: elf.SHF_INFO_LINK, link: uint32(newSymtabIdx),
				info: uint32(poolSecIdx), addralign: ptrSize, entsize: relEntSz, data: poolRelData,
			})
		}
	}

	secLocalSym := make(map[int]uint32)
	for i := 1; i < insertAt; i++ {
		if !keepSym[i] || keptShndx[i] == 0 {
			continue
		}
		if info, _, _, ok := readELFSymMeta(is64, bo, symData, uint32(i)); ok &&
			elf.ST_BIND(info) == elf.STB_LOCAL && elf.ST_TYPE(info) == elf.STT_SECTION {
			if _, exists := secLocalSym[int(keptShndx[i])]; !exists {
				secLocalSym[int(keptShndx[i])] = symMap[i]
			}
		}
	}
	for k, secIdx := range extraSecSyms {
		secLocalSym[secIdx] = writeLocalSecSym(int(auxLocalCount)+k, secIdx)
	}

	var pclnAddrSigSyms []uint32
	for i, f := range sortedFuncs {
		cp := batch.Payloads[i]
		funcSecNew := 0
		if f.FuncSecIdx > 0 && f.FuncSecIdx < len(secMap) {
			funcSecNew = secMap[f.FuncSecIdx]
		}
		grpSecNew := 0
		if f.ELFGroupSecIdx > 0 && f.ELFGroupSecIdx < len(secMap) {
			grpSecNew = secMap[f.ELFGroupSecIdx]
		}
		grpFlag := elf.SectionFlag(0)
		if grpSecNew > 0 {
			grpFlag = elf.SHF_GROUP
		}

		payBytes := slices.Clone(cp.Bytes)
		rodataIdx := len(newSecs)
		newSecs = append(newSecs, secEntry{
			name: fmt.Sprintf(".rodata.llgo_pcln.%d", i), typ: elf.SHT_PROGBITS,
			flags: elf.SHF_ALLOC | grpFlag, addralign: 1, data: payBytes,
		})
		paySymIdx := writeLocalSecSym(int(auxLocalCount)+len(extraSecSyms)+i, rodataIdx)

		rodataRelIdx := 0
		if cp.HasPoolRel {
			roRelData := make([]byte, int(relEntSz))
			writeELFRelocAddend(is64, bo, useRela, roRelData, 1, poolSecSymIdx, pcRel32Type, 0)
			rodataRelIdx = len(newSecs)
			newSecs = append(newSecs, secEntry{
				name: fmt.Sprintf("%srodata.llgo_pcln.%d", relPrefix, i), typ: relType,
				flags: elf.SHF_INFO_LINK | grpFlag, link: uint32(newSymtabIdx),
				info: uint32(rodataIdx), addralign: ptrSize, entsize: relEntSz, data: roRelData,
			})
		}

		fnSymIdx, rerr := remapSym(f.SymIdx)
		if rerr != nil {
			return nil, fmt.Errorf("objpcln: remap llgo_pcln func %q: %w", f.GoName, rerr)
		}
		if len(f.Lines) > 0 && fnSymIdx != 0 {
			pclnAddrSigSyms = append(pclnAddrSigSyms, fnSymIdx)
		}
		relFnSym := fnSymIdx
		var relFnAddend int64
		if info, other, val, ok := readELFSymMeta(is64, bo, symData, f.SymIdx); ok && isELFPreemptibleSym(info, other) {
			if secSym := secLocalSym[funcSecNew]; secSym != 0 {
				relFnSym = secSym
				relFnAddend = int64(val)
			}
		}

		entData := make([]byte, EmbeddedEntrySize)
		if !useRela && relFnAddend != 0 {
			bo.PutUint32(entData[0:4], uint32(relFnAddend))
		}
		bo.PutUint32(entData[8:12], PackEmbeddedSizeFlags(f.FnSize, cp.Flags))
		pclnIdx := len(newSecs)
		pclnFlags := elf.SHF_ALLOC | grpFlag
		if funcSecNew > 0 {
			pclnFlags |= elfSHFLinkOrder
		}
		newSecs = append(newSecs, secEntry{
			name: "llgo_pcln", typ: elf.SHT_PROGBITS, flags: pclnFlags,
			link: uint32(funcSecNew), addralign: EmbeddedEntryAlign, data: entData,
		})

		relData := make([]byte, int(relEntSz)*2)
		writeELFRelocAddend(is64, bo, useRela, relData[0:relEntSz], 0, relFnSym, pcRel32Type, relFnAddend)
		writeELFRelocAddend(is64, bo, useRela, relData[relEntSz:relEntSz*2], 4, paySymIdx, pcRel32Type, 0)
		relIdx := len(newSecs)
		newSecs = append(newSecs, secEntry{
			name: relPrefix + "llgo_pcln", typ: relType, flags: elf.SHF_INFO_LINK | grpFlag,
			link: uint32(newSymtabIdx), info: uint32(pclnIdx), addralign: ptrSize, entsize: relEntSz, data: relData,
		})

		if grpSecNew > 0 {
			var members [16]byte
			nMem := 0
			bo.PutUint32(members[nMem:nMem+4], uint32(rodataIdx))
			nMem += 4
			if rodataRelIdx > 0 {
				bo.PutUint32(members[nMem:nMem+4], uint32(rodataRelIdx))
				nMem += 4
			}
			bo.PutUint32(members[nMem:nMem+4], uint32(pclnIdx))
			nMem += 4
			bo.PutUint32(members[nMem:nMem+4], uint32(relIdx))
			nMem += 4
			newSecs[grpSecNew].data = append(newSecs[grpSecNew].data, members[:nMem]...)
		}
	}

	if len(pclnAddrSigSyms) > 0 {
		// Record PCLN-lined Go functions in SHT_LLVM_ADDRSIG so --icf=safe
		// preserves distinct function PCs for stack tracebacks while still
		// folding identical line-less stubs and read-only data.
		if addrSigIdx >= 0 && newSecs[addrSigIdx].link == uint32(newSymtabIdx) {
			updated, aerr := appendELFAddrSigSyms(newSecs[addrSigIdx].data, pclnAddrSigSyms)
			if aerr != nil {
				return nil, fmt.Errorf("objpcln: update %q: %w", newSecs[addrSigIdx].name, aerr)
			}
			newSecs[addrSigIdx].data = updated
		} else {
			updated, aerr := appendELFAddrSigSyms(nil, pclnAddrSigSyms)
			if aerr != nil {
				return nil, fmt.Errorf("objpcln: encode .llvm_addrsig: %w", aerr)
			}
			newSecs = append(newSecs, secEntry{
				name: ".llvm_addrsig", typ: elfSHTLLVMAddrSig,
				flags: elfSHFExclude, link: uint32(newSymtabIdx),
				addralign: 1, data: updated,
			})
		}
	}

	var finalShndx []uint32
	if droppedCount > 0 || newLocalCount > 0 {
		totalSyms := origSymCount - droppedCount + int(newLocalCount)
		merged := make([]byte, 0, totalSyms*symEntSz)
		if needExtendedShndx {
			finalShndx = make([]uint32, 0, totalSyms)
		}
		appendKept := func(idx int) {
			off := idx * symEntSz
			merged = append(merged, symData[off:off+symEntSz]...)
			if needExtendedShndx {
				finalShndx = append(finalShndx, keptShndx[idx])
			}
		}
		appendKept(0)
		for i := 1; i < insertAt; i++ {
			if keepSym[i] {
				appendKept(i)
			}
		}
		merged = append(merged, newSymBytes...)
		if needExtendedShndx {
			finalShndx = append(finalShndx, newShndxEntries...)
		}
		for i := insertAt; i < origSymCount; i++ {
			if keepSym[i] {
				appendKept(i)
			}
		}
		newSecs[newSymtabIdx].data = merged
		newSecs[newSymtabIdx].info = uint32(keptLocalCount) + newLocalCount
	} else if needExtendedShndx && shndxDirty {
		finalShndx = keptShndx
	}
	if len(finalShndx) > 0 {
		shndxBuf := make([]byte, len(finalShndx)*4)
		for i, v := range finalShndx {
			bo.PutUint32(shndxBuf[i*4:i*4+4], v)
		}
		if newShndxIdx >= 0 {
			newSecs[newShndxIdx].data = shndxBuf
		} else {
			newSecs = append(newSecs, secEntry{
				name: ".symtab_shndx", typ: elf.SHT_SYMTAB_SHNDX,
				link: uint32(newSymtabIdx), addralign: 4, entsize: 4, data: shndxBuf,
			})
		}
	}

	// Never overwrite .strtab when clang/LLVM shares it as both sh_link and e_shstrndx.
	if newShstrIdx == int(newSecs[newSymtabIdx].link) {
		newShstrIdx = len(newSecs)
		newSecs = append(newSecs, secEntry{name: ".shstrtab", typ: elf.SHT_STRTAB, addralign: 1})
	}
	var shstr bytes.Buffer
	shstr.WriteByte(0)
	nameOffs := make([]uint32, len(newSecs))
	strOffCache := make(map[string]uint32, len(newSecs))
	for i := 1; i < len(newSecs); i++ {
		n := newSecs[i].name
		if off, ok := strOffCache[n]; ok {
			nameOffs[i] = off
			continue
		}
		off := uint32(shstr.Len())
		shstr.WriteString(n)
		shstr.WriteByte(0)
		strOffCache[n] = off
		nameOffs[i] = off
	}
	newSecs[newShstrIdx].data = shstr.Bytes()

	ehdrSize := 52
	shEntSize := uint16(40)
	if is64 {
		ehdrSize = 64
		shEntSize = 64
	}
	var out bytes.Buffer
	out.Write(make([]byte, ehdrSize))
	secOffs := make([]uint64, len(newSecs))
	for i := 1; i < len(newSecs); i++ {
		if newSecs[i].typ == elf.SHT_NOBITS {
			secOffs[i] = uint64(out.Len())
			continue
		}
		align := int(min(max(newSecs[i].addralign, 1), 64))
		padBuf(&out, align)
		secOffs[i] = uint64(out.Len())
		out.Write(newSecs[i].data)
	}
	padBuf(&out, int(ptrSize))
	shOff := uint64(out.Len())

	shnumField := uint16(len(newSecs))
	shstrField := uint16(newShstrIdx)
	if len(newSecs) >= int(elf.SHN_LORESERVE) {
		shnumField = 0
		newSecs[0].data = nil
	}
	if newShstrIdx >= int(elf.SHN_LORESERVE) {
		shstrField = uint16(elf.SHN_XINDEX)
		newSecs[0].link = uint32(newShstrIdx)
	}

	for i, s := range newSecs {
		sz := uint64(len(s.data))
		if i == 0 && shnumField == 0 {
			sz = uint64(len(newSecs))
		} else if s.typ == elf.SHT_NOBITS && s.oldIdx > 0 {
			sz = ef.Sections[s.oldIdx].Size
		}
		if is64 {
			_ = binary.Write(&out, bo, elf.Section64{
				Name: nameOffs[i], Type: uint32(s.typ), Flags: uint64(s.flags),
				Addr: s.addr, Off: secOffs[i], Size: sz, Link: s.link, Info: s.info,
				Addralign: s.addralign, Entsize: s.entsize,
			})
		} else {
			_ = binary.Write(&out, bo, elf.Section32{
				Name: nameOffs[i], Type: uint32(s.typ), Flags: uint32(s.flags),
				Addr: uint32(s.addr), Off: uint32(secOffs[i]), Size: uint32(sz),
				Link: s.link, Info: s.info, Addralign: uint32(s.addralign), Entsize: uint32(s.entsize),
			})
		}
	}

	raw := out.Bytes()
	var hbuf bytes.Buffer
	if is64 {
		_ = binary.Write(&hbuf, bo, elf.Header64{
			Ident: elfIdent, Type: uint16(elf.ET_REL), Machine: uint16(ef.Machine),
			Version: elfVersion, Shoff: shOff, Flags: elfFlags,
			Ehsize: uint16(ehdrSize), Shentsize: shEntSize, Shnum: shnumField, Shstrndx: shstrField,
		})
	} else {
		_ = binary.Write(&hbuf, bo, elf.Header32{
			Ident: elfIdent, Type: uint16(elf.ET_REL), Machine: uint16(ef.Machine),
			Version: elfVersion, Shoff: uint32(shOff), Flags: elfFlags,
			Ehsize: uint16(ehdrSize), Shentsize: shEntSize, Shnum: shnumField, Shstrndx: shstrField,
		})
	}
	copy(raw[:ehdrSize], hbuf.Bytes())
	return raw, nil
}
