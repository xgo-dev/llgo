package objpcln

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func assertExtractedSynthPCLN(t *testing.T, format string, funcs []*FuncRecord) {
	t.Helper()
	if len(funcs) != 2 {
		t.Fatalf("%s: extracted %d funcs, want 2", format, len(funcs))
	}
	var caller, boxRun *FuncRecord
	for _, f := range funcs {
		switch f.GoName {
		case "example.com/objtest.Caller":
			caller = f
		case "example.com/objtest.(*Box).Run":
			boxRun = f
		}
	}
	if caller == nil || boxRun == nil {
		t.Fatalf("%s: missing expected funcs: %+v", format, funcs)
	}
	if len(caller.Lines) < 2 {
		t.Fatalf("%s: Caller lines = %+v, want >= 2", format, caller.Lines)
	}
	if len(caller.InlRanges) != 3 {
		t.Fatalf("%s: Caller inlRanges = %+v, want 3 (mid, leaf, direct)", format, caller.InlRanges)
	}
	var sawNested bool
	for _, r := range caller.InlRanges {
		if r.ParentIdx >= 0 {
			sawNested = true
		}
	}
	if !sawNested {
		t.Fatalf("%s: expected nested inline range with ParentIdx >= 0: %+v", format, caller.InlRanges)
	}
	if len(boxRun.Lines) != 1 || boxRun.Lines[0].Line != 80 {
		t.Fatalf("%s: Box.Run lines = %+v, want line 80", format, boxRun.Lines)
	}
	if format == "elf" && boxRun.ELFGroup == "" {
		t.Fatalf("elf: expected COMDAT ELFGroup on Box.Run")
	}
	if strings.HasPrefix(format, "coff") && !boxRun.IsCOMDAT {
		t.Fatalf("%s: expected IsCOMDAT=true on Box.Run", format)
	}
}

func assertMachOSegmentInvariants(t *testing.T, raw []byte) *macho.File {
	t.Helper()
	mf, err := macho.NewFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("macho.NewFile: %v", err)
	}
	var seg *macho.Segment
	for _, load := range mf.Loads {
		if s, ok := load.(*macho.Segment); ok {
			seg = s
			break
		}
	}
	if seg == nil {
		mf.Close()
		t.Fatal("Mach-O missing LC_SEGMENT_64")
	}
	if seg.Filesz > seg.Memsz {
		mf.Close()
		t.Fatalf("LC_SEGMENT_64 filesize (%#x) > vmsize (%#x)", seg.Filesz, seg.Memsz)
	}
	fileLen := uint64(len(raw))
	if seg.Offset+seg.Filesz > fileLen {
		mf.Close()
		t.Fatalf("LC_SEGMENT_64 file range [%#x,%#x) exceeds file size %#x", seg.Offset, seg.Offset+seg.Filesz, fileLen)
	}
	type span struct {
		start, end uint64
		name       string
	}
	var fileSpans []span
	segEnd := seg.Offset + seg.Filesz
	for _, sec := range mf.Sections {
		if sec.Addr < seg.Addr || sec.Addr+sec.Size > seg.Addr+seg.Memsz {
			mf.Close()
			t.Fatalf("section %s,%s VM range [%#x,%#x) outside segment [%#x,%#x)",
				sec.Seg, sec.Name, sec.Addr, sec.Addr+sec.Size, seg.Addr, seg.Addr+seg.Memsz)
		}
		if isMachOZerofill(sec.Flags) {
			if sec.Offset != 0 {
				mf.Close()
				t.Fatalf("zerofill section %s,%s has non-zero file offset %#x", sec.Seg, sec.Name, sec.Offset)
			}
		} else {
			off := uint64(sec.Offset)
			if off < seg.Offset || off+sec.Size > segEnd {
				mf.Close()
				t.Fatalf("section %s,%s file range [%#x,%#x) outside segment [%#x,%#x)",
					sec.Seg, sec.Name, off, off+sec.Size, seg.Offset, segEnd)
			}
			if sec.Size > 0 {
				fileSpans = append(fileSpans, span{off, off + sec.Size, sec.Seg + "," + sec.Name})
			}
		}
		if sec.Nreloc > 0 {
			rStart := uint64(sec.Reloff)
			rEnd := rStart + uint64(sec.Nreloc)*8
			if rEnd > fileLen || (rStart < segEnd && rEnd > seg.Offset) {
				mf.Close()
				t.Fatalf("section %s,%s relocs [%#x,%#x) invalid vs segment [%#x,%#x) / file %#x",
					sec.Seg, sec.Name, rStart, rEnd, seg.Offset, segEnd, fileLen)
			}
		}
	}
	for i := range fileSpans {
		for j := i + 1; j < len(fileSpans); j++ {
			a, b := fileSpans[i], fileSpans[j]
			if a.start < b.end && b.start < a.end {
				mf.Close()
				t.Fatalf("overlapping section file spans: %s [%#x,%#x) vs %s [%#x,%#x)",
					a.name, a.start, a.end, b.name, b.start, b.end)
			}
		}
	}
	return mf
}

