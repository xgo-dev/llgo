package llvm_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func hostTargetSpec() *target.Spec {
	return &target.Spec{
		GOOS:   runtime.GOOS,
		GOARCH: runtime.GOARCH,
	}
}

func hostAddrSize() int64 {
	if ^uintptr(0)>>63 == 1 {
		return 8
	}
	return 4
}

func isValidBitcode(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	// Raw LLVM bitcode magic: 'B', 'C', 0xC0, 0xDE.
	if b[0] == 'B' && b[1] == 'C' && b[2] == 0xC0 && b[3] == 0xDE {
		return true
	}
	// Darwin bitcode wrapper magic (0x0B17C0DE little-endian: DE C0 17 0B),
	// followed by a 20-byte header with uint32 offset to raw BC\xc0\xde payload.
	if len(b) >= 24 && b[0] == 0xDE && b[1] == 0xC0 && b[2] == 0x17 && b[3] == 0x0B {
		off := binary.LittleEndian.Uint32(b[8:12])
		if uint64(off)+4 <= uint64(len(b)) {
			p := b[off : off+4]
			return p[0] == 'B' && p[1] == 'C' && p[2] == 0xC0 && p[3] == 0xDE
		}
	}
	return false
}
func TestBackendIDFingerprintAndLifecycle(t *testing.T) {
	b1, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New(default) failed: %v", err)
	}
	b2, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New(default #2) failed: %v", err)
	}
	b3, err := llvm.New(llvm.Config{ExtraArgs: []string{"-fomit-frame-pointer"}})
	if err != nil {
		t.Fatalf("llvm.New(extra args) failed: %v", err)
	}
	defer b2.Close()
	defer b3.Close()

	if got := b1.ID(); got != "llvm-ir" {
		t.Fatalf("ID() = %q, want %q", got, "llvm-ir")
	}
	fp1 := b1.Fingerprint()
	if fp1 == ([32]byte{}) {
		t.Fatal("Fingerprint() must be non-zero")
	}
	if fp1 != b2.Fingerprint() {
		t.Fatalf("Fingerprint() not stable across equivalent sessions: %x vs %x", fp1, b2.Fingerprint())
	}
	if fp1 == b3.Fingerprint() {
		t.Fatal("Fingerprint() must change when Config.ExtraArgs changes")
	}

	if _, err := llvm.New(llvm.Config{ClangPath: "/nonexistent/llgo-missing-clang"}); err == nil {
		t.Fatal("expected New with nonexistent explicit ClangPath to fail")
	}

	// Close is idempotent and prevents subsequent CompileCGU calls.
	if err := b1.Close(); err != nil {
		t.Fatalf("Close #1 failed: %v", err)
	}
	if err := b1.Close(); err != nil {
		t.Fatalf("Close #2 failed: %v", err)
	}
	cgu := lir.NewCGU("closed.test", 8)
	if _, err := b1.CompileCGU(cgu, backend.Options{EmitIR: true}); err == nil {
		t.Fatal("expected CompileCGU on closed Backend to fail")
	}
}

func TestCGUVerifyRejection(t *testing.T) {
	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()

	t.Run("nil_cgu", func(t *testing.T) {
		if _, err := b.CompileCGU(nil, backend.Options{EmitIR: true}); err == nil {
			t.Fatal("expected error for nil CGU")
		}
	})

	t.Run("invalid_global_type_id", func(t *testing.T) {
		cgu := lir.NewCGU("bad.global", 8)
		cgu.Globals = append(cgu.Globals, lir.Global{Sym: "bad.g", TypeID: lir.TypeID(99)})
		if _, err := b.CompileCGU(cgu, backend.Options{EmitIR: true}); err == nil {
			t.Fatal("expected CGU.Verify() rejection for invalid global TypeID")
		}
	})

	t.Run("invalid_invoke_missing_landingpad", func(t *testing.T) {
		cgu := lir.NewCGU("bad.invoke", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		f := cgu.AddFunc(lir.FuncSpec{Sym: "bad.Invoke"})
		b0 := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()
		call := f.AddValue(b0, lir.OpCall, voidT, 0, "ext.Throw")
		f.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{call}, []ssa.BlockID{bNorm, bUnw})
		f.SetBlock(bNorm, lir.BlockRet, nil, nil)
		f.SetBlock(bUnw, lir.BlockUnreachable, nil, nil)
		if _, err := b.CompileCGU(cgu, backend.Options{EmitIR: true}); err == nil {
			t.Fatal("expected CGU.Verify() rejection for unwind block missing OpLandingPad")
		}
	})

	t.Run("phi_after_non_phi", func(t *testing.T) {
		cgu := lir.NewCGU("bad.phi.order", 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "bad.PhiOrder",
			Sig: lir.FuncSig{Results: []lir.TypeID{i64}},
		})
		b0 := f.AddBlock()
		b1 := f.AddBlock()
		c1 := f.AddValue(b0, lir.OpConstInt, i64, 1, "")
		f.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{b1})
		_ = f.AddValue(b1, lir.OpIAdd, i64, 0, "", c1, c1)
		phi := f.AddValue(b1, lir.OpPhi, i64, 0, "", c1)
		f.SetBlock(b1, lir.BlockRet, []ssa.ValueID{phi}, nil)
		if _, err := b.CompileCGU(cgu, backend.Options{EmitIR: true}); err == nil {
			t.Fatal("expected CGU.Verify() rejection for OpPhi after non-Phi instruction")
		}
	})

	t.Run("overlapping_relocations", func(t *testing.T) {
		cgu := lir.NewCGU("bad.reloc.overlap", 8)
		i8 := cgu.AddType(lir.PhysI8, 1, 1)
		arr16 := cgu.AddArrayType(i8, 16)
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:    "bad.overlap",
			TypeID: arr16,
			Data:   make([]byte, 16),
			Relocs: []lir.Reloc{
				{Offset: 0, Sym: "a", Kind: llvm.RelocAbsPtr},
				{Offset: 4, Sym: "b", Kind: llvm.RelocAbsPtr},
			},
		})
		if _, err := b.CompileCGU(cgu, backend.Options{EmitIR: true}); err == nil {
			t.Fatal("expected error for overlapping relocations in global")
		}
	})
}

