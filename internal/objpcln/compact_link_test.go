package objpcln

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCompactMachOWeakCoalesceDeadStripAndSymbolize(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mach-O native link test requires darwin")
	}
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not available")
	}

	dir := t.TempDir()
	asm1 := `
.subsections_via_symbols
.text
.p2align 2
.globl _liveFn
_liveFn:
	nop
	nop
	nop
	ret
.p2align 2
.globl _deadFn
_deadFn:
	nop
	ret
.p2align 2
.globl _sharedWeak
.weak_definition _sharedWeak
_sharedWeak:
	nop
	nop
	ret
.p2align 2
.globl _main
_main:
`
	if runtime.GOARCH == "arm64" {
		asm1 += "\tstp x29, x30, [sp, #-16]!\n\tbl _liveFn\n\tbl _sharedWeak\n\tmov w0, #0\n\tldp x29, x30, [sp], #16\n\tret\n"
	} else {
		asm1 += "\tcallq _liveFn\n\tcallq _sharedWeak\n\txorl %eax, %eax\n\tretq\n"
	}
	asm2 := `
.subsections_via_symbols
.text
.p2align 2
.globl _sharedWeak
.weak_definition _sharedWeak
_sharedWeak:
	nop
	nop
	ret
`
	obj1Path := filepath.Join(dir, "obj1.o")
	obj2Path := filepath.Join(dir, "obj2.o")
	s1Path := filepath.Join(dir, "obj1.s")
	s2Path := filepath.Join(dir, "obj2.s")
	if err := os.WriteFile(s1Path, []byte(asm1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2Path, []byte(asm2), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{s1Path, obj1Path}, {s2Path, obj2Path}} {
		if out, err := exec.Command(clang, "-c", pair[0], "-o", pair[1]).CombinedOutput(); err != nil {
			t.Fatalf("assemble %s: %v\n%s", pair[0], err, out)
		}
	}

	patchObj := func(objPath string, includeMainDead bool) {
		raw, err := os.ReadFile(objPath)
		if err != nil {
			t.Fatal(err)
		}
		mf, err := macho.NewFile(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		symIdx := func(name string) uint32 {
			for i, s := range mf.Symtab.Syms {
				if s.Name == name {
					return uint32(i)
				}
			}
			t.Fatalf("missing symbol %s in %s", name, objPath)
			return 0
		}
		weakRec := &FuncRecord{
			AsmSym:  "_sharedWeak",
			OrigSym: "example.com/pkg.SharedWeak",
			GoName:  "example.com/pkg.SharedWeak",
			FnSize:  12,
			SymIdx:  symIdx("_sharedWeak"),
			Files:   []string{"/opt/go/src/example.com/pkg/shared.go"},
			Lines:   []LineEntry{{PCOff: 0, FileIdx: 0, Line: 77}},
		}
		var funcs []*FuncRecord
		if includeMainDead {
			funcs = []*FuncRecord{
				{
					AsmSym:   "_liveFn",
					OrigSym:  "example.com/pkg.LiveFn",
					GoName:   "example.com/pkg.LiveFn",
					FnSize:   16,
					SymIdx:   symIdx("_liveFn"),
					Files:    []string{"/opt/go/src/example.com/pkg/live.go", "/opt/go/src/example.com/pkg/inl.go"},
					InlNames: []string{"example.com/pkg.Mid", "example.com/pkg.Leaf"},
					Lines: []LineEntry{
						{PCOff: 0, FileIdx: 0, Line: 10},
						{PCOff: 4, FileIdx: 1, Line: 55},
					},
					InlRanges: []InlinedSite{
						{StartOff: 4, EndOff: 12, NameIdx: 0, CallFileIdx: 0, CallLine: 11, ParentIdx: -1},
						{StartOff: 4, EndOff: 8, NameIdx: 1, CallFileIdx: 1, CallLine: 50, ParentIdx: 0},
					},
				},
				{
					AsmSym:   "_deadFn",
					OrigSym:  "example.com/dead.DeadFn",
					GoName:   "example.com/dead.DeadFn",
					FnSize:   8,
					SymIdx:   symIdx("_deadFn"),
					Files:    []string{"/opt/go/src/example.com/dead/dead_only.go"},
					InlNames: []string{"example.com/dead.NeverCalled"},
					Lines:    []LineEntry{{PCOff: 0, FileIdx: 0, Line: 999}},
					InlRanges: []InlinedSite{
						{StartOff: 0, EndOff: 4, NameIdx: 0, CallFileIdx: 0, CallLine: 998, ParentIdx: -1},
					},
				},
				weakRec,
				{
					AsmSym:  "_main",
					OrigSym: "main.main",
					GoName:  "main.main",
					FnSize:  24,
					SymIdx:  symIdx("_main"),
					Files:   []string{"/opt/go/src/main/main.go"},
					Lines:   []LineEntry{{PCOff: 0, FileIdx: 0, Line: 5}},
				},
			}
		} else {
			funcs = []*FuncRecord{weakRec}
		}
		mf.Close()
		patched, err := PatchMachO64(raw, funcs, true)
		if err != nil {
			t.Fatalf("PatchMachO64(%s): %v", objPath, err)
		}
		if err := os.WriteFile(objPath, patched, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	patchObj(obj1Path, true)
	patchObj(obj2Path, false)

	binPath := filepath.Join(dir, "prog")
	if out, err := exec.Command(clang, "-Wl,-dead_strip", "-Wl,-S", "-Wl,-x", obj1Path, obj2Path, "-o", binPath).CombinedOutput(); err != nil {
		t.Fatalf("link Mach-O: %v\n%s", err, out)
	}

	mf, err := macho.Open(binPath)
	if err != nil {
		t.Fatal(err)
	}
	defer mf.Close()
	pclnSec := mf.Section("__llgo_pcln")
	if pclnSec == nil {
		t.Fatal("linked Mach-O missing __llgo_pcln")
	}
	if pclnSec.Seg != "__TEXT" {
		t.Fatalf("__llgo_pcln segment = %q, want __TEXT (read-only)", pclnSec.Seg)
	}
	if pclnSec.Size != 3*EmbeddedEntrySize {
		t.Fatalf("__llgo_pcln size = %d, want %d (deadFn stripped & sharedWeak coalesced)", pclnSec.Size, 3*EmbeddedEntrySize)
	}
	for _, name := range []string{"__llgo_pcln_data", "__llgo_pcln_str"} {
		if sec := mf.Section(name); sec != nil {
			data, _ := sec.Data()
			for _, forbidden := range []string{"DeadFn", "dead_only.go", "NeverCalled"} {
				if bytes.Contains(data, []byte(forbidden)) {
					t.Fatalf("dead-stripped string %q survived in %s", forbidden, name)
				}
			}
		}
	}

	tbl, err := LoadEmbeddedSymbolTable(binPath)
	if err != nil {
		t.Fatalf("LoadEmbeddedSymbolTable(Mach-O): %v", err)
	}
	if len(tbl.Entries) != 3 {
		t.Fatalf("symbol table entries = %d, want 3", len(tbl.Entries))
	}
	var sawLive, sawWeak bool
	for _, e := range tbl.Entries {
		switch e.Payload.GoName {
		case "example.com/pkg.LiveFn":
			sawLive = true
			frames := tbl.Resolve(e.LinkedPC + 4)
			if len(frames) != 3 ||
				frames[0].Func != "example.com/pkg.Leaf" || frames[0].File != "/opt/go/src/example.com/pkg/inl.go" || frames[0].Line != 55 ||
				frames[1].Func != "example.com/pkg.Mid" || frames[1].Line != 50 ||
				frames[2].Func != "example.com/pkg.LiveFn" || frames[2].File != "/opt/go/src/example.com/pkg/live.go" || frames[2].Line != 11 {
				t.Fatalf("LiveFn frames at +4 = %+v", frames)
			}
		case "example.com/pkg.SharedWeak":
			sawWeak = true
			frames := tbl.Resolve(e.LinkedPC)
			if len(frames) != 1 || frames[0].File != "/opt/go/src/example.com/pkg/shared.go" || frames[0].Line != 77 {
				t.Fatalf("SharedWeak frames = %+v", frames)
			}
		case "example.com/dead.DeadFn":
			t.Fatal("deadFn survived in linked Mach-O symbol table")
		}
	}
	if !sawLive || !sawWeak {
		t.Fatalf("missing expected entries: sawLive=%v sawWeak=%v", sawLive, sawWeak)
	}
}

func TestCompactELF64GCSectionsAndSymbolize(t *testing.T) {
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not available")
	}
	lld, err := exec.LookPath("ld.lld")
	if err != nil {
		t.Skip("ld.lld not available")
	}

	for _, tc := range []struct {
		name     string
		target   string
		asm      string
		wantRelA bool
		wantStr  bool
	}{
		{
			name:   "x86_64",
			target: "x86_64-unknown-linux-gnu",
			asm: `
.section .text.liveFn,"ax",@progbits
.globl liveFn
.type liveFn,@function
liveFn:
	nop
	nop
	nop
	nop
	ret
.size liveFn, .-liveFn
.section .text.deadFn,"ax",@progbits
.globl deadFn
.type deadFn,@function
deadFn:
	nop
	ret
.size deadFn, .-deadFn
.section .text._start,"ax",@progbits
.globl _start
.type _start,@function
_start:
	call liveFn
	ret
.size _start, .-_start
`,
			wantRelA: true,
		},
		{
			name:   "aarch64",
			target: "aarch64-unknown-linux-gnu",
			asm: `
.section .text.liveFn,"ax",@progbits
.globl liveFn
.type liveFn,@function
liveFn:
	nop
	nop
	nop
	ret
.size liveFn, .-liveFn
.section .text.deadFn,"ax",@progbits
.globl deadFn
.type deadFn,@function
deadFn:
	nop
	ret
.size deadFn, .-deadFn
.section .text._start,"ax",@progbits
.globl _start
.type _start,@function
_start:
	bl liveFn
	ret
.size _start, .-_start
`,
			wantRelA: true,
		},
		{
			name:   "i386",
			target: "i386-unknown-linux-gnu",
			asm: `
.section .text.liveFn,"ax",@progbits
.globl liveFn
.type liveFn,@function
liveFn:
	nop
	nop
	nop
	nop
	ret
.size liveFn, .-liveFn
.section .text.deadFn,"ax",@progbits
.globl deadFn
.type deadFn,@function
deadFn:
	nop
	ret
.size deadFn, .-deadFn
.section .text._start,"ax",@progbits
.globl _start
.type _start,@function
_start:
	call liveFn
	ret
.size _start, .-_start
`,
			wantRelA: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sPath := filepath.Join(dir, "elf.s")
			oPath := filepath.Join(dir, "elf.o")
			if err := os.WriteFile(sPath, []byte(tc.asm), 0o644); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command(clang, "--target="+tc.target, "-c", sPath, "-o", oPath).CombinedOutput(); err != nil {
				t.Fatalf("assemble %s: %v\n%s", tc.name, err, out)
			}
			raw, err := os.ReadFile(oPath)
			if err != nil {
				t.Fatal(err)
			}
			ef, err := elf.NewFile(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			syms, err := ef.Symbols()
			if err != nil {
				t.Fatal(err)
			}
			findSym := func(name string) (uint32, int) {
				for i, s := range syms {
					if s.Name == name {
						return uint32(i + 1), int(s.Section)
					}
				}
				t.Fatalf("missing ELF symbol %s", name)
				return 0, 0
			}
			liveIdx, liveSec := findSym("liveFn")
			deadIdx, deadSec := findSym("deadFn")
			startIdx, startSec := findSym("_start")
			ef.Close()

			funcs := []*FuncRecord{
				{
					AsmSym:     "liveFn",
					OrigSym:    "example.com/elfpkg.LiveFn",
					GoName:     "example.com/elfpkg.LiveFn",
					FnSize:     16,
					SymIdx:     liveIdx,
					FuncSecIdx: liveSec,
					Files:      []string{"/opt/go/src/example.com/elfpkg/live.go", "/opt/go/src/example.com/elfpkg/inl.go"},
					InlNames:   []string{"example.com/elfpkg.InlCallee"},
					Lines:      []LineEntry{{PCOff: 0, FileIdx: 0, Line: 12}, {PCOff: 4, FileIdx: 1, Line: 88}},
					InlRanges:  []InlinedSite{{StartOff: 4, EndOff: 8, NameIdx: 0, CallFileIdx: 0, CallLine: 13, ParentIdx: -1}},
				},
				{
					AsmSym:     "deadFn",
					OrigSym:    "example.com/dead.DeadFn",
					GoName:     "example.com/dead.DeadFn",
					FnSize:     8,
					SymIdx:     deadIdx,
					FuncSecIdx: deadSec,
					Files:      []string{"/opt/go/src/example.com/dead/dead_elf.go"},
					Lines:      []LineEntry{{PCOff: 0, FileIdx: 0, Line: 999}},
				},
				{
					AsmSym:     "_start",
					OrigSym:    "main.main",
					GoName:     "main.main",
					FnSize:     8,
					SymIdx:     startIdx,
					FuncSecIdx: startSec,
					Files:      []string{"/opt/go/src/main/start.go"},
					Lines:      []LineEntry{{PCOff: 0, FileIdx: 0, Line: 1}},
				},
			}
			patched, err := PatchELF(raw, funcs, true)
			if err != nil {
				t.Fatalf("PatchELF(%s): %v", tc.name, err)
			}
			pef, err := elf.NewFile(bytes.NewReader(patched))
			if err != nil {
				t.Fatal(err)
			}
			strSec := pef.Section(".rodata.llgo_pcln_str")
			if strSec == nil {
				t.Fatalf("%s missing .rodata.llgo_pcln_str", tc.name)
			}
			if tc.wantRelA && (strSec.Flags&(elf.SHF_MERGE|elf.SHF_STRINGS) != (elf.SHF_MERGE|elf.SHF_STRINGS) || strSec.Entsize != 1) {
				t.Fatalf("%s .rodata.llgo_pcln_str flags=%#x entsize=%d", tc.name, strSec.Flags, strSec.Entsize)
			}
			pef.Close()

			if err := os.WriteFile(oPath, patched, 0o644); err != nil {
				t.Fatal(err)
			}
			binPath := filepath.Join(dir, "elfprog")
			if out, err := exec.Command(lld, "--gc-sections", "-pie", "-e", "_start", oPath, "-o", binPath).CombinedOutput(); err != nil {
				t.Fatalf("ld.lld %s --gc-sections -pie: %v\n%s", tc.name, err, out)
			}
			lef, err := elf.Open(binPath)
			if err != nil {
				t.Fatal(err)
			}
			if sec := lef.Section("llgo_pcln"); sec == nil || sec.Flags&elf.SHF_WRITE != 0 || sec.Size != 2*EmbeddedEntrySize {
				lef.Close()
				t.Fatalf("%s linked llgo_pcln unexpected: %+v", tc.name, sec)
			}
			for _, sec := range lef.Sections {
				if sec.Type == elf.SHT_RELA || sec.Type == elf.SHT_REL {
					if data, rerr := sec.Data(); rerr == nil && len(data) > 0 {
						lef.Close()
						t.Fatalf("%s linked PIE unexpectedly emitted dynamic relocs in %s (%d bytes)", tc.name, sec.Name, len(data))
					}
				}
			}
			lef.Close()
			if tc.name != "i386" {
				soPath := filepath.Join(dir, "elflib.so")
				if out, err := exec.Command(lld, "--gc-sections", "-shared", oPath, "-o", soPath).CombinedOutput(); err != nil {
					t.Fatalf("ld.lld %s -shared failed (preemptible sym in RO llgo_pcln?): %v\n%s", tc.name, err, out)
				}
			}
			tbl, err := LoadEmbeddedSymbolTable(binPath)
			if err != nil {
				t.Fatalf("LoadEmbeddedSymbolTable(%s): %v", tc.name, err)
			}
			if len(tbl.Entries) != 2 {
				t.Fatalf("%s symbol entries = %d, want 2 (deadFn stripped)", tc.name, len(tbl.Entries))
			}
			var sawLive bool
			for _, e := range tbl.Entries {
				if e.Payload.GoName == "example.com/dead.DeadFn" {
					t.Fatalf("%s deadFn survived --gc-sections", tc.name)
				}
				if e.Payload.GoName == "example.com/elfpkg.LiveFn" {
					sawLive = true
					frames := tbl.Resolve(e.LinkedPC + 4)
					if len(frames) != 2 ||
						frames[0].Func != "example.com/elfpkg.InlCallee" || frames[0].File != "/opt/go/src/example.com/elfpkg/inl.go" || frames[0].Line != 88 ||
						frames[1].Func != "example.com/elfpkg.LiveFn" || frames[1].File != "/opt/go/src/example.com/elfpkg/live.go" || frames[1].Line != 13 {
						t.Fatalf("%s LiveFn frames = %+v", tc.name, frames)
					}
				}
			}
			if !sawLive {
				t.Fatalf("%s missing LiveFn in linked ELF symbol table", tc.name)
			}
		})
	}
}

func TestCompactCOFFOptRefAndSymbolize(t *testing.T) {
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not available")
	}
	lldLink, err := exec.LookPath("lld-link")
	if err != nil {
		t.Skip("lld-link not available")
	}

	for _, tc := range []struct {
		name   string
		target string
		entry  string
		asm    string
	}{
		{
			name:   "amd64",
			target: "x86_64-pc-windows-msvc",
			entry:  "mainCRTStartup",
			asm: `
.section .text$liveFn,"xr",one_only,liveFn
.globl liveFn
liveFn:
	nop
	nop
	nop
	nop
	ret
.section .text$deadFn,"xr",one_only,deadFn
.globl deadFn
deadFn:
	nop
	ret
.section .text$mainCRTStartup,"xr",one_only,mainCRTStartup
.globl mainCRTStartup
mainCRTStartup:
	call liveFn
	ret
`,
		},
		{
			name:   "arm64",
			target: "aarch64-pc-windows-msvc",
			entry:  "mainCRTStartup",
			asm: `
.section .text$liveFn,"xr",one_only,liveFn
.globl liveFn
liveFn:
	nop
	nop
	nop
	ret
.section .text$deadFn,"xr",one_only,deadFn
.globl deadFn
deadFn:
	nop
	ret
.section .text$mainCRTStartup,"xr",one_only,mainCRTStartup
.globl mainCRTStartup
mainCRTStartup:
	bl liveFn
	ret
`,
		},
		{
			name:   "i386",
			target: "i386-pc-windows-msvc",
			entry:  "mainCRTStartup",
			asm: `
.section .text$liveFn,"xr",one_only,_liveFn
.globl _liveFn
_liveFn:
	nop
	nop
	nop
	nop
	ret
.section .text$deadFn,"xr",one_only,_deadFn
.globl _deadFn
_deadFn:
	nop
	ret
.section .text$mainCRTStartup,"xr",one_only,_mainCRTStartup
.globl _mainCRTStartup
_mainCRTStartup:
	call _liveFn
	ret
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sPath := filepath.Join(dir, "win.s")
			oPath := filepath.Join(dir, "win.obj")
			if err := os.WriteFile(sPath, []byte(tc.asm), 0o644); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command(clang, "--target="+tc.target, "-c", sPath, "-o", oPath).CombinedOutput(); err != nil {
				t.Fatalf("assemble COFF %s: %v\n%s", tc.name, err, out)
			}
			raw, err := os.ReadFile(oPath)
			if err != nil {
				t.Fatal(err)
			}
			pf, err := pe.NewFile(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			symPrefix := ""
			if tc.name == "i386" {
				symPrefix = "_"
			}
			findSym := func(name string) (uint32, int) {
				symOff := int(pf.FileHeader.PointerToSymbolTable)
				for idx := 0; idx < int(pf.FileHeader.NumberOfSymbols); {
					ent := raw[symOff+idx*18 : symOff+(idx+1)*18]
					var sname string
					if binary.LittleEndian.Uint32(ent[0:4]) == 0 {
						strOff := binary.LittleEndian.Uint32(ent[4:8])
						strBase := symOff + int(pf.FileHeader.NumberOfSymbols)*18 + int(strOff)
						end := strBase
						for end < len(raw) && raw[end] != 0 {
							end++
						}
						sname = string(raw[strBase:end])
					} else {
						sname = strings.TrimRight(string(ent[0:8]), "\x00")
					}
					if sname == name {
						return uint32(idx), int(binary.LittleEndian.Uint16(ent[12:14]))
					}
					idx += 1 + int(ent[17])
				}
				t.Fatalf("missing COFF symbol %s", name)
				return 0, 0
			}
			liveIdx, liveSec := findSym(symPrefix + "liveFn")
			deadIdx, deadSec := findSym(symPrefix + "deadFn")
			mainIdx, mainSec := findSym(symPrefix + "mainCRTStartup")
			pf.Close()

			funcs := []*FuncRecord{
				{
					AsmSym:     symPrefix + "liveFn",
					OrigSym:    "example.com/winpkg.LiveFn",
					GoName:     "example.com/winpkg.LiveFn",
					FnSize:     16,
					SymIdx:     liveIdx,
					FuncSecIdx: liveSec,
					IsCOMDAT:   true,
					Files:      []string{"/opt/go/src/example.com/winpkg/live.go", "/opt/go/src/example.com/winpkg/inl.go"},
					InlNames:   []string{"example.com/winpkg.InlCallee"},
					Lines:      []LineEntry{{PCOff: 0, FileIdx: 0, Line: 21}, {PCOff: 4, FileIdx: 1, Line: 64}},
					InlRanges:  []InlinedSite{{StartOff: 4, EndOff: 8, NameIdx: 0, CallFileIdx: 0, CallLine: 22, ParentIdx: -1}},
				},
				{
					AsmSym:     symPrefix + "deadFn",
					OrigSym:    "example.com/dead.DeadFn",
					GoName:     "example.com/dead.DeadFn",
					FnSize:     8,
					SymIdx:     deadIdx,
					FuncSecIdx: deadSec,
					IsCOMDAT:   true,
					Files:      []string{"/opt/go/src/example.com/dead/dead_win.go"},
					Lines:      []LineEntry{{PCOff: 0, FileIdx: 0, Line: 999}},
				},
				{
					AsmSym:     symPrefix + "mainCRTStartup",
					OrigSym:    "main.main",
					GoName:     "main.main",
					FnSize:     8,
					SymIdx:     mainIdx,
					FuncSecIdx: mainSec,
					IsCOMDAT:   true,
					Files:      []string{"/opt/go/src/main/win.go"},
					Lines:      []LineEntry{{PCOff: 0, FileIdx: 0, Line: 3}},
				},
			}
			patched, err := PatchCOFF(raw, funcs, true)
			if err != nil {
				t.Fatalf("PatchCOFF(%s): %v", tc.name, err)
			}
			ppf, err := pe.NewFile(bytes.NewReader(patched))
			if err != nil {
				t.Fatal(err)
			}
			for _, sec := range ppf.Sections {
				if sec.Name == ".rdata" && sec.NumberOfRelocations != 0 {
					t.Fatalf("COFF %s compact .rdata has %d relocations, want 0", tc.name, sec.NumberOfRelocations)
				}
			}
			ppf.Close()

			if err := os.WriteFile(oPath, patched, 0o644); err != nil {
				t.Fatal(err)
			}
			exePath := filepath.Join(dir, "winprog.exe")
			linkArgs := []string{"/OPT:REF", "/ENTRY:" + tc.entry, "/SUBSYSTEM:CONSOLE", "/NODEFAULTLIB", "/OUT:" + exePath, oPath}
			if tc.name == "i386" {
				linkArgs = append([]string{"/SAFESEH:NO"}, linkArgs...)
			}
			if out, err := exec.Command(lldLink, linkArgs...).CombinedOutput(); err != nil {
				t.Fatalf("lld-link %s /OPT:REF: %v\n%s", tc.name, err, out)
			}
			if epf, perr := pe.Open(exePath); perr == nil {
				if epf.Section(".reloc") != nil {
					epf.Close()
					t.Fatalf("PE %s unexpectedly emitted .reloc base relocations for REL32 .llgo_pcln", tc.name)
				}
				epf.Close()
			}
			tbl, err := LoadEmbeddedSymbolTable(exePath)
			if err != nil {
				if epf, perr := pe.Open(exePath); perr == nil {
					var names []string
					for _, s := range epf.Sections {
						names = append(names, s.Name)
					}
					epf.Close()
					t.Fatalf("LoadEmbeddedSymbolTable(PE %s): %v (sections=%v)", tc.name, err, names)
				}
				t.Fatalf("LoadEmbeddedSymbolTable(PE %s): %v", tc.name, err)
			}
			if len(tbl.Entries) != 2 {
				t.Fatalf("PE %s symbol entries = %d, want 2 (deadFn stripped)", tc.name, len(tbl.Entries))
			}
			var sawLive bool
			for _, e := range tbl.Entries {
				if e.Payload.GoName == "example.com/dead.DeadFn" {
					t.Fatalf("PE %s deadFn survived /OPT:REF", tc.name)
				}
				if e.Payload.GoName == "example.com/winpkg.LiveFn" {
					sawLive = true
					frames := tbl.Resolve(e.LinkedPC + 4)
					if len(frames) != 2 ||
						frames[0].Func != "example.com/winpkg.InlCallee" || frames[0].File != "/opt/go/src/example.com/winpkg/inl.go" || frames[0].Line != 64 ||
						frames[1].Func != "example.com/winpkg.LiveFn" || frames[1].File != "/opt/go/src/example.com/winpkg/live.go" || frames[1].Line != 22 {
						t.Fatalf("PE %s LiveFn frames = %+v", tc.name, frames)
					}
				}
			}
			if !sawLive {
				t.Fatalf("PE %s missing LiveFn in linked symbol table", tc.name)
			}
		})
	}
}
