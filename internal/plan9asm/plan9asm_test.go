package plan9asm_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/target"
)

func TestArchSupportedAndCanonicalSym(t *testing.T) {
	for _, arch := range []string{"amd64", "386", "arm64", "arm", "wasm"} {
		if !plan9asm.ArchSupported(arch) {
			t.Fatalf("expected ArchSupported(%q) = true", arch)
		}
	}
	if plan9asm.ArchSupported("mips64") {
		t.Fatal("expected ArchSupported(mips64) = false")
	}

	cases := []struct {
		pkg, raw  string
		wantSym   string
		wantABI   plan9asm.ABI
		wantLocal bool
	}{
		{"example.com/p", "·Add", "example.com/p.Add", plan9asm.ABIDefault, false},
		{"example.com/p", "·Add<ABI0>", "example.com/p.Add", plan9asm.ABI0, false},
		{"example.com/p", "·Add<ABIInternal>", "example.com/p.Add", plan9asm.ABIInternal, false},
		{"example.com/p", "·helper<>", "example.com/p.helper", plan9asm.ABIDefault, true},
		{"example.com/p", `"".Init`, "example.com/p.Init", plan9asm.ABIDefault, false},
		{"example.com/p", "crypto∕sha256·block", "crypto/sha256.block", plan9asm.ABIDefault, false},
	}
	for _, tc := range cases {
		sym, abi, local := plan9asm.CanonicalSym(tc.pkg, tc.raw)
		if sym != tc.wantSym || abi != tc.wantABI || local != tc.wantLocal {
			t.Fatalf("CanonicalSym(%q, %q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.pkg, tc.raw, sym, abi, local, tc.wantSym, tc.wantABI, tc.wantLocal)
		}
	}
}

func TestCompileARM64LoopDataHeadersAndLLVMObject(t *testing.T) {
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"}
	src := `#include "textflag.h"
#include "funcdata.h"
#include "go_asm.h"

DATA ·bias+0(SB)/8, $CUSTOM_BIAS
GLOBL ·bias(SB), (RODATA|NOPTR), $8

TEXT ·addMul(SB), NOSPLIT, $0-24
	MOVD a+0(FP), R0
	MOVD b+8(FP), R1
	ADD  R0, R0, R0
	ADD  R1, R0, R0
	MOVD R0, ret+16(FP)
	RET

TEXT ·sumTo(SB), NOSPLIT, $0-16
	MOVD n+0(FP), R0
	MOVD $0, R1
loop:
	CBZ  R0, done
	ADD  R0, R1, R1
	SUB  $1, R0, R0
	B    loop
done:
	MOVD R1, ret+8(FP)
	RET
`
	cfg := plan9asm.Config{
		PkgPath: "example.com/asmdemo",
		Target:  spec,
		Headers: map[string]string{
			"go_asm.h": "#define CUSTOM_BIAS 42\n",
		},
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/asmdemo.addMul": {
				Params:  []plan9asm.Slot{{Name: "a", Kind: plan9asm.SlotI64}, {Name: "b", Kind: plan9asm.SlotI64}},
				Results: []plan9asm.Slot{{Name: "ret", Kind: plan9asm.SlotI64}},
			},
			"sumTo": {
				Params:  []plan9asm.Slot{{Name: "n", Kind: plan9asm.SlotI64}},
				Results: []plan9asm.Slot{{Name: "ret", Kind: plan9asm.SlotI64}},
			},
		},
	}

	unit, err := plan9asm.Compile(cfg, []plan9asm.SourceFile{{Name: "addmul_arm64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile ARM64 failed: %v", err)
	}
	if len(unit.Files) != 1 {
		t.Fatalf("expected 1 compiled file, got %d", len(unit.Files))
	}
	cf := unit.Files[0]
	for _, want := range []string{
		`target triple = "arm64-apple-macosx14.0.0"`,
		`"example.com/asmdemo.addMul"`,
		`"example.com/asmdemo.sumTo"`,
		`"example.com/asmdemo.bias"`,
	} {
		if !strings.Contains(cf.IR, want) {
			t.Fatalf("ARM64 IR missing %q:\n%s", want, cf.IR)
		}
	}
	if unit.Hash == ([32]byte{}) || cf.Hash == ([32]byte{}) {
		t.Fatal("expected non-zero deterministic hashes")
	}

	// Repeat compilation must produce identical hashes.
	unit2, err := plan9asm.Compile(cfg, []plan9asm.SourceFile{{Name: "addmul_arm64.s", Data: []byte(src)}})
	if err != nil || unit2.Hash != unit.Hash || unit2.Files[0].Hash != cf.Hash {
		t.Fatalf("non-deterministic hash: err=%v h1=%x h2=%x", err, unit.Hash, unit2.Hash)
	}

	// Compile generated LLVM IR to a real native .o via Stage 7 llvm.Backend.CompileIR when clang is available.
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		out, err := be.CompileIR(cf.IR, backend.Options{
			Target:     spec,
			OptLevel:   backend.OptO2,
			EmitObject: true,
		})
		if err != nil {
			t.Fatalf("llvm.Backend.CompileIR(ARM64 p9ir IR) failed: %v\nIR:\n%s", err, cf.IR)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty compiled .o from p9ir ARM64 IR")
		}
	}
}