func assertPatchedMachO(t *testing.T, patched []byte, stripDWARF bool) {
	t.Helper()
	mf := assertMachOSegmentInvariants(t, patched)
	defer mf.Close()
	if sec := mf.Section("__llgo_pcln"); sec == nil || sec.Seg != "__TEXT" || sec.Size != 2*EmbeddedEntrySize || sec.Nreloc != 8 || sec.Align != 2 {
		t.Fatalf("patched Mach-O __llgo_pcln unexpected: %+v", sec)
	}
	if sec := mf.Section("__llgo_pcln_data"); sec == nil || sec.Size == 0 {
		t.Fatalf("patched Mach-O missing __llgo_pcln_data: %+v", sec)
	}
	hasDwarf := mf.Section("__debug_info") != nil
	if stripDWARF && hasDwarf {
		t.Fatal("patched Mach-O stripDWARF=true retained __debug_info")
	}
	if !stripDWARF && !hasDwarf {
		t.Fatal("patched Mach-O stripDWARF=false dropped __debug_info")
	}
	if mf.Flags&machoFlagSubsectionsViaSyms == 0 {
		t.Fatal("patched Mach-O missing MH_SUBSECTIONS_VIA_SYMBOLS")
	}
	// Verify ARM64_RELOC_ADDEND (type=10, value=0x28) was NOT remapped as a section index.
	textSec := mf.Section("__text")
	if textSec == nil || len(textSec.Relocs) != 3 {
		t.Fatalf("patched Mach-O __text relocs = %+v, want 3", textSec)
	}
	if textSec.Relocs[2].Type != machoARM64RelocAddend || textSec.Relocs[2].Value != 0x28 {
		t.Fatalf("ARM64_RELOC_ADDEND corrupted: %+v", textSec.Relocs[2])
	}
}

func assertPatchedELF(t *testing.T, patched []byte, stripDWARF bool) {
	t.Helper()
	ef, err := elf.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("elf.NewFile(patched strip=%v): %v", stripDWARF, err)
	}
	defer ef.Close()
	pclnCount := 0
	hasDwarf := false
	for _, s := range ef.Sections {
		if s.Name == "llgo_pcln" && s.Size == EmbeddedEntrySize && s.Flags&elf.SHF_WRITE == 0 {
			pclnCount++
		}
		if strings.HasPrefix(s.Name, ".debug_") {
			hasDwarf = true
		}
	}
	if pclnCount != 2 {
		t.Fatalf("patched ELF llgo_pcln section count = %d, want 2", pclnCount)
	}
	if stripDWARF && hasDwarf {
		t.Fatal("patched ELF stripDWARF=true retained .debug_*")
	}
	if !stripDWARF && !hasDwarf {
		t.Fatal("patched ELF stripDWARF=false dropped .debug_*")
	}
}

