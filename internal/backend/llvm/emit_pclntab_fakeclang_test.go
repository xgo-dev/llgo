package llvm

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func assertExtractedSynthPCLN(t *testing.T, format string, funcs []*pclnFuncRecord) {
	t.Helper()
	if len(funcs) != 2 {
		t.Fatalf("%s: extracted %d funcs, want 2", format, len(funcs))
	}
	var caller, boxRun *pclnFuncRecord
	for _, f := range funcs {
		switch f.goName {
		case "example.com/objtest.Caller":
			caller = f
		case "example.com/objtest.(*Box).Run":
			boxRun = f
		}
	}
	if caller == nil || boxRun == nil {
		t.Fatalf("%s: missing expected funcs: %+v", format, funcs)
	}
	if len(caller.lines) < 2 {
		t.Fatalf("%s: Caller lines = %+v, want >= 2", format, caller.lines)
	}
	if len(caller.inlRanges) != 3 {
		t.Fatalf("%s: Caller inlRanges = %+v, want 3 (mid, leaf, direct)", format, caller.inlRanges)
	}
	var sawNested bool
	for _, r := range caller.inlRanges {
		if r.parentIdx >= 0 {
			sawNested = true
		}
	}
	if !sawNested {
		t.Fatalf("%s: expected nested inline range with parentIdx >= 0: %+v", format, caller.inlRanges)
	}
	if len(boxRun.lines) != 1 || boxRun.lines[0].line != 80 {
		t.Fatalf("%s: Box.Run lines = %+v, want line 80", format, boxRun.lines)
	}
	if format == "elf" && boxRun.elfGroup == "" {
		t.Fatalf("elf: expected COMDAT elfGroup on Box.Run")
	}
	if strings.HasPrefix(format, "coff") && !boxRun.isCOMDAT {
		t.Fatalf("%s: expected isCOMDAT=true on Box.Run", format)
	}
}

func assertPatchedMachO(t *testing.T, patched []byte, stripDWARF bool) {
	t.Helper()
	mf, err := macho.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("macho.NewFile(patched strip=%v): %v", stripDWARF, err)
	}
	defer mf.Close()
	if sec := mf.Section("__llgo_pcln"); sec == nil || sec.Size != 48 || sec.Nreloc != 4 {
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
		if s.Name == "llgo_pcln" && s.Size == 24 {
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
	machoRT, _ := resolveTarget(machoSpec, 8)
	machoPath := filepath.Join(tmp, "synth.macho.o")
	writeSyntheticMachO(t, machoPath)
	machoCGU := buildSynthObjTestCGU(machoSpec)
	funcs, err := extractPCLNFromObject(machoPath, machoRT, machoCGU)
	if err != nil {
		t.Fatalf("extractPCLNFromObject(macho): %v", err)
	}
	assertExtractedSynthPCLN(t, "macho", funcs)
	machoRaw, _ := os.ReadFile(machoPath)
	for _, strip := range []bool{true, false} {
		patched, perr := patchObjectWithPCLN(machoRaw, machoRT, machoCGU, strip)
		if perr != nil {
			t.Fatalf("patchObjectWithPCLN(macho strip=%v): %v", strip, perr)
		}
		assertPatchedMachO(t, patched, strip)
	}

	// 2. ELF64 extract + patch (with SHT_GROUP COMDAT + .rela.debug_*).
	elfSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve linux/amd64: %v", err)
	}
	elfRT, _ := resolveTarget(elfSpec, 8)
	elfPath := filepath.Join(tmp, "synth.elf.o")
	writeSyntheticELF64(t, elfPath)
	elfCGU := buildSynthObjTestCGU(elfSpec)
	funcs, err = extractPCLNFromObject(elfPath, elfRT, elfCGU)
	if err != nil {
		t.Fatalf("extractPCLNFromObject(elf): %v", err)
	}
	assertExtractedSynthPCLN(t, "elf", funcs)
	elfRaw, _ := os.ReadFile(elfPath)
	for _, strip := range []bool{true, false} {
		patched, perr := patchObjectWithPCLN(elfRaw, elfRT, elfCGU, strip)
		if perr != nil {
			t.Fatalf("patchObjectWithPCLN(elf strip=%v): %v", strip, perr)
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
		winRT, _ := resolveTarget(winSpec, 8)
		coffPath := filepath.Join(tmp, "synth.coff."+tc.goarch+".o")
		writeSyntheticCOFF(t, coffPath, tc.machine)
		winCGU := buildSynthObjTestCGU(winSpec)
		funcs, err = extractPCLNFromObject(coffPath, winRT, winCGU)
		if err != nil {
			t.Fatalf("extractPCLNFromObject(coff/%s): %v", tc.goarch, err)
		}
		assertExtractedSynthPCLN(t, "coff_"+tc.goarch, funcs)
		coffRaw, _ := os.ReadFile(coffPath)
		for _, strip := range []bool{true, false} {
			patched, perr := patchObjectWithPCLN(coffRaw, winRT, winCGU, strip)
			if perr != nil {
				t.Fatalf("patchObjectWithPCLN(coff/%s strip=%v): %v", tc.goarch, strip, perr)
			}
			assertPatchedCOFF(t, "coff_"+tc.goarch, patched, strip)
		}
	}

	// Error / empty branches.
	emptyCGU := lir.NewCGU("empty", 8)
	if recs, err := extractPCLNFromObject(elfPath, elfRT, emptyCGU); err != nil || len(recs) != 0 {
		t.Fatalf("empty CGU = (%v, %v), want nil", recs, err)
	}
	if _, err := extractPCLNFromObject(filepath.Join(tmp, "missing.o"), elfRT, elfCGU); err == nil {
		t.Fatal("expected error for missing object file")
	}
	if _, err := extractPCLNMachOBytes([]byte("bad"), map[string]cguFuncMeta{"a": {}}); err == nil {
		t.Fatal("expected error for invalid Mach-O bytes")
	}
	if _, err := extractPCLNELFBytes([]byte("bad"), map[string]cguFuncMeta{"a": {}}); err == nil {
		t.Fatal("expected error for invalid ELF bytes")
	}
	if _, err := extractPCLNCOFFBytes([]byte("bad"), map[string]cguFuncMeta{"a": {}}); err == nil {
		t.Fatal("expected error for invalid COFF bytes")
	}
	if _, err := patchMachO64PCLN([]byte("bad"), nil, true); err == nil {
		t.Fatal("expected error for truncated Mach-O patch")
	}
	if _, err := patchELFPCLN([]byte("bad"), nil, true, true); err == nil {
		t.Fatal("expected error for invalid ELF patch")
	}
	if _, err := patchCOFFPCLN([]byte("bad"), nil, true); err == nil {
		t.Fatal("expected error for truncated COFF patch")
	}
}

// TestCompileObjectWithPCLNFakeClang exercises CompileCGU -> single-pass
// compileWithClang (direct -cc1 fast path & driver) -> patchObjectWithPCLN on
// Unix without requiring a real host clang.
func TestCompileObjectWithPCLNFakeClang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake clang helper requires unix")
	}
	tmp := t.TempDir()
	elfPath := filepath.Join(tmp, "fixture.elf.o")
	writeSyntheticELF64(t, elfPath)
	cc1Marker := filepath.Join(tmp, "cc1_used")

	fakeClang := filepath.Join(tmp, "fake-clang")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "clang version 22.1.0"
  exit 0
