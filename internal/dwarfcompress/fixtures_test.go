// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package dwarfcompress

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
)

func dwarfFixture(repeats int) (abbrev, info, str []byte) {
	return dwarfFixtureEndian(repeats, binary.LittleEndian, 8)
}

func dwarfFixtureEndian(repeats int, bo binary.ByteOrder, addrSize byte) (abbrev, info, str []byte) {
	// One DWARF 4 compilation unit with independently decoded inline strings.
	abbrev = []byte{1, 0x11, 0, 3, 8, 0x25, 8, 0, 0, 0}
	info = make([]byte, 12)
	bo.PutUint16(info[4:6], 4)
	bo.PutUint32(info[6:10], 0)
	info[10] = addrSize
	info[11] = 1
	info = append(info, []byte("fixture.go\x00")...)
	for range repeats {
		info = append(info, "producer "...)
	}
	info = append(info, 0)
	bo.PutUint32(info[0:4], uint32(len(info)-4))
	for range repeats {
		str = append(str, "unused string\x00"...)
	}
	return
}

func elfFixture(t interface{ Helper() }, is64 bool, bo binary.ByteOrder) []byte {
	return elfFixtureSize(t, is64, bo, 8000, elf.ET_EXEC)
}

func elfFixtureSize(t interface{ Helper() }, is64 bool, bo binary.ByteOrder, repeats int, typ elf.Type) []byte {
	t.Helper()
	addrSize := byte(4)
	if is64 {
		addrSize = 8
	}
	abbrev, info, str := dwarfFixtureEndian(repeats, bo, addrSize)
	comment := []byte("llgo-fixture-comment\x00")
	textData := []byte{0xc3, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90}

	var buf bytes.Buffer
	write := func(v any) {
		_ = binary.Write(&buf, bo, v)
	}
	padTo := func(a int) {
		for buf.Len()%a != 0 {
			buf.WriteByte(0)
		}
	}

	ehsize := elfHeader32Size
	phentsize := elfProg32Size
	shentsize := elfSection32Size
	shAlign := 4
	symAlign := 4
	if is64 {
		ehsize = elfHeader64Size
		phentsize = elfProg64Size
		shentsize = elfSection64Size
		shAlign = 8
		symAlign = 8
	}

	// Reserve ELF header and 2 program headers (PT_LOAD for .text, PT_LOAD for .bss).
	phoff := uint64(ehsize)
	phnum := uint16(2)
	buf.Write(make([]byte, ehsize+int(phnum)*phentsize))

	type secSpec struct {
		name    string
		typ     elf.SectionType
		flags   elf.SectionFlag
		addr    uint64
		off     uint64
		size    uint64
		link    uint32
		info    uint32
		align   uint64
		entsize uint64
	}
	secs := []secSpec{{}} // SHT_NULL
	shstr := []byte{0}
	addName := func(n string) uint32 {
		off := uint32(len(shstr))
		shstr = append(shstr, n...)
		shstr = append(shstr, 0)
		return off
	}
	nameOffs := []uint32{0}

	// 1: .text (SHF_ALLOC | SHF_EXECINSTR)
	padTo(16)
	textOff := uint64(buf.Len())
	buf.Write(textData)
	nameOffs = append(nameOffs, addName(".text"))
	secs = append(secs, secSpec{
		name: ".text", typ: elf.SHT_PROGBITS,
		flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR,
		addr:  0x1000 + textOff, off: textOff, size: uint64(len(textData)), align: 16,
	})

	// 2: .bss (SHT_NOBITS, shares file offset with .debug_abbrev just like ld.lld)
	bssOff := uint64(buf.Len())
	nameOffs = append(nameOffs, addName(".bss"))
	secs = append(secs, secSpec{
		name: ".bss", typ: elf.SHT_NOBITS,
		flags: elf.SHF_ALLOC | elf.SHF_WRITE,
		addr:  0x2000 + bssOff, off: bssOff, size: 32, align: 8,
	})

	// 3: .debug_abbrev
	abbrevOff := uint64(buf.Len())
	buf.Write(abbrev)
	nameOffs = append(nameOffs, addName(".debug_abbrev"))
	secs = append(secs, secSpec{
		name: ".debug_abbrev", typ: elf.SHT_PROGBITS,
		off: abbrevOff, size: uint64(len(abbrev)), align: 1,
	})

	// 4: .debug_info (unaligned start offset on purpose to exercise Chdr realignment)
	infoOff := uint64(buf.Len())
	buf.Write(info)
	nameOffs = append(nameOffs, addName(".debug_info"))
	secs = append(secs, secSpec{
		name: ".debug_info", typ: elf.SHT_PROGBITS,
		off: infoOff, size: uint64(len(info)), align: 1,
	})

	// 5: .comment (non-debug section placed between two DWARF sections)
	commentOff := uint64(buf.Len())
	buf.Write(comment)
	nameOffs = append(nameOffs, addName(".comment"))
	secs = append(secs, secSpec{
		name: ".comment", typ: elf.SHT_PROGBITS,
		flags: elf.SHF_MERGE | elf.SHF_STRINGS,
		off:   commentOff, size: uint64(len(comment)), align: 1, entsize: 1,
	})

	// 6: .debug_str
	strOff := uint64(buf.Len())
	buf.Write(str)
	nameOffs = append(nameOffs, addName(".debug_str"))
	secs = append(secs, secSpec{
		name: ".debug_str", typ: elf.SHT_PROGBITS,
		flags: elf.SHF_MERGE | elf.SHF_STRINGS,
		off:   strOff, size: uint64(len(str)), align: 1, entsize: 1,
	})

	// 7: .strtab
	strtab := []byte("\x00main\x00")
	strtabIdx := uint32(len(secs))
	strtabOff := uint64(buf.Len())
	buf.Write(strtab)
	nameOffs = append(nameOffs, addName(".strtab"))
	secs = append(secs, secSpec{
		name: ".strtab", typ: elf.SHT_STRTAB,
		off: strtabOff, size: uint64(len(strtab)), align: 1,
	})

	// 8: .symtab (contains null sym, STT_SECTION sym for .debug_info, and FUNC sym in .text)
	padTo(symAlign)
	symtabOff := uint64(buf.Len())
	var symEntSize uint64
	if is64 {
		symEntSize = uint64(binary.Size(elf.Sym64{}))
		write(elf.Sym64{})
		write(elf.Sym64{Info: elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), Shndx: 4})
		write(elf.Sym64{Name: 1, Info: elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC), Shndx: 1, Value: secs[1].addr, Size: uint64(len(textData))})
	} else {
		symEntSize = uint64(binary.Size(elf.Sym32{}))
		write(elf.Sym32{})
		write(elf.Sym32{Info: elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), Shndx: 4})
		write(elf.Sym32{Name: 1, Info: elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC), Shndx: 1, Value: uint32(secs[1].addr), Size: uint32(len(textData))})
	}
	symtabSize := uint64(buf.Len()) - symtabOff
	nameOffs = append(nameOffs, addName(".symtab"))
	secs = append(secs, secSpec{
		name: ".symtab", typ: elf.SHT_SYMTAB,
		off: symtabOff, size: symtabSize, link: strtabIdx, info: 2, align: uint64(symAlign), entsize: symEntSize,
	})

	// 9: .shstrtab
	shstrIdx := uint16(len(secs))
	nameOffs = append(nameOffs, addName(".shstrtab"))
	shstrOff := uint64(buf.Len())
	buf.Write(shstr)
	secs = append(secs, secSpec{
		name: ".shstrtab", typ: elf.SHT_STRTAB,
		off: shstrOff, size: uint64(len(shstr)), align: 1,
	})

	// Section header table
	padTo(shAlign)
	shoff := uint64(buf.Len())
	for i, s := range secs {
		if is64 {
			write(elf.Section64{
				Name: nameOffs[i], Type: uint32(s.typ), Flags: uint64(s.flags),
				Addr: s.addr, Off: s.off, Size: s.size, Link: s.link, Info: s.info,
				Addralign: s.align, Entsize: s.entsize,
			})
		} else {
			write(elf.Section32{
				Name: nameOffs[i], Type: uint32(s.typ), Flags: uint32(s.flags),
				Addr: uint32(s.addr), Off: uint32(s.off), Size: uint32(s.size),
				Link: s.link, Info: s.info, Addralign: uint32(s.align), Entsize: uint32(s.entsize),
			})
		}
	}

	raw := bytes.Clone(buf.Bytes())

	// Populate ELF header and program headers at the start of raw.
	var hdrBuf bytes.Buffer
	writeHdr := func(v any) { _ = binary.Write(&hdrBuf, bo, v) }
	var ident [elf.EI_NIDENT]byte
	copy(ident[:], elf.ELFMAG)
	if is64 {
		ident[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	} else {
		ident[elf.EI_CLASS] = byte(elf.ELFCLASS32)
	}
	if bo == binary.BigEndian {
		ident[elf.EI_DATA] = byte(elf.ELFDATA2MSB)
	} else {
		ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	}
	ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	if is64 {
		writeHdr(elf.Header64{
			Ident: ident, Type: uint16(typ), Machine: uint16(elf.EM_X86_64),
			Version: uint32(elf.EV_CURRENT), Entry: secs[1].addr,
			Phoff: phoff, Shoff: shoff, Ehsize: uint16(ehsize),
			Phentsize: uint16(phentsize), Phnum: phnum,
			Shentsize: uint16(shentsize), Shnum: uint16(len(secs)), Shstrndx: shstrIdx,
		})
		writeHdr(elf.Prog64{
			Type: uint32(elf.PT_LOAD), Flags: uint32(elf.PF_R | elf.PF_X),
			Off: 0, Vaddr: 0x1000, Paddr: 0x1000, Filesz: textOff + uint64(len(textData)),
			Memsz: textOff + uint64(len(textData)), Align: 0x1000,
		})
		writeHdr(elf.Prog64{
			Type: uint32(elf.PT_LOAD), Flags: uint32(elf.PF_R | elf.PF_W),
			Off: bssOff, Vaddr: 0x2000 + bssOff, Paddr: 0x2000 + bssOff,
			Filesz: 0, Memsz: 32, Align: 0x1000,
		})
	} else {
		writeHdr(elf.Header32{
			Ident: ident, Type: uint16(typ), Machine: uint16(elf.EM_386),
			Version: uint32(elf.EV_CURRENT), Entry: uint32(secs[1].addr),
			Phoff: uint32(phoff), Shoff: uint32(shoff), Ehsize: uint16(ehsize),
			Phentsize: uint16(phentsize), Phnum: phnum,
			Shentsize: uint16(shentsize), Shnum: uint16(len(secs)), Shstrndx: shstrIdx,
		})
		writeHdr(elf.Prog32{
			Type: uint32(elf.PT_LOAD), Flags: uint32(elf.PF_R | elf.PF_X),
			Off: 0, Vaddr: 0x1000, Paddr: 0x1000, Filesz: uint32(textOff + uint64(len(textData))),
			Memsz: uint32(textOff + uint64(len(textData))), Align: 0x1000,
		})
		writeHdr(elf.Prog32{
			Type: uint32(elf.PT_LOAD), Flags: uint32(elf.PF_R | elf.PF_W),
			Off: uint32(bssOff), Vaddr: uint32(0x2000 + bssOff), Paddr: uint32(0x2000 + bssOff),
			Filesz: 0, Memsz: 32, Align: 0x1000,
		})
	}
	copy(raw, hdrBuf.Bytes())
	return raw
}

