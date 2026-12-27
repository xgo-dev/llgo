// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package dwarfcompress

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

const (
	elfHeader32Size    = 52
	elfHeader64Size    = 64
	elfProg32Size      = 32
	elfProg64Size      = 56
	elfSection32Size   = 40
	elfSection64Size   = 64
	elfChdr32Size      = 12
	elfChdr64Size      = 24
	elfPNXNum          = 0xffff
	elfMaxSectionAlign = 65536
)

type elfMeta struct {
	is64      bool
	bo        binary.ByteOrder
	ehsize    uint64
	phoff     uint64
	phentsize uint64
	phnum     uint64
	shoff     uint64
	shentsize uint64
	shnum     uint64
	shstrndx  uint64
	chdrAlign uint64
}

type rawELFSection struct {
	typ    elf.SectionType
	flags  elf.SectionFlag
	offset uint64
	size   uint64
	link   uint32
	info   uint32
	align  uint64
}

type rawELFProg struct {
	offset uint64
	filesz uint64
}

type elfSpan struct {
	start uint64
	end   uint64
}

func compressELF(raw []byte, level int) ([]byte, error) {
	meta, progs, rawSections, err := parseELFMeta(raw)
	if err != nil {
		return nil, err
	}
	if meta.shnum == 0 {
		return raw, nil
	}
	f, err := elf.NewFile(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if len(f.Sections) != int(meta.shnum) {
		return nil, fmt.Errorf("inconsistent ELF section count")
	}

	// Track sections targeted by relocation sections and compute the highest
	// byte occupied by fixed headers, segments, or allocatable sections.
	relocTargets := make(map[int]bool)
	fixedEnd := meta.ehsize
	if meta.phnum > 0 {
		fixedEnd = max(fixedEnd, meta.phoff+meta.phnum*meta.phentsize)
	}
	for _, p := range progs {
		if p.filesz > 0 {
			fixedEnd = max(fixedEnd, p.offset+p.filesz)
		} else if p.offset > 0 {
			fixedEnd = max(fixedEnd, p.offset)
		}
	}
	for _, s := range rawSections {
		if s.typ == elf.SHT_REL || s.typ == elf.SHT_RELA {
			relocTargets[int(s.info)] = true
		}
		if s.flags&elf.SHF_ALLOC != 0 {
			if s.typ != elf.SHT_NOBITS {
				fixedEnd = max(fixedEnd, s.offset+s.size)
			} else if s.offset > 0 {
				fixedEnd = max(fixedEnd, s.offset)
			}
		}
	}

	compData := make(map[int][]byte)
	var repackStart uint64 = math.MaxUint64
	for i, s := range f.Sections {
		if i == 0 {
			continue
		}
		rs := rawSections[i]
		if rs.typ != elf.SHT_PROGBITS || rs.flags&elf.SHF_ALLOC != 0 || rs.flags&elf.SHF_COMPRESSED != 0 || rs.size == 0 {
			continue
		}
		if !strings.HasPrefix(s.Name, ".debug_") || s.Name == ".debug_gdb_scripts" {
			continue
		}
		if relocTargets[i] {
			return nil, fmt.Errorf("unrelocated ELF DWARF section %s", s.Name)
		}
		if rs.offset < fixedEnd {
			return nil, fmt.Errorf("ELF DWARF section %s precedes loadable segments", s.Name)
		}
		encoded, err := elfCompressed(raw[rs.offset:rs.offset+rs.size], meta.is64, meta.bo, rs.align, level)
		if err != nil {
			return nil, err
		}
		if encoded == nil {
			continue
		}
		compData[i] = encoded
		if rs.offset < repackStart {
			repackStart = rs.offset
		}
	}
	if len(compData) == 0 {
		return raw, nil
	}

	if err := verifyELFSymbols(f, compData); err != nil {
		return nil, err
	}

	return repackELF(raw, meta, rawSections, compData, repackStart)
}

func parseELFMeta(raw []byte) (elfMeta, []rawELFProg, []rawELFSection, error) {
	var meta elfMeta
	if len(raw) < elf.EI_NIDENT || string(raw[:4]) != elf.ELFMAG {
		return meta, nil, nil, fmt.Errorf("truncated ELF header")
	}
	switch elf.Class(raw[elf.EI_CLASS]) {
	case elf.ELFCLASS32:
		meta.is64 = false
		meta.chdrAlign = 4
	case elf.ELFCLASS64:
		meta.is64 = true
		meta.chdrAlign = 8
	default:
		return meta, nil, nil, fmt.Errorf("unsupported ELF class %d", raw[elf.EI_CLASS])
	}
	switch elf.Data(raw[elf.EI_DATA]) {
	case elf.ELFDATA2LSB:
		meta.bo = binary.LittleEndian
	case elf.ELFDATA2MSB:
		meta.bo = binary.BigEndian
	default:
		return meta, nil, nil, fmt.Errorf("unsupported ELF byte order %d", raw[elf.EI_DATA])
	}
	if elf.Version(raw[elf.EI_VERSION]) != elf.EV_CURRENT {
		return meta, nil, nil, fmt.Errorf("unsupported ELF version %d", raw[elf.EI_VERSION])
	}

	var eType elf.Type
	var eVersion uint32
	if meta.is64 {
		if len(raw) < elfHeader64Size {
			return meta, nil, nil, fmt.Errorf("truncated ELF64 header")
		}
		eType = elf.Type(meta.bo.Uint16(raw[16:]))
		eVersion = meta.bo.Uint32(raw[20:])
		meta.phoff = meta.bo.Uint64(raw[32:])
		meta.shoff = meta.bo.Uint64(raw[40:])
		meta.ehsize = uint64(meta.bo.Uint16(raw[52:]))
		meta.phentsize = uint64(meta.bo.Uint16(raw[54:]))
		meta.phnum = uint64(meta.bo.Uint16(raw[56:]))
		meta.shentsize = uint64(meta.bo.Uint16(raw[58:]))
		meta.shnum = uint64(meta.bo.Uint16(raw[60:]))
		meta.shstrndx = uint64(meta.bo.Uint16(raw[62:]))
		if meta.ehsize != elfHeader64Size {
			return meta, nil, nil, fmt.Errorf("invalid ELF64 header size %d", meta.ehsize)
		}
	} else {
		if len(raw) < elfHeader32Size {
			return meta, nil, nil, fmt.Errorf("truncated ELF32 header")
		}
		eType = elf.Type(meta.bo.Uint16(raw[16:]))
		eVersion = meta.bo.Uint32(raw[20:])
		meta.phoff = uint64(meta.bo.Uint32(raw[28:]))
		meta.shoff = uint64(meta.bo.Uint32(raw[32:]))
		meta.ehsize = uint64(meta.bo.Uint16(raw[40:]))
		meta.phentsize = uint64(meta.bo.Uint16(raw[42:]))
		meta.phnum = uint64(meta.bo.Uint16(raw[44:]))
		meta.shentsize = uint64(meta.bo.Uint16(raw[46:]))
		meta.shnum = uint64(meta.bo.Uint16(raw[48:]))
		meta.shstrndx = uint64(meta.bo.Uint16(raw[50:]))
		if meta.ehsize != elfHeader32Size {
			return meta, nil, nil, fmt.Errorf("invalid ELF32 header size %d", meta.ehsize)
		}
	}
	if elf.Version(eVersion) != elf.EV_CURRENT {
		return meta, nil, nil, fmt.Errorf("unsupported ELF header version %d", eVersion)
	}
	if eType != elf.ET_EXEC && eType != elf.ET_DYN {
		return meta, nil, nil, fmt.Errorf("ELF DWARF compression requires an executable or shared object")
	}
	if meta.shoff == 0 {
		if meta.shnum != 0 {
			return meta, nil, nil, fmt.Errorf("ELF section count without a section header table")
		}
		return meta, nil, nil, nil
	}

	wantShent := uint64(elfSection32Size)
	wantPhent := uint64(elfProg32Size)
	if meta.is64 {
		wantShent = elfSection64Size
		wantPhent = elfProg64Size
	}
	if meta.shentsize != wantShent {
		return meta, nil, nil, fmt.Errorf("invalid ELF section header entry size %d", meta.shentsize)
	}
	if !inFile(raw, meta.shoff, meta.shentsize) {
		return meta, nil, nil, fmt.Errorf("invalid ELF section header table")
	}
	sec0 := readRawELFSection(raw[meta.shoff:meta.shoff+meta.shentsize], meta.is64, meta.bo)
	if meta.shnum == 0 {
		if sec0.size < uint64(elf.SHN_LORESERVE) {
			return meta, nil, nil, fmt.Errorf("invalid ELF extended section count %d", sec0.size)
		}
		meta.shnum = sec0.size
	}
	if meta.phnum == elfPNXNum {
		if sec0.info < elfPNXNum {
			return meta, nil, nil, fmt.Errorf("invalid ELF extended program header count %d", sec0.info)
		}
		meta.phnum = uint64(sec0.info)
	}
	if meta.shstrndx == uint64(elf.SHN_XINDEX) {
		meta.shstrndx = uint64(sec0.link)
	}
	if meta.shnum == 0 || meta.shnum > uint64(len(raw))/meta.shentsize || !inFile(raw, meta.shoff, meta.shnum*meta.shentsize) {
		return meta, nil, nil, fmt.Errorf("invalid ELF section header table range")
	}
	if meta.shstrndx >= meta.shnum {
		return meta, nil, nil, fmt.Errorf("invalid ELF section name string table index")
	}

	var spans []elfSpan
	spans = append(spans, elfSpan{0, meta.ehsize})
	spans = append(spans, elfSpan{meta.shoff, meta.shoff + meta.shnum*meta.shentsize})

	var progs []rawELFProg
	if meta.phnum > 0 {
		if meta.phentsize != wantPhent || meta.phnum > uint64(len(raw))/meta.phentsize || !inFile(raw, meta.phoff, meta.phnum*meta.phentsize) {
			return meta, nil, nil, fmt.Errorf("invalid ELF program header table range")
		}
		spans = append(spans, elfSpan{meta.phoff, meta.phoff + meta.phnum*meta.phentsize})
		progs = make([]rawELFProg, meta.phnum)
		for i := uint64(0); i < meta.phnum; i++ {
			off := meta.phoff + i*meta.phentsize
			p := readRawELFProg(raw[off:off+meta.phentsize], meta.is64, meta.bo)
			if p.filesz > 0 && !inFile(raw, p.offset, p.filesz) {
				return meta, nil, nil, fmt.Errorf("invalid ELF program header range")
			}
			if p.filesz == 0 && p.offset > uint64(len(raw)) {
				return meta, nil, nil, fmt.Errorf("invalid ELF program header offset")
			}
			progs[i] = p
		}
	}

	rawSections := make([]rawELFSection, meta.shnum)
	for i := uint64(0); i < meta.shnum; i++ {
		off := meta.shoff + i*meta.shentsize
		s := readRawELFSection(raw[off:off+meta.shentsize], meta.is64, meta.bo)
		rawSections[i] = s
		if i == 0 || s.typ == elf.SHT_NULL || s.typ == elf.SHT_NOBITS {
			continue
		}
		if s.size == 0 {
			if s.offset > uint64(len(raw)) {
				return meta, nil, nil, fmt.Errorf("invalid ELF section offset")
			}
			continue
		}
		if !inFile(raw, s.offset, s.size) {
			return meta, nil, nil, fmt.Errorf("invalid ELF section range")
		}
		spans = append(spans, elfSpan{s.offset, s.offset + s.size})
	}
	if err := checkDisjointELFSpans(spans); err != nil {
		return meta, nil, nil, err
	}
	return meta, progs, rawSections, nil
}

func readRawELFSection(entry []byte, is64 bool, bo binary.ByteOrder) rawELFSection {
	if is64 {
		return rawELFSection{
			typ:    elf.SectionType(bo.Uint32(entry[4:])),
			flags:  elf.SectionFlag(bo.Uint64(entry[8:])),
			offset: bo.Uint64(entry[24:]),
			size:   bo.Uint64(entry[32:]),
			link:   bo.Uint32(entry[40:]),
			info:   bo.Uint32(entry[44:]),
			align:  bo.Uint64(entry[48:]),
		}
	}
	return rawELFSection{
		typ:    elf.SectionType(bo.Uint32(entry[4:])),
		flags:  elf.SectionFlag(bo.Uint32(entry[8:])),
		offset: uint64(bo.Uint32(entry[16:])),
		size:   uint64(bo.Uint32(entry[20:])),
		link:   bo.Uint32(entry[24:]),
		info:   bo.Uint32(entry[28:]),
		align:  uint64(bo.Uint32(entry[32:])),
	}
}

func readRawELFProg(entry []byte, is64 bool, bo binary.ByteOrder) rawELFProg {
	if is64 {
		return rawELFProg{
			offset: bo.Uint64(entry[8:]),
			filesz: bo.Uint64(entry[32:]),
		}
	}
	return rawELFProg{
		offset: uint64(bo.Uint32(entry[4:])),
		filesz: uint64(bo.Uint32(entry[16:])),
	}
}

func checkDisjointELFSpans(spans []elfSpan) error {
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start == spans[j].start {
			return spans[i].end < spans[j].end
		}
		return spans[i].start < spans[j].start
	})
	var end uint64
	for _, sp := range spans {
		if sp.start < end || sp.end < sp.start {
			return fmt.Errorf("overlapping ELF file ranges")
		}
		end = sp.end
	}
	return nil
}

