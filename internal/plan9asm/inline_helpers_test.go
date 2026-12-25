package plan9asm_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/target"
)

func TestInlineIntraFileTailJmpHelpers_ARM64_BigmodStyle(t *testing.T) {
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"}
	// Mirrors crypto/internal/fips140/bigmod/nat_arm64.s, plus a caller that
	// defines its own `loop:` and `done:` labels to verify collision-free
	// label prefixing across multiple callers.
	src := `#include "textflag.h"

TEXT "".addMulVVW1024(SB), $0-32
	MOVD	$16, R0
	CBZ	R0, done
loop:
	B	done
done:
	JMP	addMulVVWx(SB)

TEXT "".addMulVVW1536(SB), $0-32
	MOVD	$24, R0
	JMP	addMulVVWx(SB)

TEXT "".addMulVVW2048(SB), $0-32
	MOVD	$32, R0
	JMP	addMulVVWx(SB)

TEXT addMulVVWx(SB), NOFRAME|NOSPLIT, $0
	MOVD	z+0(FP), R1
	MOVD	x+8(FP), R2
	MOVD	y+16(FP), R3
	MOVD	$0, R4
loop:
	CBZ	R0, done
	MOVD.P	8(R2), R5
	MUL	R5, R3, R6
	MOVD	(R1), R7
	ADD	R6, R7, R7
	ADD	R4, R7, R7
	MOVD.P	R7, 8(R1)
	SUB	$1, R0
	B	loop
done:
	MOVD	R4, c+24(FP)
	RET
`
	sig := plan9asm.FuncSig{
		Params: []plan9asm.Slot{
			{Name: "z", Kind: plan9asm.SlotPtr, Offset: 0, HasOffset: true},
			{Name: "x", Kind: plan9asm.SlotPtr, Offset: 8, HasOffset: true},
			{Name: "y", Kind: plan9asm.SlotUintptr, Offset: 16, HasOffset: true},
		},
		Results: []plan9asm.Slot{
			{Name: "c", Kind: plan9asm.SlotUintptr, Offset: 24, HasOffset: true},
		},
	}
	unit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/bigmod",
		Target:  spec,
		Sigs: map[string]plan9asm.FuncSig{
			"example.com/bigmod.addMulVVW1024": sig,
			"example.com/bigmod.addMulVVW1536": sig,
			"example.com/bigmod.addMulVVW2048": sig,
		},
	}, []plan9asm.SourceFile{{Name: "nat_arm64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile ARM64 tail-JMP helper failed: %v", err)
	}
	if len(unit.Files) != 1 {
		t.Fatalf("expected 1 compiled file, got %d", len(unit.Files))
	}
	cf := unit.Files[0]
	for _, fn := range cf.Funcs {
		if strings.Contains(fn, "addMulVVWx") {
			t.Fatalf("expected inlined internal helper addMulVVWx to be pruned from Funcs: %v", cf.Funcs)
		}
	}
	if strings.Contains(cf.IR, `define void @"addMulVVWx"`) || strings.Contains(cf.IR, `@"addMulVVWx"`) {
		t.Fatalf("expected addMulVVWx to be fully inlined and absent from IR:\n%s", cf.IR)
	}
	for _, want := range []string{
		`"example.com/bigmod.addMulVVW1024"`,
		`"example.com/bigmod.addMulVVW1536"`,
		`"example.com/bigmod.addMulVVW2048"`,
	} {
		if !strings.Contains(cf.IR, want) {
			t.Fatalf("IR missing caller %s:\n%s", want, cf.IR)
		}
	}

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
			t.Fatalf("llvm.Backend.CompileIR failed: %v\nIR:\n%s", err, cf.IR)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty compiled .o")
		}
	}
}

