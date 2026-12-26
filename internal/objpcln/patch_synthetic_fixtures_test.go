package objpcln

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"os"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

type synthReloc struct {
	sec    string
	off    uint64
	symIdx uint32 // 1 = Caller, 2 = Box.Run
	addend uint64
	width  int // 8 = ADDR64, 4 = ADDR32, -4 = SECREL
}

type synthDWARF struct {
	abbrev []byte
	info   []byte
	line   []byte
	ranges []byte
	relocs []synthReloc
}

func appendSLEB128Test(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func buildSyntheticDWARF(addr1, addr2 uint64, useRelocs bool) synthDWARF {
	var dw synthDWARF
	le := binary.LittleEndian

	// .debug_abbrev (DWARF v4)
	var ab []byte
	addAbbrev := func(code, tag, children byte, attrs ...byte) {
		ab = append(ab, code, tag, children)
		ab = append(ab, attrs...)
		ab = append(ab, 0, 0)
	}
	// 1: DW_TAG_compile_unit (stmt_list: sec_offset, low_pc: addr)
	addAbbrev(1, 0x11, 1, 0x10, 0x17, 0x11, 0x01)
	// 2: DW_TAG_subprogram abstract (name: string)
	addAbbrev(2, 0x2e, 0, 0x03, 0x08)
	// 3: DW_TAG_subprogram abstract (linkage_name: string)
	addAbbrev(3, 0x2e, 0, 0x6e, 0x08)
	// 4: DW_TAG_subprogram concrete (name: string, low_pc: addr, high_pc: data4)
	addAbbrev(4, 0x2e, 1, 0x03, 0x08, 0x11, 0x01, 0x12, 0x06)
	// 5: DW_TAG_inlined_subroutine with children (abstract_origin: ref4, low_pc: addr, high_pc: data4, call_file: data1, call_line: data1)
	addAbbrev(5, 0x1d, 1, 0x31, 0x13, 0x11, 0x01, 0x12, 0x06, 0x58, 0x0b, 0x59, 0x0b)
	// 6: DW_TAG_inlined_subroutine leaf (abstract_origin: ref4, ranges: sec_offset, call_file: data1, call_line: data1)
	addAbbrev(6, 0x1d, 0, 0x31, 0x13, 0x55, 0x17, 0x58, 0x0b, 0x59, 0x0b)
	// 7: DW_TAG_inlined_subroutine direct name fallback (name: string, low_pc: addr, high_pc: data4, call_file: data1, call_line: data1)
	addAbbrev(7, 0x1d, 0, 0x03, 0x08, 0x11, 0x01, 0x12, 0x06, 0x58, 0x0b, 0x59, 0x0b)
	ab = append(ab, 0)
	dw.abbrev = ab

	// .debug_ranges (absolute range [addr1+0x0c, addr1+0x18) with CU low_pc=0)
	var rng bytes.Buffer
	writeAddr := func(sec string, buf *bytes.Buffer, symIdx uint32, absAddr, offInSym uint64) {
		var tmp [8]byte
		if useRelocs {
			dw.relocs = append(dw.relocs, synthReloc{sec: sec, off: uint64(buf.Len()), symIdx: symIdx, addend: offInSym, width: 8})
			le.PutUint64(tmp[:], 0)
		} else {
			le.PutUint64(tmp[:], absAddr+offInSym)
		}
		buf.Write(tmp[:])
	}
	writeAddr(".debug_ranges", &rng, 1, addr1, 0x0c)
	writeAddr(".debug_ranges", &rng, 1, addr1, 0x18)
	rng.Write(make([]byte, 16))
	dw.ranges = rng.Bytes()

	// .debug_info (DWARF v4, 64-bit addr)
	var info bytes.Buffer
	info.Write(make([]byte, 4)) // unit_length placeholder
	_ = binary.Write(&info, le, uint16(4))
	_ = binary.Write(&info, le, uint32(0)) // abbrev offset
	info.WriteByte(8)                      // addr size

	// DIE 1: CU
	info.WriteByte(1)
	if useRelocs {
		// Exercise 32-bit SECREL reloc (value 0 -> offset 0 in .debug_line).
		dw.relocs = append(dw.relocs, synthReloc{sec: ".debug_info", off: uint64(info.Len()), symIdx: 1, addend: 0, width: -4})
	}
	_ = binary.Write(&info, le, uint32(0)) // stmt_list = 0
	_ = binary.Write(&info, le, uint64(0)) // low_pc = 0

	// DIE 2: abstract subprogram mid (by DW_AT_name)
	midOff := uint32(info.Len())
	info.WriteByte(2)
	info.WriteString("example.com/objtest.mid\x00")

	// DIE 3: abstract subprogram leaf (by DW_AT_linkage_name)
	leafOff := uint32(info.Len())
	info.WriteByte(3)
	info.WriteString("example.com/objtest.leaf\x00")

	// DIE 4: concrete Caller
	info.WriteByte(4)
	info.WriteString("example.com/objtest.Caller\x00")
	writeAddr(".debug_info", &info, 1, addr1, 0)
	_ = binary.Write(&info, le, uint32(0x40))

	// Child DIE 5: inlined mid [addr1+0x08, addr1+0x28)
	info.WriteByte(5)
	_ = binary.Write(&info, le, midOff)
	writeAddr(".debug_info", &info, 1, addr1, 0x08)
	_ = binary.Write(&info, le, uint32(0x20))
	info.WriteByte(1)  // call_file = 1
	info.WriteByte(22) // call_line = 22

	// Grandchild DIE 6: inlined leaf via DW_AT_ranges [addr1+0x0c, addr1+0x18)
	info.WriteByte(6)
	_ = binary.Write(&info, le, leafOff)
	_ = binary.Write(&info, le, uint32(0)) // ranges offset 0
	info.WriteByte(1)                      // call_file = 1
	info.WriteByte(42)                     // call_line = 42
	info.WriteByte(0)                      // end children of mid

	// Child DIE 7: direct-name inline [addr1+0x28, addr1+0x30)
	info.WriteByte(7)
	info.WriteString("example.com/objtest.direct\x00")
	writeAddr(".debug_info", &info, 1, addr1, 0x28)
	_ = binary.Write(&info, le, uint32(0x08))
	info.WriteByte(2) // call_file = 2 ("??")
	info.WriteByte(1) // call_line = 1

	info.WriteByte(0) // end children of Caller
	info.WriteByte(0) // end children of CU

	dw.info = info.Bytes()
	le.PutUint32(dw.info[0:4], uint32(len(dw.info)-4))

	// .debug_line (DWARF v4)
	var hdr bytes.Buffer
	hdr.Write([]byte{
		1,       // min_instruction_length
		1,       // max_ops_per_instruction
		1,       // default_is_stmt
		0xfb,    // line_base = -5
		14,      // line_range = 14
		13,      // opcode_base = 13
		0, 1, 1, // standard_opcode_lengths[1..3]
		1, 1, 0, // [4..6]
		0, 0, 1, // [7..9]
		0, 0, 1, // [10..12]
	})
	hdr.WriteString("/tmp\x00\x00")
	hdr.WriteString("test_obj.go\x00")
	hdr.Write([]byte{1, 0, 0}) // dir=1, mtime=0, size=0
	hdr.WriteString("??\x00")
	hdr.Write([]byte{0, 0, 0}) // dir=0, mtime=0, size=0
	hdr.WriteByte(0)           // end file table

	var ln bytes.Buffer
	ln.Write(make([]byte, 4)) // unit_length
	_ = binary.Write(&ln, le, uint16(4))
	_ = binary.Write(&ln, le, uint32(hdr.Len()))
	ln.Write(hdr.Bytes())

	// Sequence 1: Caller
	ln.Write([]byte{0, 9, 2}) // DW_LNE_set_address (len 9)
	writeAddr(".debug_line", &ln, 1, addr1, 0x04)
	ln.WriteByte(3) // DW_LNS_advance_line
	ln.Write(appendSLEB128Test(nil, 51))
	ln.WriteByte(1)           // DW_LNS_copy (line 52, file 1)
	ln.Write([]byte{4, 2})    // DW_LNS_set_file(2)
	ln.Write([]byte{2, 0x24}) // DW_LNS_advance_pc(0x24) -> 0x28
	ln.WriteByte(3)           // DW_LNS_advance_line
	ln.Write(appendSLEB128Test(nil, -51))
	ln.WriteByte(1)           // DW_LNS_copy (line 1, file 2)
	ln.Write([]byte{0, 1, 1}) // DW_LNE_end_sequence

	// Sequence 2: Box.Run
	ln.Write([]byte{0, 9, 2}) // DW_LNE_set_address
	writeAddr(".debug_line", &ln, 2, addr2, 0x04)
	ln.Write([]byte{4, 1}) // DW_LNS_set_file(1)
	ln.WriteByte(3)        // DW_LNS_advance_line
	ln.Write(appendSLEB128Test(nil, 79))
	ln.WriteByte(1)           // DW_LNS_copy (line 80, file 1)
	ln.Write([]byte{0, 1, 1}) // DW_LNE_end_sequence

	dw.line = ln.Bytes()
	le.PutUint32(dw.line[0:4], uint32(len(dw.line)-4))
	return dw
}

func buildSynthObjTestCGU(spec *target.Spec) *lir.CGU {
	cgu := lir.NewCGU("example.com/objtest", spec.PtrSize())
	tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
	for _, sym := range []string{"example.com/objtest.Caller", "(*example.com/objtest.Box).Run"} {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{CallConv: lir.CCGo, Results: nil},
		})
		b := fn.NewBlock()
		b.Set(lir.BlockRet, nil, nil)
		_ = tyVoid
	}
	return cgu
}

