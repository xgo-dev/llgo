package objpcln

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestFormatGoFuncNameAndClassifyFlags(t *testing.T) {
	for _, tc := range []struct {
		cguID, sym, want string
	}{
		{"llgo.entry.main", "main", "runtime.main"},
		{"main", "(*example.com/pkg.Box).Record", "example.com/pkg.(*Box).Record"},
		{"main", "(example.com/pkg.Box).Val", "example.com/pkg.Box.Val"},
		{"main", "main.main$func1", "main.main.func1"},
		{"main", "main.main$func1$func2", "main.main.func1.2"},
		{"main", "example.com/pkg.Run$resume", "example.com/pkg.Run"},
		{"main", "example.com/pkg.Run$coro$rescoro", "example.com/pkg.Run"},
	} {
		if got := FormatGoFuncName(tc.cguID, tc.sym); got != tc.want {
			t.Errorf("FormatGoFuncName(%q, %q) = %q, want %q", tc.cguID, tc.sym, got, tc.want)
		}
	}

	if got := ClassifyFlags("llgo.entry.main", "main"); got != FlagMainEntry {
		t.Fatalf("ClassifyFlags(main entry) = %#x, want %#x", got, FlagMainEntry)
	}
	for _, skipSym := range []string{"runtime.ehRaisePanicVal", "main.f$deferUnwind", "main.g$resumeUnwind"} {
		if got := ClassifyFlags("pkg", skipSym); got != FlagSkip {
			t.Fatalf("ClassifyFlags(%q) = %#x, want FlagSkip", skipSym, got)
		}
	}
}

func TestPayloadUnitAndExternalContainerRoundTrip(t *testing.T) {
	rec1 := &FuncRecord{
		AsmSym:  "_main.alpha",
		OrigSym: "main.alpha",
		GoName:  "main.alpha",
		FnSize:  0x40,
		Flags:   0,
	}
	f0 := rec1.InternFile("./main.go")
	rec1.Lines = []LineEntry{{PCOff: 0, FileIdx: f0, Line: 10}, {PCOff: 12, FileIdx: f0, Line: 10}, {PCOff: 24, FileIdx: f0, Line: 15}}
	inl0 := rec1.InternInlName("main.inlineLeaf")
	rec1.InlRanges = []InlinedSite{{StartOff: 8, EndOff: 20, NameIdx: inl0, CallFileIdx: f0, CallLine: 11, ParentIdx: -1}}

	rec2 := &FuncRecord{
		AsmSym:  "_main",
		OrigSym: "main",
		GoName:  "runtime.main",
		FnSize:  0x20,
		Flags:   FlagMainEntry,
	}

	p1 := EncodePayload(rec1)
	if err := ValidatePayload(p1); err != nil {
		t.Fatalf("ValidatePayload(rec1): %v", err)
	}
	if err := ValidatePayload(p1[:len(p1)-1]); err == nil {
		t.Fatal("expected ValidatePayload to reject truncated payload")
	}

	unit := EncodeUnit([]*FuncRecord{rec1, rec2})
	decoded, err := DecodeUnit(unit)
	if err != nil || len(decoded) != 2 || decoded[0].GoName != "main.alpha" || decoded[1].Flags != FlagMainEntry {
		t.Fatalf("DecodeUnit = (%+v, %v)", decoded, err)
	}

	fakeBin := []byte("fake-executable-bytes-v1")
	binFP := sha256.Sum256(fakeBin)
	linkedSyms := map[string]LinkedSymbol{
		"_main.alpha":         {Addr: 0x100004000, Size: 0x44},
		"_main":               {Addr: 0x100004100, Size: 0x20},
		"_" + AnchorSymbol:    {Addr: 0x100003f00, Size: 0x10},
		"_dead.stripped.func": {Addr: 0x100005000, Size: 0x10},
	}

	sidecar, err := BuildExternalPCLNWithFingerprint(binFP, linkedSyms, [][]byte{unit}, ExternalOptions{
		GOOS:    "darwin",
		GOARCH:  "arm64",
		PtrSize: 8,
	})
	if err != nil {
		t.Fatalf("BuildExternalPCLNWithFingerprint: %v", err)
	}

	hdr, entries, payloads, err := ParseAndVerifyExternalPCLN(sidecar, fakeBin)
	if err != nil {
		t.Fatalf("ParseAndVerifyExternalPCLN: %v", err)
	}
	if hdr.AnchorPC != 0x100003f00 || len(entries) != 2 || len(payloads) == 0 {
		t.Fatalf("unexpected parsed header/entries: hdr=%+v entries=%+v", hdr, entries)
	}
	if entries[0].LinkedPC != 0x100004000 || entries[0].FnSize != 0x44 || entries[1].LinkedPC != 0x100004100 {
		t.Fatalf("unexpected sorted entries: %+v", entries)
	}

	// Corrupt byte fails checksum.
	tampered := bytes.Clone(sidecar)
	tampered[ExternalHeaderSize+4] ^= 0xff
	if _, _, _, err := ParseAndVerifyExternalPCLN(tampered, fakeBin); err == nil {
		t.Fatal("expected tampered sidecar to fail verification")
	}
	// Stale binary fails fingerprint check.
	if _, _, _, err := ParseAndVerifyExternalPCLN(sidecar, []byte("different-binary")); err == nil {
		t.Fatal("expected stale sidecar to fail fingerprint verification")
	}
	// Truncated file fails.
	if _, _, _, err := ParseAndVerifyExternalPCLN(sidecar[:len(sidecar)-5], fakeBin); err == nil {
		t.Fatal("expected truncated sidecar to fail verification")
	}

	sidecarPath := filepath.Join(t.TempDir(), "app.pclntab")
	if err := WriteExternalPCLN(sidecarPath, sidecar); err != nil {
		t.Fatalf("WriteExternalPCLN: %v", err)
	}
	diskBytes, err := os.ReadFile(sidecarPath)
	if err != nil || !bytes.Equal(diskBytes, sidecar) {
		t.Fatalf("atomic WriteExternalPCLN round-trip failed: err=%v", err)
	}
}