fi
if [ "$1" = "-###" ]; then
  printf '"%%s" "-cc1" "-emit-obj" "-o" "__LLGO_CC1_OUT_SENTINEL__" "-x" "ir" "-"\n' %q >&2
  exit 0
fi
if [ -n "$LLGO_FAKE_FAIL" ]; then
  echo "simulated clang error" >&2
  exit 1
fi
mode=""
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -cc1) : > %q; shift ;;
    -emit-llvm) mode="bc"; shift ;;
    -o) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
if [ "$mode" = "bc" ]; then
  printf "FAKEBC" > "$out"
  exit 0
fi
cp %q "$out"
`, fakeClang, cc1Marker, elfPath)
	if err := os.WriteFile(fakeClang, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-clang: %v", err)
	}

	t.Setenv("LLGO_CACHE", t.TempDir())
	be, err := New(Config{ClangPath: fakeClang})
	if err != nil {
		t.Fatalf("New(fakeClang): %v", err)
	}
	defer be.Close()

	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve linux/amd64: %v", err)
	}
	cgu := buildSynthObjTestCGU(linuxSpec)
	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo NewGen",
		UnitName:     cgu.ID,
		Triple:       linuxSpec.Triple,
		GOOS:         linuxSpec.GOOS,
		GOARCH:       linuxSpec.GOARCH,
		AddrSize:     linuxSpec.PtrSize(),
		DWARFVersion: 4,
		Files:        []string{"/tmp/test_obj.go"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "example.com/objtest.Caller", Name: "example.com/objtest.Caller", IsDefined: true, Line: 10},
		},
	}

	// 1. PCLN without -g (driver path + background -cc1 probe + EmitBitcode).
	outNoG, err := be.CompileCGU(cgu, backend.Options{
		Target:      linuxSpec,
		OptLevel:    backend.OptO2,
		EmitObject:  true,
		EmitBitcode: true,
		DebugInfo:   false,
	})
	if err != nil {
		t.Fatalf("CompileCGU(no -g): %v", err)
	}
	assertPatchedELF(t, outNoG.Object, true)
	if string(outNoG.Bitcode) != "FAKEBC" {
		t.Fatalf("bitcode = %q, want FAKEBC", string(outNoG.Bitcode))
	}

	// 2. Second call after background probe hits direct -cc1 fast path!
	be.probeWG.Wait()
	outCC1, err := be.CompileCGU(cgu, backend.Options{
		Target:     linuxSpec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
		DebugInfo:  false,
	})
	if err != nil {
		t.Fatalf("CompileCGU(cc1 fast path): %v", err)
	}
	assertPatchedELF(t, outCC1.Object, true)
	if _, err := os.Stat(cc1Marker); err != nil {
		t.Fatalf("expected direct -cc1 fast path to execute: %v", err)
	}

	// 3. PCLN with -g: preserves .debug_* sections alongside llgo_pcln.
	outWithG, err := be.CompileCGU(cgu, backend.Options{
		Target:     linuxSpec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
		DebugInfo:  true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(with -g): %v", err)
	}
	assertPatchedELF(t, outWithG.Object, false)

	// 4. Error propagation when clang fails inside compileObjectWithPCLN.
	t.Setenv("LLGO_FAKE_FAIL", "1")
	if _, err := be.CompileCGU(cgu, backend.Options{
		Target:     linuxSpec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	}); err == nil || !strings.Contains(err.Error(), "simulated clang error") {
		t.Fatalf("expected simulated clang error, got %v", err)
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
