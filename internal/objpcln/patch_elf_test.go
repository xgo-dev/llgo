package objpcln

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"testing"
)

func TestPatchELFCompactsStrippedDebugSymbols(t *testing.T) {
	for _, tc := range []struct {
		name         string
		is64         bool
		withFuncs    bool
		withShndx    bool
		sharedStrtab bool
		writablePCLN bool
	}{
		{"elf64_with_funcs_pic", true, true, false, false, true},
		{"elf64_with_funcs_static", true, true, false, false, false},
		{"elf64_shared_strtab", true, true, false, true, true},
		{"elf64_no_funcs", true, false, false, false, true},
		{"elf64_with_shndx", true, true, true, false, true},
		{"elf32_with_funcs", false, true, false, false, true},
		{"elf32_shared_strtab", false, true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := buildELFWithDebugLocalSyms(t, tc.is64, tc.withShndx, tc.sharedStrtab)
			var funcs []*FuncRecord
			if tc.withFuncs {
				funcs = []*FuncRecord{{
					AsmSym:         "main.foo",
					OrigSym:        "main.foo",
					GoName:         "main.foo",
					Addr:           0x10000,
					FnSize:         0x20,
					SymIdx:         6,
					FuncSecIdx:     1,
					ELFGroupSecIdx: 3,
					ELFGroup:       "main.foo",
				}}
			}

			patched, err := PatchELF(raw, funcs, true, tc.writablePCLN)
			if err != nil {
				t.Fatalf("PatchELF: %v", err)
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

			wantLocals := uint32(3)
			if tc.withFuncs {
				wantLocals++
			}
			if symSec.Info != wantLocals {
				t.Fatalf("SHT_SYMTAB.Info = %d, want %d", symSec.Info, wantLocals)
			}
			wantTotal := int(wantLocals) - 1 + 2
			if len(syms) != wantTotal {
				t.Fatalf("len(syms) = %d, want %d: %+v", len(syms), wantTotal, syms)
			}

			for i := 0; i < int(symSec.Info)-1; i++ {
				if elf.ST_BIND(syms[i].Info) != elf.STB_LOCAL {
					t.Fatalf("sym[%d] (%q) before sh_info is not STB_LOCAL", i+1, syms[i].Name)
				}
				if syms[i].Section == elf.SHN_UNDEF {
					t.Fatalf("local sym[%d] (%q) has SHN_UNDEF", i+1, syms[i].Name)
				}
			}

			var keptLocalIdx, fooIdx, extIdx uint32
			for i, s := range syms {
				switch s.Name {
				case ".Lkept_local":
					keptLocalIdx = uint32(i + 1)
				case "main.foo":
					fooIdx = uint32(i + 1)
				case "ext_callee":
					extIdx = uint32(i + 1)
				case ".Ldebug_lbl":
					t.Fatalf("dropped debug label .Ldebug_lbl survived compaction")
				}
			}
			if keptLocalIdx != 2 || fooIdx != symSec.Info || extIdx != symSec.Info+1 {
				t.Fatalf("unexpected indices: keptLocal=%d foo=%d ext=%d sh_info=%d", keptLocalIdx, fooIdx, extIdx, symSec.Info)
			}

			grpSec := ef.SectionByType(elf.SHT_GROUP)
			if grpSec == nil || grpSec.Info != fooIdx {
				t.Fatalf("SHT_GROUP.Info = %v, want %d", grpSec, fooIdx)
			}

			relName, relEntSz := ".rela.text.foo", 24
			if !tc.is64 {
				relName, relEntSz = ".rel.text.foo", 8
			}
			relSec := ef.Section(relName)
			if relSec == nil {
				t.Fatalf("missing %s", relName)
			}
			rdata, err := relSec.Data()
			if err != nil {
				t.Fatal(err)
			}
			readRelSym := func(buf []byte, idx int) uint32 {
				off := idx * relEntSz
				if tc.is64 {
					return uint32(binary.LittleEndian.Uint64(buf[off+8:off+16]) >> 32)
				}
				return binary.LittleEndian.Uint32(buf[off+4:off+8]) >> 8
			}
			if got := readRelSym(rdata, 0); got != extIdx {
				t.Fatalf("%s reloc[0] sym = %d, want extIdx=%d", relName, got, extIdx)
			}
			if got := readRelSym(rdata, 1); got != keptLocalIdx {
				t.Fatalf("%s reloc[1] sym = %d, want keptLocalIdx=%d", relName, got, keptLocalIdx)
			}

			if tc.withFuncs {
				pclnSec := ef.Section("llgo_pcln")
				if pclnSec == nil {
					t.Fatal("missing llgo_pcln section")
				}
				wantFlags := elf.SHF_ALLOC | elf.SHF_GROUP | elfSHFLinkOrder
				if tc.writablePCLN {
					wantFlags |= elf.SHF_WRITE
				}
				if pclnSec.Flags != wantFlags {
					t.Fatalf("llgo_pcln.Flags = %#x, want %#x", pclnSec.Flags, wantFlags)
				}
			} else if ef.Section("llgo_pcln") != nil {
				t.Fatal("unexpected llgo_pcln section when funcs is empty")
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

func TestPatchELFRejectsDroppedSymbolRefsAndEmptySymtab(t *testing.T) {
	le := binary.LittleEndian
	t.Run("empty_symtab", func(t *testing.T) {
		raw := buildSimpleELF64(t, []testELFSec{
			{".text", elf.SHT_PROGBITS, elf.SHF_ALLOC | elf.SHF_EXECINSTR, 0, 0, 0, []byte{0xc3}},
			{".symtab", elf.SHT_SYMTAB, 0, 3, 0, 24, nil},
			{".strtab", elf.SHT_STRTAB, 0, 0, 0, 0, []byte{0}},
		})
		if _, err := PatchELF(raw, nil, true, true); err == nil {
			t.Fatal("expected error for empty SHT_SYMTAB")
		}
	})
	t.Run("reloc_targets_dropped_debug_sym", func(t *testing.T) {
		raw := buildELFWithDebugLocalSyms(t, true, false, false)
		ef, err := elf.NewFile(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		sec := ef.Section(".rela.text.foo")
		le.PutUint64(raw[sec.Offset+8:sec.Offset+16], elf.R_INFO(2, uint32(elf.R_X86_64_PC32)))
		ef.Close()
		if _, err := PatchELF(raw, nil, true, true); err == nil {
			t.Fatal("expected error when kept reloc references dropped symbol")
		}
	})
	t.Run("group_info_targets_dropped_debug_sym", func(t *testing.T) {
		raw := buildELFWithDebugLocalSyms(t, true, false, false)
		var h elf.Header64
		_ = binary.Read(bytes.NewReader(raw), le, &h)
		shdrOff := h.Shoff + 3*uint64(h.Shentsize)
		le.PutUint32(raw[shdrOff+44:shdrOff+48], 2)
		if _, err := PatchELF(raw, nil, true, true); err == nil {
			t.Fatal("expected error when SHT_GROUP.Info references dropped symbol")
		}
	})
	t.Run("pcln_func_targets_dropped_or_oob_sym", func(t *testing.T) {
		raw := buildELFWithDebugLocalSyms(t, true, false, false)
		for _, idx := range []uint32{2, 99} {
			bad := []*FuncRecord{{GoName: "main.bad", SymIdx: idx, FuncSecIdx: 1, Addr: 0x100, FnSize: 0x10}}
			if _, err := PatchELF(raw, bad, true, true); err == nil {
				t.Fatalf("expected error for symIdx=%d", idx)
			}
		}
	})
}

func TestPatchELFRewritesShiftedShndxAndAddrSig(t *testing.T) {
	le := binary.LittleEndian
	t.Run("shifted_shndx_without_sym_changes", func(t *testing.T) {
		var strtab bytes.Buffer
		strtab.WriteByte(0)
		fooOff := uint32(strtab.Len())
		strtab.WriteString("main.foo")
		strtab.WriteByte(0)

		var symtab, shndx bytes.Buffer
		_ = binary.Write(&symtab, le, elf.Sym64{})
		_ = binary.Write(&symtab, le, elf.Sym64{
			Name: fooOff, Info: elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC),
			Shndx: uint16(elf.SHN_XINDEX), Size: 0x10,
		})
		_ = binary.Write(&shndx, le, uint32(0))
		_ = binary.Write(&shndx, le, uint32(2))

		raw := buildSimpleELF64(t, []testELFSec{
			{".debug_info", elf.SHT_PROGBITS, 0, 0, 0, 0, []byte{1, 2, 3, 4}},
			{".text.foo", elf.SHT_PROGBITS, elf.SHF_ALLOC | elf.SHF_EXECINSTR, 0, 0, 0, make([]byte, 0x10)},
			{".symtab", elf.SHT_SYMTAB, 0, 4, 1, 24, symtab.Bytes()},
			{".strtab", elf.SHT_STRTAB, 0, 0, 0, 0, strtab.Bytes()},
			{".symtab_shndx", elf.SHT_SYMTAB_SHNDX, 0, 3, 0, 4, shndx.Bytes()},
		})
		patched, err := PatchELF(raw, nil, true, true)
		if err != nil {
			t.Fatalf("PatchELF: %v", err)
		}
		ef, err := elf.NewFile(bytes.NewReader(patched))
		if err != nil {
			t.Fatal(err)
		}
		defer ef.Close()
		gotBytes, err := ef.SectionByType(elf.SHT_SYMTAB_SHNDX).Data()
		if err != nil || len(gotBytes) != 8 || le.Uint32(gotBytes[4:8]) != 1 {
			t.Fatalf("SHT_SYMTAB_SHNDX not rewritten to section 1: %x err=%v", gotBytes, err)
		}
	})

	t.Run("remaps_llvm_addrsig", func(t *testing.T) {
		raw := buildELFWithDebugLocalSyms(t, true, false, false)
		funcs := []*FuncRecord{{
			GoName: "main.foo", OrigSym: "main.foo",
			Addr: 0, FnSize: 0x20, SymIdx: 6, FuncSecIdx: 1, ELFGroupSecIdx: 3,
		}}
		patched, err := PatchELF(raw, funcs, true, true)
		if err != nil {
			t.Fatalf("PatchELF: %v", err)
		}
		ef, err := elf.NewFile(bytes.NewReader(patched))
		if err != nil {
			t.Fatal(err)
		}
		defer ef.Close()
		syms, err := ef.Symbols()
		if err != nil {
			t.Fatal(err)
		}
		data, err := ef.Section(".llvm_addrsig").Data()
		if err != nil {
			t.Fatal(err)
		}
		var gotNames []string
		for pos := 0; pos < len(data); {
			idx, n := binary.Uvarint(data[pos:])
			if n <= 0 || idx == 0 || int(idx-1) >= len(syms) {
				t.Fatalf("invalid .llvm_addrsig index %d", idx)
			}
			pos += n
			gotNames = append(gotNames, syms[idx-1].Name)
		}
		want := []string{".Lkept_local", "main.foo", "ext_callee"}
		if len(gotNames) != len(want) {
			t.Fatalf(".llvm_addrsig = %v, want %v", gotNames, want)
		}
		for i := range want {
			if gotNames[i] != want[i] {
				t.Fatalf(".llvm_addrsig[%d] = %q, want %q", i, gotNames[i], want[i])
			}
		}
	})

	t.Run("records_pcln_lined_funcs_in_llvm_addrsig", func(t *testing.T) {
		le := binary.LittleEndian
		var strtab bytes.Buffer
		strtab.WriteByte(0)
		addStr := func(s string) uint32 {
			off := uint32(strtab.Len())
			strtab.WriteString(s)
			strtab.WriteByte(0)
			return off
		}
		var symtab bytes.Buffer
		_ = binary.Write(&symtab, le, elf.Sym64{})
		_ = binary.Write(&symtab, le, elf.Sym64{Name: addStr("main.lined"), Info: elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC), Shndx: 1, Value: 0, Size: 8})
		_ = binary.Write(&symtab, le, elf.Sym64{Name: addStr("main.stub"), Info: elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC), Shndx: 2, Value: 0, Size: 8})

		readAddrSigNames := func(t *testing.T, obj []byte) []string {
			t.Helper()
			ef, err := elf.NewFile(bytes.NewReader(obj))
			if err != nil {
				t.Fatal(err)
			}
			defer ef.Close()
			sec := ef.Section(".llvm_addrsig")
			if sec == nil {
				t.Fatal("missing .llvm_addrsig section")
			}
			if sec.Type != elfSHTLLVMAddrSig || sec.Flags&elfSHFExclude == 0 {
				t.Fatalf(".llvm_addrsig header = (type=%#x flags=%#x), want SHT_LLVM_ADDRSIG|SHF_EXCLUDE", sec.Type, sec.Flags)
			}
			syms, err := ef.Symbols()
			if err != nil {
				t.Fatal(err)
			}
			data, err := sec.Data()
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for pos := 0; pos < len(data); {
				idx, n := binary.Uvarint(data[pos:])
				if n <= 0 || idx == 0 || int(idx-1) >= len(syms) {
					t.Fatalf("invalid .llvm_addrsig index %d", idx)
				}
				pos += n
				names = append(names, syms[idx-1].Name)
			}
			return names
		}

		funcs := []*FuncRecord{
			{
				GoName: "main.lined", OrigSym: "main.lined",
				Addr: 0, FnSize: 8, SymIdx: 1, FuncSecIdx: 1,
				Files: []string{"main.go"},
				Lines: []LineEntry{{PCOff: 0, FileIdx: 0, Line: 10}},
			},
			{
				GoName: "main.stub", OrigSym: "main.stub",
				Addr: 8, FnSize: 8, SymIdx: 2, FuncSecIdx: 2,
			},
		}

		// Case 1: creates .llvm_addrsig when absent; records lined func only.
		rawNoSig := buildSimpleELF64(t, []testELFSec{
			{name: ".text.lined", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, data: make([]byte, 8)},
			{name: ".text.stub", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, data: make([]byte, 8)},
			{name: ".symtab", typ: elf.SHT_SYMTAB, link: 4, info: 1, ent: 24, data: symtab.Bytes()},
			{name: ".strtab", typ: elf.SHT_STRTAB, data: strtab.Bytes()},
		})
		patchedNoSig, err := PatchELF(rawNoSig, funcs, true, true)
		if err != nil {
			t.Fatalf("PatchELF(no addrsig): %v", err)
		}
		if got := readAddrSigNames(t, patchedNoSig); len(got) != 1 || got[0] != "main.lined" {
			t.Fatalf("created .llvm_addrsig = %v, want [main.lined]", got)
		}

		// Case 2: appends into existing .llvm_addrsig without duplicating entries.
		existingSig := binary.AppendUvarint(nil, 2)
		rawWithSig := buildSimpleELF64(t, []testELFSec{
			{name: ".text.lined", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, data: make([]byte, 8)},
			{name: ".text.stub", typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, data: make([]byte, 8)},
			{name: ".symtab", typ: elf.SHT_SYMTAB, link: 4, info: 1, ent: 24, data: symtab.Bytes()},
			{name: ".strtab", typ: elf.SHT_STRTAB, data: strtab.Bytes()},
			{name: ".llvm_addrsig", typ: elfSHTLLVMAddrSig, flags: elfSHFExclude, link: 3, data: existingSig},
		})
		patchedWithSig, err := PatchELF(rawWithSig, funcs, true, true)
		if err != nil {
			t.Fatalf("PatchELF(existing addrsig): %v", err)
		}
		if got := readAddrSigNames(t, patchedWithSig); len(got) != 2 || got[0] != "main.stub" || got[1] != "main.lined" {
			t.Fatalf("appended .llvm_addrsig = %v, want [main.stub main.lined]", got)
		}
	})
}

type testELFSec struct {
	name  string
	typ   elf.SectionType
	flags elf.SectionFlag
	link  uint32
	info  uint32
	ent   uint64
	data  []byte
}

func buildSimpleELF64(t *testing.T, secsIn []testELFSec) []byte {
	t.Helper()
	le := binary.LittleEndian
	secs := append([]testELFSec{{typ: elf.SHT_NULL}}, secsIn...)
	shstrIdx := uint16(len(secs))
	secs = append(secs, testELFSec{name: ".shstrtab", typ: elf.SHT_STRTAB})

	var shstr bytes.Buffer
	shstr.WriteByte(0)
	nameOffs := make([]uint32, len(secs))
	for i := 1; i < len(secs); i++ {
		nameOffs[i] = uint32(shstr.Len())
		shstr.WriteString(secs[i].name)
		shstr.WriteByte(0)
	}
	secs[shstrIdx].data = shstr.Bytes()

	var out bytes.Buffer
	out.Write(make([]byte, 64))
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
		_ = binary.Write(&out, le, elf.Section64{
			Name: nameOffs[i], Type: uint32(s.typ), Flags: uint64(s.flags),
			Off: offs[i], Size: uint64(len(s.data)), Link: s.link, Info: s.info,
			Addralign: 1, Entsize: s.ent,
		})
	}
	raw := out.Bytes()
	var h elf.Header64
	copy(h.Ident[:], []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	h.Type, h.Machine, h.Version = uint16(elf.ET_REL), uint16(elf.EM_X86_64), uint32(elf.EV_CURRENT)
	h.Shoff, h.Ehsize, h.Shentsize, h.Shnum, h.Shstrndx = shOff, 64, 64, uint16(len(secs)), shstrIdx
	var hbuf bytes.Buffer
	_ = binary.Write(&hbuf, le, h)
	copy(raw[:64], hbuf.Bytes())
	return raw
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
		addStr(&strtab, "padding_symbol_name_that_exceeds_shstrtab_length_0123456789_abcdefghijklmnopqrstuvwxyz_0123456789")
	}

	var symtab bytes.Buffer
	writeSym := func(name string, info byte, shndx uint16, val, size uint64) {
		noff := addStr(&strtab, name)
		if is64 {
			_ = binary.Write(&symtab, le, elf.Sym64{Name: noff, Info: info, Shndx: shndx, Value: val, Size: size})
		} else {
			_ = binary.Write(&symtab, le, elf.Sym32{Name: noff, Info: info, Shndx: shndx, Value: uint32(val), Size: uint32(size)})
		}
	}
	writeSym("", 0, 0, 0, 0)
	writeSym("", elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), 1, 0, 0)
	writeSym("", elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), 4, 0, 0)
	writeSym(".Ldebug_lbl", elf.ST_INFO(elf.STB_LOCAL, elf.STT_NOTYPE), 4, 4, 0)
	if withShndx {
		writeSym("", elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), uint16(elf.SHN_XINDEX), 0, 0)
	} else {
		writeSym("", elf.ST_INFO(elf.STB_LOCAL, elf.STT_SECTION), 5, 0, 0)
	}
	writeSym(".Lkept_local", elf.ST_INFO(elf.STB_LOCAL, elf.STT_OBJECT), 1, 8, 4)
	writeSym("main.foo", elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC), 1, 0, 0x20)
	writeSym("ext_callee", elf.ST_INFO(elf.STB_GLOBAL, elf.STT_NOTYPE), 0, 0, 0)

	var textRel, dbgRel bytes.Buffer
	if is64 {
		_ = binary.Write(&textRel, le, elf.Rela64{Off: 4, Info: elf.R_INFO(7, uint32(elf.R_X86_64_PC32)), Addend: -4})
		_ = binary.Write(&textRel, le, elf.Rela64{Off: 12, Info: elf.R_INFO(5, uint32(elf.R_X86_64_PC32)), Addend: -4})
		_ = binary.Write(&dbgRel, le, elf.Rela64{Off: 0, Info: elf.R_INFO(2, uint32(elf.R_X86_64_64)), Addend: 0})
	} else {
		_ = binary.Write(&textRel, le, elf.Rel32{Off: 4, Info: elf.R_INFO32(7, uint32(elf.R_386_PC32))})
		_ = binary.Write(&textRel, le, elf.Rel32{Off: 12, Info: elf.R_INFO32(5, uint32(elf.R_386_PC32))})
		_ = binary.Write(&dbgRel, le, elf.Rel32{Off: 0, Info: elf.R_INFO32(2, uint32(elf.R_386_32))})
	}

	var grp bytes.Buffer
	_ = binary.Write(&grp, le, uint32(1))
	_ = binary.Write(&grp, le, uint32(1))

	relTyp, relEnt, relPfx, symEnt := elf.SHT_RELA, uint64(24), ".rela.", uint64(24)
	if !is64 {
		relTyp, relEnt, relPfx, symEnt = elf.SHT_REL, 8, ".rel.", 16
	}
	var addrsig []byte
	for _, idx := range []uint64{3, 5, 6, 7} {
		addrsig = binary.AppendUvarint(addrsig, idx)
	}
	secs := []testELFSec{
		{"", elf.SHT_NULL, 0, 0, 0, 0, nil},
		{".text.foo", elf.SHT_PROGBITS, elf.SHF_ALLOC | elf.SHF_EXECINSTR | elf.SHF_GROUP, 0, 0, 0, make([]byte, 0x20)},
		{relPfx + "text.foo", relTyp, elf.SHF_INFO_LINK, 7, 1, relEnt, textRel.Bytes()},
		{".group", elf.SHT_GROUP, 0, 7, 6, 4, grp.Bytes()},
		{".debug_info", elf.SHT_PROGBITS, 0, 0, 0, 0, []byte{1, 2, 3, 4, 5, 6, 7, 8}},
		{".debug_line", elf.SHT_PROGBITS, 0, 0, 0, 0, []byte{1, 2, 3, 4}},
		{relPfx + "debug_info", relTyp, elf.SHF_INFO_LINK, 7, 4, relEnt, dbgRel.Bytes()},
		{".symtab", elf.SHT_SYMTAB, 0, 8, 6, symEnt, symtab.Bytes()},
		{".strtab", elf.SHT_STRTAB, 0, 0, 0, 0, strtab.Bytes()},
		{".shstrtab", elf.SHT_STRTAB, 0, 0, 0, 0, nil},
		{".llvm_addrsig", elfSHTLLVMAddrSig, elf.SectionFlag(0x80000000), 7, 0, 0, addrsig},
	}
	if withShndx {
		var shndx bytes.Buffer
		for _, v := range []uint32{0, 1, 4, 4, 5, 1, 1, 0} {
			_ = binary.Write(&shndx, le, v)
		}
		secs = append(secs, testELFSec{".symtab_shndx", elf.SHT_SYMTAB_SHNDX, 0, 7, 0, 4, shndx.Bytes()})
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

	ehdrSz, shEntSz := 52, uint16(40)
	if is64 {
		ehdrSz, shEntSz = 64, 64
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
