package monitor

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/objpcln"
)

func appendULEB(dst []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func appendSLEB(dst []byte, v int64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0) {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func buildTestDWARFSections() (abbrev, info, line []byte) {
	le := binary.LittleEndian

	// .debug_abbrev
	// Abbrev 1: DW_TAG_compile_unit (0x11), children=1
	abbrev = append(abbrev,
		1, 0x11, 1,
		0x03, 0x08, // DW_AT_name, DW_FORM_string
		0x10, 0x17, // DW_AT_stmt_list, DW_FORM_sec_offset
		0x11, 0x01, // DW_AT_low_pc, DW_FORM_addr
		0x12, 0x07, // DW_AT_high_pc, DW_FORM_data8 (length)
		0, 0,
	)
	// Abbrev 2: DW_TAG_subprogram (0x2e), children=1
	abbrev = append(abbrev,
		2, 0x2e, 1,
		0x03, 0x08, // DW_AT_name
		0x11, 0x01, // DW_AT_low_pc
		0x12, 0x07, // DW_AT_high_pc (length)
		0, 0,
	)
	// Abbrev 3: abstract DW_TAG_subprogram (0x2e), children=0
	abbrev = append(abbrev,
		3, 0x2e, 0,
		0x03, 0x08, // DW_AT_name
		0, 0,
	)
	// Abbrev 4: DW_TAG_inlined_subroutine (0x1d), children=0
	abbrev = append(abbrev,
		4, 0x1d, 0,
		0x31, 0x13, // DW_AT_abstract_origin, DW_FORM_ref4
		0x11, 0x01, // DW_AT_low_pc
		0x12, 0x07, // DW_AT_high_pc (length)
		0, 0,
	)
	abbrev = append(abbrev, 0)

	// .debug_info (DWARF v4, 64-bit addresses)
	var body bytes.Buffer
	_ = binary.Write(&body, le, uint16(4)) // version
	_ = binary.Write(&body, le, uint32(0)) // abbrev offset
	body.WriteByte(8)                      // address size

	// CU DIE (abbrev 1)
	body.WriteByte(1)
	body.WriteString("main.go\x00")
	_ = binary.Write(&body, le, uint32(0))        // stmt_list
	_ = binary.Write(&body, le, uint64(0x401000)) // low_pc
	_ = binary.Write(&body, le, uint64(0x40))     // high_pc length

	// Abstract origin DIE (abbrev 3) for inlined helper; offset includes 4-byte length prefix.
	abstractOff := uint32(4 + body.Len())
	body.WriteByte(3)
	body.WriteString("main.checkHelper\x00")

	// Outer subprogram DIE (abbrev 2): main.boom$func1 -> formatted as main.boom.func1
	body.WriteByte(2)
	body.WriteString("main.boom$func1\x00")
	_ = binary.Write(&body, le, uint64(0x401000))
	_ = binary.Write(&body, le, uint64(0x40))

	// Nested DW_TAG_inlined_subroutine (abbrev 4) at [0x401010, 0x401020)
	body.WriteByte(4)
	_ = binary.Write(&body, le, abstractOff)
	_ = binary.Write(&body, le, uint64(0x401010))
	_ = binary.Write(&body, le, uint64(0x10))

	body.WriteByte(0) // end subprogram children
	body.WriteByte(0) // end CU children

	var infoBuf bytes.Buffer
	_ = binary.Write(&infoBuf, le, uint32(body.Len()))
	infoBuf.Write(body.Bytes())
	info = infoBuf.Bytes()

	// .debug_line (DWARF v4)
	var hdr bytes.Buffer
	hdr.WriteByte(1)    // min_inst_len
	hdr.WriteByte(1)    // max_ops_per_inst
	hdr.WriteByte(1)    // default_is_stmt
	hdr.WriteByte(0xfb) // line_base = -5
	hdr.WriteByte(14)   // line_range
	hdr.WriteByte(13)   // opcode_base
	hdr.Write([]byte{0, 1, 1, 1, 1, 0, 0, 0, 1, 0, 0, 1})
	hdr.WriteByte(0) // include_directories terminator
	hdr.WriteString("main.go\x00")
	hdr.Write([]byte{0, 0, 0}) // dir, mtime, size
	hdr.WriteString("helper.go\x00")
	hdr.Write([]byte{0, 0, 0})
	hdr.WriteByte(0) // file_names terminator

	var prog []byte
	setAddr := func(addr uint64) {
		prog = append(prog, 0, 9, 2) // DW_LNE_set_address (len=9, op=2)
		var b [8]byte
		le.PutUint64(b[:], addr)
		prog = append(prog, b[:]...)
	}
	endSeq := func() {
		prog = append(prog, 0, 1, 1) // DW_LNE_end_sequence
	}

	// Sequence 1: LLVM --gc-sections tombstone at address 0 (must be ignored!).
	setAddr(0x0)
	prog = append(prog, 3) // DW_LNS_advance_line
	prog = appendSLEB(prog, 99)
	prog = append(prog, 1) // DW_LNS_copy
	prog = append(prog, 2) // DW_LNS_advance_pc
	prog = appendULEB(prog, 0x50)
	endSeq()

	// Sequence 2: live code [0x401000, 0x401040).
	setAddr(0x401000)
	prog = append(prog, 3) // DW_LNS_advance_line -> 1 + 41 = 42
	prog = appendSLEB(prog, 41)
	prog = append(prog, 5) // DW_LNS_set_column -> 7
	prog = appendULEB(prog, 7)
	prog = append(prog, 1) // DW_LNS_copy

	prog = append(prog, 2) // DW_LNS_advance_pc -> 0x401010
	prog = appendULEB(prog, 0x10)
	prog = append(prog, 4) // DW_LNS_set_file -> 2 (helper.go)
	prog = appendULEB(prog, 2)
	prog = append(prog, 3) // DW_LNS_advance_line -> 42 - 30 = 12
	prog = appendSLEB(prog, -30)
	prog = append(prog, 5) // DW_LNS_set_column -> 3
	prog = appendULEB(prog, 3)
	prog = append(prog, 1) // DW_LNS_copy

	prog = append(prog, 2) // DW_LNS_advance_pc -> 0x401020
	prog = appendULEB(prog, 0x10)
	prog = append(prog, 4) // DW_LNS_set_file -> 1 (main.go)
	prog = appendULEB(prog, 1)
	prog = append(prog, 3) // DW_LNS_advance_line -> 12 + 33 = 45
	prog = appendSLEB(prog, 33)
	prog = append(prog, 5) // DW_LNS_set_column -> 0
	prog = appendULEB(prog, 0)
	prog = append(prog, 1) // DW_LNS_copy

	prog = append(prog, 2) // DW_LNS_advance_pc -> 0x401040
	prog = appendULEB(prog, 0x20)
	endSeq()

	var lineBody bytes.Buffer
	_ = binary.Write(&lineBody, le, uint16(4))
	_ = binary.Write(&lineBody, le, uint32(hdr.Len()))
	lineBody.Write(hdr.Bytes())
	lineBody.Write(prog)

	var lineBuf bytes.Buffer
	_ = binary.Write(&lineBuf, le, uint32(lineBody.Len()))
	lineBuf.Write(lineBody.Bytes())
	line = lineBuf.Bytes()
	return abbrev, info, line
}

type elfSymSpec struct {
	name string
	addr uint64
	size uint64
	typ  elf.SymType
}

// buildSyntheticELF64 constructs an in-memory ELF64 executable with .text,
// optional .symtab/.strtab, and optional DWARF sections.
func buildSyntheticELF64(withDWARF bool, syms []elfSymSpec) []byte {
	type secDef struct {
		name      string
		typ       elf.SectionType
		flags     elf.SectionFlag
		addr      uint64
		link      uint32
		info      uint32
		addralign uint64
		entsize   uint64
		data      []byte
	}

	le := binary.LittleEndian
	secs := []secDef{
		{
			name:      ".text",
			typ:       elf.SHT_PROGBITS,
			flags:     elf.SHF_ALLOC | elf.SHF_EXECINSTR,
			addr:      0x401000,
			addralign: 16,
			data:      make([]byte, 0x100),
		},
	}

	if len(syms) > 0 {
		var strtab bytes.Buffer
		strtab.WriteByte(0)
		var symtab bytes.Buffer
		// Null symbol 0
		symtab.Write(make([]byte, 24))
		for _, s := range syms {
			nameOff := uint32(strtab.Len())
			strtab.WriteString(s.name)
			strtab.WriteByte(0)
			var ent [24]byte
			le.PutUint32(ent[0:4], nameOff)
			ent[4] = elf.ST_INFO(elf.STB_GLOBAL, s.typ)
			le.PutUint16(ent[6:8], 1) // section 1 (.text)
			le.PutUint64(ent[8:16], s.addr)
			le.PutUint64(ent[16:24], s.size)
			symtab.Write(ent[:])
		}
		symIdx := uint32(len(secs) + 1)
		strIdx := symIdx + 1
		secs = append(secs,
			secDef{
				name:      ".symtab",
				typ:       elf.SHT_SYMTAB,
				link:      strIdx,
				info:      1,
				addralign: 8,
				entsize:   24,
				data:      symtab.Bytes(),
			},
			secDef{
				name:      ".strtab",
				typ:       elf.SHT_STRTAB,
				addralign: 1,
				data:      strtab.Bytes(),
			},
		)
	}

	if withDWARF {
		abbrev, info, line := buildTestDWARFSections()
		secs = append(secs,
			secDef{name: ".debug_abbrev", typ: elf.SHT_PROGBITS, addralign: 1, data: abbrev},
			secDef{name: ".debug_info", typ: elf.SHT_PROGBITS, addralign: 1, data: info},
			secDef{name: ".debug_line", typ: elf.SHT_PROGBITS, addralign: 1, data: line},
		)
	}

	var shstrtab bytes.Buffer
	shstrtab.WriteByte(0)
	nameOffsets := make([]uint32, len(secs)+1)
	for i, s := range secs {
		nameOffsets[i] = uint32(shstrtab.Len())
		shstrtab.WriteString(s.name)
		shstrtab.WriteByte(0)
	}
	nameOffsets[len(secs)] = uint32(shstrtab.Len())
	shstrtab.WriteString(".shstrtab\x00")
	secs = append(secs, secDef{
		name:      ".shstrtab",
		typ:       elf.SHT_STRTAB,
		addralign: 1,
		data:      shstrtab.Bytes(),
	})

	const ehdrSize = 64
	const shdrSize = 64
	var out bytes.Buffer
	out.Write(make([]byte, ehdrSize))

	offsets := make([]uint64, len(secs))
	for i, s := range secs {
		align := s.addralign
		if align < 1 {
			align = 1
		}
		for uint64(out.Len())%align != 0 {
			out.WriteByte(0)
		}
		offsets[i] = uint64(out.Len())
		out.Write(s.data)
	}
	for out.Len()%8 != 0 {
		out.WriteByte(0)
	}
	shoff := uint64(out.Len())

	// Null section header 0
	out.Write(make([]byte, shdrSize))
	for i, s := range secs {
		var sh [shdrSize]byte
		le.PutUint32(sh[0:4], nameOffsets[i])
		le.PutUint32(sh[4:8], uint32(s.typ))
		le.PutUint64(sh[8:16], uint64(s.flags))
		le.PutUint64(sh[16:24], s.addr)
		le.PutUint64(sh[24:32], offsets[i])
		le.PutUint64(sh[32:40], uint64(len(s.data)))
		le.PutUint32(sh[40:44], s.link)
		le.PutUint32(sh[44:48], s.info)
		le.PutUint64(sh[48:56], s.addralign)
		le.PutUint64(sh[56:64], s.entsize)
		out.Write(sh[:])
	}

	raw := out.Bytes()
	copy(raw[0:4], "\x7fELF")
	raw[4] = byte(elf.ELFCLASS64)
	raw[5] = byte(elf.ELFDATA2LSB)
	raw[6] = byte(elf.EV_CURRENT)
	le.PutUint16(raw[16:18], uint16(elf.ET_EXEC))
	le.PutUint16(raw[18:20], uint16(elf.EM_X86_64))
	le.PutUint32(raw[20:24], uint32(elf.EV_CURRENT))
	le.PutUint64(raw[40:48], shoff)
	le.PutUint16(raw[52:54], ehdrSize)
	le.PutUint16(raw[58:60], shdrSize)
	le.PutUint16(raw[60:62], uint16(len(secs)+1))
	le.PutUint16(raw[62:64], uint16(len(secs))) // .shstrtab is last
	return raw
}

func TestBinarySymbolizerDWARFAndInline(t *testing.T) {
	elfBytes := buildSyntheticELF64(true, nil)
	sym, err := NewSymbolizerFromBytes(elfBytes, nil)
	if err != nil {
		t.Fatalf("NewSymbolizerFromBytes failed: %v", err)
	}

	// Outer function at 0x401004 -> main.boom.func1 (main.go:42:7)
	loc, ok := sym.Symbolize(0x401004)
	if !ok {
		t.Fatal("expected 0x401004 to resolve")
	}
	if loc.FuncName != "main.boom.func1" || loc.File != "main.go" || loc.Line != 42 || loc.Column != 7 {
		t.Fatalf("unexpected loc for 0x401004: %+v", loc)
	}
	if got := loc.String(); got != "main.boom.func1 (main.go:42:7)" {
		t.Fatalf("loc.String() = %q", got)
	}

	// Inlined subroutine at 0x401014 -> main.checkHelper (helper.go:12:3)
	loc, ok = sym.Symbolize(0x401014)
	if !ok {
		t.Fatal("expected 0x401014 to resolve")
	}
	if loc.FuncName != "main.checkHelper" || loc.File != "helper.go" || loc.Line != 12 || loc.Column != 3 {
		t.Fatalf("unexpected loc for 0x401014: %+v", loc)
	}

	// ARM Thumb odd PC (bit 0 set): 0x401025 -> 0x401024 -> main.boom.func1 (main.go:45)
	loc, ok = sym.Symbolize(0x401025)
	if !ok {
		t.Fatal("expected odd Thumb address 0x401025 to resolve")
	}
	if loc.FuncName != "main.boom.func1" || loc.File != "main.go" || loc.Line != 45 || loc.Column != 0 {
		t.Fatalf("unexpected loc for 0x401025: %+v", loc)
	}

	// Tombstone sequence at 0x0..0x50 must NOT resolve!
	if loc, ok := sym.Symbolize(0x10); ok {
		t.Fatalf("tombstone address 0x10 must not resolve, got %+v", loc)
	}
	if _, ok := sym.Symbolize(0x500000); ok {
		t.Fatal("out-of-range address must not resolve")
	}
}

func TestBinarySymbolizerELFSymtabFallback(t *testing.T) {
	elfBytes := buildSyntheticELF64(false, []elfSymSpec{
		{name: "$t", addr: 0x401000, size: 0, typ: elf.STT_NOTYPE},
		{name: "(*example.com/app.Bot).Run", addr: 0x401000, size: 0x30, typ: elf.STT_FUNC},
		{name: "main.worker$func1", addr: 0x401040, size: 0x20, typ: elf.STT_FUNC},
	})
	sym, err := NewSymbolizerFromBytes(elfBytes, nil)
	if err != nil {
		t.Fatalf("NewSymbolizerFromBytes failed: %v", err)
	}

	loc, ok := sym.Symbolize(0x401012)
	if !ok || loc.FuncName != "example.com/app.(*Bot).Run" || loc.File != "" {
		t.Fatalf("unexpected symtab fallback loc: (%+v, %v)", loc, ok)
	}

	loc, ok = sym.Symbolize(0x401048)
	if !ok || loc.FuncName != "main.worker.func1" {
		t.Fatalf("unexpected symtab fallback loc for worker: (%+v, %v)", loc, ok)
	}
}

func TestBinarySymbolizerExternalPCLNFallback(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "stripped.elf")
	elfBytes := buildSyntheticELF64(false, nil)
	if err := os.WriteFile(binPath, elfBytes, 0o644); err != nil {
		t.Fatalf("write stripped elf: %v", err)
	}

	fn := &objpcln.FuncRecord{
		AsmSym:  "main.crash",
		OrigSym: "main.crash",
		GoName:  "main.crash",
		FnSize:  0x40,
	}
	fMain := fn.InternFile("app/main.go")
	fUtil := fn.InternFile("app/util.go")
	fn.Lines = []objpcln.LineEntry{
		{PCOff: 0x00, FileIdx: fMain, Line: 10},
		{PCOff: 0x10, FileIdx: fUtil, Line: 88},
		{PCOff: 0x20, FileIdx: fMain, Line: 15},
	}
	inlName := fn.InternInlName("app.mustNotNil")
	fn.InlRanges = []objpcln.InlinedSite{
		{StartOff: 0x10, EndOff: 0x20, NameIdx: inlName, CallFileIdx: fMain, CallLine: 12, ParentIdx: -1},
	}

	unit := objpcln.EncodeUnit([]*objpcln.FuncRecord{fn})
	linkedSyms := map[string]objpcln.LinkedSymbol{
		"main.crash": {Addr: 0x401000, Size: 0x40},
	}
	sidecar, err := objpcln.BuildExternalPCLN(binPath, linkedSyms, [][]byte{unit}, objpcln.ExternalOptions{
		GOOS:    "linux",
		GOARCH:  "amd64",
		PtrSize: 8,
	})
	if err != nil {
		t.Fatalf("BuildExternalPCLN failed: %v", err)
	}
	if err := objpcln.WriteExternalPCLN(binPath+".pclntab", sidecar); err != nil {
		t.Fatalf("WriteExternalPCLN failed: %v", err)
	}

	sym, err := OpenSymbolizer(binPath)
	if err != nil {
		t.Fatalf("OpenSymbolizer failed: %v", err)
	}

	loc, ok := sym.Symbolize(0x401004)
	if !ok || loc.FuncName != "main.crash" || loc.File != "app/main.go" || loc.Line != 10 {
		t.Fatalf("unexpected PCLN outer loc: (%+v, %v)", loc, ok)
	}

	loc, ok = sym.Symbolize(0x401014)
	if !ok || loc.FuncName != "app.mustNotNil" || loc.File != "app/util.go" || loc.Line != 88 {
		t.Fatalf("unexpected PCLN inlined loc: (%+v, %v)", loc, ok)
	}

	// Explicit sidecar path via OpenSymbolizerWithPCLN.
	altPath := filepath.Join(tmp, "custom.pclntab")
	if err := objpcln.WriteExternalPCLN(altPath, sidecar); err != nil {
		t.Fatal(err)
	}
	sym2, err := OpenSymbolizerWithPCLN(binPath, altPath)
	if err != nil {
		t.Fatalf("OpenSymbolizerWithPCLN failed: %v", err)
	}
	if loc, ok := sym2.Symbolize(0x401020); !ok || loc.FuncName != "main.crash" || loc.Line != 15 {
		t.Fatalf("unexpected explicit PCLN loc: (%+v, %v)", loc, ok)
	}

	// Unrecognized binary bytes must return an error.
	if _, err := NewSymbolizerFromBytes([]byte("not an executable"), nil); err == nil {
		t.Fatal("expected error for unrecognized executable format")
	}
	// Corrupt pclntab with no DWARF/symtab must return an error.
	if _, err := NewSymbolizerFromBytes(elfBytes, []byte("corrupt-pcln")); err == nil {
		t.Fatal("expected error for corrupt pclntab on stripped binary")
	}
}

func TestLocationStringFormatting(t *testing.T) {
	cases := []struct {
		loc  Location
		want string
	}{
		{Location{FuncName: "main.f", File: "a.go", Line: 10, Column: 2}, "main.f (a.go:10:2)"},
		{Location{FuncName: "main.f", File: "a.go", Line: 10}, "main.f (a.go:10)"},
		{Location{File: "a.go", Line: 10}, "a.go:10"},
		{Location{FuncName: "main.f"}, "main.f"},
		{Location{}, ""},
	}
	for _, tc := range cases {
		if got := tc.loc.String(); got != tc.want {
			t.Errorf("%+v.String() = %q, want %q", tc.loc, got, tc.want)
		}
	}
}