func verifyELFSymbols(f *elf.File, compData map[int][]byte) error {
	for _, load := range []func() ([]elf.Symbol, error){f.Symbols, f.DynamicSymbols} {
		syms, err := load()
		if err != nil {
			if errors.Is(err, elf.ErrNoSymbols) {
				continue
			}
			return err
		}
		for _, sym := range syms {
			if sym.Section == elf.SHN_UNDEF || sym.Section >= elf.SHN_LORESERVE {
				continue
			}
			if _, rewritten := compData[int(sym.Section)]; !rewritten {
				continue
			}
			if elf.ST_TYPE(sym.Info) == elf.STT_SECTION && sym.Value == 0 && sym.Size == 0 {
				continue
			}
			// ARM/AArch64 linkers emit zero-size local mapping symbols ($a, $t,
			// $x, $d) in debug sections; they are ABI markers, not references.
			if elf.ST_TYPE(sym.Info) == elf.STT_NOTYPE && elf.ST_BIND(sym.Info) == elf.STB_LOCAL && sym.Size == 0 && isELFMappingSymbol(sym.Name) {
				continue
			}
			return fmt.Errorf("ELF symbol %s refers into a rewritten debug section", sym.Name)
		}
	}
	return nil
}

func isELFMappingSymbol(name string) bool {
	for _, prefix := range []string{"$a", "$t", "$x", "$d"} {
		if name == prefix || strings.HasPrefix(name, prefix+".") {
			return true
		}
	}
	return false
}