func machoFixture(t interface{ Helper() }) []byte {
	return machoFixtureSize(t, 8000)
}

func machoFixtureSize(t interface{ Helper() }, repeats int) []byte {
	t.Helper()
	abbrev, info, str := dwarfFixture(repeats)
	const start = 16384
	const nsec = 3
	const dwarfCommand = 72 + nsec*80
	const commands = dwarfCommand + 72 + 24 + 24
	data := [][]byte{abbrev, info, str}
	names := []string{"__debug_abbrev", "__debug_info", "__debug_str"}
	end := start
	for _, d := range data {
		end += len(d)
	}
	linkedit := ((end + 16383) / 16384) * 16384
	symbolStrings := []byte("\x00probe\x00")
	raw := make([]byte, linkedit+16+len(symbolStrings))
	u32 := func(p int, v uint32) { binary.LittleEndian.PutUint32(raw[p:], v) }
	u64 := func(p int, v uint64) { binary.LittleEndian.PutUint64(raw[p:], v) }
	u32(0, 0xfeedfacf)
	u32(4, 0x100000c)
	u32(12, 0xa)
	u32(16, 4)
	u32(20, commands)
	p := 32
	u32(p, 0x19)
	u32(p+4, dwarfCommand)
	copy(raw[p+8:], "__DWARF")
	u64(p+24, 0x10000)
	u64(p+32, uint64(linkedit-start))
	u64(p+40, start)
	u64(p+48, uint64(linkedit-start))
	u32(p+64, nsec)
	off := start
	for i, d := range data {
		s := p + 72 + i*80
		copy(raw[s:s+16], names[i])
		copy(raw[s+16:s+32], "__DWARF")
		u64(s+32, 0x10000+uint64(off-start))
		u64(s+40, uint64(len(d)))
		u32(s+48, uint32(off))
		u32(s+64, 0x02000000)
		copy(raw[off:], d)
		off += len(d)
	}
	p += dwarfCommand
	u32(p, 0x19)
	u32(p+4, 72)
	copy(raw[p+8:], "__LINKEDIT")
	u64(p+24, 0x10000+uint64(linkedit-start))
	u64(p+32, 16384)
	u64(p+40, uint64(linkedit))
	u64(p+48, uint64(16+len(symbolStrings)))
	p += 72
	u32(p, 2)
	u32(p+4, 24)
	u32(p+8, uint32(linkedit))
	u32(p+12, 1)
	u32(p+16, uint32(linkedit+16))
	u32(p+20, uint32(len(symbolStrings)))
	p += 24
	u32(p, 0x1b)
	u32(p+4, 24)
	for i := range 16 {
		raw[p+8+i] = byte(i)
	}
	u32(linkedit, 1)
	raw[linkedit+4] = 3 // N_ABS | N_EXT
	u64(linkedit+8, 0x1234)
	copy(raw[linkedit+16:], symbolStrings)
	return raw
}