func TestInlineIntraFileTailJmpHelpers_386_And_ARM_PCRelative(t *testing.T) {
	// 1. 386: bigmod-style FP-slot sharing + JLE 2(PC) inside helper.
	spec386 := &target.Spec{GOOS: "linux", GOARCH: "386"}
	src386 := `#include "textflag.h"
TEXT "".mul32(SB), $0-16
	MOVL	$4, BX
	JMP	mulx(SB)

TEXT mulx(SB), NOFRAME|NOSPLIT, $0
	MOVL	z+0(FP), DI
	MOVL	x+4(FP), SI
	MOVL	y+8(FP), BP
	MOVL	$0, CX
	CMPL	BX, $0
	JLE	2(PC)
	JMP	L6
	JMP	done
L6:
	MOVL	(SI), AX
	ADDL	BP, AX
	MOVL	AX, (DI)
	ADDL	$1, CX
	SUBL	$1, BX
	CMPL	BX, $0
	JG	L6
done:
	MOVL	CX, c+12(FP)
	RET
`
	sig32 := plan9asm.FuncSig{
		Params: []plan9asm.Slot{
			{Name: "z", Kind: plan9asm.SlotPtr, Offset: 0, HasOffset: true},
			{Name: "x", Kind: plan9asm.SlotPtr, Offset: 4, HasOffset: true},
			{Name: "y", Kind: plan9asm.SlotI32, Offset: 8, HasOffset: true},
		},
		Results: []plan9asm.Slot{
			{Name: "c", Kind: plan9asm.SlotI32, Offset: 12, HasOffset: true},
		},
	}
	u386, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/big386",
		Target:  spec386,
		Sigs:    map[string]plan9asm.FuncSig{"example.com/big386.mul32": sig32},
	}, []plan9asm.SourceFile{{Name: "nat_386.s", Data: []byte(src386)}})
	if err != nil {
		t.Fatalf("Compile 386 tail-JMP helper failed: %v", err)
	}
	if strings.Contains(u386.Files[0].IR, `@"mulx"`) {
		t.Fatalf("expected mulx to be pruned from 386 IR:\n%s", u386.Files[0].IR)
	}

	// 2. ARM: PC-relative BEQ 2(PC) right before JMP fallback + tail-JMP helper
	// reading caller R1 + FP slots (mirrors internal/runtime/atomic/atomic_arm.s).
	specARM := &target.Spec{GOOS: "linux", GOARCH: "arm"}
	srcARM := `#include "textflag.h"
TEXT armHelper<>(SB), NOSPLIT, $0-12
	MOVW	v+4(FP), R2
	ADD	R2, R1, R0
	MOVW	R0, ret+8(FP)
	RET

TEXT "".entry(SB), NOSPLIT, $0-12
	MOVW	a+0(FP), R1
	CMP	$0, R1
	BEQ	2(PC)
	JMP	armHelper<>(SB)
	MOVW	$7, R0
	MOVW	R0, ret+8(FP)
	RET
`
	sigARM := plan9asm.FuncSig{
		Params: []plan9asm.Slot{
			{Name: "a", Kind: plan9asm.SlotI32, Offset: 0, HasOffset: true},
			{Name: "v", Kind: plan9asm.SlotI32, Offset: 4, HasOffset: true},
		},
		Results: []plan9asm.Slot{
			{Name: "ret", Kind: plan9asm.SlotI32, Offset: 8, HasOffset: true},
		},
	}
	uARM, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/armtail",
		Target:  specARM,
		Sigs:    map[string]plan9asm.FuncSig{"example.com/armtail.entry": sigARM},
	}, []plan9asm.SourceFile{{Name: "tail_arm.s", Data: []byte(srcARM)}})
	if err != nil {
		t.Fatalf("Compile ARM tail-JMP helper failed: %v", err)
	}
	if strings.Contains(uARM.Files[0].IR, `@"armHelper"`) {
		t.Fatalf("expected armHelper to be pruned from ARM IR:\n%s", uARM.Files[0].IR)
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		if _, err := be.CompileIR(u386.Files[0].IR, backend.Options{Target: spec386, OptLevel: backend.OptO0, EmitObject: true}); err != nil {
			t.Fatalf("clang rejected 386 tail-JMP IR: %v\nIR:\n%s", err, u386.Files[0].IR)
		}
		if _, err := be.CompileIR(uARM.Files[0].IR, backend.Options{Target: specARM, OptLevel: backend.OptO0, EmitObject: true}); err != nil {
			t.Fatalf("clang rejected ARM tail-JMP IR: %v\nIR:\n%s", err, uARM.Files[0].IR)
		}
	}
}