// elfCompressed builds an ELF gABI SHF_COMPRESSED payload (Chdr64 or Chdr32
// followed by raw zlib data), or nil if compression would not shrink data.
func elfCompressed(data []byte, is64 bool, bo binary.ByteOrder, origAlign uint64, level int) ([]byte, error) {
	payload, err := zlibPayload(data, level)
	if err != nil {
		return nil, err
	}
	hdrSize := elfChdr32Size
	if is64 {
		hdrSize = elfChdr64Size
	}
	if hdrSize+len(payload) >= len(data) {
		return nil, nil
	}
	if !is64 && (uint64(len(data)) > math.MaxUint32 || origAlign > math.MaxUint32) {
		return nil, fmt.Errorf("ELF32 DWARF section exceeds 32-bit compression header")
	}
	out := make([]byte, hdrSize+len(payload))
	if is64 {
		bo.PutUint32(out[0:4], uint32(elf.COMPRESS_ZLIB))
		bo.PutUint32(out[4:8], 0)
		bo.PutUint64(out[8:16], uint64(len(data)))
		bo.PutUint64(out[16:24], origAlign)
	} else {
		bo.PutUint32(out[0:4], uint32(elf.COMPRESS_ZLIB))
		bo.PutUint32(out[4:8], uint32(len(data)))
		bo.PutUint32(out[8:12], uint32(origAlign))
	}
	copy(out[hdrSize:], payload)
	return out, nil
}

