package llvm

import (
	"debug/pe"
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

// TestExtractPCLNSyntheticObjectsNoClang exercises Mach-O, ELF64 (with COMDAT
// and RELA), COFF AMD64/ARM64 (with COMDAT and relocs), and DWARF inline tree
// extraction purely in-process with zero external clang dependency.
func TestExtractPCLNSyntheticObjectsNoClang(t *testing.T) {
	tmp := t.TempDir()

	// 1. Mach-O
	machoSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("resolve darwin/arm64: %v", err)
	}
	machoRT, _ := resolveTarget(machoSpec, 8)
	machoPath := filepath.Join(tmp, "synth.macho.o")
	writeSyntheticMachO(t, machoPath)
	funcs, err := extractPCLNFromObject(machoPath, machoRT, buildSynthObjTestCGU(machoSpec))
	if err != nil {
		t.Fatalf("extractPCLNFromObject(macho): %v", err)
	}
	assertExtractedSynthPCLN(t, "macho", funcs)

	// 2. ELF64 with SHT_GROUP COMDAT + .rela.debug_*
	elfSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve linux/amd64: %v", err)
	}
	elfRT, _ := resolveTarget(elfSpec, 8)
	elfPath := filepath.Join(tmp, "synth.elf.o")
	writeSyntheticELF64(t, elfPath)
	funcs, err = extractPCLNFromObject(elfPath, elfRT, buildSynthObjTestCGU(elfSpec))
	if err != nil {
		t.Fatalf("extractPCLNFromObject(elf): %v", err)
	}
	assertExtractedSynthPCLN(t, "elf", funcs)

	// 3. COFF AMD64 & ARM64 with IMAGE_SCN_LNK_COMDAT + relocs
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
		funcs, err = extractPCLNFromObject(coffPath, winRT, buildSynthObjTestCGU(winSpec))
		if err != nil {
			t.Fatalf("extractPCLNFromObject(coff/%s): %v", tc.goarch, err)
		}
		assertExtractedSynthPCLN(t, "coff_"+tc.goarch, funcs)
	}

	// Error / empty branches.
	emptyCGU := lir.NewCGU("empty", 8)
	if recs, err := extractPCLNFromObject(elfPath, elfRT, emptyCGU); err != nil || len(recs) != 0 {
		t.Fatalf("empty CGU = (%v, %v), want nil", recs, err)
	}
	if _, err := extractPCLNMachO(filepath.Join(tmp, "missing.o"), map[string]cguFuncMeta{"a": {}}); err == nil {
		t.Fatal("expected error for missing Mach-O")
	}
	if _, err := extractPCLNELF(filepath.Join(tmp, "missing.o"), map[string]cguFuncMeta{"a": {}}); err == nil {
		t.Fatal("expected error for missing ELF")
	}
	if _, err := extractPCLNCOFF(filepath.Join(tmp, "missing.o"), map[string]cguFuncMeta{"a": {}}); err == nil {
		t.Fatal("expected error for missing COFF")
	}
}

// TestCompileObjectWithPCLNFakeClang exercises CompileCGU, compileObjectWithPCLN,
// and the non-PCLN compileWithClang branch on Unix without requiring a real clang.
func TestCompileObjectWithPCLNFakeClang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake clang helper requires unix")
	}
	tmp := t.TempDir()
	elfPath := filepath.Join(tmp, "fixture.elf.o")
	writeSyntheticELF64(t, elfPath)

	fakeClang := filepath.Join(tmp, "fake-clang")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "clang version 22.1.0"
  exit 0
fi
if [ "$1" = "-###" ]; then
  printf '"%%s" "-cc1" "-S" "-o" "__LLGO_CC1_OUT_SENTINEL__" "-x" "ir" "-"\n' %q >&2
  exit 0
fi
if [ -n "$LLGO_FAKE_FAIL" ]; then
  echo "simulated clang error" >&2
  exit 1
fi
mode=""
out=""
in=""
is_cc1=""
while [ $# -gt 0 ]; do
  case "$1" in
    -cc1) is_cc1="1"; shift ;;
    -S) mode="S"; shift ;;
    -c) mode="${mode:-c}"; shift ;;
    -emit-llvm) mode="bc"; shift ;;
    -o) out="$2"; shift 2 ;;
    -x) shift 2 ;;
    *) in="$1"; shift ;;
  esac
done
if [ "$mode" = "S" ]; then
  cat > "$out" <<ASM
	# cc1=$is_cc1
	.text
	.file 1 "/tmp/test_obj.go"
	.loc 1 52 0
	.globl "example.com/objtest.Caller"
"example.com/objtest.Caller":
	ret
	.section .debug_info,"",%%progbits
	.byte 1,2,3
ASM
  exit 0
fi
if [ "$mode" = "bc" ]; then
  printf "FAKEBC" > "$out"
  exit 0
fi
case "$out" in
  */tmp.o) cp %q "$out" ;;
  *) if [ -f "$in" ]; then cp "$in" "$out"; else printf "FAKEOBJ" > "$out"; fi ;;
esac
`, fakeClang, elfPath)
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
	asmNoG := string(outNoG.Object)
	if strings.Contains(asmNoG, ".debug_info") || !strings.Contains(asmNoG, `llgo_pcln,"ao",%progbits`) {
		t.Fatalf("unexpected non-debug PCLN output:\n%s", asmNoG)
	}
	if string(outNoG.Bitcode) != "FAKEBC" {
		t.Fatalf("bitcode = %q, want FAKEBC", string(outNoG.Bitcode))
	}

	// 1b. Second call after background probe finishes hits direct -cc1 fast path!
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
	if !strings.Contains(string(outCC1.Object), "# cc1=1") || !strings.Contains(string(outCC1.Object), `llgo_pcln,"ao",%progbits`) {
		t.Fatalf("expected direct -cc1 fast path for PCLN -S, got:\n%s", string(outCC1.Object))
	}

	// 2. PCLN with -g: retains .debug_info and appends llgo_pcln asm.
	outWithG, err := be.CompileCGU(cgu, backend.Options{
		Target:     linuxSpec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
		DebugInfo:  true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(with -g): %v", err)
	}
	asmWithG := string(outWithG.Object)
	if !strings.Contains(asmWithG, ".debug_info") || !strings.Contains(asmWithG, `llgo_pcln,"ao",%progbits`) {
		t.Fatalf("unexpected debug PCLN output:\n%s", asmWithG)
	}

	// 3. Non-PCLN target (wasip1/wasm): exercises !wantPCLN -> compileWithClang.
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("resolve wasip1/wasm: %v", err)
	}
	outWasm, err := be.CompileCGU(buildSynthObjTestCGU(wasmSpec), backend.Options{
		Target:     wasmSpec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(wasm): %v", err)
	}
	if string(outWasm.Object) != "FAKEOBJ" {
		t.Fatalf("wasm object = %q, want FAKEOBJ", string(outWasm.Object))
	}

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
