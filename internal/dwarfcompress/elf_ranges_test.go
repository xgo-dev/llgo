// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package dwarfcompress

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"math"
	"testing"
)

func TestELFSharedObjectAndOverlayPreservation(t *testing.T) {
	raw := elfFixtureSize(t, true, binary.LittleEndian, 4000, elf.ET_DYN)
	overlay := []byte("LLGO-OVERLAY-TRAILER-BYTES")
	raw = append(raw, overlay...)
	out, err := Compress(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) >= len(raw) {
		t.Fatalf("ET_DYN with overlay did not shrink: %d -> %d", len(raw), len(out))
	}
	if !bytes.HasSuffix(out, overlay) {
		t.Fatal("compression dropped trailing ELF overlay bytes")
	}
	f, err := elf.NewFile(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if f.Type != elf.ET_DYN || f.Section(".debug_info").Flags&elf.SHF_COMPRESSED == 0 {
		t.Fatalf("unexpected compressed ET_DYN state: type=%v", f.Type)
	}
}

func TestELFSmallAndStrippedNoOp(t *testing.T) {
	t.Run("incompressible_small_dwarf", func(t *testing.T) {
		raw := elfFixtureSize(t, true, binary.LittleEndian, 0, elf.ET_EXEC)
		out, err := Compress(raw)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out, raw) {
			t.Fatalf("tiny DWARF should remain unchanged: %d -> %d", len(raw), len(out))
		}
	})

	t.Run("no_section_headers", func(t *testing.T) {
		raw := elfFixtureSize(t, true, binary.LittleEndian, 4, elf.ET_EXEC)
		binary.LittleEndian.PutUint64(raw[40:48], 0) // e_shoff = 0
		binary.LittleEndian.PutUint16(raw[60:62], 0) // e_shnum = 0
		binary.LittleEndian.PutUint16(raw[62:64], 0) // e_shstrndx = 0
		out, err := Compress(raw)
		if err != nil || !bytes.Equal(out, raw) {
			t.Fatalf("sectionless ELF should return unchanged: %v", err)
		}
	})

	t.Run("rejects_invalid_extended_section_count", func(t *testing.T) {
		raw := elfFixture(t, true, binary.LittleEndian)
		shoff := binary.LittleEndian.Uint64(raw[40:48])
		shnum := binary.LittleEndian.Uint16(raw[60:62])
		// ELF gABI requires extended sh_size >= SHN_LORESERVE (0xff00).
		binary.LittleEndian.PutUint16(raw[60:62], 0)
		binary.LittleEndian.PutUint64(raw[shoff+32:shoff+40], uint64(shnum))
		if _, err := Compress(raw); err == nil {
			t.Fatal("accepted extended section count below SHN_LORESERVE")
		}
	})
}