func TestInlineIntraFileCallHelpers_ARM64_And_AMD64(t *testing.T) {
	// 1. ARM64: register-passing CALL helper invoked twice with internal labels
	// (including a local label named `ret:` to test no collision with synthetic `_ret`).
	specARM64 := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"}
	arm64Src := `#include "textflag.h"
TEXT subInternal<>(SB), NOSPLIT, $0
	CBZ	R1, ret
	SUB	R1, R0, R0
ret:
	RET

TEXT "".subTwice(SB), NOSPLIT, $0-24
	MOVD	a+0(FP), R0
	MOVD	b+8(FP), R1
	CALL	subInternal<>(SB)
	CALL	subInternal<>(SB)
	MOVD	R0, out+16(FP)
	RET
`
	sig64 := plan9asm.FuncSig{
		Params: []plan9asm.Slot{
			{Name: "a", Kind: plan9asm.SlotI64, Offset: 0, HasOffset: true},
			{Name: "b", Kind: plan9asm.SlotI64, Offset: 8, HasOffset: true},
		},
		Results: []plan9asm.Slot{
			{Name: "out", Kind: plan9asm.SlotI64, Offset: 16, HasOffset: true},
		},
	}
	uARM64, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/p256",
		Target:  specARM64,
		Sigs:    map[string]plan9asm.FuncSig{"example.com/p256.subTwice": sig64},
	}, []plan9asm.SourceFile{{Name: "p256_arm64.s", Data: []byte(arm64Src)}})
	if err != nil {
		t.Fatalf("Compile ARM64 CALL helper failed: %v", err)
	}
	if strings.Contains(uARM64.Files[0].IR, `subInternal`) {
		t.Fatalf("expected subInternal<> to be inlined and pruned:\n%s", uARM64.Files[0].IR)
	}

	// 2. AMD64: chained helper (`alias<> -> JMP leaf<>`) invoked via CALL
	// (mirrors crypto/internal/fips140/aes/aes_amd64.s `_expand_key_256a<>`).
	specAMD64 := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	amd64Src := `#include "textflag.h"
TEXT leaf<>(SB), NOSPLIT, $0
	ADDQ	BX, AX
	RET

TEXT alias<>(SB), NOSPLIT, $0
	JMP	leaf<>(SB)

TEXT "".addTwice(SB), NOSPLIT, $0-24
	MOVQ	a+0(FP), AX
	MOVQ	b+8(FP), BX
	CALL	alias<>(SB)
	CALL	leaf<>(SB)
	MOVQ	AX, out+16(FP)
	RET
`
	uAMD64, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/aes",
		Target:  specAMD64,
		Sigs:    map[string]plan9asm.FuncSig{"example.com/aes.addTwice": sig64},
	}, []plan9asm.SourceFile{{Name: "aes_amd64.s", Data: []byte(amd64Src)}})
	if err != nil {
		t.Fatalf("Compile AMD64 chained CALL helper failed: %v", err)
	}
	if strings.Contains(uAMD64.Files[0].IR, `"leaf"`) || strings.Contains(uAMD64.Files[0].IR, `"alias"`) {
		t.Fatalf("expected chained helpers leaf<> and alias<> to be inlined and pruned:\n%s", uAMD64.Files[0].IR)
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		if _, err := be.CompileIR(uARM64.Files[0].IR, backend.Options{Target: specARM64, OptLevel: backend.OptO2, EmitObject: true}); err != nil {
			t.Fatalf("clang rejected ARM64 CALL-inlined IR: %v\nIR:\n%s", err, uARM64.Files[0].IR)
		}
		if _, err := be.CompileIR(uAMD64.Files[0].IR, backend.Options{Target: specAMD64, OptLevel: backend.OptO2, EmitObject: true}); err != nil {
			t.Fatalf("clang rejected AMD64 CALL-inlined IR: %v\nIR:\n%s", err, uAMD64.Files[0].IR)
		}
	}
}

func TestInlineIntraFileHelpers_PreservesAddressTakenAndReflectFallback(t *testing.T) {
	// 1. Address-taken internal TEXT must NOT be pruned.
	specARM64 := &target.Spec{GOOS: "linux", GOARCH: "arm64"}
	addrTakenSrc := `#include "textflag.h"
DATA "".fnptr+0(SB)/8, $StaticText<>(SB)
GLOBL "".fnptr(SB), (RODATA|NOPTR), $8

TEXT StaticText<>(SB), NOSPLIT, $0
	RET

TEXT "".noop(SB), NOSPLIT, $0-0
	RET
`
	uAddr, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "example.com/addrtaken",
		Target:  specARM64,
		Sigs:    map[string]plan9asm.FuncSig{"example.com/addrtaken.noop": {}},
	}, []plan9asm.SourceFile{{Name: "check_arm64.s", Data: []byte(addrTakenSrc)}})
	if err != nil {
		t.Fatalf("Compile address-taken internal TEXT failed: %v", err)
	}
	if !strings.Contains(uAddr.Files[0].IR, `StaticText`) {
		t.Fatalf("address-taken StaticText<> must be preserved in IR:\n%s", uAddr.Files[0].IR)
	}

	// 2. reflect/asm_amd64.s style (CALL runtime.spillArgs + LEAQ argframe+0(FP))
	// must lower to the real runtime.rtReflectMakeFuncCall trampoline.
	specAMD64 := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	reflectSrc := "#include \"textflag.h\"\n" +
		"TEXT \"\".makeFuncStub(SB), NOSPLIT, $64\n" +
		"\tCALL\truntime\u00b7spillArgs(SB)\n" +
		"\tLEAQ\targframe+0(FP), CX\n" +
		"\tRET\n"
	uRef, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "reflect",
		Target:  specAMD64,
		Sigs:    map[string]plan9asm.FuncSig{"reflect.makeFuncStub": {}},
	}, []plan9asm.SourceFile{{Name: "asm_amd64.s", Data: []byte(reflectSrc)}})
	if err != nil {
		t.Fatalf("Compile reflect amd64 trampoline failed: %v", err)
	}
	if !strings.Contains(uRef.Files[0].IR, `@"runtime.rtReflectMakeFuncCall"`) || !strings.Contains(uRef.Files[0].IR, `"reflect.makeFuncStub"`) {
		t.Fatalf("expected rtReflectMakeFuncCall trampoline for reflect.makeFuncStub:\n%s", uRef.Files[0].IR)
	}
}