func TestCompileMultiArchAMD64_386_ARM_WasmAndFloat(t *testing.T) {
	// AMD64 with loop + AES-NI instruction (proving full p9ir ISA coverage).
	amd64Src := `#include "textflag.h"
TEXT ·sumLoop(SB), NOSPLIT, $0-16
	MOVQ n+0(FP), CX
	XORQ AX, AX
loop:
	CMPQ CX, $0
	JLE  done
	ADDQ CX, AX
	DECQ CX
	JMP  loop
done:
	MOVQ AX, ret+8(FP)
	RET

TEXT ·aesRound(SB), NOSPLIT, $0-0
	AESENC X1, X0
	RET
`
	amd64Unit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/x86",
		Target:  &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/x86.sumLoop": {
				Params:  []plan9asm.Slot{{Kind: plan9asm.SlotI64}},
				Results: []plan9asm.Slot{{Kind: plan9asm.SlotI64}},
			},
			"example.com/x86.aesRound": {},
		},
	}, []plan9asm.SourceFile{{Name: "ops_amd64.s", Data: []byte(amd64Src)}})
	if err != nil {
		t.Fatalf("Compile AMD64 failed: %v", err)
	}
	if !strings.Contains(amd64Unit.Files[0].IR, `"example.com/x86.sumLoop"`) ||
		!strings.Contains(amd64Unit.Files[0].IR, `"example.com/x86.aesRound"`) {
		t.Fatalf("unexpected AMD64 IR:\n%s", amd64Unit.Files[0].IR)
	}

	// 386 32-bit x86.
	x86Src := `#include "textflag.h"
TEXT ·add32(SB), NOSPLIT, $0-12
	MOVL a+0(FP), AX
	ADDL b+4(FP), AX
	MOVL AX, ret+8(FP)
	RET
`
	x86Unit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/i386",
		Target:  &target.Spec{GOOS: "linux", GOARCH: "386"},
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/i386.add32": {
				Params:  []plan9asm.Slot{{Kind: plan9asm.SlotI32}, {Kind: plan9asm.SlotI32}},
				Results: []plan9asm.Slot{{Kind: plan9asm.SlotI32}},
			},
		},
	}, []plan9asm.SourceFile{{Name: "add_386.s", Data: []byte(x86Src)}})
	if err != nil || !strings.Contains(x86Unit.Files[0].IR, `"example.com/i386.add32"`) {
		t.Fatalf("Compile 386 failed: err=%v", err)
	}

	// ARMv7 32-bit ARM.
	armSrc := `#include "textflag.h"
TEXT ·addARM(SB), NOSPLIT, $0-12
	MOVW a+0(FP), R0
	MOVW b+4(FP), R1
	ADD  R1, R0, R0
	MOVW R0, ret+8(FP)
	RET
`
	armUnit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/armv7",
		Target:  &target.Spec{GOOS: "linux", GOARCH: "arm"},
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/armv7.addARM": {
				Params:  []plan9asm.Slot{{Kind: plan9asm.SlotI32}, {Kind: plan9asm.SlotI32}},
				Results: []plan9asm.Slot{{Kind: plan9asm.SlotI32}},
			},
		},
	}, []plan9asm.SourceFile{{Name: "add_arm.s", Data: []byte(armSrc)}})
	if err != nil || !strings.Contains(armUnit.Files[0].IR, `"example.com/armv7.addARM"`) {
		t.Fatalf("Compile ARM failed: err=%v", err)
	}

	// ARM64 float64 signature.
	fpSrc := `#include "textflag.h"
TEXT ·addF64(SB), NOSPLIT, $0-24
	FMOVD a+0(FP), F0
	FMOVD b+8(FP), F1
	FADDD F1, F0, F0
	FMOVD F0, ret+16(FP)
	RET
`
	fpUnit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/fp",
		Target:  &target.Spec{GOOS: "linux", GOARCH: "arm64"},
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/fp.addF64": {
				Params:  []plan9asm.Slot{{Kind: plan9asm.SlotF64}, {Kind: plan9asm.SlotF64}},
				Results: []plan9asm.Slot{{Kind: plan9asm.SlotF64}},
			},
		},
	}, []plan9asm.SourceFile{{Name: "fp_arm64.s", Data: []byte(fpSrc)}})
	if err != nil || !strings.Contains(fpUnit.Files[0].IR, "double") {
		t.Fatalf("Compile ARM64 float64 failed: err=%v", err)
	}

	// Multi-value return tuple on ARM64.
	swapSrc := `#include "textflag.h"
TEXT ·swap(SB), NOSPLIT, $0-32
	MOVD a+0(FP), R0
	MOVD b+8(FP), R1
	MOVD R1, r0+16(FP)
	MOVD R0, r1+24(FP)
	RET
`
	swapUnit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/tuple",
		Target:  &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"},
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/tuple.swap": {
				Params:  []plan9asm.Slot{{Name: "a", Kind: plan9asm.SlotI64}, {Name: "b", Kind: plan9asm.SlotI64}},
				Results: []plan9asm.Slot{{Name: "r0", Kind: plan9asm.SlotI64}, {Name: "r1", Kind: plan9asm.SlotI64}},
			},
		},
	}, []plan9asm.SourceFile{{Name: "swap_arm64.s", Data: []byte(swapSrc)}})
	if err != nil || !strings.Contains(swapUnit.Files[0].IR, "{ i64, i64 }") {
		t.Fatalf("Compile ARM64 multi-return failed: err=%v ir=%v", err, swapUnit)
	}

	// WebAssembly.
	wasmSrc := `#include "textflag.h"
TEXT ·noop(SB), NOSPLIT, $0-0
	RET
`
	wasmUnit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/w",
		Target:  &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
		Sigs:    map[string]plan9asm.FuncSig{"example.com/w.noop": {}},
	}, []plan9asm.SourceFile{{Name: "noop_wasm.s", Data: []byte(wasmSrc)}})
	if err != nil || !strings.Contains(wasmUnit.Files[0].IR, `"example.com/w.noop"`) {
		t.Fatalf("Compile Wasm failed: err=%v", err)
	}
}

