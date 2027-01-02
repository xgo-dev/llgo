package objpcln

import (
	"debug/dwarf"
	"encoding/binary"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
)

func buildCrossFuncInlinedDWARF(t *testing.T, fnA, fnB *FuncRecord) *dwarf.Data {
	t.Helper()
	le := binary.LittleEndian

	// Abbrev table:
	// 1: DW_TAG_compile_unit (children), DW_AT_low_pc (addr), DW_AT_high_pc (data4)
	// 2: DW_TAG_subprogram (no children), DW_AT_name (string)
	// 3: DW_TAG_inlined_subroutine (children), DW_AT_abstract_origin (ref4), DW_AT_ranges (sec_offset)
	// 4: DW_TAG_inlined_subroutine (no children), DW_AT_abstract_origin (ref4), DW_AT_ranges (sec_offset)
	abbrev := []byte{
		// Code 1: compile_unit
		1, 0x11, 1,
		0x11, 0x01, // DW_AT_low_pc, DW_FORM_addr
		0x12, 0x06, // DW_AT_high_pc, DW_FORM_data4
		0, 0,
		// Code 2: subprogram
		2, 0x2e, 0,
		0x03, 0x08, // DW_AT_name, DW_FORM_string
		0, 0,
		// Code 3: inlined_subroutine (has children)
		3, 0x1d, 1,
		0x31, 0x13, // DW_AT_abstract_origin, DW_FORM_ref4
		0x55, 0x17, // DW_AT_ranges, DW_FORM_sec_offset
		0, 0,
		// Code 4: inlined_subroutine (leaf)
		4, 0x1d, 0,
		0x31, 0x13, // DW_AT_abstract_origin, DW_FORM_ref4
		0x55, 0x17, // DW_AT_ranges, DW_FORM_sec_offset
		0, 0,
		0,
	}

	// .debug_ranges (4-byte addresses, relative to CU base low_pc = 0):
	// List 0 (outer inlined subroutine): spans BOTH fnA [0x10..0x30) and fnB [0x08..0x28)
	// List 1 (inner inlined subroutine): spans BOTH fnA [0x14..0x20) and fnB [0x0c..0x18)
	var ranges []byte
	appendU32 := func(dst *[]byte, v uint32) {
		var b [4]byte
		le.PutUint32(b[:], v)
		*dst = append(*dst, b[:]...)
	}
	outerRangesOff := uint32(len(ranges))
	appendU32(&ranges, uint32(fnA.Addr+0x10))
	appendU32(&ranges, uint32(fnA.Addr+0x30))
	appendU32(&ranges, uint32(fnB.Addr+0x08))
	appendU32(&ranges, uint32(fnB.Addr+0x28))
	appendU32(&ranges, 0)
	appendU32(&ranges, 0)

	innerRangesOff := uint32(len(ranges))
	appendU32(&ranges, uint32(fnA.Addr+0x14))
	appendU32(&ranges, uint32(fnA.Addr+0x20))
	appendU32(&ranges, uint32(fnB.Addr+0x0c))
	appendU32(&ranges, uint32(fnB.Addr+0x18))
	appendU32(&ranges, 0)
	appendU32(&ranges, 0)

	// .debug_info (DWARF v4, 32-bit, addr_size = 4):
	var body []byte
	body = append(body, 1) // CU abbrev 1
	appendU32(&body, 0)    // DW_AT_low_pc = 0
	appendU32(&body, 0x100000)

	outerSubprogOff := uint32(11 + len(body))
	body = append(body, 2) // subprogram abbrev 2
	body = append(body, "pkg.outerInl\x00"...)

	innerSubprogOff := uint32(11 + len(body))
	body = append(body, 2) // subprogram abbrev 2
	body = append(body, "pkg.innerInl\x00"...)

	body = append(body, 3) // outer inlined_subroutine (has children)
	appendU32(&body, outerSubprogOff)
	appendU32(&body, outerRangesOff)

	body = append(body, 4) // inner inlined_subroutine (leaf)
	appendU32(&body, innerSubprogOff)
	appendU32(&body, innerRangesOff)

	body = append(body, 0) // end outer children
	body = append(body, 0) // end CU children

	unitLen := uint32(7 + len(body)) // version(2) + abbrev_off(4) + addr_size(1) + body
	var info []byte
	appendU32(&info, unitLen)
	info = append(info, 4, 0) // DWARF version 4
	appendU32(&info, 0)       // abbrev offset 0
	info = append(info, 4)    // address size 4
	info = append(info, body...)

	dw, err := dwarf.New(abbrev, nil, nil, info, nil, nil, ranges, nil)
	if err != nil {
		t.Fatalf("dwarf.New: %v", err)
	}
	return dw
}