func TestTargetTriplesAndDataLayouts(t *testing.T) {
	cases := []struct {
		name           string
		addrSize       int64
		spec           *target.Spec
		wantTriple     string
		wantDataLayout string
	}{
		{
			name:           "darwin_arm64",
			addrSize:       8,
			spec:           &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
			wantTriple:     `target triple = "aarch64-apple-macosx"`,
			wantDataLayout: `target datalayout = "e-m:o-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-n32:64-S128-Fn32"`,
		},
		{
			name:           "darwin_amd64",
			addrSize:       8,
			spec:           &target.Spec{GOOS: "darwin", GOARCH: "amd64"},
			wantTriple:     `target triple = "x86_64-apple-macosx"`,
			wantDataLayout: `target datalayout = "e-m:o-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-f80:128-n8:16:32:64-S128"`,
		},
		{
			name:           "linux_amd64",
			addrSize:       8,
			spec:           &target.Spec{GOOS: "linux", GOARCH: "amd64"},
			wantTriple:     `target triple = "x86_64-unknown-linux-gnu"`,
			wantDataLayout: `target datalayout = "e-m:e-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-f80:128-n8:16:32:64-S128"`,
		},
		{
			name:           "linux_arm64",
			addrSize:       8,
			spec:           &target.Spec{GOOS: "linux", GOARCH: "arm64"},
			wantTriple:     `target triple = "aarch64-unknown-linux-gnu"`,
			wantDataLayout: `target datalayout = "e-m:e-p270:32:32-p271:32:32-p272:64:64-i8:8:32-i16:16:32-i64:64-i128:128-n32:64-S128-Fn32"`,
		},
		{
			name:           "linux_386",
			addrSize:       4,
			spec:           &target.Spec{GOOS: "linux", GOARCH: "386"},
			wantTriple:     `target triple = "i686-unknown-linux-gnu"`,
			wantDataLayout: `target datalayout = "e-m:e-p:32:32-p270:32:32-p271:32:32-p272:64:64-i128:128-f64:32:64-f80:32-n8:16:32-S128"`,
		},
		{
			name:           "wasip1_wasm",
			addrSize:       4,
			spec:           &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
			wantTriple:     `target triple = "wasm32-unknown-wasip1"`,
			wantDataLayout: `target datalayout = "e-m:e-p:32:32-p10:8:8-p20:8:8-i64:64-i128:128-n32:64-S128-ni:1:10:20"`,
		},
		{
			name:           "js_wasm_emscripten_mem64",
			addrSize:       8,
			spec:           &target.Spec{GOOS: "js", GOARCH: "wasm", WasmProfile: "j64", WasmProvider: "emscripten"},
			wantTriple:     `target triple = "wasm64-unknown-emscripten"`,
			wantDataLayout: `target datalayout = "e-m:e-p:64:64-p10:8:8-p20:8:8-i64:64-i128:128-f128:64-n32:64-S128-ni:1:10:20"`,
		},
		{
			name:           "windows_amd64",
			addrSize:       8,
			spec:           &target.Spec{GOOS: "windows", GOARCH: "amd64"},
			wantTriple:     `target triple = "x86_64-pc-windows-msvc"`,
			wantDataLayout: `target datalayout = "e-m:w-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-f80:128-n8:16:32:64-S128"`,
		},
		{
			name:           "embedded_thumbv7em",
			addrSize:       4,
			spec:           &target.Spec{Triple: "thumbv7em-none-eabihf"},
			wantTriple:     `target triple = "thumbv7em-none-eabihf"`,
			wantDataLayout: `target datalayout = "e-m:e-p:32:32-Fi8-i64:64-v128:64:128-a:0:32-n32-S64"`,
		},
	}

	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cgu := lir.NewCGU("target."+tc.name, tc.addrSize)
			out, err := b.CompileCGU(cgu, backend.Options{Target: tc.spec, EmitIR: true})
			if err != nil {
				t.Fatalf("CompileCGU failed: %v", err)
			}
			assertContainsAll(t, out.IR, tc.wantTriple, tc.wantDataLayout)
		})
	}
}
func TestEndToEndNativeCompileLinkAndExecute(t *testing.T) {
	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() == "" {
		t.Skip("clang not found on PATH; skipping native compile/link/execute integration test")
	}
	if maj := b.ClangMajorVersion(); maj > 0 && maj < 16 {
		t.Skipf("clang major version %d (%q) is below minimum supported LLVM 16; skipping", maj, b.ClangVersion())
	}

	addrSize := hostAddrSize()
	cgu := lir.NewCGU("e2e.native", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)

	msg := []byte("llgo-llvm-ok\x00")
	msgT := cgu.AddArrayType(i8, int64(len(msg)))
	tblT := cgu.AddArrayType(i8, addrSize+8)

	var seedBytes [8]byte
	binary.LittleEndian.PutUint64(seedBytes[:], 17)

	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     "e2e.banner",
			TypeID:  msgT,
			Linkage: lir.LinkPrivate,
			Const:   true,
			Align:   1,
			Data:    msg,
		},
		lir.Global{
			Sym:     "e2e.dispatchTable",
			TypeID:  tblT,
			Linkage: lir.LinkInternal,
			Const:   true,
			Align:   int32(addrSize),
			Data:    append(make([]byte, addrSize), seedBytes[:]...),
			Relocs: []lir.Reloc{
				{Offset: 0, Sym: "e2e.helper$sum", Kind: llvm.RelocAbsPtr},
			},
		},
	)

	// External libc puts(const char*) -> int.
	_ = cgu.AddFunc(lir.FuncSpec{
		Sym: "puts",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}},
			Results: []lir.TypeID{i32},
		},
		Linkage: lir.LinkExternal,
	})

	// Internal helper: computes sum_{k=0..n-1} k + seed, using stack allocs and a loop.
	// With n=5 and seed=17: sum = (0+1+2+3+4) + 17 = 27.
	helper := cgu.AddFunc(lir.FuncSpec{
		Sym: "e2e.helper$sum",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64}, {TypeID: i64}},
			Results: []lir.TypeID{i64},
		},
		Linkage: lir.LinkInternal,
	})
	hbEntry := helper.AddBlock()
	hbLoop := helper.AddBlock()
	hbBody := helper.AddBlock()
	hbDone := helper.AddBlock()

	hn := helper.AddValue(hbEntry, lir.OpParam, i64, 0, "")
	hSeed := helper.AddValue(hbEntry, lir.OpParam, i64, 1, "")
	hZero := helper.AddValue(hbEntry, lir.OpConstInt, i64, 0, "")
	hOne := helper.AddValue(hbEntry, lir.OpConstInt, i64, 1, "")
	hIdxSlot := helper.AddValue(hbEntry, lir.OpStackAlloc, ptrT, 8, "")
	hAccSlot := helper.AddValue(hbEntry, lir.OpStackAlloc, ptrT, 8, "")
	_ = helper.AddValue(hbEntry, lir.OpStore, voidT, 8, "", hIdxSlot, hZero)
	_ = helper.AddValue(hbEntry, lir.OpStore, voidT, 8, "", hAccSlot, hSeed)
	helper.SetBlock(hbEntry, lir.BlockPlain, nil, []ssa.BlockID{hbLoop})

	hIdx := helper.AddValue(hbLoop, lir.OpLoad, i64, 8, "", hIdxSlot)
	hCond := helper.AddValue(hbLoop, lir.OpICmp, i1, int64(llvm.ICmpSLT), "", hIdx, hn)
	helper.SetBlock(hbLoop, lir.BlockIf, []ssa.ValueID{hCond}, []ssa.BlockID{hbBody, hbDone})

	hAcc := helper.AddValue(hbBody, lir.OpLoad, i64, 8, "", hAccSlot)
	hNewAcc := helper.AddValue(hbBody, lir.OpIAdd, i64, 0, "", hAcc, hIdx)
	hNextIdx := helper.AddValue(hbBody, lir.OpIAdd, i64, 0, "", hIdx, hOne)
	_ = helper.AddValue(hbBody, lir.OpStore, voidT, 8, "", hAccSlot, hNewAcc)
	_ = helper.AddValue(hbBody, lir.OpStore, voidT, 8, "", hIdxSlot, hNextIdx)
	helper.SetBlock(hbBody, lir.BlockPlain, nil, []ssa.BlockID{hbLoop})

	hFinal := helper.AddValue(hbDone, lir.OpLoad, i64, 8, "", hAccSlot)
	helper.SetBlock(hbDone, lir.BlockRet, []ssa.ValueID{hFinal}, nil)

	// PreserveMost helper adding 11 + popcount(0xF) = 15 (27 + 15 = 42!).
	bonus := cgu.AddFunc(lir.FuncSpec{
		Sym: "e2e.bonus$pm",
		Sig: lir.FuncSig{
			CallConv: lir.CCPreserveMost,
			Params:   []lir.ParamSpec{{TypeID: i64}},
			Results:  []lir.TypeID{i64},
		},
		Linkage: lir.LinkInternal,
		Attr:    lir.AttrNoInline | lir.AttrNoUnwind,
	})
	bb0 := bonus.AddBlock()
	bArg := bonus.AddValue(bb0, lir.OpParam, i64, 0, "")
	bMask := bonus.AddValue(bb0, lir.OpConstInt, i64, 0x0F, "")
	bPop := bonus.AddValue(bb0, lir.OpHWIntrinsic, i64, int64(llvm.HWCtpop), "", bMask) // 4
	bConst11 := bonus.AddValue(bb0, lir.OpConstInt, i64, 11, "")
	bSum1 := bonus.AddValue(bb0, lir.OpIAdd, i64, 0, "", bArg, bConst11)
	bSum2 := bonus.AddValue(bb0, lir.OpIAdd, i64, 0, "", bSum1, bPop)
	bonus.SetBlock(bb0, lir.BlockRet, []ssa.ValueID{bSum2}, nil)

	// main() -> i32:
	//  1. Prints banner via puts.
	//  2. Loads helper fn ptr at e2e.dispatchTable[0] and seed at e2e.dispatchTable[addrSize].
	//  3. Calls helper indirectly -> 27.
	//  4. Calls preserve_mostcc bonus(27) -> 42.
	//  5. Returns 42 as process exit status.
	mainFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "main",
		Sig: lir.FuncSig{
			Results: []lir.TypeID{i32},
		},
		Linkage: lir.LinkExternal,
	})
	mb0 := mainFn.AddBlock()
	bannerPtr := mainFn.AddValue(mb0, lir.OpSymAddr, ptrT, 0, "e2e.banner")
	_ = mainFn.AddValue(mb0, lir.OpCall, voidT, 0, "puts", bannerPtr)

	tblPtr := mainFn.AddValue(mb0, lir.OpSymAddr, ptrT, 0, "e2e.dispatchTable")
	fnPtr := mainFn.AddValue(mb0, lir.OpLoad, ptrT, addrSize, "", tblPtr)
	seedPtr := mainFn.AddValue(mb0, lir.OpFieldPtr, ptrT, addrSize, "", tblPtr)
	seedVal := mainFn.AddValue(mb0, lir.OpLoad, i64, 8, "", seedPtr)
	c5 := mainFn.AddValue(mb0, lir.OpConstInt, i64, 5, "")

	res1 := mainFn.AddValue(mb0, lir.OpCallIndirect, i64, int64(lir.CCC), "", fnPtr, c5, seedVal)
	res2 := mainFn.AddValue(mb0, lir.OpCall, i64, 0, "e2e.bonus$pm", res1)
	exitCode := mainFn.AddValue(mb0, lir.OpTrunc, i32, 0, "", res2)
	mainFn.SetBlock(mb0, lir.BlockRet, []ssa.ValueID{exitCode}, nil)

	out, err := b.CompileCGU(cgu, backend.Options{
		Target:      hostTargetSpec(),
		OptLevel:    backend.OptO2,
		EmitIR:      true,
		EmitObject:  true,
		EmitBitcode: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU failed: %v", err)
	}
	if out.IR == "" {
		t.Fatal("expected non-empty IR")
	}
	if len(out.Object) == 0 {
		t.Fatal("expected non-empty Object bytes")
	}
	if !isValidBitcode(out.Bitcode) {
		t.Fatalf("Bitcode output lacks valid LLVM bitcode magic, first 24 bytes: %x", out.Bitcode[:min(24, len(out.Bitcode))])
	}

	// Verify raw BC\xc0\xde magic at offset 0 on ELF target (linux/amd64).
	bcLinuxOut, err := b.CompileCGU(cgu, backend.Options{
		Target:      &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		OptLevel:    backend.OptO1,
		EmitBitcode: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(linux/amd64 bitcode) failed: %v", err)
	}
	if len(bcLinuxOut.Bitcode) < 4 || !bytes.Equal(bcLinuxOut.Bitcode[:4], []byte{'B', 'C', 0xC0, 0xDE}) {
		t.Fatalf("linux/amd64 bitcode magic = %x, want 4243c0de (BC\\xc0\\xde)", bcLinuxOut.Bitcode[:min(4, len(bcLinuxOut.Bitcode))])
	}

	// Link the compiled native .o and execute the resulting binary!
	tmpDir := t.TempDir()
	objPath := filepath.Join(tmpDir, "e2e.o")
	exePath := filepath.Join(tmpDir, "e2e_bin")
	if runtime.GOOS == "windows" {
		exePath += ".exe"
	}
	if err := os.WriteFile(objPath, out.Object, 0o600); err != nil {
		t.Fatalf("write object: %v", err)
	}

	linkCmd := exec.Command(b.ClangPath(), objPath, "-o", exePath)
	if linkOut, err := linkCmd.CombinedOutput(); err != nil {
		t.Fatalf("link failed: %v\n%s\n--- IR ---\n%s", err, linkOut, out.IR)
	}

	runCmd := exec.Command(exePath)
	stdout, err := runCmd.Output()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected exit code 42, got err=%v stdout=%q", err, stdout)
	}
	if got := exitErr.ExitCode(); got != 42 {
		t.Fatalf("executable exit code = %d, want 42 (stdout=%q)", got, stdout)
	}
	if got := strings.ReplaceAll(string(stdout), "\r\n", "\n"); got != "llgo-llvm-ok\n" {
		t.Fatalf("executable stdout = %q, want %q", got, "llgo-llvm-ok\n")
	}
}