func writeSyntheticMachO(t *testing.T, path string) {
	t.Helper()
	le := binary.LittleEndian
	dw := buildSyntheticDWARF(0x00, 0x40, false)

	type secSpec struct {
		name, seg string
		addr      uint64
		size      uint64
		flags     uint32
		data      []byte
		relocs    []byte
	}
	// Include kept relocs on __text: extern ref (sym 2), section-relative ref (sec 1),
	// and ARM64_RELOC_ADDEND (type=10, extern=0, addend=0x28 -- must NOT be remapped!).
	var textRelocs bytes.Buffer
	_ = binary.Write(&textRelocs, le, uint32(0x04))
	_ = binary.Write(&textRelocs, le, uint32(2)|(3<<25)|(1<<27))
	_ = binary.Write(&textRelocs, le, uint32(0x08))
	_ = binary.Write(&textRelocs, le, uint32(1)|(3<<25))
	_ = binary.Write(&textRelocs, le, uint32(0x0c))
	_ = binary.Write(&textRelocs, le, uint32(0x28)|(2<<25)|(machoARM64RelocAddend<<28))

	secs := []secSpec{
		{"__text", "__TEXT", 0x00, 0x80, 0x80000400, make([]byte, 0x80), textRelocs.Bytes()},
		{"__bss", "__DATA", 0x80, 0x10, machoSecTypeZerofill, nil, nil},
		{"__debug_abbrev", "__DWARF", 0x90, uint64(len(dw.abbrev)), 0x02000000, dw.abbrev, nil},
		{"__debug_info", "__DWARF", 0x100, uint64(len(dw.info)), 0x02000000, dw.info, nil},
		{"__debug_line", "__DWARF", 0x300, uint64(len(dw.line)), 0x02000000, dw.line, nil},
		{"__debug_ranges", "__DWARF", 0x500, uint64(len(dw.ranges)), 0x02000000, dw.ranges, nil},
	}

	const (
		hdrSize    = 32
		buildCmdSz = 24
		diceCmdSz  = 16
		symCmdSz   = 24
		dysymCmdSz = 80
	)
	segCmdSz := uint32(72 + len(secs)*80)
	cmdTotal := segCmdSz + buildCmdSz + diceCmdSz + symCmdSz + dysymCmdSz
	dataStart := hdrSize + int(cmdTotal)

	var dataBuf bytes.Buffer
	secOff := make([]uint32, len(secs))
	for i, s := range secs {
		if isMachOZerofill(s.flags) {
			secOff[i] = 0
			continue
		}
		secOff[i] = uint32(dataStart + dataBuf.Len())
		dataBuf.Write(s.data)
	}
	segFilesz := uint64(dataBuf.Len())

	relOff := make([]uint32, len(secs))
	for i, s := range secs {
		if len(s.relocs) == 0 {
			continue
		}
		relOff[i] = uint32(dataStart + dataBuf.Len())
		dataBuf.Write(s.relocs)
	}
	diceOff := uint32(dataStart + dataBuf.Len())
	dicePayload := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	dataBuf.Write(dicePayload)

	symOff := uint32(dataStart + dataBuf.Len())

	var strtab bytes.Buffer
	strtab.WriteByte(0)
	addStr := func(s string) uint32 {
		off := uint32(strtab.Len())
		strtab.WriteString(s)
		strtab.WriteByte(0)
		return off
	}
	// Locals first (0, 1), then extdefs (2, 3) to match LC_DYSYMTAB layout.
	syms := []macho.Nlist64{
		{Name: addStr("ltmp0"), Type: 0x0e, Sect: 1, Value: 0x10},
		{Name: addStr("stab_skip"), Type: 0x24, Sect: 1, Value: 0x00},
		{Name: addStr("_example.com/objtest.Caller"), Type: 0x0f, Sect: 1, Value: 0x00},
		{Name: addStr("_(*example.com/objtest.Box).Run"), Type: 0x0f, Sect: 1, Value: 0x40},
	}
	indirectOff := symOff + uint32(len(syms)*16)
	indirectEntries := []uint32{2, 0x80000000}
	strOff := indirectOff + uint32(len(indirectEntries)*4)

	var out bytes.Buffer
	// Mach-O 64 header
	_ = binary.Write(&out, le, macho.Magic64)
	_ = binary.Write(&out, le, uint32(macho.CpuArm64))
	_ = binary.Write(&out, le, uint32(0))
	_ = binary.Write(&out, le, uint32(macho.TypeObj))
	_ = binary.Write(&out, le, uint32(5))
	_ = binary.Write(&out, le, cmdTotal)
	_ = binary.Write(&out, le, uint32(0))
	_ = binary.Write(&out, le, uint32(0))

	// LC_SEGMENT_64
	_ = binary.Write(&out, le, uint32(macho.LoadCmdSegment64))
	_ = binary.Write(&out, le, segCmdSz)
	out.Write(make([]byte, 16))
	_ = binary.Write(&out, le, uint64(0))
	_ = binary.Write(&out, le, uint64(0x600))
	_ = binary.Write(&out, le, uint64(dataStart))
	_ = binary.Write(&out, le, segFilesz)
	_ = binary.Write(&out, le, uint32(7))
	_ = binary.Write(&out, le, uint32(7))
	_ = binary.Write(&out, le, uint32(len(secs)))
	_ = binary.Write(&out, le, uint32(0))

	writeFixed16 := func(s string) {
		var b [16]byte
		copy(b[:], s)
		out.Write(b[:])
	}
	for i, s := range secs {
		writeFixed16(s.name)
		writeFixed16(s.seg)
		_ = binary.Write(&out, le, s.addr)
		_ = binary.Write(&out, le, s.size)
		_ = binary.Write(&out, le, secOff[i])
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, relOff[i])
		_ = binary.Write(&out, le, uint32(len(s.relocs)/8))
		_ = binary.Write(&out, le, s.flags)
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, uint32(0))
	}

	// LC_BUILD_VERSION
	_ = binary.Write(&out, le, uint32(machoCmdBuildVersion))
	_ = binary.Write(&out, le, uint32(buildCmdSz))
	_ = binary.Write(&out, le, uint32(1))
	_ = binary.Write(&out, le, uint32(0x000e0000))
	_ = binary.Write(&out, le, uint32(0))
	_ = binary.Write(&out, le, uint32(0))

	// LC_DATA_IN_CODE
	_ = binary.Write(&out, le, uint32(machoCmdDataInCode))
	_ = binary.Write(&out, le, uint32(diceCmdSz))
	_ = binary.Write(&out, le, diceOff)
	_ = binary.Write(&out, le, uint32(len(dicePayload)))

	// LC_SYMTAB
	_ = binary.Write(&out, le, uint32(macho.LoadCmdSymtab))
	_ = binary.Write(&out, le, uint32(symCmdSz))
	_ = binary.Write(&out, le, symOff)
	_ = binary.Write(&out, le, uint32(len(syms)))
	_ = binary.Write(&out, le, strOff)
	_ = binary.Write(&out, le, uint32(strtab.Len()))

	// LC_DYSYMTAB
	_ = binary.Write(&out, le, macho.DysymtabCmd{
		Cmd:            macho.LoadCmdDysymtab,
		Len:            dysymCmdSz,
		Ilocalsym:      0,
		Nlocalsym:      2,
		Iextdefsym:     2,
		Nextdefsym:     2,
		Iundefsym:      4,
		Nundefsym:      0,
		Indirectsymoff: indirectOff,
		Nindirectsyms:  uint32(len(indirectEntries)),
	})

	out.Write(dataBuf.Bytes())
	for _, s := range syms {
		_ = binary.Write(&out, le, s)
	}
	for _, e := range indirectEntries {
		_ = binary.Write(&out, le, e)
	}
	out.Write(strtab.Bytes())

	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write synthetic Mach-O: %v", err)
	}
}

