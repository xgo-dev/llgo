package llvm

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"testing"
)

// TestPatchELFPCLNCompactsStrippedDebugSymbols verifies that stripping .debug_*
// sections removes all .symtab (and SHT_SYMTAB_SHNDX) entries defined in the
// dropped sections, updates SHT_SYMTAB.sh_info, and remaps kept .rela.*,
// SHT_GROUP, and llgo_pcln symbol indices so GNU ld never rejects the object
// with "corrupt symbol table".
func TestPatchELFPCLNCompactsStrippedDebugSymbols(t *testing.T) {
	for _, tc := range []struct {
		name         string
		is64         bool
		withFuncs    bool
		withShndx    bool
		sharedStrtab bool
	}{
		{"elf64_with_funcs", true, true, false, false},
		{"elf64_shared_strtab", true, true, false, true},
		{"elf64_no_funcs", true, false, false, false},
		{"elf64_with_shndx", true, true, true, false},
		{"elf32_with_funcs", false, true, false, false},
		{"elf32_shared_strtab", false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := buildELFWithDebugLocalSyms(t, tc.is64, tc.withShndx, tc.sharedStrtab)
			var funcs []*pclnFuncRecord
			if tc.withFuncs {
				funcs = []*pclnFuncRecord{{
					asmSym:         "main.foo",
					origSym:        "main.foo",
					goName:         "main.foo",
					addr:           0x10000,
					fnSize:         0x20,
					symIdx:         5, // global main.foo (after 4 locals + STN_UNDEF)
					funcSecIdx:     1, // .text.foo
					elfGroupSecIdx: 3, // .group
					elfGroup:       "main.foo",
				}}
			}

			patched, err := patchELFPCLN(raw, funcs, true)
			if err != nil {
				t.Fatalf("patchELFPCLN: %v", err)
			}

			ef, err := elf.NewFile(bytes.NewReader(patched))
			if err != nil {
				t.Fatalf("parse patched ELF: %v", err)
			}
			defer ef.Close()

			for _, s := range ef.Sections {
				if isStrippableELFDebugSection(s.Name) {
					t.Fatalf("stripped debug section %q still present", s.Name)
				}
			}

			symSec := ef.SectionByType(elf.SHT_SYMTAB)
			if symSec == nil {
				t.Fatal("patched ELF missing SHT_SYMTAB")
			}
			syms, err := ef.Symbols()
			if err != nil {
				t.Fatalf("read patched symbols: %v", err)
			}

			// Original symbols:
			//   0: STN_UNDEF
			//   1: LOCAL STT_SECTION .text.foo    (kept)
			//   2: LOCAL STT_SECTION .debug_info  (dropped)
			//   3: LOCAL STT_NOTYPE  .Ldebug_lbl  (dropped)
			//   4: LOCAL STT_SECTION .debug_line  (dropped)
			//   5: GLOBAL STT_FUNC   main.foo     (kept)
			//   6: GLOBAL STT_FUNC   ext_callee   (SHN_UNDEF, kept)
			wantLocals := uint32(2) // STN_UNDEF + .text.foo
			if tc.withFuncs {
				wantLocals++ // + .rodata.llgo_pcln.0
			}
			if symSec.Info != wantLocals {
				t.Fatalf("SHT_SYMTAB.Info = %d, want %d", symSec.Info, wantLocals)
			}
			wantTotal := int(wantLocals) - 1 + 2 // ef.Symbols() omits STN_UNDEF
			if len(syms) != wantTotal {
				t.Fatalf("len(syms) = %d, want %d: %+v", len(syms), wantTotal, syms)
			}

			// Every local symbol (1..sh_info-1) must reference a valid kept section,
			// never SHN_UNDEF (which GNU ld rejects as "corrupt symbol table").
			for i := 0; i < int(symSec.Info)-1; i++ {
				if elf.ST_BIND(syms[i].Info) != elf.STB_LOCAL {
					t.Fatalf("sym[%d] (%q) before sh_info is not STB_LOCAL", i+1, syms[i].Name)
				}
				if syms[i].Section == elf.SHN_UNDEF {
					t.Fatalf("local sym[%d] (%q, type=%v) has SHN_UNDEF", i+1, syms[i].Name, elf.ST_TYPE(syms[i].Info))
				}
			}

			// Locate remapped main.foo & ext_callee indices (1-based).
			var fooIdx, extIdx uint32
			for i, s := range syms {
				switch s.Name {
				case "main.foo":
					fooIdx = uint32(i + 1)
				case "ext_callee":
					extIdx = uint32(i + 1)
				case ".Ldebug_lbl":
					t.Fatalf("dropped debug label .Ldebug_lbl survived compaction")
				}
			}
			if fooIdx != symSec.Info || extIdx != symSec.Info+1 {
				t.Fatalf("unexpected global indices: fooIdx=%d extIdx=%d (sh_info=%d)", fooIdx, extIdx, symSec.Info)
			}

			// Verify SHT_GROUP signature symbol index was remapped to fooIdx.
			grpSec := ef.SectionByType(elf.SHT_GROUP)
			if grpSec == nil || grpSec.Info != fooIdx {
				t.Fatalf("SHT_GROUP.Info = %v, want %d", grpSec, fooIdx)
			}

			// Verify .rela.text.foo / .rel.text.foo relocation targets extIdx.
			relName := ".rela.text.foo"
			if !tc.is64 {
				relName = ".rel.text.foo"
			}
			relSec := ef.Section(relName)
			if relSec == nil {
				t.Fatalf("missing %s", relName)
			}
			rdata, err := relSec.Data()
			if err != nil {
				t.Fatal(err)
			}
			var gotRelSym uint32
			if tc.is64 {
				gotRelSym = uint32(binary.LittleEndian.Uint64(rdata[8:16]) >> 32)
			} else {
				gotRelSym = binary.LittleEndian.Uint32(rdata[4:8]) >> 8
			}
			if gotRelSym != extIdx {
				t.Fatalf("%s reloc sym = %d, want extIdx=%d", relName, gotRelSym, extIdx)
			}

			if tc.withFuncs {
				pclnSec := ef.Section("llgo_pcln")
				if pclnSec == nil {
					t.Fatal("missing llgo_pcln section")
				}
				wantFlags := elf.SHF_ALLOC | elf.SHF_WRITE | elf.SHF_GROUP | elfSHFLinkOrder
				if pclnSec.Flags != wantFlags {
					t.Fatalf("llgo_pcln.Flags = %#x, want %#x (SHF_WRITE required for PIE/PIC ld.lld)", pclnSec.Flags, wantFlags)
				}
			}

			if tc.withShndx {
				shndxSec := ef.SectionByType(elf.SHT_SYMTAB_SHNDX)
				if shndxSec == nil {
					t.Fatal("missing SHT_SYMTAB_SHNDX")
				}
				shndxBytes, err := shndxSec.Data()
				if err != nil {
					t.Fatal(err)
				}
				if gotEnts := len(shndxBytes) / 4; gotEnts != wantTotal+1 {
					t.Fatalf("SHT_SYMTAB_SHNDX entries = %d, want %d", gotEnts, wantTotal+1)
				}
			}
		})
	}
}