func TestEndToEndClangCompilesAllFeatureCGUs(t *testing.T) {
	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() == "" {
		t.Skip("clang not found on PATH; skipping LLVM IR verification via clang")
	}
	if maj := b.ClangMajorVersion(); maj > 0 && maj < 16 {
		t.Skipf("clang major version %d (%q) is below minimum supported LLVM 16; skipping", maj, b.ClangVersion())
	}

	addrSize := hostAddrSize()
	spec := hostTargetSpec()
	suites := []struct {
		name string
		cgu  *lir.CGU
	}{
		{"arith_casts", buildArithmeticAndCastsCGU(addrSize)},
		{"cfg_switch_phi_multiret", buildControlFlowAndMultiRetCGU(addrSize)},
		{"structs_gep_bulkmem", buildStructsGEPAndBulkMemCGU(addrSize)},
		{"globals_tls_relocs", buildGlobalsTLSAndRelocsCGU(addrSize)},
		{"cc_attrs_eh", buildCallingConvAttrsAndEHCGU(addrSize)},
		{"atomics_intrinsics_asm", buildAtomicsSIMDIntrinsicsAsmCGU(addrSize)},
	}

	for _, s := range suites {
		for _, optLvl := range []backend.OptLevel{backend.OptO0, backend.OptO2} {
			t.Run(s.name, func(t *testing.T) {
				out, err := b.CompileCGU(s.cgu, backend.Options{
					Target:     spec,
					OptLevel:   optLvl,
					EmitIR:     true,
					EmitObject: true,
				})
				if err != nil {
					t.Fatalf("clang compile (%s, opt=%d) failed: %v", s.name, optLvl, err)
				}
				if len(out.Object) == 0 {
					t.Fatalf("empty object output for %s", s.name)
				}
			})
		}
	}
}