func TestReadLinkedSymbolsFromDarwinMap(t *testing.T) {
	mapContent := `# Path: /tmp/app
# Arch: arm64
# Object files:
[  0] linker synthesized
[  1] /tmp/main.o
# Sections:
# Address	Size    	Segment	Section
0x100000300	0x00000100	__TEXT	__text
0x100000400	0x00000060	__TEXT	__unwind_info
# Symbols:
# Address	Size    	File  Name
0x100000000	0x00000000	[  0] __mh_execute_header
0x100000300	0x00000028	[  1] _main.work
0x100000328	0x00000018	[  1] _runtime.rtPCLNAnchor
0x100000340	0x00000020	[  1] _main
0x100000400	0x00000060	[  0] compact unwind info
# Dead Stripped Symbols:
#      Size    	File  Name
<<dead>> 	0x00000010	[  1] _main.deadFunc
`
	p := filepath.Join(t.TempDir(), "app.map")
	if err := os.WriteFile(p, []byte(mapContent), 0o600); err != nil {
		t.Fatal(err)
	}
	syms, err := ReadLinkedSymbolsFromDarwinMap(p)
	if err != nil {
		t.Fatalf("ReadLinkedSymbolsFromDarwinMap: %v", err)
	}
	if len(syms) != 3 {
		t.Fatalf("got %d symbols %+v, want 3 live __text symbols", len(syms), syms)
	}
	if got := syms["_main.work"]; got.Addr != 0x100000300 || got.Size != 0x28 {
		t.Fatalf("_main.work = %+v, want addr=0x100000300 size=0x28", got)
	}
	if got := syms["_runtime.rtPCLNAnchor"]; got.Addr != 0x100000328 || got.Size != 0x18 {
		t.Fatalf("_runtime.rtPCLNAnchor = %+v, want addr=0x100000328 size=0x18", got)
	}
	if _, dead := syms["_main.deadFunc"]; dead {
		t.Fatal("dead stripped symbol unexpectedly parsed")
	}
}

