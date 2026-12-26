package llvm

import (
	"bytes"
	"encoding/binary"
	"strings"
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