func TestEmitIRWorksWithoutClangAndNoLeakedTempFiles(t *testing.T) {
	// Disable well-known Windows probes and clear PATH/LLGO_CLANG so discoverClang finds no clang binary.
	llvm.SetProbeWellKnownWindowsClangForTest(t, false)
	t.Setenv("PATH", "")
	t.Setenv("LLGO_CLANG", "")

	bNoClang, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("New without clang must succeed for EmitIR-only mode: %v", err)
	}
	defer bNoClang.Close()
	if bNoClang.ClangPath() != "" {
		t.Fatalf("expected empty ClangPath with empty PATH, got %q", bNoClang.ClangPath())
	}
	if bNoClang.ClangVersion() != "none" {
		t.Fatalf("expected ClangVersion == \"none\", got %q", bNoClang.ClangVersion())
	}

	cgu := lir.NewCGU("no_clang.test", 8)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	fn := cgu.AddFunc(lir.FuncSpec{Sym: "ret0", Sig: lir.FuncSig{Results: []lir.TypeID{i32}}})
	b0 := fn.AddBlock()
	z := fn.AddValue(b0, lir.OpConstInt, i32, 0, "")
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{z}, nil)

	out, err := bNoClang.CompileCGU(cgu, backend.Options{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		EmitIR: true,
	})
	if err != nil {
		t.Fatalf("EmitIR without clang failed: %v", err)
	}
	assertContainsAll(t, out.IR, "define i32 @ret0()", "ret i32 0")

	if _, err := bNoClang.CompileCGU(cgu, backend.Options{
		Target:     &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		EmitObject: true,
	}); err == nil {
		t.Fatal("expected EmitObject without clang to return a clear error")
	}
}