func assertPatchedCOFF(t *testing.T, format string, patched []byte, stripDWARF bool) {
	t.Helper()
	pf, err := pe.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("pe.NewFile(%s strip=%v): %v", format, stripDWARF, err)
	}
	defer pf.Close()
	pclnCount := 0
	hasDwarf := false
	for _, s := range pf.Sections {
		if s.Name == ".llgo_pcln$m" && s.Size > 0 {
			pclnCount++
		}
		if strings.HasPrefix(s.Name, ".debug_") {
			hasDwarf = true
		}
	}
	if pclnCount != 2 {
		t.Fatalf("patched %s .llgo_pcln$m count = %d, want 2 (1 plain + 1 associative COMDAT)", format, pclnCount)
	}
	if stripDWARF && hasDwarf {
		t.Fatalf("patched %s stripDWARF=true retained .debug_*", format)
	}
	if !stripDWARF && !hasDwarf {
		t.Fatalf("patched %s stripDWARF=false dropped .debug_*", format)
	}
}

// TestExtractAndPatchPCLNSyntheticObjectsNoClang exercises Mach-O, ELF64 (with
// COMDAT and RELA), COFF AMD64/ARM64 (with COMDAT and relocs), DWARF inline
// extraction, and pure-Go binary object patching with zero external clang.
func TestExtractAndPatchPCLNSyntheticObjectsNoClang(t *testing.T) {
	tmp := t.TempDir()

	// 1. Mach-O extract + patch (both stripDWARF=true and false).
	machoSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("resolve darwin/arm64: %v", err)
	}
	machoFmt, machoPtr := FormatFromTarget(machoSpec, 8)
	machoPath := filepath.Join(tmp, "synth.macho.o")
	writeSyntheticMachO(t, machoPath)
	machoCGU := buildSynthObjTestCGU(machoSpec)
	funcs, err := ExtractFromObject(machoPath, machoFmt, machoPtr, machoCGU)
	if err != nil {
		t.Fatalf("ExtractFromObject(macho): %v", err)
	}
	assertExtractedSynthPCLN(t, "macho", funcs)
	machoRaw, _ := os.ReadFile(machoPath)
	for _, strip := range []bool{true, false} {
		patched, perr := PatchObject(machoRaw, machoFmt, machoPtr, machoCGU, strip)
		if perr != nil {
			t.Fatalf("PatchObject(macho strip=%v): %v", strip, perr)
		}
		assertPatchedMachO(t, patched, strip)
	}

	// 2. ELF64 extract + patch (with SHT_GROUP COMDAT + .rela.debug_*).
	elfSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve linux/amd64: %v", err)
	}
	elfFmt, elfPtr := FormatFromTarget(elfSpec, 8)
	elfPath := filepath.Join(tmp, "synth.elf.o")
	writeSyntheticELF64(t, elfPath)
	elfCGU := buildSynthObjTestCGU(elfSpec)
	funcs, err = ExtractFromObject(elfPath, elfFmt, elfPtr, elfCGU)
	if err != nil {
		t.Fatalf("ExtractFromObject(elf): %v", err)
	}
	assertExtractedSynthPCLN(t, "elf", funcs)
	elfRaw, _ := os.ReadFile(elfPath)
	for _, strip := range []bool{true, false} {
		patched, perr := PatchObject(elfRaw, elfFmt, elfPtr, elfCGU, strip)
		if perr != nil {
			t.Fatalf("PatchObject(elf strip=%v): %v", strip, perr)
		}
		assertPatchedELF(t, patched, strip)
	}

	// 3. COFF AMD64 & ARM64 extract + patch (with IMAGE_SCN_LNK_COMDAT + relocs).
	for _, tc := range []struct {
		goarch  string
		machine uint16
	}{
		{"amd64", pe.IMAGE_FILE_MACHINE_AMD64},
		{"arm64", pe.IMAGE_FILE_MACHINE_ARM64},
	} {
		winSpec, err := target.Resolve("windows", tc.goarch, "")
		if err != nil {
			t.Fatalf("resolve windows/%s: %v", tc.goarch, err)
		}
		winFmt, winPtr := FormatFromTarget(winSpec, 8)
		coffPath := filepath.Join(tmp, "synth.coff."+tc.goarch+".o")
		writeSyntheticCOFF(t, coffPath, tc.machine)
		winCGU := buildSynthObjTestCGU(winSpec)
		funcs, err = ExtractFromObject(coffPath, winFmt, winPtr, winCGU)
		if err != nil {
			t.Fatalf("ExtractFromObject(coff/%s): %v", tc.goarch, err)
		}
		assertExtractedSynthPCLN(t, "coff_"+tc.goarch, funcs)
		coffRaw, _ := os.ReadFile(coffPath)
		for _, strip := range []bool{true, false} {
			patched, perr := PatchObject(coffRaw, winFmt, winPtr, winCGU, strip)
			if perr != nil {
				t.Fatalf("PatchObject(coff/%s strip=%v): %v", tc.goarch, strip, perr)
			}
			assertPatchedCOFF(t, "coff_"+tc.goarch, patched, strip)
		}
	}

	// Error / empty branches.
	emptyCGU := lir.NewCGU("empty", 8)
	if recs, err := ExtractFromObject(elfPath, elfFmt, elfPtr, emptyCGU); err != nil || len(recs) != 0 {
		t.Fatalf("empty CGU = (%v, %v), want nil", recs, err)
	}
	if _, err := ExtractFromObject(filepath.Join(tmp, "missing.o"), elfFmt, elfPtr, elfCGU); err == nil {
		t.Fatal("expected error for missing object file")
	}
	if _, err := extractMachOBytes([]byte("bad"), map[string]cguFuncMeta{"a": {}}); err == nil {
		t.Fatal("expected error for invalid Mach-O bytes")
	}
	if _, err := extractELFBytes([]byte("bad"), map[string]cguFuncMeta{"a": {}}); err == nil {
		t.Fatal("expected error for invalid ELF bytes")
	}
	if _, err := extractCOFFBytes([]byte("bad"), map[string]cguFuncMeta{"a": {}}); err == nil {
		t.Fatal("expected error for invalid COFF bytes")
	}
	if _, err := PatchMachO64([]byte("bad"), nil, true); err == nil {
		t.Fatal("expected error for truncated Mach-O patch")
	}
	if _, err := PatchELF([]byte("bad"), nil, true); err == nil {
		t.Fatal("expected error for invalid ELF patch")
	}
	if _, err := PatchCOFF([]byte("bad"), nil, true); err == nil {
		t.Fatal("expected error for truncated COFF patch")
	}
}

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
	elfFmt, elfPtr := FormatFromTarget(spec386, 4)
	patched, err := PatchObject(raw, elfFmt, elfPtr, buildSynthObjTestCGU(spec386), true)
	if err != nil {
		t.Fatalf("PatchObject(elf32): %v", err)
	}
	ef, err := elf.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("elf.NewFile(patched elf32): %v", err)
	}
	defer ef.Close()
	if s := ef.Section("llgo_pcln"); s == nil || s.Size != EmbeddedEntrySize || s.Flags&elf.SHF_WRITE != 0 {
		t.Fatalf("elf32 llgo_pcln = %+v, want %d read-only bytes", s, EmbeddedEntrySize)
	}
	if ef.Section(".debug_info") != nil {
		t.Fatal("elf32 stripDWARF=true retained .debug_info")
	}

	// Cover architecture relocation tables directly.
	for _, tc := range []struct {
		m  elf.Machine
		ok bool
	}{
		{elf.EM_X86_64, true},
		{elf.EM_AARCH64, true},
		{elf.EM_386, true},
		{elf.EM_ARM, true},
		{elf.EM_RISCV, true},
		{elf.EM_NONE, false},
	} {
		if _, _, got := elfPCRel32RelocType(tc.m); got != tc.ok {
			t.Fatalf("elfPCRel32RelocType(%v) ok=%v, want %v", tc.m, got, tc.ok)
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
		if _, got := coffPCRel32Reloc(tc.m); got != tc.ok {
			t.Fatalf("coffPCRel32Reloc(%#x) ok=%v, want %v", tc.m, got, tc.ok)
		}
	}
}

