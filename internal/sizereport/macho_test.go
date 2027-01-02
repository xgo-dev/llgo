// Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
// Licensed under the Apache License, Version 2.0.

package sizereport

import (
	"debug/macho"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestMachOSectionKind(t *testing.T) {
	cases := []struct {
		name  string
		seg   string
		flags uint32
		want  sectionKind
	}{
		{"__text", "__TEXT", machoAttrPureInstructions | machoAttrSomeInstructions, sectionText},
		{"__auth_stubs", "__TEXT", machoAttrPureInstructions | machoAttrSomeInstructions | 0x8, sectionText},
		{"__cstring", "__TEXT", machoSecCStringLiterals, sectionROData},
		{"__unwind_info", "__TEXT", 0, sectionROData},
		{"__llgo_ro1", "__TEXT", 0, sectionROData},
		{"__const", "__TEXT", 0, sectionROData},
		{"__data", "__DATA", 0, sectionData},
		{"__bss", "__DATA", machoSecZerofill, sectionBSS},
		{"__thread_bss", "__DATA", machoSecThreadLocalZerofill, sectionBSS},
		{"__debug_info", "__DWARF", machoAttrDebug, sectionUnknown},
		{"__debug_str", "__TEXT", machoAttrDebug, sectionUnknown},
	}
	for _, tc := range cases {
		sec := &macho.Section{SectionHeader: macho.SectionHeader{Name: tc.name, Seg: tc.seg, Flags: tc.flags}}
		if got := machoSectionKind(sec); got != tc.want {
			t.Fatalf("machoSectionKind(%s,%s,%#x) = %v, want %v", tc.seg, tc.name, tc.flags, got, tc.want)
		}
	}
}

func TestLLGORO1AndConstDedupSymbolAttribution(t *testing.T) {
	if got := classifySection("__llgo_ro1", "__TEXT"); got != sectionROData {
		t.Fatalf("classifySection(__llgo_ro1, __TEXT) = %v, want %v", got, sectionROData)
	}
	if got := classifySectionCategory("__llgo_ro1", "__TEXT", sectionROData, false); got != CatROData {
		t.Fatalf("classifySectionCategory(__llgo_ro1, __TEXT) = %q, want %q", got, CatROData)
	}
	res := NewSymbolResolver([]Package{{Path: "example.com/app", Module: "example.com/app"}})
	for _, sym := range []string{
		"_$lc$1.0123456789abcdef01234567",
		"$lc$8.fedcba9876543210fedcba98",
		"_$lcp$1.0123456789abcdef01234567",
		"$lcp$1.fedcba9876543210fedcba98",
	} {
		if got := moduleNameFromSymbol(sym); got != "(rodata)" {
			t.Fatalf("moduleNameFromSymbol(%q) = %q, want (rodata)", sym, got)
		}
		if got := res.ResolvePackage(sym); got != "(rodata)" {
			t.Fatalf("ResolvePackage(%q) = %q, want (rodata)", sym, got)
		}
		if got := res.ResolveModule(sym); got != "(rodata)" {
			t.Fatalf("ResolveModule(%q) = %q, want (rodata)", sym, got)
		}
	}
}

func TestMachOSizeFinalArtifact(t *testing.T) {
	for _, withSymbols := range []bool{false, true} {
		name := "stripped"
		if withSymbols {
			name = "symbols"
		}
		t.Run(name, func(t *testing.T) {
			raw := machoSizeFixture(t, withSymbols)
			path := filepath.Join(t.TempDir(), "app.macho")
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			pkgs := []Package{
				{Path: "example.com/app/pkg", Module: "example.com/app"},
			}
			rep, err := Analyze(path, Options{Level: LevelModule, Packages: pkgs})
			if err != nil {
				t.Fatal(err)
			}
			// __text=32, __cstring=12, __data=8, __bss=16, __DWARF/__debug_info=64 (ignored)
			if rep.Format != "macho" || rep.FileSize != uint64(len(raw)) ||
				rep.Total.Code != 32 || rep.Total.ROData != 12 || rep.Total.Data != 8 || rep.Total.BSS != 16 ||
				rep.Total.Flash() != 52 || rep.Total.RAM() != 24 {
				t.Fatalf("unexpected Mach-O totals: %+v", rep)
			}
			if withSymbols {
				if mod := rep.Modules["example.com/app"]; mod == nil || mod.Code != 20 || mod.Data != 8 {
					t.Fatalf("module attribution = %+v", rep.Modules)
				}
				if mod := rep.Modules["runtime"]; mod == nil || mod.Code != 12 || mod.BSS != 16 {
					t.Fatalf("runtime attribution = %+v", rep.Modules)
				}
				pkgRep, err := Analyze(path, Options{Level: LevelPackage, Packages: pkgs})
				if err != nil {
					t.Fatal(err)
				}
				if mod := pkgRep.Modules["example.com/app/pkg"]; mod == nil || mod.Code != 20 {
					t.Fatalf("package attribution = %+v", pkgRep.Modules)
				}
				fullRep, err := Analyze(path, Options{Level: LevelFull, Packages: pkgs})
				if err != nil {
					t.Fatal(err)
				}
				// debug/macho strips the leading Mach-O underscore from symbol names.
				if mod := fullRep.Modules["example.com/app/pkg.Run"]; mod == nil || mod.Code != 20 {
					t.Fatalf("full attribution = %+v", fullRep.Modules)
				}
			} else if mod := rep.Modules["(unknown __text)"]; mod == nil || mod.Code != 32 {
				t.Fatalf("stripped Mach-O code attribution = %+v", rep.Modules)
			}
		})
	}
}

func TestMachOFatBinary(t *testing.T) {
	slice := machoSizeFixture(t, true)
	const sliceOff = 4096
	fat := make([]byte, sliceOff+len(slice))
	be := binary.BigEndian
	be.PutUint32(fat[0:4], macho.MagicFat)
	be.PutUint32(fat[4:8], 1) // nfat_arch
	be.PutUint32(fat[8:12], uint32(macho.CpuArm64))
	be.PutUint32(fat[12:16], 0)
	be.PutUint32(fat[16:20], sliceOff)
	be.PutUint32(fat[20:24], uint32(len(slice)))
	be.PutUint32(fat[24:28], 12) // align 2^12 = 4096
	copy(fat[sliceOff:], slice)

	path := filepath.Join(t.TempDir(), "universal.macho")
	if err := os.WriteFile(path, fat, 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := Analyze(path, Options{
		Level:    LevelModule,
		Packages: []Package{{Path: "example.com/app/pkg", Module: "example.com/app"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Format != "macho" || rep.Total.Code != 32 || rep.Total.ROData != 12 || rep.Total.Data != 8 || rep.Total.BSS != 16 {
		t.Fatalf("unexpected fat Mach-O report: %+v", rep)
	}
}

func TestMachOSizeRejectsMalformedAndJavaMagic(t *testing.T) {
	dir := t.TempDir()
	// Java class files share 0xcafebabe magic with universal Mach-O; OpenFat
	// returns ErrNotFat, which Analyze must map to ErrUnsupportedFormat.
	javaPath := filepath.Join(dir, "Hello.class")
	if err := os.WriteFile(javaPath, []byte{0xca, 0xfe, 0xba, 0xbe, 0x00, 0x00, 0x00, 0x41}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Analyze(javaPath, Options{}); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("Java class magic error = %v, want ErrUnsupportedFormat", err)
	}

	badPath := filepath.Join(dir, "bad.macho")
	if err := os.WriteFile(badPath, []byte{0xcf, 0xfa, 0xed, 0xfe, 0, 0, 0, 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Analyze(badPath, Options{}); err == nil {
		t.Fatal("truncated Mach-O accepted")
	}
}

func TestMachOSizeHostExecutable(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("host binary is not Mach-O")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Analyze(exe, Options{Level: LevelModule})
	if err != nil {
		t.Fatalf("Analyze(%s): %v", exe, err)
	}
	if rep.Format != "macho" || rep.Total.Code == 0 || rep.Total.Flash() == 0 || rep.FileSize == 0 {
		t.Fatalf("unexpected host Mach-O report: format=%q file=%d total=%+v", rep.Format, rep.FileSize, rep.Total)
	}
}

// machoSizeFixture constructs a small valid 64-bit Mach-O executable with
// __TEXT (__text, __cstring), __DATA (__data, __bss zerofill), and __DWARF
// (__debug_info), plus optional SYMTAB entries including a STAB entry that
// must be ignored.
func machoSizeFixture(t *testing.T, withSymbols bool) []byte {
	t.Helper()
	const (
		hdrSize  = 32
		segSize  = 72
		secSize  = 80
		symSize  = 24
		nlist64  = 16
		dataBase = 4096
	)
	textCmd := segSize + 2*secSize
	dataCmd := segSize + 2*secSize
	dwarfCmd := segSize + 1*secSize
	ncmds := uint32(3)
	cmdSize := uint32(textCmd + dataCmd + dwarfCmd)
	if withSymbols {
		ncmds++
		cmdSize += symSize
	}

	textOff := uint32(dataBase)
	cstringOff := textOff + 32
	dataOff := cstringOff + 12
	dwarfOff := dataOff + 8
	symOff := dwarfOff + 64

	var strtab []byte
	var syms []struct {
		strx  uint32
		typ   uint8
		sect  uint8
		value uint64
	}
	if withSymbols {
		strtab = []byte{0}
		addSym := func(name string, typ, sect uint8, val uint64) {
			off := uint32(len(strtab))
			strtab = append(strtab, name...)
			strtab = append(strtab, 0)
			syms = append(syms, struct {
				strx  uint32
				typ   uint8
				sect  uint8
				value uint64
			}{off, typ, sect, val})
		}
		// Section indices in Mach-O are 1-based across segments:
		// 1=__text, 2=__cstring, 3=__data, 4=__bss, 5=__debug_info.
		addSym("_example.com/app/pkg.Run", machoNSect|0x01, 1, 0x1000)
		addSym("_runtime.main", machoNSect|0x01, 1, 0x1014)
		addSym("stab.ignored", 0x20, 1, 0x1004) // N_STAB debug entry
		addSym("_example.com/app/pkg.global", machoNSect|0x01, 3, 0x2000)
		addSym("_runtime.zero", machoNSect|0x01, 4, 0x3000)
	}

	totalSize := int(symOff) + len(syms)*nlist64 + len(strtab)
	raw := make([]byte, totalSize)
	u32 := func(p int, v uint32) { binary.LittleEndian.PutUint32(raw[p:], v) }
	u64 := func(p int, v uint64) { binary.LittleEndian.PutUint64(raw[p:], v) }

	// mach_header_64
	u32(0, macho.Magic64)
	u32(4, uint32(macho.CpuArm64))
	u32(12, uint32(macho.TypeExec))
	u32(16, ncmds)
	u32(20, cmdSize)

	p := hdrSize
	// __TEXT segment
	u32(p, uint32(macho.LoadCmdSegment64))
	u32(p+4, uint32(textCmd))
	copy(raw[p+8:], "__TEXT")
	u64(p+24, 0x1000)
	u64(p+32, 0x1000)
	u64(p+40, uint64(textOff))
	u64(p+48, 44)
	u32(p+64, 2)
	// section 1: __text
	s := p + segSize
	copy(raw[s:s+16], "__text")
	copy(raw[s+16:s+32], "__TEXT")
	u64(s+32, 0x1000)
	u64(s+40, 32)
	u32(s+48, textOff)
	u32(s+64, machoAttrPureInstructions|machoAttrSomeInstructions)
	// section 2: __cstring
	s += secSize
	copy(raw[s:s+16], "__cstring")
	copy(raw[s+16:s+32], "__TEXT")
	u64(s+32, 0x1020)
	u64(s+40, 12)
	u32(s+48, cstringOff)
	u32(s+64, machoSecCStringLiterals)
	p += textCmd

	// __DATA segment
	u32(p, uint32(macho.LoadCmdSegment64))
	u32(p+4, uint32(dataCmd))
	copy(raw[p+8:], "__DATA")
	u64(p+24, 0x2000)
	u64(p+32, 0x2000)
	u64(p+40, uint64(dataOff))
	u64(p+48, 8)
	u32(p+64, 2)
	// section 3: __data
	s = p + segSize
	copy(raw[s:s+16], "__data")
	copy(raw[s+16:s+32], "__DATA")
	u64(s+32, 0x2000)
	u64(s+40, 8)
	u32(s+48, dataOff)
	// section 4: __bss (zerofill)
	s += secSize
	copy(raw[s:s+16], "__bss")
	copy(raw[s+16:s+32], "__DATA")
	u64(s+32, 0x3000)
	u64(s+40, 16)
	u32(s+64, machoSecZerofill)
	p += dataCmd

	// __DWARF segment (must be excluded)
	u32(p, uint32(macho.LoadCmdSegment64))
	u32(p+4, uint32(dwarfCmd))
	copy(raw[p+8:], "__DWARF")
	u64(p+24, 0x4000)
	u64(p+32, 0x1000)
	u64(p+40, uint64(dwarfOff))
	u64(p+48, 64)
	u32(p+64, 1)
	s = p + segSize
	copy(raw[s:s+16], "__debug_info")
	copy(raw[s+16:s+32], "__DWARF")
	u64(s+32, 0x4000)
	u64(s+40, 64)
	u32(s+48, dwarfOff)
	u32(s+64, machoAttrDebug)
	p += dwarfCmd

	if withSymbols {
		strOff := symOff + uint32(len(syms)*nlist64)
		u32(p, uint32(macho.LoadCmdSymtab))
		u32(p+4, symSize)
		u32(p+8, symOff)
		u32(p+12, uint32(len(syms)))
		u32(p+16, strOff)
		u32(p+20, uint32(len(strtab)))
		for i, sym := range syms {
			pos := int(symOff) + i*nlist64
			u32(pos, sym.strx)
			raw[pos+4] = sym.typ
			raw[pos+5] = sym.sect
			u64(pos+8, sym.value)
		}
		copy(raw[strOff:], strtab)
	}
	return raw
}