func TestExtractPatchAndStripRealObjects(t *testing.T) {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not on PATH")
	}

	srcC := `
static inline int leaf(int x) { return x + 7; }
int work(int x) {
	int a = leaf(x);
	return a * 2;
}
`
	tmp := t.TempDir()
	cPath := filepath.Join(tmp, "work.c")
	if err := os.WriteFile(cPath, []byte(srcC), 0o600); err != nil {
		t.Fatal(err)
	}

	makeCGU := func(addrSize int64) *lir.CGU {
		cgu := lir.NewCGU("testpkg", addrSize)
		tyI32 := cgu.AddType(lir.PhysI32, 4, 4)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "work",
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: tyI32}}, Results: []lir.TypeID{tyI32}},
			Linkage: lir.LinkExternal,
		})
		blk := fn.NewBlock()
		p := blk.AddValue(lir.OpParam, tyI32, 0, "")
		blk.Set(lir.BlockRet, []lir.ValueID{p.ID}, nil)
		return cgu
	}

	targets := []struct {
		name   string
		triple string
		spec   *target.Spec
	}{
		{"macho_arm64", "arm64-apple-macosx14.0", &target.Spec{GOOS: "darwin", GOARCH: "arm64"}},
		{"elf_amd64", "x86_64-unknown-linux-gnu", &target.Spec{GOOS: "linux", GOARCH: "amd64"}},
		{"coff_amd64", "x86_64-pc-windows-msvc", &target.Spec{GOOS: "windows", GOARCH: "amd64"}},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec.Finalize()
			format, ptrSize := FormatFromTarget(tc.spec, 8)
			objPath := filepath.Join(tmp, tc.name+".o")
			args := []string{"-target", tc.triple, "-g", "-O2", "-c", cPath, "-o", objPath}
			if format == FormatELF {
				args = append(args, "-ffunction-sections")
			} else if format == FormatCOFF {
				args = append(args, "-gdwarf")
			}
			if out, err := exec.Command(clangPath, args...).CombinedOutput(); err != nil {
				t.Skipf("clang cannot target %s: %v\n%s", tc.triple, err, out)
			}
			raw, err := os.ReadFile(objPath)
			if err != nil {
				t.Fatal(err)
			}
			cgu := makeCGU(ptrSize)

			funcs, err := ExtractFromBytes(raw, format, ptrSize, cgu)
			if err != nil {
				t.Fatalf("ExtractFromBytes: %v", err)
			}
			if len(funcs) != 1 || funcs[0].GoName != "work" || len(funcs[0].Lines) == 0 {
				t.Fatalf("unexpected extracted funcs: %+v", funcs)
			}

			// Embedded patch with stripDWARF=true injects PCLN and removes DWARF.
			patched, err := PatchObject(raw, format, ptrSize, cgu, true, true)
			if err != nil {
				t.Fatalf("PatchObject: %v", err)
			}
			// External DWARF-only strip removes DWARF and injects NO PCLN section.
			strippedOnly, err := StripObjectDWARF(raw, format)
			if err != nil {
				t.Fatalf("StripObjectDWARF: %v", err)
			}

			switch format {
			case FormatMachO:
				mf, err := macho.NewFile(bytes.NewReader(patched))
				if err != nil {
					t.Fatal(err)
				}
				if mf.Section("__llgo_pcln") == nil || mf.Section("__debug_info") != nil {
					t.Fatalf("Mach-O patched sections unexpected")
				}
				mf.Close()
				ms, err := macho.NewFile(bytes.NewReader(strippedOnly))
				if err != nil {
					t.Fatal(err)
				}
				if ms.Section("__llgo_pcln") != nil || ms.Section("__debug_info") != nil {
					t.Fatalf("Mach-O StripObjectDWARF sections unexpected")
				}
				ms.Close()
			case FormatELF:
				ef, err := elf.NewFile(bytes.NewReader(patched))
				if err != nil {
					t.Fatal(err)
				}
				if ef.Section("llgo_pcln") == nil || ef.Section(".debug_info") != nil {
					t.Fatalf("ELF patched sections unexpected")
				}
				ef.Close()
				es, err := elf.NewFile(bytes.NewReader(strippedOnly))
				if err != nil {
					t.Fatal(err)
				}
				if es.Section("llgo_pcln") != nil || es.Section(".debug_info") != nil {
					t.Fatalf("ELF StripObjectDWARF sections unexpected")
				}
				es.Close()
			case FormatCOFF:
				pf, err := pe.NewFile(bytes.NewReader(patched))
				if err != nil {
					t.Fatal(err)
				}
				if pf.Section(".llgo_pcln$m") == nil || pf.Section(".debug_info") != nil {
					t.Fatalf("COFF patched sections unexpected")
				}
				pf.Close()
				ps, err := pe.NewFile(bytes.NewReader(strippedOnly))
				if err != nil {
					t.Fatal(err)
				}
				if ps.Section(".llgo_pcln$m") != nil || ps.Section(".debug_info") != nil {
					t.Fatalf("COFF StripObjectDWARF sections unexpected")
				}
				ps.Close()
			}
		})
	}
}
