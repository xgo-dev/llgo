package llvm

import (
	"bytes"
	"debug/dwarf"
	"debug/macho"
	"encoding/binary"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

// TestExtractDWARF5CallFileZero verifies that DWARF 5's 0-based line-table file
// index (DW_AT_call_file == 0 -> primary CU file at cuFiles[0]) is preserved on
// inlined call sites instead of being dropped by a DWARF-4-only cf > 0 check.
func TestExtractDWARF5CallFileZero(t *testing.T) {
	le := binary.LittleEndian

	// .debug_abbrev (DWARF 5)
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
	// 3: DW_TAG_subprogram concrete (name: string, low_pc: addr, high_pc: data4)
	addAbbrev(3, 0x2e, 1, 0x03, 0x08, 0x11, 0x01, 0x12, 0x06)
	// 4: DW_TAG_inlined_subroutine (abstract_origin: ref4, low_pc: addr, high_pc: data4, call_file: data1, call_line: data1)
	addAbbrev(4, 0x1d, 0, 0x31, 0x13, 0x11, 0x01, 0x12, 0x06, 0x58, 0x0b, 0x59, 0x0b)
	ab = append(ab, 0)

	// .debug_info (DWARF 5, DW_UT_compile = 1, 64-bit addr)
	var info bytes.Buffer
	info.Write(make([]byte, 4)) // unit_length placeholder
	_ = binary.Write(&info, le, uint16(5))
	info.WriteByte(1)                      // DW_UT_compile
	info.WriteByte(8)                      // address_size
	_ = binary.Write(&info, le, uint32(0)) // debug_abbrev_offset

	// DIE 1: CU
	info.WriteByte(1)
	_ = binary.Write(&info, le, uint32(0)) // stmt_list = 0
	_ = binary.Write(&info, le, uint64(0)) // low_pc = 0

	// DIE 2: abstract subprogram inlLeaf
	leafOff := uint32(info.Len())
	info.WriteByte(2)
	info.WriteString("example.com/d5.inlLeaf\x00")

	// DIE 3: concrete Caller [0x1000, 0x1040)
	info.WriteByte(3)
	info.WriteString("example.com/d5.Caller\x00")
	_ = binary.Write(&info, le, uint64(0x1000))
	_ = binary.Write(&info, le, uint32(0x40))

	// Child DIE 4: inlined inlLeaf [0x1008, 0x1020) with DW_AT_call_file == 0!
	info.WriteByte(4)
	_ = binary.Write(&info, le, leafOff)
	_ = binary.Write(&info, le, uint64(0x1008))
	_ = binary.Write(&info, le, uint32(0x18))
	info.WriteByte(0)  // call_file = 0 (primary file in DWARF 5!)
	info.WriteByte(27) // call_line = 27

	info.WriteByte(0) // end Caller children
	info.WriteByte(0) // end CU children
	infoBytes := info.Bytes()
	le.PutUint32(infoBytes[0:4], uint32(len(infoBytes)-4))

	// .debug_line (DWARF 5, 0-based directory & file tables)
	var hdr bytes.Buffer
	hdr.Write([]byte{
		1,    // minimum_instruction_length
		1,    // maximum_operations_per_instruction
		1,    // default_is_stmt
		0xfb, // line_base = -5
		14,   // line_range = 14
		13,   // opcode_base = 13
		0, 1, 1,
		1, 1, 0,
		0, 0, 1,
		0, 0, 1,
	})
	// Directory table: 1 format (DW_LNCT_path=1, DW_FORM_string=8), 1 entry: "/tmp"
	hdr.Write([]byte{1, 1, 8, 1})
	hdr.WriteString("/tmp\x00")
	// File table: 2 formats (path=string, dir_index=udata), 1 entry at index 0!
	hdr.Write([]byte{2, 1, 8, 2, 0x0f, 1})
	hdr.WriteString("dwarf5_main.go\x00")
	hdr.WriteByte(0) // directory_index = 0

	var ln bytes.Buffer
	ln.Write(make([]byte, 4)) // unit_length placeholder
	_ = binary.Write(&ln, le, uint16(5))
	ln.WriteByte(8) // address_size
	ln.WriteByte(0) // segment_selector_size
	_ = binary.Write(&ln, le, uint32(hdr.Len()))
	ln.Write(hdr.Bytes())

	// Line entry: file 0, address 0x100c, line 99
	ln.Write([]byte{4, 0})    // DW_LNS_set_file(0)
	ln.Write([]byte{0, 9, 2}) // DW_LNE_set_address
	_ = binary.Write(&ln, le, uint64(0x100c))
	ln.WriteByte(3) // DW_LNS_advance_line
	ln.Write(appendSLEB128Test(nil, 98))
	ln.WriteByte(1)           // DW_LNS_copy (line 99, file 0)
	ln.Write([]byte{0, 1, 1}) // DW_LNE_end_sequence
	lineBytes := ln.Bytes()
	le.PutUint32(lineBytes[0:4], uint32(len(lineBytes)-4))

	dw, err := dwarf.New(ab, nil, nil, infoBytes, lineBytes, nil, nil, nil)
	if err != nil {
		t.Fatalf("dwarf.New(DWARF 5): %v", err)
	}

	fn := &pclnFuncRecord{
		goName: "example.com/d5.Caller",
		addr:   0x1000,
		fnSize: 0x40,
	}
	extractDWARFPCLN(dw, []*pclnFuncRecord{fn})

	if len(fn.lines) != 1 || fn.lines[0].line != 99 {
		t.Fatalf("DWARF 5 lines = %+v, want line 99", fn.lines)
	}
	if got := fn.files[fn.lines[0].fileIdx]; got != "/tmp/dwarf5_main.go" {
		t.Fatalf("DWARF 5 leaf file = %q, want /tmp/dwarf5_main.go", got)
	}
	if len(fn.inlRanges) != 1 {
		t.Fatalf("DWARF 5 inlRanges = %+v, want 1", fn.inlRanges)
	}
	r := fn.inlRanges[0]
	if r.callLine != 27 {
		t.Fatalf("DWARF 5 callLine = %d, want 27", r.callLine)
	}
	if got := fn.files[r.callFileIdx]; got != "/tmp/dwarf5_main.go" {
		t.Fatalf("DWARF 5 callFile for DW_AT_call_file==0 = %q, want /tmp/dwarf5_main.go", got)
	}
}

// buildRelocatedSyntheticMachO builds a 64-bit Mach-O relocatable object whose
// __text sits at non-zero VM address 0x1000 and whose __DWARF sections carry
// extern ARM64_RELOC_UNSIGNED relocations (in-place addends only, useRelocs=true).
func buildRelocatedSyntheticMachO(t *testing.T) []byte {
	t.Helper()
	le := binary.LittleEndian
	dw := buildSyntheticDWARF(0x1000, 0x1040, true)

	// Map synthReloc (symIdx 1 -> sym 2 Caller, symIdx 2 -> sym 3 Box.Run) to
	// Mach-O extern UNSIGNED relocations with in-place addends.
	patchDebug := func(secName string, raw []byte) ([]byte, []byte) {
		cp := append([]byte(nil), raw...)
		var rbuf bytes.Buffer
		for _, r := range dw.relocs {
			if r.sec != secName || r.width != 8 {
				continue
			}
			le.PutUint64(cp[r.off:r.off+8], r.addend)
			machoSym := r.symIdx + 1 // 1 -> sym 2 (Caller), 2 -> sym 3 (Box.Run)
			_ = binary.Write(&rbuf, le, uint32(r.off))
			// r_symbolnum=machoSym, r_length=3 (8B), r_extern=1, r_type=0 (ARM64_RELOC_UNSIGNED)
			_ = binary.Write(&rbuf, le, (machoSym&0x00ffffff)|(3<<25)|(1<<27))
		}
		return cp, rbuf.Bytes()
	}

	infoData, infoRel := patchDebug(".debug_info", dw.info)
	lineData, lineRel := patchDebug(".debug_line", dw.line)
	rngData, rngRel := patchDebug(".debug_ranges", dw.ranges)

	type secSpec struct {
		name, seg string
		addr      uint64
		data      []byte
		relocs    []byte
	}
	secs := []secSpec{
		{"__text", "__TEXT", 0x1000, make([]byte, 0x80), nil},
		{"__debug_abbrev", "__DWARF", 0x1080, dw.abbrev, nil},
		{"__debug_info", "__DWARF", 0x1100, infoData, infoRel},
		{"__debug_line", "__DWARF", 0x1300, lineData, lineRel},
		{"__debug_ranges", "__DWARF", 0x1500, rngData, rngRel},
		// Exercise 16-char truncated DWARF 5 section name (__debug_str_offs -> str_offsets).
		{"__debug_str_offs", "__DWARF", 0x1600, []byte{0, 0, 0, 0}, nil},
	}

	const hdrSize = 32
	const symCmdSz = 24
	segCmdSz := uint32(72 + len(secs)*80)
	cmdTotal := segCmdSz + symCmdSz
	dataStart := hdrSize + int(cmdTotal)

	var body bytes.Buffer
	secOff := make([]uint32, len(secs))
	for i, s := range secs {
		secOff[i] = uint32(dataStart + body.Len())
		body.Write(s.data)
	}
	segFilesz := uint64(body.Len())
	relOff := make([]uint32, len(secs))
	for i, s := range secs {
		if len(s.relocs) == 0 {
			continue
		}
		relOff[i] = uint32(dataStart + body.Len())
		body.Write(s.relocs)
	}
	symOff := uint32(dataStart + body.Len())

	var strtab bytes.Buffer
	strtab.WriteByte(0)
	addStr := func(s string) uint32 {
		off := uint32(strtab.Len())
		strtab.WriteString(s)
		strtab.WriteByte(0)
		return off
	}
	// Include an equal-value alias at 0x1000 to also exercise O(n) alias sizing.
	syms := []macho.Nlist64{
		{Name: addStr("_alias_at_caller"), Type: 0x0f, Sect: 1, Value: 0x1000},
		{Name: addStr("ltmp0"), Type: 0x0e, Sect: 1, Value: 0x1010},
		{Name: addStr("_example.com/objtest.Caller"), Type: 0x0f, Sect: 1, Value: 0x1000},
		{Name: addStr("_(*example.com/objtest.Box).Run"), Type: 0x0f, Sect: 1, Value: 0x1040},
	}
	strOff := symOff + uint32(len(syms)*16)

	var out bytes.Buffer
	_ = binary.Write(&out, le, macho.Magic64)
	_ = binary.Write(&out, le, uint32(macho.CpuArm64))
	_ = binary.Write(&out, le, uint32(0))
	_ = binary.Write(&out, le, uint32(macho.TypeObj))
	_ = binary.Write(&out, le, uint32(2))
	_ = binary.Write(&out, le, cmdTotal)
	_ = binary.Write(&out, le, uint32(0))
	_ = binary.Write(&out, le, uint32(0))

	_ = binary.Write(&out, le, uint32(macho.LoadCmdSegment64))
	_ = binary.Write(&out, le, segCmdSz)
	out.Write(make([]byte, 16))
	_ = binary.Write(&out, le, uint64(0x1000))
	_ = binary.Write(&out, le, uint64(0x700))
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
		_ = binary.Write(&out, le, uint64(len(s.data)))
		_ = binary.Write(&out, le, secOff[i])
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, relOff[i])
		_ = binary.Write(&out, le, uint32(len(s.relocs)/8))
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, uint32(0))
		_ = binary.Write(&out, le, uint32(0))
	}

	_ = binary.Write(&out, le, uint32(macho.LoadCmdSymtab))
	_ = binary.Write(&out, le, uint32(symCmdSz))
	_ = binary.Write(&out, le, symOff)
	_ = binary.Write(&out, le, uint32(len(syms)))
	_ = binary.Write(&out, le, strOff)
	_ = binary.Write(&out, le, uint32(strtab.Len()))

	out.Write(body.Bytes())
	for _, s := range syms {
		_ = binary.Write(&out, le, s)
	}
	out.Write(strtab.Bytes())
	return out.Bytes()
}