func TestELFPartiallyCompressedAndGdbScriptsUntouched(t *testing.T) {
	// Build a minimal ELF64 with an uncompressed .debug_info, an already
	// SHF_COMPRESSED .debug_str, and a compressible .debug_gdb_scripts section.
	_, info, str := dwarfFixtureEndian(2000, binary.LittleEndian, 8)
	compStr, err := elfCompressed(str, true, binary.LittleEndian, 1, -1)
	if err != nil || compStr == nil {
		t.Fatalf("prepare compressed .debug_str: %v", err)
	}
	gdbScripts := bytes.Repeat([]byte("python print('ok')\n"), 200)

	var buf bytes.Buffer
	write := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }
	pad := func(a int) {
		for buf.Len()%a != 0 {
			buf.WriteByte(0)
		}
	}
	buf.Write(make([]byte, elfHeader64Size))

	shstr := []byte{0}
	addName := func(n string) uint32 {
		off := uint32(len(shstr))
		shstr = append(shstr, n...)
		shstr = append(shstr, 0)
		return off
	}
	secs := []elf.Section64{{}}

	infoOff := uint64(buf.Len())
	buf.Write(info)
	secs = append(secs, elf.Section64{
		Name: addName(".debug_info"), Type: uint32(elf.SHT_PROGBITS),
		Off: infoOff, Size: uint64(len(info)), Addralign: 1,
	})

	pad(8)
	strOff := uint64(buf.Len())
	buf.Write(compStr)
	secs = append(secs, elf.Section64{
		Name: addName(".debug_str"), Type: uint32(elf.SHT_PROGBITS),
		Flags: uint64(elf.SHF_COMPRESSED), Off: strOff, Size: uint64(len(compStr)), Addralign: 8,
	})

	gdbOff := uint64(buf.Len())
	buf.Write(gdbScripts)
	secs = append(secs, elf.Section64{
		Name: addName(".debug_gdb_scripts"), Type: uint32(elf.SHT_PROGBITS),
		Off: gdbOff, Size: uint64(len(gdbScripts)), Addralign: 1,
	})

	shstrIdx := uint16(len(secs))
	shstrName := addName(".shstrtab")
	shstrOff := uint64(buf.Len())
	buf.Write(shstr)
	secs = append(secs, elf.Section64{
		Name: shstrName, Type: uint32(elf.SHT_STRTAB),
		Off: shstrOff, Size: uint64(len(shstr)), Addralign: 1,
	})

	pad(8)
	shoff := uint64(buf.Len())
	write(secs)

	raw := bytes.Clone(buf.Bytes())
	var hdr bytes.Buffer
	var ident [elf.EI_NIDENT]byte
	copy(ident[:], elf.ELFMAG)
	ident[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	_ = binary.Write(&hdr, binary.LittleEndian, elf.Header64{
		Ident: ident, Type: uint16(elf.ET_EXEC), Machine: uint16(elf.EM_X86_64),
		Version: uint32(elf.EV_CURRENT), Shoff: shoff,
		Ehsize: elfHeader64Size, Shentsize: elfSection64Size,
		Shnum: uint16(len(secs)), Shstrndx: shstrIdx,
	})
	copy(raw, hdr.Bytes())

	out, err := Compress(raw)
	if err != nil {
		t.Fatal(err)
	}
	f, err := elf.NewFile(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if f.Section(".debug_info").Flags&elf.SHF_COMPRESSED == 0 {
		t.Fatal(".debug_info was not compressed")
	}
	if f.Section(".debug_str").Flags&elf.SHF_COMPRESSED == 0 {
		t.Fatal("already-compressed .debug_str lost SHF_COMPRESSED")
	}
	gotStr, err := f.Section(".debug_str").Data()
	if err != nil || !bytes.Equal(gotStr, str) {
		t.Fatalf("already-compressed .debug_str corrupted: err=%v len=%d/%d", err, len(gotStr), len(str))
	}
	gdbSec := f.Section(".debug_gdb_scripts")
	if gdbSec.Flags&elf.SHF_COMPRESSED != 0 {
		t.Fatal(".debug_gdb_scripts must not be compressed")
	}
	gotGDB, err := gdbSec.Data()
	if err != nil || !bytes.Equal(gotGDB, gdbScripts) {
		t.Fatalf(".debug_gdb_scripts corrupted: err=%v", err)
	}
}

func TestELFMalformedRanges(t *testing.T) {
	base64 := elfFixture(t, true, binary.LittleEndian)
	base32 := elfFixture(t, false, binary.LittleEndian)
	u16 := binary.LittleEndian.PutUint16
	u32 := binary.LittleEndian.PutUint32
	u64 := binary.LittleEndian.PutUint64

	secOff64 := func(b []byte, idx int) uint64 {
		return binary.LittleEndian.Uint64(b[40:48]) + uint64(idx)*elfSection64Size
	}

	tests := []struct {
		name string
		raw  []byte
		edit func([]byte)
	}{
		{"ELF64 truncated header", base64[:50], nil},
		{"ELF32 truncated header", base32[:40], nil},
		{"ELF64 bad ehsize", base64, func(b []byte) { u16(b[52:], 32) }},
		{"ELF32 bad ehsize", base32, func(b []byte) { u16(b[40:], 32) }},
		{"ELF64 bad version", base64, func(b []byte) { b[elf.EI_VERSION] = 2 }},
		{"ELF64 bad header version", base64, func(b []byte) { u32(b[20:], 2) }},
		{"ELF64 shnum without shoff", base64, func(b []byte) { u64(b[40:], 0) }},
		{"ELF64 bad shentsize", base64, func(b []byte) { u16(b[58:], 32) }},
		{"ELF64 bad phentsize", base64, func(b []byte) { u16(b[54:], 16) }},
		{"ELF64 shoff out of file", base64, func(b []byte) { u64(b[40:], uint64(len(b))) }},
		{"ELF64 huge shnum", base64, func(b []byte) { u16(b[60:], 0xff00) }},
		{"ELF64 huge phnum", base64, func(b []byte) { u16(b[56:], 0xff00) }},
		{"ELF64 bad shstrndx", base64, func(b []byte) { u16(b[62:], 99) }},
		{"ELF64 overlapping sections", base64, func(b []byte) {
			s4 := secOff64(b, 4)
			s6 := secOff64(b, 6)
			u64(b[s6+24:], binary.LittleEndian.Uint64(b[s4+24:]))
		}},
		{"ELF64 section past EOF", base64, func(b []byte) {
			s4 := secOff64(b, 4)
			u64(b[s4+32:], uint64(len(b)))
		}},
		{"ELF64 prog past EOF", base64, func(b []byte) {
			phoff := binary.LittleEndian.Uint64(b[32:40])
			u64(b[phoff+32:], uint64(len(b)+1))
		}},
		{"ELF64 unrelocated debug section", base64, func(b []byte) {
			// Turn .comment (section 5) into SHT_RELA targeting .debug_info (section 4).
			s5 := secOff64(b, 5)
			u32(b[s5+4:], uint32(elf.SHT_RELA))
			u32(b[s5+44:], 4)
		}},
		{"ELF64 debug symbol with non-zero value", base64, func(b []byte) {
			s8 := secOff64(b, 8)
			symOff := binary.LittleEndian.Uint64(b[s8+24:])
			// Symbol 1 is STT_SECTION for section 4 (.debug_info); give it non-zero value.
			u64(b[symOff+24+8:], 16)
		}},
		{"ELF64 debug precedes load segment", base64, func(b []byte) {
			// Move PT_LOAD[1] (.bss) offset past .debug_info.
			phoff := binary.LittleEndian.Uint64(b[32:40])
			s6 := secOff64(b, 6)
			strOff := binary.LittleEndian.Uint64(b[s6+24:])
			u64(b[phoff+elfProg64Size+8:], strOff)
		}},
		{"ELF64 non-zero unmapped gap", base64, func(b []byte) {
			// Insert a non-zero byte in the alignment padding before .symtab (section 8)
			// by shrinking .strtab (section 7) by 1 byte while keeping its last byte non-zero.
			s7 := secOff64(b, 7)
			strtabOff := binary.LittleEndian.Uint64(b[s7+24:])
			strtabSize := binary.LittleEndian.Uint64(b[s7+32:])
			b[strtabOff+strtabSize-1] = 0x7f
			u64(b[s7+32:], strtabSize-1)
		}},
		{"ELF64 invalid huge section alignment", base64, func(b []byte) {
			s8 := secOff64(b, 8)
			u64(b[s8+48:], 1<<20)
		}},
		{"ELF64 non-power-of-two section alignment", base64, func(b []byte) {
			s8 := secOff64(b, 8)
			u64(b[s8+48:], 6)
		}},
		{"ELF32 section offset past EOF", base32, func(b []byte) {
			shoff := uint64(binary.LittleEndian.Uint32(b[32:36]))
			s4 := shoff + 4*elfSection32Size
			u32(b[s4+16:], math.MaxUint32)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := bytes.Clone(tt.raw)
			if tt.edit != nil {
				tt.edit(raw)
			}
			before := bytes.Clone(raw)
			if _, err := Compress(raw); err == nil {
				t.Fatal("malformed ELF was accepted")
			}
			if !bytes.Equal(raw, before) {
				t.Fatal("failed ELF compression mutated input")
			}
		})
	}
}