func TestConcurrentCompileAndZeroTempFileLeak(t *testing.T) {
	isolatedTmp := t.TempDir()
	b, err := llvm.New(llvm.Config{TempDir: isolatedTmp})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()

	cgu := buildArithmeticAndCastsCGU(hostAddrSize())
	opts := backend.Options{
		Target:      hostTargetSpec(),
		OptLevel:    backend.OptO1,
		EmitIR:      true,
		EmitObject:  b.ClangPath() != "",
		EmitBitcode: b.ClangPath() != "",
	}

	const workers = 4
	errs := make(chan error, workers)
	irs := make(chan string, workers)
	for range workers {
		go func() {
			out, err := b.CompileCGU(cgu, opts)
			if err != nil {
				errs <- err
				return
			}
			irs <- out.IR
			errs <- nil
		}()
	}
	var firstIR string
	for range workers {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent CompileCGU failed: %v", err)
		}
		ir := <-irs
		if firstIR == "" {
			firstIR = ir
		} else if ir != firstIR {
			t.Fatal("concurrent CompileCGU produced differing IR outputs")
		}
	}

	entries, err := os.ReadDir(isolatedTmp)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", isolatedTmp, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 leaked temp entries in %s, found %d", isolatedTmp, len(entries))
	}
}
func TestReviewEdgeCasesAndValidation(t *testing.T) {
	t.Run("EncodeDecodeAlignFlag_MaxPowerOfTwo", func(t *testing.T) {
		for shift := uint(0); shift <= 62; shift++ {
			want := int64(1) << shift
			flags := llvm.EncodeAlignFlag(want)
			if got := llvm.DecodeAlignFlag(flags); got != want {
				t.Fatalf("align 1<<%d: EncodeAlignFlag=0x%x decoded=%d, want %d", shift, flags, got, want)
			}
		}
	})

	t.Run("UnpackAndValidateCmpXchgOrder", func(t *testing.T) {
		s, f := llvm.UnpackCmpXchgOrder(int64(llvm.OrderUnordered))
		if s != llvm.OrderUnordered || f != llvm.OrderUnordered {
			t.Fatalf("UnpackCmpXchgOrder(Unordered) = (%v, %v), want (Unordered, Unordered)", s, f)
		}
		if err := llvm.ValidateCmpXchgOrder(s, f); err == nil {
			t.Fatal("expected ValidateCmpXchgOrder to reject unordered")
		}
		s2, f2 := llvm.UnpackCmpXchgOrder(llvm.PackCmpXchgOrder(llvm.OrderMonotonic, llvm.OrderSeqCst))
		if err := llvm.ValidateCmpXchgOrder(s2, f2); err == nil {
			t.Fatal("expected ValidateCmpXchgOrder to reject failure > success")
		}
		if err := llvm.ValidateCmpXchgOrder(llvm.OrderSeqCst, llvm.OrderRelease); err == nil {
			t.Fatal("expected ValidateCmpXchgOrder to reject failure=release")
		}
		if err := llvm.ValidateCmpXchgOrder(llvm.OrderAcqRel, llvm.OrderAcquire); err != nil {
			t.Fatalf("unexpected error for valid (acq_rel, acquire): %v", err)
		}
	})

	t.Run("VoidResultCmpXchgAndInvalidOrderRejected", func(t *testing.T) {
		cgu := lir.NewCGU("edge.cmpxchg", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: "edge.voidCAS",
			Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i64}, {TypeID: i64}}},
		})
		b0 := fn.AddBlock()
		p := fn.AddValue(b0, lir.OpParam, ptrT, 0, "")
		oldV := fn.AddValue(b0, lir.OpParam, i64, 1, "")
		newV := fn.AddValue(b0, lir.OpParam, i64, 2, "")
		_ = fn.AddValue(b0, lir.OpAtomicCmpXchg, voidT, llvm.PackCmpXchgOrder(llvm.OrderSeqCst, llvm.OrderAcquire), "", p, oldV, newV)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)

		ir, err := llvm.EmitIR(cgu, backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}})
		if err != nil {
			t.Fatalf("EmitIR(void cmpxchg) failed: %v", err)
		}
		assertContainsAll(t, ir, `  cmpxchg ptr %p0, i64 %p1, i64 %p2 seq_cst acquire, align 8`)
		if strings.Contains(ir, "= extractvalue") {
			t.Fatalf("unexpected extractvalue for void cmpxchg:\n%s", ir)
		}

		// Invalid ordering (failure > success) must fail.
		badCGU := lir.NewCGU("edge.badcas", 8)
		bVoid := badCGU.AddType(lir.PhysVoid, 0, 1)
		bI64 := badCGU.AddType(lir.PhysI64, 8, 8)
		bPtr := badCGU.AddType(lir.PhysPtr, 8, 8)
		bfn := badCGU.AddFunc(lir.FuncSpec{
			Sym: "edge.badCAS",
			Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: bPtr}, {TypeID: bI64}, {TypeID: bI64}}},
		})
		bb0 := bfn.AddBlock()
		bp := bfn.AddValue(bb0, lir.OpParam, bPtr, 0, "")
		bo := bfn.AddValue(bb0, lir.OpParam, bI64, 1, "")
		bn := bfn.AddValue(bb0, lir.OpParam, bI64, 2, "")
		_ = bfn.AddValue(bb0, lir.OpAtomicCmpXchg, bVoid, llvm.PackCmpXchgOrder(llvm.OrderMonotonic, llvm.OrderSeqCst), "", bp, bo, bn)
		bfn.SetBlock(bb0, lir.BlockRet, nil, nil)
		if _, err := llvm.EmitIR(badCGU, backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}}); err == nil {
			t.Fatal("expected invalid cmpxchg ordering to fail EmitIR")
		}
	})

	t.Run("AutoDeclaredCallVoidNormalizationAndConflictRejection", func(t *testing.T) {
		cgu := lir.NewCGU("edge.autocall", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		i32 := cgu.AddType(lir.PhysI32, 4, 4)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: "edge.caller",
			Sig: lir.FuncSig{Results: []lir.TypeID{i32}},
		})
		b0 := fn.AddBlock()
		c1 := fn.AddValue(b0, lir.OpConstInt, i32, 1, "")
		_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "ext.Mixed", c1)
		res := fn.AddValue(b0, lir.OpCall, i32, 0, "ext.Mixed", c1)
		fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{res}, nil)

		ir, err := llvm.EmitIR(cgu, backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}})
		if err != nil {
			t.Fatalf("EmitIR(auto void+i32) failed: %v", err)
		}
		assertContainsAll(t, ir,
			`declare i32 @"ext.Mixed"(i32)`,
			`  call i32 @"ext.Mixed"(i32 1)`,
			` = call i32 @"ext.Mixed"(i32 1)`,
		)
		if strings.Contains(ir, `call void @"ext.Mixed"`) {
			t.Fatalf("void call against non-void auto-declared function was not normalized:\n%s", ir)
		}

		// Conflicting non-void return types must fail.
		badCGU := lir.NewCGU("edge.autoconflict", 8)
		bi32 := badCGU.AddType(lir.PhysI32, 4, 4)
		bi64 := badCGU.AddType(lir.PhysI64, 8, 8)
		bfn := badCGU.AddFunc(lir.FuncSpec{Sym: "edge.conflict", Sig: lir.FuncSig{Results: []lir.TypeID{bi64}}})
		bb0 := bfn.AddBlock()
		_ = bfn.AddValue(bb0, lir.OpCall, bi32, 0, "ext.Conflict")
		r2 := bfn.AddValue(bb0, lir.OpCall, bi64, 0, "ext.Conflict")
		bfn.SetBlock(bb0, lir.BlockRet, []ssa.ValueID{r2}, nil)
		if _, err := llvm.EmitIR(badCGU, backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}}); err == nil {
			t.Fatal("expected conflicting auto-declared return types to fail EmitIR")
		}
	})

	t.Run("UnrecognizedICmpFCmpSymRejected", func(t *testing.T) {
		for _, op := range []lir.Op{lir.OpICmp, lir.OpFCmp} {
			cgu := lir.NewCGU("edge.badcmp", 8)
			i1 := cgu.AddType(lir.PhysI1, 1, 1)
			valT := cgu.AddType(lir.PhysI64, 8, 8)
			if op == lir.OpFCmp {
				valT = cgu.AddType(lir.PhysF64, 8, 8)
			}
			fn := cgu.AddFunc(lir.FuncSpec{
				Sym: "edge.cmp",
				Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: valT}, {TypeID: valT}}, Results: []lir.TypeID{i1}},
			})
			b0 := fn.AddBlock()
			a := fn.AddValue(b0, lir.OpParam, valT, 0, "")
			b := fn.AddValue(b0, lir.OpParam, valT, 1, "")
			r := fn.AddValue(b0, op, i1, 0, "sltx", a, b)
			fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{r}, nil)
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}}); err == nil {
				t.Fatalf("expected unrecognized AuxSym on %v to fail EmitIR", op)
			}
		}
	})

	t.Run("InvalidTargetTripleAndUnknownEnumsRejected", func(t *testing.T) {
		cgu := lir.NewCGU("edge.triple", 8)
		_ = cgu.AddType(lir.PhysVoid, 0, 1)
		fn := cgu.AddFunc(lir.FuncSpec{Sym: "edge.f"})
		b0 := fn.AddBlock()
		fn.SetBlock(b0, lir.BlockRet, nil, nil)

		if _, err := llvm.EmitIR(cgu, backend.Options{
			Target: &target.Spec{Triple: "x86_64-linux-gnu\"\n@evil = global i32 0\n\""},
		}); err == nil {
			t.Fatal("expected invalid target triple with quote/newline to fail")
		}

		// Unknown linkage
		cguLink := lir.NewCGU("edge.link", 8)
		fnL := cguLink.AddFunc(lir.FuncSpec{Sym: "edge.badLink", Linkage: lir.Linkage(99)})
		bL := fnL.AddBlock()
		fnL.SetBlock(bL, lir.BlockRet, nil, nil)
		if _, err := llvm.EmitIR(cguLink, backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}}); err == nil {
			t.Fatal("expected unknown Linkage enum to fail")
		}

		// Unknown visibility
		cguVis := lir.NewCGU("edge.vis", 8)
		fnV := cguVis.AddFunc(lir.FuncSpec{Sym: "edge.badVis", Vis: lir.Visibility(99)})
		bV := fnV.AddBlock()
		fnV.SetBlock(bV, lir.BlockRet, nil, nil)
		if _, err := llvm.EmitIR(cguVis, backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}}); err == nil {
			t.Fatal("expected unknown Visibility enum to fail")
		}

		// Unknown callconv
		cguCC := lir.NewCGU("edge.cc", 8)
		fnC := cguCC.AddFunc(lir.FuncSpec{Sym: "edge.badCC", Sig: lir.FuncSig{CallConv: lir.CallConv(99)}})
		bC := fnC.AddBlock()
		fnC.SetBlock(bC, lir.BlockRet, nil, nil)
		if _, err := llvm.EmitIR(cguCC, backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}}); err == nil {
			t.Fatal("expected unknown CallConv enum to fail")
		}
	})

	t.Run("UnresolvableLLGOClangEnvFails", func(t *testing.T) {
		t.Setenv("LLGO_CLANG", "/nonexistent/llgo-missing-clang-env")
		if _, err := llvm.New(llvm.Config{}); err == nil {
			t.Fatal("expected unresolvable LLGO_CLANG env to return error instead of falling back to PATH")
		}
	})

	t.Run("CompileIR", func(t *testing.T) {
		be, err := llvm.New(llvm.Config{})
		if err != nil {
			t.Fatalf("llvm.New: %v", err)
		}
		defer be.Close()
		const sampleIR = "define i64 @demo.add(i64 %a, i64 %b) {\nentry:\n  %s = add i64 %a, %b\n  ret i64 %s\n}\n"
		spec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
		out, err := be.CompileIR(sampleIR, backend.Options{Target: spec, EmitIR: true})
		if err != nil || out.IR != sampleIR {
			t.Fatalf("CompileIR(EmitIR): out=%+v err=%v", out, err)
		}
		if be.ClangPath() != "" {
			objOut, err := be.CompileIR(sampleIR, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitObject: true})
			if err != nil || len(objOut.Object) == 0 {
				t.Fatalf("CompileIR(EmitObject): len=%d err=%v", len(objOut.Object), err)
			}
		}
		_ = be.Close()
		if _, err := be.CompileIR(sampleIR, backend.Options{Target: spec, EmitIR: true}); err == nil {
			t.Fatal("expected CompileIR on closed backend to fail")
		}
	})
}