func TestClassifyPCLNFlagsSkipsEHRaisePanicVal(t *testing.T) {
	if got := classifyPCLNFlags("runtime.ehRaisePanicVal", "runtime.ehRaisePanicVal"); got != pclnFlagSkip {
		t.Fatalf("classifyPCLNFlags(runtime.ehRaisePanicVal) = %#x, want pclnFlagSkip (%#x)", got, pclnFlagSkip)
	}
}

func buildELFWithDebugLocalSyms(t *testing.T, is64, withShndx, sharedStrtab bool) []byte {
	t.Helper()
	le := binary.LittleEndian
	var strtab, shstr bytes.Buffer
	strtab.WriteByte(0)
	shstr.WriteByte(0)
	addStr := func(buf *bytes.Buffer, s string) uint32 {
		if s == "" {
			return 0
		}
		off := uint32(buf.Len())
		buf.WriteString(s)
		buf.WriteByte(0)
		return off
	}
	if sharedStrtab {
		// Pad strtab so symbol st_name offsets exceed rebuilt .shstrtab length,
		// reproducing LLVM/Clang's merged .strtab == e_shstrndx layout.
		addStr(&strtab, "padding_symbol_name_that_exceeds_shstrtab_length_0123456789_abcdefghijklmnopqrstuvwxyz_0123456789_abcdefghijklmnopqrstuvwxyz")
	}

	// Section indices:
	//  0: NULL
	//  1: .text.foo (SHF_GROUP)
	//  2: .rela.text.foo / .rel.text.foo (refs sym 6 = ext_callee)
	//  3: .group (info = sym 5 = main.foo, member = sec 1)
	//  4: .debug_info
	//  5: .debug_line
	//  6: .rela.debug_info / .rel.debug_info (refs sym 2)
	//  7: .symtab (info = 5)
	//  8: .strtab
	//  9: .shstrtab
	// 10 (optional): .symtab_shndx
	var symtab bytes.Buffer
	writeSym := func(name string, info byte, shndx uint16, val, size uint64) {
		noff := addStr(&strtab, name)
		if is64 {
			_ = binary.Write(&symtab, le, elf.Sym64{Name: noff, Info: info, Shndx: shndx, Value: val, Size: size})
		} else {
			_ = binary.Write(&symtab, le, elf.Sym32{Name: noff, Info: info, Shndx: shndx, Value: uint32(val), Size: uint32(size)})
		}
	}
	writeSym("", 0, 0, 0, 0)                                                     // 0: STN_UNDEF
	writeSym("", elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), 1, 0, 0)           // 1: .text.foo
	writeSym("", elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), 4, 0, 0)           // 2: .debug_info (dropped)
	writeSym(".Ldebug_lbl", elf.ST_INFO(elf.STB_LOCAL, elf.STT_NOTYPE), 4, 4, 0) // 3: debug label (dropped)
	if withShndx {
		writeSym("", elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), uint16(elf.SHN_XINDEX), 0, 0) // 4: .debug_line via shndx (dropped)
	} else {
		writeSym("", elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), 5, 0, 0) // 4: .debug_line (dropped)
	}
	writeSym("main.foo", elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC), 1, 0, 0x20)  // 5: global func
	writeSym("ext_callee", elf.ST_INFO(elf.STB_GLOBAL, elf.STT_NOTYPE), 0, 0, 0) // 6: external undef

	var textRel, dbgRel bytes.Buffer
	if is64 {
		_ = binary.Write(&textRel, le, elf.Rela64{Off: 4, Info: elf.R_INFO(6, uint32(elf.R_X86_64_PC32)), Addend: -4})
		_ = binary.Write(&dbgRel, le, elf.Rela64{Off: 0, Info: elf.R_INFO(2, uint32(elf.R_X86_64_64)), Addend: 0})
	} else {
		_ = binary.Write(&textRel, le, elf.Rel32{Off: 4, Info: elf.R_INFO32(6, uint32(elf.R_386_PC32))})
		_ = binary.Write(&dbgRel, le, elf.Rel32{Off: 0, Info: elf.R_INFO32(2, uint32(elf.R_386_32))})
	}

	var grp bytes.Buffer
	_ = binary.Write(&grp, le, uint32(1)) // GRP_COMDAT
	_ = binary.Write(&grp, le, uint32(1)) // .text.foo

	type sec struct {
		name  string
		typ   elf.SectionType
		flags elf.SectionFlag
		link  uint32
		info  uint32
		ent   uint64
		data  []byte
	}
	relTyp := elf.SHT_RELA
	relEnt := uint64(24)
	relPfx := ".rela."
	symEnt := uint64(24)
	if !is64 {
		relTyp = elf.SHT_REL
		relEnt = 8
		relPfx = ".rel."
		symEnt = 16
	}
	secs := []sec{
		{"", elf.SHT_NULL, 0, 0, 0, 0, nil},
		{".text.foo", elf.SHT_PROGBITS, elf.SHF_ALLOC | elf.SHF_EXECINSTR | elf.SHF_GROUP, 0, 0, 0, make([]byte, 0x20)},
		{relPfx + "text.foo", relTyp, elf.SHF_INFO_LINK, 7, 1, relEnt, textRel.Bytes()},
		{".group", elf.SHT_GROUP, 0, 7, 5, 4, grp.Bytes()},
		{".debug_info", elf.SHT_PROGBITS, 0, 0, 0, 0, []byte{1, 2, 3, 4, 5, 6, 7, 8}},
		{".debug_line", elf.SHT_PROGBITS, 0, 0, 0, 0, []byte{1, 2, 3, 4}},
		{relPfx + "debug_info", relTyp, elf.SHF_INFO_LINK, 7, 4, relEnt, dbgRel.Bytes()},
		{".symtab", elf.SHT_SYMTAB, 0, 8, 5, symEnt, symtab.Bytes()},
		{".strtab", elf.SHT_STRTAB, 0, 0, 0, 0, strtab.Bytes()},
		{".shstrtab", elf.SHT_STRTAB, 0, 0, 0, 0, nil},
	}
	if withShndx {
		var shndx bytes.Buffer
		for _, v := range []uint32{0, 1, 4, 4, 5, 1, 0} {
			_ = binary.Write(&shndx, le, v)
		}
		secs = append(secs, sec{".symtab_shndx", elf.SHT_SYMTAB_SHNDX, 0, 7, 0, 4, shndx.Bytes()})
	}

	shstrIdx := uint16(9)
	if sharedStrtab {
		secs = append(secs[:9], secs[10:]...)
		shstrIdx = 8
	}

	nameOffs := make([]uint32, len(secs))
	if sharedStrtab {
		for i := 1; i < len(secs); i++ {
			nameOffs[i] = addStr(&strtab, secs[i].name)
		}
		secs[8].data = strtab.Bytes()
	} else {
		for i := 1; i < len(secs); i++ {
			nameOffs[i] = addStr(&shstr, secs[i].name)
		}
		secs[9].data = shstr.Bytes()
	}

	ehdrSz := 52
	shEntSz := uint16(40)
	if is64 {
		ehdrSz = 64
		shEntSz = 64
	}
	var out bytes.Buffer
	out.Write(make([]byte, ehdrSz))
	offs := make([]uint64, len(secs))
	for i := 1; i < len(secs); i++ {
		for out.Len()%8 != 0 {
			out.WriteByte(0)
		}
		offs[i] = uint64(out.Len())
		out.Write(secs[i].data)
	}
	for out.Len()%8 != 0 {
		out.WriteByte(0)
	}
	shOff := uint64(out.Len())
	for i, s := range secs {
		if is64 {
			_ = binary.Write(&out, le, elf.Section64{
				Name: nameOffs[i], Type: uint32(s.typ), Flags: uint64(s.flags),
				Off: offs[i], Size: uint64(len(s.data)), Link: s.link, Info: s.info,
				Addralign: 1, Entsize: s.ent,
			})
		} else {
			_ = binary.Write(&out, le, elf.Section32{
				Name: nameOffs[i], Type: uint32(s.typ), Flags: uint32(s.flags),
				Off: uint32(offs[i]), Size: uint32(len(s.data)), Link: s.link, Info: s.info,
				Addralign: 1, Entsize: uint32(s.ent),
			})
		}
	}

	raw := out.Bytes()
	var hbuf bytes.Buffer
	if is64 {
		var h elf.Header64
		copy(h.Ident[:], []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
		h.Type, h.Machine, h.Version = uint16(elf.ET_REL), uint16(elf.EM_X86_64), uint32(elf.EV_CURRENT)
		h.Shoff, h.Ehsize, h.Shentsize, h.Shnum, h.Shstrndx = shOff, uint16(ehdrSz), shEntSz, uint16(len(secs)), shstrIdx
		_ = binary.Write(&hbuf, le, h)
	} else {
		var h elf.Header32
		copy(h.Ident[:], []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS32), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
		h.Type, h.Machine, h.Version = uint16(elf.ET_REL), uint16(elf.EM_386), uint32(elf.EV_CURRENT)
		h.Shoff, h.Ehsize, h.Shentsize, h.Shnum, h.Shstrndx = uint32(shOff), uint16(ehdrSz), shEntSz, uint16(len(secs)), shstrIdx
		_ = binary.Write(&hbuf, le, h)
	}
	copy(raw[:ehdrSz], hbuf.Bytes())
	return raw
}