func TestExtractDWARFPCLN_CrossFuncInlinedRanges(t *testing.T) {
	fnA := &FuncRecord{
		AsmSym:  "_pkg.fnA",
		OrigSym: "pkg.fnA",
		GoName:  "pkg.fnA",
		Addr:    0x10000,
		FnSize:  0x100,
	}
	// Pre-populate 6 existing inlined ranges in fnA so the outer range appended
	// to fnA gets index 6, while fnB starts with only 1 existing range (length 2
	// after outer range is appended) -- reproducing the exact [6] with length 2
	// out-of-range panic previously hit on windows/386.
	for i := range 6 {
		fnA.InlRanges = append(fnA.InlRanges, InlinedSite{
			StartOff:  uint32(i * 2),
			EndOff:    uint32(i*2 + 1),
			ParentIdx: -1,
		})
	}
	fnB := &FuncRecord{
		AsmSym:  "_pkg.fnB",
		OrigSym: "pkg.fnB",
		GoName:  "pkg.fnB",
		Addr:    0x10200,
		FnSize:  0x100,
		InlRanges: []InlinedSite{{
			StartOff:  0,
			EndOff:    4,
			ParentIdx: -1,
		}},
	}

	dw := buildCrossFuncInlinedDWARF(t, fnA, fnB)
	extractDWARFPCLN(dw, []*FuncRecord{fnA, fnB})

	// fnA should have 6 pre-existing + outer (idx 6) + inner (idx 7, parent 6).
	if len(fnA.InlRanges) != 8 {
		t.Fatalf("len(fnA.InlRanges) = %d, want 8", len(fnA.InlRanges))
	}
	if got := fnA.InlRanges[6]; got.StartOff != 0x10 || got.EndOff != 0x30 || got.ParentIdx != -1 {
		t.Fatalf("fnA outer site = %+v, want [0x10..0x30) parent=-1", got)
	}
	if got := fnA.InlRanges[7]; got.StartOff != 0x14 || got.EndOff != 0x20 || got.ParentIdx != 6 {
		t.Fatalf("fnA inner site = %+v, want [0x14..0x20) parent=6", got)
	}

	// fnB should have 1 pre-existing + outer (idx 1) + inner (idx 2, parent 1).
	if len(fnB.InlRanges) != 3 {
		t.Fatalf("len(fnB.InlRanges) = %d, want 3", len(fnB.InlRanges))
	}
	if got := fnB.InlRanges[1]; got.StartOff != 0x08 || got.EndOff != 0x28 || got.ParentIdx != -1 {
		t.Fatalf("fnB outer site = %+v, want [0x08..0x28) parent=-1", got)
	}
	if got := fnB.InlRanges[2]; got.StartOff != 0x0c || got.EndOff != 0x18 || got.ParentIdx != 1 {
		t.Fatalf("fnB inner site = %+v, want [0x0c..0x18) parent=1", got)
	}
}

func TestExtractCOFFBytes_Windows386DWARFRelocsAndPatch(t *testing.T) {
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not found in PATH")
	}

	cSrc := `
extern void sink(int);
static __attribute__((always_inline)) void inner_add(int x) { sink(x + 7); }
static __attribute__((always_inline)) void mid_calc(int x) { inner_add(x * 3); }
void win386_entry(int a) { mid_calc(a + 1); }
`
	objPath := t.TempDir() + "/win386.o"
	cmd := exec.Command(clang, "--target=i686-pc-windows-msvc", "-gdwarf-4", "-O2", "-c", "-x", "c", "-", "-o", objPath)
	cmd.Stdin = strings.NewReader(cSrc)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("clang --target=i686-pc-windows-msvc unavailable: %v\n%s", err, out)
	}

	cgu := lir.NewCGU("example.com/win386", 4)
	fn := cgu.AddFunc(lir.FuncSpec{Sym: "win386_entry"})
	b0 := fn.AddBlock()
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	funcs, err := ExtractFromObject(objPath, FormatCOFF, 4, cgu)
	if err != nil {
		t.Fatalf("ExtractFromObject(COFF i386): %v", err)
	}
	if len(funcs) != 1 || funcs[0].OrigSym != "win386_entry" {
		t.Fatalf("unexpected extracted funcs: %+v", funcs)
	}
	if len(funcs[0].Lines) == 0 {
		t.Fatalf("expected relocated DWARF lines for windows/386 COFF object, got none")
	}
	if len(funcs[0].InlRanges) < 2 {
		t.Fatalf("expected relocated nested inlined sites for windows/386 COFF object, got %+v", funcs[0].InlRanges)
	}
	hasNestedParent := false
	for _, site := range funcs[0].InlRanges {
		if site.ParentIdx >= 0 && int(site.ParentIdx) < len(funcs[0].InlRanges) {
			hasNestedParent = true
			break
		}
	}
	if !hasNestedParent {
		t.Fatalf("expected nested inlined site with valid ParentIdx, got %+v", funcs[0].InlRanges)
	}

	rawObj, err := os.ReadFile(objPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", objPath, err)
	}
	patched, err := PatchObject(rawObj, FormatCOFF, 4, cgu, true)
	if err != nil {
		t.Fatalf("PatchObject(COFF i386): %v", err)
	}
	if len(patched) == 0 {
		t.Fatal("PatchObject(COFF i386) returned empty object")
	}
}