func TestExtractMachORelocatedDWARF(t *testing.T) {
	rawObj := buildRelocatedSyntheticMachO(t)

	// Confirm raw mf.DWARF() without relocations fails to resolve relocated addresses.
	mf, err := macho.NewFile(bytes.NewReader(rawObj))
	if err != nil {
		t.Fatalf("macho.NewFile: %v", err)
	}
	defer mf.Close()
	rawDW, err := mf.DWARF()
	if err != nil {
		t.Fatalf("mf.DWARF: %v", err)
	}
	probe := []*pclnFuncRecord{
		{goName: "example.com/objtest.Caller", addr: 0x1000, fnSize: 0x40},
		{goName: "example.com/objtest.(*Box).Run", addr: 0x1040, fnSize: 0x40},
	}
	extractDWARFPCLN(rawDW, probe)
	if len(probe[0].lines) != 0 || len(probe[1].lines) != 0 {
		t.Fatalf("expected raw unrelocated mf.DWARF() to miss 0x1000/0x1040, got lines=%+v / %+v", probe[0].lines, probe[1].lines)
	}

	// Now extract via extractPCLNFromBytes -> loadRelocatedMachODWARF.
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	rt, err := resolveTarget(spec, spec.PtrSize())
	if err != nil {
		t.Fatalf("resolveTarget: %v", err)
	}
	cgu := buildSynthObjTestCGU(spec)
	funcs, err := extractPCLNFromBytes(rawObj, rt, cgu)
	if err != nil {
		t.Fatalf("extractPCLNFromBytes(relocated Mach-O): %v", err)
	}
	assertExtractedSynthPCLN(t, "macho-reloc", funcs)

	// Also unit-test applyMachODebugRelocs edge cases: X86_64 4-byte UNSIGNED,
	// SUBTRACTOR+UNSIGNED pair, 32-bit GENERIC_RELOC_VANILLA, and ignored relocs.
	x86File := &macho.File{
		FileHeader: macho.FileHeader{Cpu: macho.CpuAmd64},
		ByteOrder:  binary.LittleEndian,
		Symtab: &macho.Symtab{Syms: []macho.Symbol{
			{Value: 0x2000},
			{Value: 0x2080},
		}},
	}
	buf := make([]byte, 16)
	binary.LittleEndian.PutUint32(buf[0:4], 0x10)
	binary.LittleEndian.PutUint64(buf[8:16], 0x04)
	applyMachODebugRelocs(x86File, []macho.Reloc{
		// 4-byte extern UNSIGNED: 0x10 + 0x2000 = 0x2010
		{Addr: 0, Value: 0, Type: uint8(macho.X86_64_RELOC_UNSIGNED), Len: 2, Extern: true},
		// 8-byte paired SUBTRACTOR(sym0=0x2000) + UNSIGNED(sym1=0x2080): 0x04 + (0x2080 - 0x2000) = 0x84
		{Addr: 8, Value: 0, Type: uint8(macho.X86_64_RELOC_SUBTRACTOR), Len: 3, Extern: true},
		{Addr: 8, Value: 1, Type: uint8(macho.X86_64_RELOC_UNSIGNED), Len: 3, Extern: true},
		// Ignored cases: Pcrel, invalid Len, out-of-bounds Addr, out-of-bounds SymIdx.
		{Addr: 0, Value: 0, Type: uint8(macho.X86_64_RELOC_UNSIGNED), Len: 2, Extern: true, Pcrel: true},
		{Addr: 0, Value: 0, Type: uint8(macho.X86_64_RELOC_UNSIGNED), Len: 1, Extern: true},
		{Addr: 14, Value: 0, Type: uint8(macho.X86_64_RELOC_UNSIGNED), Len: 2, Extern: true},
		{Addr: 0, Value: 99, Type: uint8(macho.X86_64_RELOC_UNSIGNED), Len: 2, Extern: true},
	}, buf)
	if got := binary.LittleEndian.Uint32(buf[0:4]); got != 0x2010 {
		t.Fatalf("x86_64 4-byte extern UNSIGNED = %#x, want 0x2010", got)
	}
	if got := binary.LittleEndian.Uint64(buf[8:16]); got != 0x84 {
		t.Fatalf("x86_64 SUBTRACTOR+UNSIGNED = %#x, want 0x84", got)
	}

	i386File := &macho.File{
		FileHeader: macho.FileHeader{Cpu: macho.Cpu386},
		ByteOrder:  binary.LittleEndian,
		Symtab:     &macho.Symtab{Syms: []macho.Symbol{{Value: 0x3000}}},
	}
	buf32 := make([]byte, 4)
	binary.LittleEndian.PutUint32(buf32, 0x08)
	applyMachODebugRelocs(i386File, []macho.Reloc{
		{Addr: 0, Value: 0, Type: uint8(macho.GENERIC_RELOC_VANILLA), Len: 2, Extern: true},
	}, buf32)
	if got := binary.LittleEndian.Uint32(buf32); got != 0x3008 {
		t.Fatalf("386 GENERIC_RELOC_VANILLA = %#x, want 0x3008", got)
	}

	// Unsupported CPU is a clean no-op.
	ppcFile := &macho.File{FileHeader: macho.FileHeader{Cpu: macho.CpuPpc}, ByteOrder: binary.LittleEndian}
	applyMachODebugRelocs(ppcFile, []macho.Reloc{{Addr: 0, Len: 2, Extern: true}}, buf32)
	if got := binary.LittleEndian.Uint32(buf32); got != 0x3008 {
		t.Fatalf("unsupported CPU mutated buffer: %#x", got)
	}

	// Empty Mach-O without debug sections returns (nil, nil).
	if dw, err := loadRelocatedMachODWARF(&macho.File{}); err != nil || dw != nil {
		t.Fatalf("loadRelocatedMachODWARF(empty) = (%v, %v), want (nil, nil)", dw, err)
	}
}

func TestComputeNextGreaterAddrsAliases(t *testing.T) {
	vals := []uint64{0x10, 0x10, 0x10, 0x30, 0x30, 0x60}
	got := computeNextGreaterAddrs(vals, 0x90, func(v uint64) uint64 { return v })
	want := []uint64{0x30, 0x30, 0x30, 0x60, 0x60, 0x90}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("computeNextGreaterAddrs[%d] = %#x, want %#x (full=%#x)", i, got[i], want[i], got)
		}
	}
	if empty := computeNextGreaterAddrs([]uint64(nil), 0x90, func(v uint64) uint64 { return v }); len(empty) != 0 {
		t.Fatalf("expected empty result, got %v", empty)
	}
}