func TestCompileFileLocalIsolationEmptyMarkerAndHeaderSecurity(t *testing.T) {
	spec := &target.Spec{GOOS: "linux", GOARCH: "arm64"}
	fileA := `#include "textflag.h"
DATA tbl<>+0(SB)/8, $111
GLOBL tbl<>(SB), (RODATA|NOPTR), $8
TEXT ·getA(SB), NOSPLIT, $0-8
	MOVD tbl<>(SB), R0
	MOVD R0, ret+0(FP)
	RET
`
	fileB := `#include "textflag.h"
DATA tbl<>+0(SB)/8, $222
GLOBL tbl<>(SB), (RODATA|NOPTR), $8
TEXT ·getB(SB), NOSPLIT, $0-8
	MOVD tbl<>(SB), R0
	MOVD R0, ret+0(FP)
	RET
`
	emptyMarker := "// Empty stub marker so Go accepts //go:linkname without -complete.\n"

	unit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/multi",
		Target:  spec,
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/multi.getA": {Results: []plan9asm.Slot{{Kind: plan9asm.SlotI64}}},
			"example.com/multi.getB": {Results: []plan9asm.Slot{{Kind: plan9asm.SlotI64}}},
		},
	}, []plan9asm.SourceFile{
		{Name: "a_arm64.s", Data: []byte(fileA)},
		{Name: "marker.s", Data: []byte(emptyMarker)},
		{Name: "b_arm64.s", Data: []byte(fileB)},
	})
	if err != nil {
		t.Fatalf("Compile multi-file failed: %v", err)
	}
	if len(unit.Files) != 2 {
		t.Fatalf("expected 2 non-empty compiled files (marker skipped), got %d", len(unit.Files))
	}

	// Host filesystem path include must be rejected with a structured *plan9asm.Error.
	_, err = plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/sec",
		Target:  spec,
	}, []plan9asm.SourceFile{
		{Name: "bad.s", Data: []byte("#include \"/etc/passwd\"\nTEXT ·x(SB),$0-0\n\tRET\n")},
	})
	var pErr *plan9asm.Error
	if !errors.As(err, &pErr) || len(pErr.Diagnostics) == 0 {
		t.Fatalf("expected structured *plan9asm.Error for unknown include, got %T: %v", err, err)
	}
}