// TestPatchMachO64SegmentFileSizeWithinVMSize verifies that PatchMachO64
// preserves LC_SEGMENT_64 invariants (filesize <= vmsize, section file/VM
// containment, non-overlapping spans, and zeroed empty linkedit dataoff)
// across high-alignment sections where load commands end on an unaligned
// file offset, out-of-order section addresses, and DWARF stripping.
func TestPatchMachO64SegmentFileSizeWithinVMSize(t *testing.T) {
	le := binary.LittleEndian

	type secDef struct {
		name, seg string
		addr      uint64
		align     uint32
		flags     uint32
		data      []byte
	}

	buildMachO := func(secs []secDef, emptyDiceOff uint32) []byte {
		const (
			hdrSize   = 32
			diceCmdSz = 16
			symCmdSz  = 24
		)
		segCmdSz := uint32(72 + len(secs)*80)
		cmdTotal := segCmdSz + diceCmdSz + symCmdSz
		dataStart := hdrSize + int(cmdTotal)

		var dataBuf bytes.Buffer
		secOff := make([]uint32, len(secs))
		maxVM := uint64(0)
		for i, s := range secs {
			if end := s.addr + uint64(len(s.data)); end > maxVM {
				maxVM = end
			}
			if isMachOZerofill(s.flags) {
				continue
			}
			align := 1 << min(s.align, 12)
			if rem := dataBuf.Len() % align; rem != 0 {
				dataBuf.Write(make([]byte, align-rem))
			}
			secOff[i] = uint32(dataStart + dataBuf.Len())
			dataBuf.Write(s.data)
		}
		segFilesz := uint64(dataBuf.Len())
		if segFilesz > maxVM {
			maxVM = segFilesz
		}
		symOff := uint32(dataStart + dataBuf.Len())

		var strtab bytes.Buffer
		strtab.WriteByte(0)
		symNameOff := uint32(strtab.Len())
		strtab.WriteString("_main.work\x00")
		sym := macho.Nlist64{Name: symNameOff, Type: 0x0f, Sect: 1, Value: secs[0].addr}
		strOff := symOff + 16

		var out bytes.Buffer
		_ = binary.Write(&out, le, macho.Magic64)
		_ = binary.Write(&out, le, uint32(macho.CpuArm64))
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, uint32(macho.TypeObj))
		_ = binary.Write(&out, le, uint32(3))
		_ = binary.Write(&out, le, cmdTotal)
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, uint32(0))

		_ = binary.Write(&out, le, uint32(macho.LoadCmdSegment64))
		_ = binary.Write(&out, le, segCmdSz)
		out.Write(make([]byte, 16))
		_ = binary.Write(&out, le, uint64(0))
		_ = binary.Write(&out, le, maxVM)
		_ = binary.Write(&out, le, uint64(dataStart))
		_ = binary.Write(&out, le, segFilesz)
		_ = binary.Write(&out, le, uint32(7))
		_ = binary.Write(&out, le, uint32(7))
		_ = binary.Write(&out, le, uint32(len(secs)))
		_ = binary.Write(&out, le, uint32(0))

		for i, s := range secs {
			var nb, sb [16]byte
			copy(nb[:], s.name)
			copy(sb[:], s.seg)
			out.Write(nb[:])
			out.Write(sb[:])
			_ = binary.Write(&out, le, s.addr)
			_ = binary.Write(&out, le, uint64(len(s.data)))
			_ = binary.Write(&out, le, secOff[i])
			_ = binary.Write(&out, le, s.align)
			_ = binary.Write(&out, le, uint32(0))
			_ = binary.Write(&out, le, uint32(0))
			_ = binary.Write(&out, le, s.flags)
			_ = binary.Write(&out, le, uint32(0))
			_ = binary.Write(&out, le, uint32(0))
			_ = binary.Write(&out, le, uint32(0))
		}

		// LC_DATA_IN_CODE with datasize=0 and potentially stale dataoff.
		_ = binary.Write(&out, le, uint32(machoCmdDataInCode))
		_ = binary.Write(&out, le, uint32(diceCmdSz))
		_ = binary.Write(&out, le, emptyDiceOff)
		_ = binary.Write(&out, le, uint32(0))

		// LC_SYMTAB
		_ = binary.Write(&out, le, uint32(macho.LoadCmdSymtab))
		_ = binary.Write(&out, le, uint32(symCmdSz))
		_ = binary.Write(&out, le, symOff)
		_ = binary.Write(&out, le, uint32(1))
		_ = binary.Write(&out, le, strOff)
		_ = binary.Write(&out, le, uint32(strtab.Len()))

		out.Write(dataBuf.Bytes())
		_ = binary.Write(&out, le, sym)
		out.Write(strtab.Bytes())
		return out.Bytes()
	}

	sampleFuncs := []*FuncRecord{{
		AsmSym:  "_main.work",
		OrigSym: "main.work",
		GoName:  "main.work",
		Addr:    0,
		FnSize:  0x40,
		SymIdx:  0,
	}}

	cases := []struct {
		name string
		secs []secDef
	}{
		{
			// Exact repro of the c-archive nm failure: __text has align=2^6 (64)
			// with no zerofill sections, and 32+cmdsz is not 64-byte aligned.
			name: "high_align_first_section",
			secs: []secDef{
				{"__text", "__TEXT", 0x00, 6, 0x80000400, make([]byte, 0x44)},
				{"__const", "__TEXT", 0x44, 0, 0, make([]byte, 0x12)},
				{"__debug_info", "__DWARF", 0x56, 0, 0x02000000, make([]byte, 0x33)},
			},
		},
		{
			// Later section has larger alignment than section 0.
			name: "higher_align_later_section",
			secs: []secDef{
				{"__text", "__TEXT", 0x00, 2, 0x80000400, make([]byte, 0x40)},
				{"__const", "__TEXT", 0x40, 6, 0, make([]byte, 0x10)},
				{"__data", "__DATA", 0x80, 7, 0, make([]byte, 0x20)},
				{"__debug_line", "__DWARF", 0xa0, 0, 0x02000000, make([]byte, 0x17)},
			},
		},
		{
			// Out-of-order section VM addresses where file padding exceeds orig nextVM.
			name: "out_of_order_vm_addrs",
			secs: []secDef{
				{"__text", "__TEXT", 0x40, 2, 0x80000400, make([]byte, 0x04)},
				{"__const", "__TEXT", 0x00, 6, 0, make([]byte, 0x40)},
				{"__debug_info", "__DWARF", 0x44, 0, 0x02000000, make([]byte, 0x80)},
			},
		},
	}

	for _, tc := range cases {
		raw := buildMachO(tc.secs, 0x7fffffff)
		for _, strip := range []bool{false, true} {
			for _, withFuncs := range []bool{true, false} {
				var funcs []*FuncRecord
				if withFuncs {
					funcs = sampleFuncs
				}
				patched, err := PatchMachO64(raw, funcs, strip)
				if err != nil {
					t.Fatalf("%s(strip=%v, funcs=%v): %v", tc.name, strip, withFuncs, err)
				}
				mf := assertMachOSegmentInvariants(t, patched)
				// Verify empty LC_DATA_IN_CODE dataoff was cleared to 0.
				off := 32
				ncmds := le.Uint32(patched[16:20])
				for range ncmds {
					cmd := le.Uint32(patched[off : off+4])
					cmdSz := le.Uint32(patched[off+4 : off+8])
					if cmd == machoCmdDataInCode {
						if gotOff := le.Uint32(patched[off+8 : off+12]); gotOff != 0 {
							mf.Close()
							t.Fatalf("%s: empty LC_DATA_IN_CODE retained stale dataoff=%#x", tc.name, gotOff)
						}
					}
					off += int(cmdSz)
				}
				mf.Close()
			}
		}
	}
}