func writeSyntheticELF64(t *testing.T, path string) {
	t.Helper()
	le := binary.LittleEndian
	// ELF synthetic bases assigned by extractELFBytes: sec1=0x10000, sec2=0x10040.
	dw := buildSyntheticDWARF(0x10000, 0x10040, true)

	var shstr, strtab bytes.Buffer
	shstr.WriteByte(0)
	strtab.WriteByte(0)
	addStr := func(buf *bytes.Buffer, s string) uint32 {
		off := uint32(buf.Len())
		buf.WriteString(s)
		buf.WriteByte(0)
		return off
	}

	// Symbols: 0=NULL, 1=Caller (sec 1, size 0x40), 2=Box.Run (sec 2, size 0 -> exercises size fallback)
	var symtab bytes.Buffer
	_ = binary.Write(&symtab, le, elf.Sym64{})
	_ = binary.Write(&symtab, le, elf.Sym64{
		Name:  addStr(&strtab, "example.com/objtest.Caller"),
		Info:  elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC),
		Shndx: 1,
		Value: 0,
		Size:  0x40,
	})
	_ = binary.Write(&symtab, le, elf.Sym64{
		Name:  addStr(&strtab, "(*example.com/objtest.Box).Run"),
		Info:  elf.ST_INFO(elf.STB_WEAK, elf.STT_FUNC),
		Shndx: 2,
		Value: 0,
		Size:  0,
	})

	// SHT_GROUP data: GRP_COMDAT (1), member section 2 (.text.boxrun).
	var grpData bytes.Buffer
	_ = binary.Write(&grpData, le, uint32(1))
	_ = binary.Write(&grpData, le, uint32(2))

	buildRela := func(secName string) []byte {
		var buf bytes.Buffer
		for _, r := range dw.relocs {
			if r.sec != secName {
				continue
			}
			var rType uint32
			switch r.width {
			case 8:
				rType = uint32(elf.R_X86_64_64)
			case -4:
				continue // COFF-only SECREL test entry
			default:
				rType = uint32(elf.R_X86_64_32)
			}
			_ = binary.Write(&buf, le, elf.Rela64{
				Off:    r.off,
				Info:   elf.R_INFO(r.symIdx, rType),
				Addend: int64(r.addend),
			})
		}
		return buf.Bytes()
	}

	var textRela bytes.Buffer
	_ = binary.Write(&textRela, le, elf.Rela64{
		Off:    0x04,
		Info:   elf.R_INFO(2, uint32(elf.R_X86_64_64)),
		Addend: 0,
	})

	type elfSec struct {
		name    string
		typ     elf.SectionType
		flags   elf.SectionFlag
		link    uint32
		info    uint32
		entsize uint64
		size    uint64
		data    []byte
	}
	const symtabIdx = 13
	const strtabIdx = 14
	const shstrIdx = 15
	secs := []elfSec{
		{"", elf.SHT_NULL, 0, 0, 0, 0, 0, nil},
		{".text.caller", elf.SHT_PROGBITS, elf.SHF_ALLOC | elf.SHF_EXECINSTR, 0, 0, 0, 0x40, make([]byte, 0x40)},
		{".text.boxrun", elf.SHT_PROGBITS, elf.SHF_ALLOC | elf.SHF_EXECINSTR | elf.SHF_GROUP, 0, 0, 0, 0x40, make([]byte, 0x40)},
		{".bss", elf.SHT_NOBITS, elf.SHF_ALLOC | elf.SHF_WRITE, 0, 0, 0, 0x20, nil},
		{".rela.text.caller", elf.SHT_RELA, elf.SHF_INFO_LINK, symtabIdx, 1, 24, uint64(textRela.Len()), textRela.Bytes()},
		{".group", elf.SHT_GROUP, 0, symtabIdx, 2, 4, uint64(grpData.Len()), grpData.Bytes()},
		{".debug_abbrev", elf.SHT_PROGBITS, 0, 0, 0, 0, uint64(len(dw.abbrev)), dw.abbrev},
		{".debug_info", elf.SHT_PROGBITS, 0, 0, 0, 0, uint64(len(dw.info)), dw.info},
		{".debug_line", elf.SHT_PROGBITS, 0, 0, 0, 0, uint64(len(dw.line)), dw.line},
		{".debug_ranges", elf.SHT_PROGBITS, 0, 0, 0, 0, uint64(len(dw.ranges)), dw.ranges},
		{".rela.debug_info", elf.SHT_RELA, 0, symtabIdx, 7, 24, 0, buildRela(".debug_info")},
		{".rela.debug_line", elf.SHT_RELA, 0, symtabIdx, 8, 24, 0, buildRela(".debug_line")},
		{".rela.debug_ranges", elf.SHT_RELA, 0, symtabIdx, 9, 24, 0, buildRela(".debug_ranges")},
		{".symtab", elf.SHT_SYMTAB, 0, strtabIdx, 1, 24, uint64(symtab.Len()), symtab.Bytes()},
		{".strtab", elf.SHT_STRTAB, 0, 0, 0, 0, uint64(strtab.Len()), strtab.Bytes()},
		{".shstrtab", elf.SHT_STRTAB, 0, 0, 0, 0, 0, nil},
	}
	secs[10].size = uint64(len(secs[10].data))
	secs[11].size = uint64(len(secs[11].data))
	secs[12].size = uint64(len(secs[12].data))

	nameOffs := make([]uint32, len(secs))
	for i := 1; i < len(secs); i++ {
		nameOffs[i] = addStr(&shstr, secs[i].name)
	}
	secs[shstrIdx].data = shstr.Bytes()
	secs[shstrIdx].size = uint64(len(secs[shstrIdx].data))

	var out bytes.Buffer
	out.Write(make([]byte, 64)) // ELF64 header placeholder
	secOffs := make([]uint64, len(secs))
	for i := 1; i < len(secs); i++ {
		for out.Len()%8 != 0 {
			out.WriteByte(0)
		}
		secOffs[i] = uint64(out.Len())
		out.Write(secs[i].data)
	}
	for out.Len()%8 != 0 {
		out.WriteByte(0)
	}
	shOff := uint64(out.Len())
	for i, s := range secs {
		_ = binary.Write(&out, le, elf.Section64{
			Name:      nameOffs[i],
			Type:      uint32(s.typ),
			Flags:     uint64(s.flags),
			Off:       secOffs[i],
			Size:      s.size,
			Link:      s.link,
			Info:      s.info,
			Addralign: 1,
			Entsize:   s.entsize,
		})
	}

	raw := out.Bytes()
	var hdr elf.Header64
	copy(hdr.Ident[:], []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	hdr.Type = uint16(elf.ET_REL)
	hdr.Machine = uint16(elf.EM_X86_64)
	hdr.Version = uint32(elf.EV_CURRENT)
	hdr.Shoff = shOff
	hdr.Ehsize = 64
	hdr.Shentsize = 64
	hdr.Shnum = uint16(len(secs))
	hdr.Shstrndx = shstrIdx
	var hbuf bytes.Buffer
	_ = binary.Write(&hbuf, le, hdr)
	copy(raw[:64], hbuf.Bytes())

	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write synthetic ELF64: %v", err)
	}
}