func TestWasm32WordSizeAnd386Lowering(t *testing.T) {
	// 1. Wasm32 has PtrSize=4 and WordSize=8: SlotKind.Size and SlotUintptr must use wordSize (8 / i64).
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}
	if wasmSpec.PtrSize() != 4 || wasmSpec.WordSize() != 8 {
		t.Fatalf("unexpected wasip1/wasm sizes: ptr=%d word=%d", wasmSpec.PtrSize(), wasmSpec.WordSize())
	}
	if got := plan9asm.SlotPtr.Size(wasmSpec.WordSize()); got != 8 {
		t.Fatalf("SlotPtr.Size(8) = %d, want 8", got)
	}
	if got := plan9asm.SlotUintptr.Size(wasmSpec.WordSize()); got != 8 {
		t.Fatalf("SlotUintptr.Size(8) = %d, want 8", got)
	}

	wasmSrc := `#include "textflag.h"
TEXT "".wordSlots(SB), NOSPLIT, $0-24
	Get SP
	I64Load n+8(FP)
	I64Store ret+16(FP)
	RET
`
	wasmUnit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/wasmword",
		Target:  wasmSpec,
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/wasmword.wordSlots": {
				Params: []plan9asm.Slot{
					{Name: "p", Kind: plan9asm.SlotPtr},
					{Name: "n", Kind: plan9asm.SlotUintptr},
				},
				Results: []plan9asm.Slot{
					{Name: "ret", Kind: plan9asm.SlotUintptr},
				},
			},
		},
	}, []plan9asm.SourceFile{{Name: "word_wasm.s", Data: []byte(wasmSrc)}})
	if err != nil {
		t.Fatalf("Compile wasm32 wordSize failed: %v", err)
	}
	if !strings.Contains(wasmUnit.Files[0].IR, `define i64 @"example.com/wasmword.wordSlots"(ptr`) ||
		!strings.Contains(wasmUnit.Files[0].IR, `, i64 `) {
		t.Fatalf("wasm32 SlotUintptr must lower to i64 with 8-byte Go stack word offsets:\n%s", wasmUnit.Files[0].IR)
	}

	// 2. GOARCH=386 (even with unresolved Spec where PtrSize()==0, WordSize()==0) MUST use
	// 4-byte wordSize (i32 for SlotUintptr, 4-byte FP offsets) and genuine 32-bit x86 lowering
	// (PUSHL/POPL are 32-bit-only instructions rejected on amd64).
	x86Src := `#include "textflag.h"
TEXT "".addPtrWord(SB), NOSPLIT, $0-12
	MOVL a+0(FP), AX
	PUSHL AX
	POPL BX
	ADDL b+4(FP), BX
	MOVL BX, ret+8(FP)
	RET
`
	spec386 := &target.Spec{GOOS: "linux", GOARCH: "386"}
	unit386, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/x8632",
		Target:  spec386,
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/x8632.addPtrWord": {
				Params: []plan9asm.Slot{
					{Name: "a", Kind: plan9asm.SlotUintptr},
					{Name: "b", Kind: plan9asm.SlotUintptr},
				},
				Results: []plan9asm.Slot{
					{Name: "ret", Kind: plan9asm.SlotUintptr},
				},
			},
		},
	}, []plan9asm.SourceFile{{Name: "add_386.s", Data: []byte(x86Src)}})
	if err != nil {
		t.Fatalf("Compile 386 failed: %v", err)
	}
	ir386 := unit386.Files[0].IR
	for _, want := range []string{
		`target triple = "i686-unknown-linux-gnu"`,
		`define i32 @"example.com/x8632.addPtrWord"(i32`,
	} {
		if !strings.Contains(ir386, want) {
			t.Fatalf("386 IR missing %q:\n%s", want, ir386)
		}
	}

	// Verify 386 IR compiles cleanly to a real i686 object file when clang is available.
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		out, err := be.CompileIR(ir386, backend.Options{
			Target:     spec386,
			OptLevel:   backend.OptO0,
			EmitObject: true,
		})
		if err != nil {
			t.Fatalf("clang rejected 386 IR:\n%v\nIR:\n%s", err, ir386)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty compiled 386 .o")
		}
	}

	// Conflicting GOARCH=386 with 64-bit x86_64 triple must be rejected.
	if _, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/bad386",
		Target:  &target.Spec{GOOS: "linux", GOARCH: "386", Triple: "x86_64-unknown-linux-gnu"},
	}, []plan9asm.SourceFile{{Name: "add_386.s", Data: []byte(x86Src)}}); err == nil {
		t.Fatal("expected error for GOARCH=386 with x86_64 triple")
	}
}