func repackELF(raw []byte, meta elfMeta, rawSections []rawELFSection, compData map[int][]byte, repackStart uint64) ([]byte, error) {
	type tailItem struct {
		isSHT    bool
		secIdx   int
		origOff  uint64
		origSize uint64
		reqAlign uint64
	}
	var items []tailItem
	for i := 1; i < len(rawSections); i++ {
		rs := rawSections[i]
		if rs.typ == elf.SHT_NULL {
			continue
		}
		if rs.offset < repackStart {
			continue
		}
		itemSize := rs.size
		if rs.typ == elf.SHT_NOBITS {
			itemSize = 0
		}
		reqAlign := rs.align
		if _, ok := compData[i]; ok {
			reqAlign = meta.chdrAlign
		} else if reqAlign <= 1 {
			reqAlign = 1
		} else if reqAlign > elfMaxSectionAlign || reqAlign&(reqAlign-1) != 0 {
			return nil, fmt.Errorf("unsupported ELF section alignment %d", reqAlign)
		}
		items = append(items, tailItem{
			secIdx:   i,
			origOff:  rs.offset,
			origSize: itemSize,
			reqAlign: reqAlign,
		})
	}
	shTableSize := meta.shnum * meta.shentsize
	if meta.shoff >= repackStart {
		items = append(items, tailItem{
			isSHT:    true,
			origOff:  meta.shoff,
			origSize: shTableSize,
			reqAlign: meta.chdrAlign,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].origOff != items[j].origOff {
			return items[i].origOff < items[j].origOff
		}
		if (items[i].origSize == 0) != (items[j].origSize == 0) {
			return items[i].origSize == 0
		}
		if items[i].isSHT != items[j].isSHT {
			return !items[i].isSHT
		}
		return items[i].secIdx < items[j].secIdx
	})

	// Reject any non-zero unmapped bytes between repacked items so unknown
	// embedded metadata is never silently discarded.
	cursor := repackStart
	maxTailEnd := repackStart
	for _, it := range items {
		if it.origOff > cursor {
			for pos := cursor; pos < it.origOff; pos++ {
				if raw[pos] != 0 {
					return nil, fmt.Errorf("unmapped non-zero ELF data at offset %#x", pos)
				}
			}
		}
		if it.origOff+it.origSize > cursor {
			cursor = it.origOff + it.origSize
		}
		if cursor > maxTailEnd {
			maxTailEnd = cursor
		}
	}

	out := make([]byte, 0, len(raw))
	out = append(out, raw[:repackStart]...)
	newSecOff := make(map[int]uint64, len(items))
	newShoff := meta.shoff
	for _, it := range items {
		if it.reqAlign > 1 {
			aligned := align(uint64(len(out)), it.reqAlign)
			if aligned > uint64(len(out)) {
				out = append(out, make([]byte, aligned-uint64(len(out)))...)
			}
		}
		cur := uint64(len(out))
		if it.isSHT {
			newShoff = cur
			out = append(out, make([]byte, shTableSize)...)
			continue
		}
		newSecOff[it.secIdx] = cur
		if data, ok := compData[it.secIdx]; ok {
			out = append(out, data...)
		} else if it.origSize > 0 {
			out = append(out, raw[it.origOff:it.origOff+it.origSize]...)
		}
	}
	if maxTailEnd < uint64(len(raw)) {
		out = append(out, raw[maxTailEnd:]...)
	}
	if !meta.is64 && uint64(len(out)) > math.MaxUint32 {
		return nil, fmt.Errorf("compressed ELF32 artifact exceeds 32-bit file offsets")
	}
	if len(out) >= len(raw) {
		return raw, nil
	}

	// Copy original section headers to the new table offset and update fields.
	copy(out[newShoff:newShoff+shTableSize], raw[meta.shoff:meta.shoff+shTableSize])
	if meta.is64 {
		meta.bo.PutUint64(out[40:48], newShoff)
	} else {
		meta.bo.PutUint32(out[32:36], uint32(newShoff))
	}
	for i := 1; i < len(rawSections); i++ {
		entry := out[newShoff+uint64(i)*meta.shentsize : newShoff+uint64(i+1)*meta.shentsize]
		if off, moved := newSecOff[i]; moved {
			if meta.is64 {
				meta.bo.PutUint64(entry[24:32], off)
			} else {
				meta.bo.PutUint32(entry[16:20], uint32(off))
			}
		}
		if data, ok := compData[i]; ok {
			flags := rawSections[i].flags | elf.SHF_COMPRESSED
			if meta.is64 {
				meta.bo.PutUint64(entry[8:16], uint64(flags))
				meta.bo.PutUint64(entry[32:40], uint64(len(data)))
				meta.bo.PutUint64(entry[48:56], meta.chdrAlign)
			} else {
				meta.bo.PutUint32(entry[8:12], uint32(flags))
				meta.bo.PutUint32(entry[20:24], uint32(len(data)))
				meta.bo.PutUint32(entry[32:36], uint32(meta.chdrAlign))
			}
		}
	}

	if _, err := elf.NewFile(bytes.NewReader(out)); err != nil {
		return nil, fmt.Errorf("invalid compressed ELF: %w", err)
	}
	return out, nil
}