func peFixture(t interface{ Helper() }, bits int) []byte {
	return peFixtureSize(t, bits, 8000)
}

func peFixtureSize(t interface{ Helper() }, bits, repeats int) []byte {
	t.Helper()
	abbrev, info, str := dwarfFixture(repeats)
	data := [][]byte{[]byte{0xc3}, abbrev, info, str, make([]byte, 64)}
	names := []string{".text", ".debug_abbrev", ".debug_info", ".debug_str", ".rdata"}
	const peoff = 0x80
	const coff = peoff + 4
	optionalSize, directory := 240, 112
	if bits == 32 {
		optionalSize, directory = 224, 96
	}
	optional := coff + 20
	sections := optional + optionalSize
	start := ((sections + len(data)*40 + 511) / 512) * 512
	offsets := make([]int, len(data))
	sizes := make([]int, len(data))
	end := start
	for i, d := range data {
		offsets[i] = end
		sizes[i] = ((len(d) + 511) / 512) * 512
		end += sizes[i]
	}
	stringsData := []byte{4, 0, 0, 0}
	strNames := make([]uint32, len(data))
	for i, name := range names {
		if len(name) > 8 {
			strNames[i] = uint32(len(stringsData))
			stringsData = append(stringsData, name...)
			stringsData = append(stringsData, 0)
		}
	}
	binary.LittleEndian.PutUint32(stringsData, uint32(len(stringsData)))
	raw := make([]byte, end+len(stringsData))
	u16 := func(p int, v uint16) { binary.LittleEndian.PutUint16(raw[p:], v) }
	u32 := func(p int, v uint32) { binary.LittleEndian.PutUint32(raw[p:], v) }
	copy(raw, "MZ")
	u32(60, peoff)
	copy(raw[peoff:], "PE\x00\x00")
	u16(coff, 0x8664)
	if bits == 32 {
		u16(coff, 0x14c)
	}
	u16(coff+2, uint16(len(data)))
	u32(coff+8, uint32(end))
	u16(coff+16, uint16(optionalSize))
	u16(coff+18, 2)
	u16(optional, 0x20b)
	if bits == 32 {
		u16(optional, 0x10b)
	}
	u32(optional+4, uint32(sizes[0]))
	u32(optional+8, uint32(end-start-sizes[0]))
	u32(optional+16, 0x1000)
	u32(optional+32, 4096)
	u32(optional+36, 512)
	u32(optional+56, 0x100000)
	u32(optional+60, uint32(start))
	u32(optional+directory-4, 16)
	rva := uint32(0x1000)
	for i, d := range data {
		p := sections + i*40
		if strNames[i] != 0 {
			copy(raw[p:p+8], "/"+decimal(strNames[i]))
		} else {
			copy(raw[p:p+8], names[i])
		}
		u32(p+8, uint32(len(d)))
		u32(p+12, rva)
		u32(p+16, uint32(sizes[i]))
		u32(p+20, uint32(offsets[i]))
		u32(p+36, 0x40000040)
		if i == 0 {
			u32(p+36, 0x60000020)
		}
		copy(raw[offsets[i]:], d)
		if i == len(data)-1 {
			u32(optional+directory+6*8, rva)
			u32(optional+directory+6*8+4, 28)
			u32(offsets[i]+12, 2) // IMAGE_DEBUG_TYPE_CODEVIEW
			u32(offsets[i]+16, 5)
			u32(offsets[i]+20, rva+28)
			u32(offsets[i]+24, uint32(offsets[i]+28))
			copy(raw[offsets[i]+28:], "RSDS\x00")
		}
		rva += uint32(((len(d) + 4095) / 4096) * 4096)
	}
	copy(raw[end:], stringsData)
	return raw
}

func decimal(v uint32) string {
	if v < 10 {
		return string(rune('0' + v))
	}
	return decimal(v/10) + string(rune('0'+v%10))
}