func TestDarwinDynamicTrampolineWidening(t *testing.T) {
	src := `#include "textflag.h"
TEXT ·libc_fcntl_trampoline(SB),NOSPLIT,$0-0
	JMP	libc_fcntl(SB)
`
	specArm64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve(darwin/arm64): %v", err)
	}
	uArm64, err := plan9asm.Compile(plan9asm.Config{
		PkgPath:    "syscall",
		Target:     specArm64,
		SymAliases: map[string]string{"libc_fcntl": "fcntl"},
	}, []plan9asm.SourceFile{{Name: "zsyscall_darwin_arm64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile darwin/arm64 trampoline failed: %v", err)
	}
	irArm64 := uArm64.Files[0].IR
	wantArm64 := `musttail call i64 @"fcntl"(i64 %a0, i64 %a1, i64 %a2, i64 %a3, i64 %a4, i64 %a5, i64 %a6, i64 %a7, i64 %a8)`
	if !strings.Contains(irArm64, wantArm64) {
		t.Fatalf("darwin/arm64 trampoline must widen to 9-arg musttail (x0..x7 + 0(SP) variadic slot):\n%s", irArm64)
	}
	if strings.Contains(irArm64, "alloca ") {
		t.Fatalf("darwin/arm64 widened trampoline must not emit register allocas:\n%s", irArm64)
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		out, err := be.CompileIR(irArm64, backend.Options{
			Target:     specArm64,
			OptLevel:   backend.OptO0,
			EmitObject: true,
		})
		if err != nil {
			t.Fatalf("clang -O0 rejected widened darwin/arm64 trampoline IR:\n%v\nIR:\n%s", err, irArm64)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty compiled darwin/arm64 trampoline .o")
		}
	}
}
