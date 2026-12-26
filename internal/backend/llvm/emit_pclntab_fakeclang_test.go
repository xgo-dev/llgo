package llvm

import (
	"bytes"
	"debug/elf"
	"debug/pe"
	"encoding/binary"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

// TestPatchELF32AndRelocTypeHelpersNoClang exercises 32-bit ELF (EM_386, SHT_REL)
// binary patching and architecture relocation tables without external clang.
func TestPatchELF32AndRelocTypeHelpersNoClang(t *testing.T) {
	le := binary.LittleEndian
	var shstr, strtab bytes.Buffer
	shstr.WriteByte(0)
	strtab.WriteByte(0)
	addStr := func(buf *bytes.Buffer, s string) uint32 {
		off := uint32(buf.Len())
		buf.WriteString(s)
		buf.WriteByte(0)
		return off
	}

	var symtab bytes.Buffer
	_ = binary.Write(&symtab, le, elf.Sym32{})
	_ = binary.Write(&symtab, le, elf.Sym32{
		Name:  addStr(&strtab, "example.com/objtest.Caller"),
		Info:  elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC),
		Shndx: 1,
		Value: 0,
		Size:  0x20,
	})
	var textRel bytes.Buffer
	_ = binary.Write(&textRel, le, elf.Rel32{
		Off:  0x04,
		Info: elf.R_INFO32(1, uint32(elf.R_386_32)),
	})

	type sec32 struct {
		name    string
		typ     elf.SectionType
		flags   elf.SectionFlag
		link    uint32
		info    uint32
		entsize uint32
		data    []byte
	}
	secs := []sec32{
		{"", elf.SHT_NULL, 0, 0, 0, 0, nil},
		{".text", elf.SHT_PROGBITS, elf.SHF_ALLOC | elf.SHF_EXECINSTR, 0, 0, 0, make([]byte, 0x20)},
		{".rel.text", elf.SHT_REL, elf.SHF_INFO_LINK, 5, 1, 8, textRel.Bytes()},
		{".debug_info", elf.SHT_PROGBITS, 0, 0, 0, 0, []byte{1, 2, 3, 4}},
		{".rel.debug_info", elf.SHT_REL, 0, 5, 3, 8, textRel.Bytes()},
		{".symtab", elf.SHT_SYMTAB, 0, 6, 1, 16, symtab.Bytes()},
		{".strtab", elf.SHT_STRTAB, 0, 0, 0, 0, strtab.Bytes()},
		{".shstrtab", elf.SHT_STRTAB, 0, 0, 0, 0, nil},
	}
	nameOffs := make([]uint32, len(secs))
	for i := 1; i < len(secs); i++ {
		nameOffs[i] = addStr(&shstr, secs[i].name)
	}
	secs[7].data = shstr.Bytes()

	var out bytes.Buffer
	out.Write(make([]byte, 52))
	secOffs := make([]uint32, len(secs))
	for i := 1; i < len(secs); i++ {
		padBuf(&out, 4)
		secOffs[i] = uint32(out.Len())
		out.Write(secs[i].data)
	}
	padBuf(&out, 4)
	shOff := uint32(out.Len())
	for i, s := range secs {
		_ = binary.Write(&out, le, elf.Section32{
			Name:      nameOffs[i],
			Type:      uint32(s.typ),
			Flags:     uint32(s.flags),
			Off:       secOffs[i],
			Size:      uint32(len(s.data)),
			Link:      s.link,
			Info:      s.info,
			Addralign: 4,
			Entsize:   s.entsize,
		})
	}
	raw := out.Bytes()
	var hdr elf.Header32
	copy(hdr.Ident[:], []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS32), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	hdr.Type = uint16(elf.ET_REL)
	hdr.Machine = uint16(elf.EM_386)
	hdr.Version = uint32(elf.EV_CURRENT)
	hdr.Shoff = shOff
	hdr.Ehsize = 52
	hdr.Shentsize = 40
	hdr.Shnum = uint16(len(secs))
	hdr.Shstrndx = 7
	var hbuf bytes.Buffer
	_ = binary.Write(&hbuf, le, hdr)
	copy(raw[:52], hbuf.Bytes())

	spec386, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatal(err)
	}
	rt386, _ := resolveTarget(spec386, 4)
	patched, err := patchObjectWithPCLN(raw, rt386, buildSynthObjTestCGU(spec386), true)
	if err != nil {
		t.Fatalf("patchObjectWithPCLN(elf32): %v", err)
	}
	ef, err := elf.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("elf.NewFile(patched elf32): %v", err)
	}
	defer ef.Close()
	if s := ef.Section("llgo_pcln"); s == nil || s.Size != 16 {
		t.Fatalf("elf32 llgo_pcln = %+v, want 16 bytes", s)
	}
	if ef.Section(".debug_info") != nil {
		t.Fatal("elf32 stripDWARF=true retained .debug_info")
	}

	// Cover architecture relocation tables directly.
	for _, tc := range []struct {
		m    elf.Machine
		is64 bool
		ok   bool
	}{
		{elf.EM_X86_64, true, true},
		{elf.EM_AARCH64, true, true},
		{elf.EM_386, false, true},
		{elf.EM_ARM, false, true},
		{elf.EM_RISCV, true, true},
		{elf.EM_RISCV, false, true},
		{elf.EM_NONE, true, false},
	} {
		if _, _, got := elfAbsPtrRelocType(tc.m, tc.is64); got != tc.ok {
			t.Fatalf("elfAbsPtrRelocType(%v, %v) ok=%v, want %v", tc.m, tc.is64, got, tc.ok)
		}
	}
	for _, tc := range []struct {
		m  uint16
		ok bool
	}{
		{pe.IMAGE_FILE_MACHINE_AMD64, true},
		{pe.IMAGE_FILE_MACHINE_ARM64, true},
		{pe.IMAGE_FILE_MACHINE_I386, true},
		{0, false},
	} {
		if _, _, got := coffAbsPtrReloc(tc.m); got != tc.ok {
			t.Fatalf("coffAbsPtrReloc(%#x) ok=%v, want %v", tc.m, got, tc.ok)
		}
	}
}