func TestInlineIntraFileTailJmpHelpers_ARM64_BytealgCompareStyle(t *testing.T) {
	// Mirrors internal/bytealg/compare_arm64.s where Compare<ABIInternal> and
	// runtime.cmpstring<ABIInternal> both tail-branch via B cmpbody<>(SB) and
	// rely on register arguments (R0..R3) and return value in R0.
	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"}
	src := "#include \"textflag.h\"\n" +
		"TEXT \"\".Compare<ABIInternal>(SB), NOSPLIT|NOFRAME, $0-56\n" +
		"\tMOVD\tR3, R2\n" +
		"\tMOVD\tR4, R3\n" +
		"\tB\tcmpbody<>(SB)\n\n" +
		"TEXT runtime\u00b7cmpstring<ABIInternal>(SB), NOSPLIT|NOFRAME, $0-40\n" +
		"\tB\tcmpbody<>(SB)\n\n" +
		"TEXT cmpbody<>(SB), NOSPLIT|NOFRAME, $0-0\n" +
		"\tCMP\tR0, R2\n" +
		"\tBEQ\tsame\n" +
		"\tCMP\tR1, R3\n" +
		"\tBNE\tdiff\n" +
		"same:\n" +
		"\tMOVD\t$0, R0\n" +
		"\tRET\n" +
		"diff:\n" +
		"\tMOVD\t$1, R0\n" +
		"\tCNEG\tLO, R0, R0\n" +
		"\tRET\n"
	unit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "internal/bytealg",
		Target:  spec,
		Sigs: map[string]plan9asm.FuncSig{
			"internal/bytealg.Compare": {
				Params: []plan9asm.Slot{
					{Name: "a_base", Kind: plan9asm.SlotPtr, Offset: 0, HasOffset: true},
					{Name: "a_len", Kind: plan9asm.SlotI64, Offset: 8, HasOffset: true},
					{Name: "a_cap", Kind: plan9asm.SlotI64, Offset: 16, HasOffset: true},
					{Name: "b_base", Kind: plan9asm.SlotPtr, Offset: 24, HasOffset: true},
					{Name: "b_len", Kind: plan9asm.SlotI64, Offset: 32, HasOffset: true},
					{Name: "b_cap", Kind: plan9asm.SlotI64, Offset: 40, HasOffset: true},
				},
				Results: []plan9asm.Slot{
					{Name: "ret", Kind: plan9asm.SlotI64, Offset: 48, HasOffset: true},
				},
			},
			"runtime.cmpstring": {
				Params: []plan9asm.Slot{
					{Name: "a_base", Kind: plan9asm.SlotPtr, Offset: 0, HasOffset: true},
					{Name: "a_len", Kind: plan9asm.SlotI64, Offset: 8, HasOffset: true},
					{Name: "b_base", Kind: plan9asm.SlotPtr, Offset: 16, HasOffset: true},
					{Name: "b_len", Kind: plan9asm.SlotI64, Offset: 24, HasOffset: true},
				},
				Results: []plan9asm.Slot{
					{Name: "ret", Kind: plan9asm.SlotI64, Offset: 32, HasOffset: true},
				},
			},
		},
	}, []plan9asm.SourceFile{{Name: "compare_arm64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile bytealg compare_arm64.s failed: %v", err)
	}
	ir := unit.Files[0].IR
	if strings.Contains(ir, `cmpbody`) {
		t.Fatalf("expected cmpbody<> to be inlined and pruned from IR:\n%s", ir)
	}
	for _, want := range []string{
		`define i64 @"internal/bytealg.Compare"`,
		`define weak i64 @"runtime.cmpstring"`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("IR missing %q:\n%s", want, ir)
		}
	}
}