func writeSyntheticCOFF(t *testing.T, path string, machine uint16) {
	t.Helper()
	le := binary.LittleEndian
	dw := buildSyntheticDWARF(0x10000, 0x10040, true)

	// COFF string table begins with 4-byte total length.
	var strtab bytes.Buffer
	strtab.Write(make([]byte, 4))
	addLongStr := func(s string) uint32 {
		off := uint32(strtab.Len())
		strtab.WriteString(s)
		strtab.WriteByte(0)
		return off
	}
	encodeSecName := func(s string) [8]byte {
		var b [8]byte
		if len(s) <= 8 {
			copy(b[:], s)
		} else {
			copy(b[:], fmt.Sprintf("/%d", addLongStr(s)))
		}
		return b
	}

	// Patch addends in-place into COFF section data (COFF uses REL semantics).
	patchRelocs := func(secName string, data []byte) ([]byte, []pe.Reloc) {
		cp := append([]byte(nil), data...)
		var rels []pe.Reloc
		for _, r := range dw.relocs {
			if r.sec != secName {
				continue
			}
			var rType uint16
			switch machine {
			case pe.IMAGE_FILE_MACHINE_AMD64:
				switch r.width {
				case 8:
					rType = 1 // IMAGE_REL_AMD64_ADDR64
					le.PutUint64(cp[r.off:r.off+8], r.addend)
				case -4:
					rType = 11 // IMAGE_REL_AMD64_SECREL
				default:
					rType = 2 // IMAGE_REL_AMD64_ADDR32
					le.PutUint32(cp[r.off:r.off+4], uint32(r.addend))
				}
			case pe.IMAGE_FILE_MACHINE_ARM64:
				switch r.width {
				case 8:
					rType = 14 // IMAGE_REL_ARM64_ADDR64
					le.PutUint64(cp[r.off:r.off+8], r.addend)
				case -4:
					rType = 8 // IMAGE_REL_ARM64_SECREL
				default:
					rType = 1 // IMAGE_REL_ARM64_ADDR32
					le.PutUint32(cp[r.off:r.off+4], uint32(r.addend))
				}
			}
			rels = append(rels, pe.Reloc{
				VirtualAddress:   uint32(r.off),
				SymbolTableIndex: r.symIdx - 1, // 0-based COFF symbol index
				Type:             rType,
			})
		}
		return cp, rels
	}

	const (
		scnExec   = 0x20000000
		scnComdat = 0x00001000
	)
	infoData, infoRels := patchRelocs(".debug_info", dw.info)
	lineData, lineRels := patchRelocs(".debug_line", dw.line)
	rngData, rngRels := patchRelocs(".debug_ranges", dw.ranges)

	type coffSec struct {
		name  [8]byte
		chars uint32
		data  []byte
		rels  []pe.Reloc
	}
	secs := []coffSec{
		{encodeSecName(".text"), scnExec, make([]byte, 0x40), nil},
		{encodeSecName(".text$mn"), scnExec | scnComdat, make([]byte, 0x40), nil},
		{encodeSecName(".debug_abbrev"), 0, dw.abbrev, nil},
		{encodeSecName(".debug_info"), 0, infoData, infoRels},
		{encodeSecName(".debug_line"), 0, lineData, lineRels},
		{encodeSecName(".debug_ranges"), 0, rngData, rngRels},
	}

	symNames := []uint32{
		addLongStr("example.com/objtest.Caller"),
		addLongStr("(*example.com/objtest.Box).Run"),
	}
	strBytes := strtab.Bytes()
	le.PutUint32(strBytes[0:4], uint32(len(strBytes)))

	dataStart := uint32(20 + len(secs)*40)
	var body bytes.Buffer
	type secLayout struct {
		dataOff uint32
		relOff  uint32
	}
	layouts := make([]secLayout, len(secs))
	for i, s := range secs {
		layouts[i].dataOff = dataStart + uint32(body.Len())
		body.Write(s.data)
		if len(s.rels) > 0 {
			layouts[i].relOff = dataStart + uint32(body.Len())
			for _, rel := range s.rels {
				_ = binary.Write(&body, le, rel)
			}
		}
	}
	symTableOff := dataStart + uint32(body.Len())

	var out bytes.Buffer
	_ = binary.Write(&out, le, pe.FileHeader{
		Machine:              machine,
		NumberOfSections:     uint16(len(secs)),
		PointerToSymbolTable: symTableOff,
		NumberOfSymbols:      2,
	})
	for i, s := range secs {
		_ = binary.Write(&out, le, pe.SectionHeader32{
			Name:                 s.name,
			SizeOfRawData:        uint32(len(s.data)),
			PointerToRawData:     layouts[i].dataOff,
			PointerToRelocations: layouts[i].relOff,
			NumberOfRelocations:  uint16(len(s.rels)),
			Characteristics:      s.chars,
		})
	}
	out.Write(body.Bytes())

	// 2 COFF symbols (18 bytes each).
	for i, off := range symNames {
		var sym pe.COFFSymbol
		le.PutUint32(sym.Name[0:4], 0)
		le.PutUint32(sym.Name[4:8], off)
		sym.Value = 0
		sym.SectionNumber = int16(i + 1)
		sym.StorageClass = 2 // IMAGE_SYM_CLASS_EXTERNAL
		_ = binary.Write(&out, le, sym)
	}
	out.Write(strBytes)

	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write synthetic COFF: %v", err)
	}
}
