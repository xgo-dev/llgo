package plan9asm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func mustTarget(t *testing.T, goos, goarch string) *target.Spec {
	t.Helper()
	spec, err := target.Resolve(goos, goarch, "")
	if err != nil {
		t.Fatalf("target.Resolve(%s, %s): %v", goos, goarch, err)
	}
	return spec
}

func findInlineAsm(t *testing.T, fn *lir.Func) (asm, constraints string, count int) {
	t.Helper()
	if fn.NumBlocks() == 0 {
		t.Fatalf("func %s has 0 blocks", fn.Spec.Sym)
	}
	b := fn.Block(fn.EntryBlock())
	for i := range b.NumValues() {
		v := fn.Value(b.ValueID(i))
		if v.Op == lir.OpInlineAsm {
			a, c := SplitInlineAsm(v.AuxSym)
			asm, constraints = a, c
			count++
		}
	}
	return asm, constraints, count
}

func hasOp(fn *lir.Func, op lir.Op) bool {
	b := fn.Block(fn.EntryBlock())
	for i := range b.NumValues() {
		if fn.Value(b.ValueID(i)).Op == op {
			return true
		}
	}
	return false
}

func findGlobal(cgu *lir.CGU, sym string) *lir.Global {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return &cgu.Globals[i]
		}
	}
	return nil
}

func TestPreprocessorMacrosConditionalsAndComments(t *testing.T) {
	src := `
// Leading line comment with /* ignored opener
/* Multi-line
   block comment preserving line count */
#include "textflag.h"
#include "go_asm.h"

#define BASE_VAL 10
#define ADD_SHIFT(x, s) ((x) << (s))
#define STEP_PAIR(dst, src) \
	ADDQ src, dst \
	XORQ $1, dst

#ifdef GOARCH_amd64
  #define PICKED_CONST ADD_SHIFT(BASE_VAL, 2)
#else
  #define PICKED_CONST 999
#endif

#ifndef UNDEFINED_FLAG
  #if defined(GOOS_linux) && (BASE_VAL == 10)
    #define FINAL_FLAGS (NOSPLIT|NOFRAME)
  #else
    #define FINAL_FLAGS NOSPLIT
  #endif
#endif

DATA ·banner(SB)/8, $"a//b/*c"
GLOBL ·banner(SB), RODATA|NOPTR, $8

TEXT ·Calc(SB), FINAL_FLAGS, $0-24
	MOVQ a+0(FP), AX
	MOVQ b+8(FP), BX
	ADDQ $PICKED_CONST, AX
	ADDQ $struct_field_off, AX
	STEP_PAIR(AX, BX)
	MOVQ AX, ret+16(FP)
	RET
`
	cfg := Config{
		PkgPath: "example/pp",
		Target:  mustTarget(t, "linux", "amd64"),
		Headers: map[string]string{
			"go_asm.h": "#define struct_field_off 16\n",
		},
	}

	unit, err := Parse(cfg, []SourceFile{{Name: "pp_amd64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if len(unit.Funcs) != 1 {
		t.Fatalf("got %d funcs, want 1", len(unit.Funcs))
	}
	fn := unit.Funcs[0]
	if fn.Flags != (FlagNoSplit | FlagNoFrame) {
		t.Fatalf("TEXT flags = %d, want NOSPLIT|NOFRAME (%d)", fn.Flags, FlagNoSplit|FlagNoFrame)
	}
	// Verify comments inside string literals were NOT stripped.
	if len(unit.Data) != 1 || unit.Data[0].StrVal != "a//b/*c" {
		t.Fatalf("DATA string = %+v, want \"a//b/*c\"", unit.Data)
	}

	cgu, err := Compile(cfg, []SourceFile{{Name: "pp_amd64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	g := findGlobal(cgu, "example/pp.banner")
	if g == nil || !g.Const || !bytes.Equal(g.Data, []byte("a//b/*c\x00")) {
		t.Fatalf("unexpected banner global: %+v", g)
	}
	// Calc is branch-free and lowers straight to pure LIR SSA (0 OpInlineAsm)!
	lf := cgu.Func("example/pp.Calc")
	if lf == nil {
		t.Fatal("missing compiled func example/pp.Calc")
	}
	if _, _, nAsm := findInlineAsm(t, lf); nAsm != 0 {
		t.Fatalf("expected branch-free Calc to lower to pure LIR, got %d OpInlineAsm", nAsm)
	}
	// Verify constant 40 (10<<2) and 16 (from go_asm.h) were materialized.
	found40, found16 := false, false
	b0 := lf.Block(lf.EntryBlock())
	for i := range b0.NumValues() {
		v := lf.Value(b0.ValueID(i))
		if v.Op == lir.OpConstInt && v.AuxInt == 40 {
			found40 = true
		}
		if v.Op == lir.OpConstInt && v.AuxInt == 16 {
			found16 = true
		}
	}
	if !found40 || !found16 {
		t.Fatalf("expected expanded macro constants 40 and 16 in pure LIR (found40=%v, found16=%v)", found40, found16)
	}
}

func TestDataAndGloblLowering(t *testing.T) {
	file1 := `
#include "textflag.h"

DATA ktable<>+0(SB)/1, $0x7f
DATA ktable<>+1(SB)/1, $0x80
DATA ktable<>+2(SB)/2, $0x1234
DATA ktable<>+4(SB)/4, $0x428a2f98
DATA ktable<>+8(SB)/8, $0x0405060700010203
GLOBL ktable<>(SB), RODATA|NOPTR, $16

DATA ·shared(SB)/4, $1.5
DATA ·shared+8(SB)/8, $-2.25
GLOBL ·shared(SB), DUPOK|RODATA, $16

DATA ·ptrs+0(SB)/8, $crypto∕sha256·block+16(SB)
DATA ·ptrs+8(SB)/8, $ktable<>(SB)
GLOBL ·ptrs(SB), NOPTR, $16

GLOBL ·zeroBuf(SB), NOPTR, $32
GLOBL ·tlsSlot(SB), TLSBSS|NOPTR, $8
`
	// Second file defines its own file-local ktable<> to verify disambiguation.
	file2 := `
#include "textflag.h"
DATA ktable<>+0(SB)/4, $0xdeadbeef
GLOBL ktable<>(SB), RODATA, $4
`
	cfg := Config{
		PkgPath: "crypto/demo",
		Target:  mustTarget(t, "linux", "amd64"),
	}
	cgu, err := Compile(cfg, []SourceFile{
		{Name: "tables1_amd64.s", Data: []byte(file1)},
		{Name: "tables2_amd64.s", Data: []byte(file2)},
	})
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}

	// 1. ktable<> from file1
	kt := findGlobal(cgu, "crypto/demo.ktable")
	if kt == nil {
		t.Fatal("missing global crypto/demo.ktable")
	}
	if !kt.Const || kt.Linkage != lir.LinkInternal || kt.Vis != lir.VisHidden || kt.Align != 16 {
		t.Fatalf("ktable attrs = (const=%v link=%v vis=%v align=%d), want (true, Internal, Hidden, 16)",
			kt.Const, kt.Linkage, kt.Vis, kt.Align)
	}
	wantBytes := make([]byte, 16)
	wantBytes[0] = 0x7f
	wantBytes[1] = 0x80
	binary.LittleEndian.PutUint16(wantBytes[2:4], 0x1234)
	binary.LittleEndian.PutUint32(wantBytes[4:8], 0x428a2f98)
	binary.LittleEndian.PutUint64(wantBytes[8:16], 0x0405060700010203)
	if !bytes.Equal(kt.Data, wantBytes) {
		t.Fatalf("ktable bytes = %x, want %x", kt.Data, wantBytes)
	}

	// 2. Second file's file-local ktable<> disambiguated without duplicate-sym collision.
	kt2 := findGlobal(cgu, "crypto/demo.ktable$f1")
	if kt2 == nil || binary.LittleEndian.Uint32(kt2.Data) != 0xdeadbeef {
		t.Fatalf("unexpected disambiguated file2 ktable: %+v", kt2)
	}

	// 3. DUPOK + RODATA float table
	sh := findGlobal(cgu, "crypto/demo.shared")
	if sh == nil || !sh.Const || sh.Linkage != lir.LinkOnceODR {
		t.Fatalf("unexpected shared global: %+v", sh)
	}
	if got := math.Float32frombits(binary.LittleEndian.Uint32(sh.Data[0:4])); got != 1.5 {
		t.Fatalf("shared float32 = %v, want 1.5", got)
	}
	if got := math.Float64frombits(binary.LittleEndian.Uint64(sh.Data[8:16])); got != -2.25 {
		t.Fatalf("shared float64 = %v, want -2.25", got)
	}

	// 4. Relocations with U+2215 (∕) and U+00B7 (·) canonicalization
	ptrs := findGlobal(cgu, "crypto/demo.ptrs")
	if ptrs == nil || len(ptrs.Relocs) != 2 {
		t.Fatalf("unexpected ptrs global/relocs: %+v", ptrs)
	}
	if ptrs.Relocs[0] != (lir.Reloc{Offset: 0, Sym: "crypto/sha256.block", Addend: 16, Kind: 1}) {
		t.Fatalf("reloc[0] = %+v, want crypto/sha256.block+16 AbsPtr", ptrs.Relocs[0])
	}
	if ptrs.Relocs[1] != (lir.Reloc{Offset: 8, Sym: "crypto/demo.ktable", Addend: 0, Kind: 1}) {
		t.Fatalf("reloc[1] = %+v, want crypto/demo.ktable AbsPtr", ptrs.Relocs[1])
	}

	// 5. Zero-init BSS & TLSBSS
	zb := findGlobal(cgu, "crypto/demo.zeroBuf")
	if zb == nil || zb.Data != nil || zb.Align != 32 {
		t.Fatalf("unexpected zeroBuf global: %+v", zb)
	}
	tls := findGlobal(cgu, "crypto/demo.tlsSlot")
	if tls == nil || !tls.IsTLS() {
		t.Fatalf("expected TLS global for TLSBSS, got %+v", tls)
	}
}

func TestPureLIRDirectLowering(t *testing.T) {
	amd64Src := `
#include "textflag.h"

TEXT ·Nop(SB), NOSPLIT, $0-0
	RET

TEXT ·Const42(SB), NOSPLIT, $0-8
	MOVQ $42, ret+0(FP)
	RET

TEXT ·Zero(SB), NOSPLIT, $0-8
	XORQ AX, AX
	MOVQ AX, ret+0(FP)
	RET

TEXT ·BswapPopcnt(SB), NOSPLIT, $0-16
	MOVQ x+0(FP), AX
	BSWAPQ AX
	POPCNTQ AX, AX
	MOVQ AX, ret+8(FP)
	RET

TEXT ·CopyBytes(SB), NOSPLIT, $0-24
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	REP; MOVSB
	RET
`
	cfg := Config{
		PkgPath: "pure/amd64",
		Target:  mustTarget(t, "linux", "amd64"),
		Sigs: map[string]FuncSig{
			"CopyBytes": {
				Params: []Slot{{Name: "dst", Kind: SlotPtr}, {Name: "src", Kind: SlotPtr}, {Name: "n", Kind: SlotI64}},
			},
		},
	}
	cgu, err := Compile(cfg, []SourceFile{{Name: "pure_amd64.s", Data: []byte(amd64Src)}})
	if err != nil {
		t.Fatalf("Compile pure amd64 failed: %v", err)
	}
	for _, name := range []string{"Nop", "Const42", "Zero", "BswapPopcnt", "CopyBytes"} {
		fn := cgu.Func("pure/amd64." + name)
		if fn == nil {
			t.Fatalf("missing func %s", name)
		}
		if _, _, nAsm := findInlineAsm(t, fn); nAsm != 0 {
			t.Fatalf("func %s should lower to pure LIR (0 OpInlineAsm), got %d", name, nAsm)
		}
	}
	if !hasOp(cgu.Func("pure/amd64.BswapPopcnt"), lir.OpHWIntrinsic) {
		t.Fatal("expected OpHWIntrinsic in BswapPopcnt")
	}
	if !hasOp(cgu.Func("pure/amd64.CopyBytes"), lir.OpMemcpy) {
		t.Fatal("expected OpMemcpy in CopyBytes")
	}

	// ARM64 ABIInternal pure-LIR fast path (REV + ADD + ZR).
	arm64Src := `
#include "textflag.h"
TEXT ·RevAdd<ABIInternal>(SB), NOSPLIT, $0-24
	REV R0, R0
	ADD R1, R0, R0
	RET

TEXT ·RetZero(SB), NOSPLIT, $0-8
	MOVD ZR, ret+0(FP)
	RET
`
	armCfg := Config{
		PkgPath: "pure/arm64",
		Target:  mustTarget(t, "darwin", "arm64"),
		Sigs: map[string]FuncSig{
			"RevAdd": {
				ABI:     ABIInternal,
				Params:  []Slot{{Name: "a", Kind: SlotI64}, {Name: "b", Kind: SlotI64}},
				Results: []Slot{{Name: "out", Kind: SlotI64}},
			},
		},
	}
	armCGU, err := Compile(armCfg, []SourceFile{{Name: "pure_arm64.s", Data: []byte(arm64Src)}})
	if err != nil {
		t.Fatalf("Compile pure arm64 failed: %v", err)
	}
	revAdd := armCGU.Func("pure/arm64.RevAdd")
	if _, _, nAsm := findInlineAsm(t, revAdd); nAsm != 0 {
		t.Fatalf("expected arm64 RevAdd to lower to pure LIR, got %d OpInlineAsm", nAsm)
	}
	if !hasOp(revAdd, lir.OpHWIntrinsic) || !hasOp(revAdd, lir.OpIAdd) {
		t.Fatal("expected OpHWIntrinsic(bswap) and OpIAdd in arm64 RevAdd")
	}
	if _, _, nAsm := findInlineAsm(t, armCGU.Func("pure/arm64.RetZero")); nAsm != 0 {
		t.Fatalf("expected arm64 RetZero to lower to pure LIR, got %d OpInlineAsm", nAsm)
	}
}

func TestAMD64GOROOTIdioms(t *testing.T) {
	t.Run("bytealg_IndexByte", func(t *testing.T) {
		src := `
#include "go_asm.h"
#include "textflag.h"

TEXT ·IndexByte(SB), NOSPLIT, $0-40
	MOVQ b_base+0(FP), SI
	MOVQ b_len+8(FP), BX
	MOVB c+24(FP), AL
	LEAQ ret+32(FP), R8
	JMP  indexbytebody<>(SB)

TEXT indexbytebody<>(SB), NOSPLIT, $0
	MOVD AX, X0
	PUNPCKLBW X0, X0
	PSHUFL $0, X0, X0
	CMPQ BX, $16
	JLT small
	MOVQ SI, DI
	LEAQ -16(SI)(BX*1), AX
	PCALIGN $16
sseloop:
	MOVOU (DI), X1
	PCMPEQB X0, X1
	PMOVMSKB X1, DX
	BSFL DX, DX
	JNZ ssesuccess
	ADDQ $16, DI
	CMPQ DI, AX
	JB sseloop
failure:
	MOVQ $-1, (R8)
	RET
ssesuccess:
	SUBQ SI, DI
	ADDQ DX, DI
	MOVQ DI, (R8)
	RET
small:
	PCMPESTRI $0x08, (SI), X0
	JEQ failure
	MOVQ CX, (R8)
	RET
`
		cfg := Config{
			PkgPath: "internal/bytealg",
			Target:  mustTarget(t, "linux", "amd64"),
			Sigs: map[string]FuncSig{
				"IndexByte": {
					Params: []Slot{
						{Name: "b_base", Kind: SlotPtr},
						{Name: "b_len", Kind: SlotI64},
						{Name: "b_cap", Kind: SlotI64},
						{Name: "c", Kind: SlotI8},
					},
					Results: []Slot{{Name: "ret", Kind: SlotI64}},
				},
			},
		}
		cgu, err := Compile(cfg, []SourceFile{{Name: "indexbyte_amd64.s", Data: []byte(src)}})
		if err != nil {
			t.Fatalf("Compile IndexByte amd64 failed: %v", err)
		}

		idxFn := cgu.Func("internal/bytealg.IndexByte")
		if idxFn == nil {
			t.Fatal("missing internal/bytealg.IndexByte")
		}
		if !hasOp(idxFn, lir.OpStackAlloc) || !hasOp(idxFn, lir.OpLoad) {
			t.Fatal("expected OpStackAlloc + OpLoad for address-taken LEAQ ret+32(FP)")
		}
		asm, constraints, n := findInlineAsm(t, idxFn)
		if n != 1 {
			t.Fatalf("got %d OpInlineAsm, want 1", n)
		}
		for _, want := range []string{"movq $0, %rsi", "movq $1, %rbx", "movb $3, %al", "movq $4, %r8", "jmp internal/bytealg.indexbytebody"} {
			if !strings.Contains(asm, want) {
				t.Errorf("IndexByte asm missing %q:\n%s", want, asm)
			}
		}
		if !strings.Contains(constraints, "~{r8}") || !strings.Contains(constraints, "~{memory}") {
			t.Errorf("IndexByte constraints missing expected clobbers: %s", constraints)
		}

		bodyFn := cgu.Func("internal/bytealg.indexbytebody")
		if bodyFn == nil || bodyFn.Spec.Linkage != lir.LinkInternal {
			t.Fatalf("expected internal indexbytebody, got %+v", bodyFn)
		}
		bodyAsm, bodyCons, _ := findInlineAsm(t, bodyFn)
		for _, want := range []string{
			"cmpq $$16, %rbx",        // Reversed Plan 9 CMPQ BX, $16
			"leaq -16(%rsi,%rbx,1),", // Scaled-index addressing
			".balign 16",
			"movdqu (%rdi), %xmm1",
			"pcmpeqb %xmm0, %xmm1",
			"pmovmskb %xmm1, %edx",
			"pcmpestri $$8, (%rsi), %xmm0",
			"jmp .L1_ret", // Mid-function RET rewritten to exit label
			".L1_ret:",
		} {
			if !strings.Contains(bodyAsm, want) {
				t.Errorf("indexbytebody asm missing %q:\n%s", want, bodyAsm)
			}
		}
		for _, wantClob := range []string{"~{cc}", "~{memory}", "~{rcx}", "~{xmm0}", "~{xmm1}"} {
			if !strings.Contains(bodyCons, wantClob) {
				t.Errorf("indexbytebody constraints missing %s: %s", wantClob, bodyCons)
			}
		}
	})

	t.Run("math_big_addVV_and_crypto", func(t *testing.T) {
		src := `
#include "textflag.h"

DATA flip_mask<>+0(SB)/8, $0x0405060700010203
DATA flip_mask<>+8(SB)/8, $0x0c0d0e0f08090a0b
GLOBL flip_mask<>(SB), RODATA|NOPTR, $16

TEXT ·addVV(SB), NOSPLIT, $0
	MOVQ z_len+8(FP), BX
	MOVQ x_base+24(FP), SI
	MOVQ y_base+48(FP), DI
	MOVQ z_base+0(FP), R8
	MOVQ BX, R9
	ANDQ $3, R9
	SHRQ $2, BX
	MOVQ $0, R10
loop1:
	TESTQ R9, R9; JZ loop1done
	ADDQ R10, R10
	MOVQ 0(SI), R10
	ADCQ 0(DI), R10
	MOVQ R10, 0(R8)
	SBBQ R10, R10
	LEAQ 8(SI), SI
	LEAQ 8(DI), DI
	LEAQ 8(R8), R8
	SUBQ $1, R9; JNZ loop1
loop1done:
	NEGQ R10
	MOVQ R10, c+72(FP)
	RET

TEXT ·aesBlock(SB), NOSPLIT, $0-24
	MOVQ key+0(FP), AX
	MOVQ src+8(FP), SI
	MOVQ dst+16(FP), DI
	MOVOU (SI), X0
	MOVOU flip_mask<>(SB), X1
	PXOR X1, X0
	AESENC (AX), X0
	AESENCLAST 16(AX), X0
	MOVOU X0, (DI)
	RET
`
		cfg := Config{
			PkgPath: "math/big",
			Target:  mustTarget(t, "linux", "amd64"),
		}
		cgu, err := Compile(cfg, []SourceFile{{Name: "arith_amd64.s", Data: []byte(src)}})
		if err != nil {
			t.Fatalf("Compile addVV+aesBlock failed: %v", err)
		}
		addFn := cgu.Func("math/big.addVV")
		if addFn == nil || len(addFn.Spec.Sig.Params) != 4 || len(addFn.Spec.Sig.Results) != 1 {
			t.Fatalf("unexpected inferred addVV sig: %+v", addFn.Spec.Sig)
		}
		asm, cons, _ := findInlineAsm(t, addFn)
		for _, want := range []string{"adcq (%rdi), %r10", "sbbq %r10, %r10", "movq %r10, $0", "je .L0_loop1done"} {
			if !strings.Contains(asm, want) {
				t.Errorf("addVV asm missing %q:\n%s", want, asm)
			}
		}
		if !strings.HasPrefix(cons, "=&r,") {
			t.Errorf("addVV constraints should start with output =&r, got %s", cons)
		}

		aesFn := cgu.Func("math/big.aesBlock")
		if aesFn == nil || !hasOp(aesFn, lir.OpSymAddr) {
			t.Fatal("expected aesBlock with OpSymAddr binding to flip_mask")
		}
		aesAsm, aesCons, _ := findInlineAsm(t, aesFn)
		for _, want := range []string{"pxor %xmm1, %xmm0", "aesenc (%rax), %xmm0", "aesenclast 16(%rax), %xmm0"} {
			if !strings.Contains(aesAsm, want) {
				t.Errorf("aesBlock asm missing %q:\n%s", want, aesAsm)
			}
		}
		if !strings.Contains(aesCons, "~{xmm0}") || !strings.Contains(aesCons, "~{xmm1}") {
			t.Errorf("aesBlock constraints missing XMM clobbers: %s", aesCons)
		}
	})
}

func TestARM64GOROOTIdioms(t *testing.T) {
	src := `
#include "textflag.h"

#define HASHUPDATE \
	SHA256H V9.S4, V3, V2 \
	SHA256H2 V9.S4, V8, V3 \
	VMOV V2.B16, V8.B16

DATA ·_K+0(SB)/4, $0x428a2f98
DATA ·_K+4(SB)/4, $0x71374491
DATA ·_K+8(SB)/4, $0xb5c0fbcf
DATA ·_K+12(SB)/4, $0xe9b5dba5
GLOBL ·_K(SB), RODATA|NOPTR, $16

TEXT ·IndexByte<ABIInternal>(SB), NOSPLIT, $0-40
	MOVD R3, R2
	B ·IndexByteString<ABIInternal>(SB)

TEXT ·IndexByteString<ABIInternal>(SB), NOSPLIT, $0-32
	CBZ R1, fail
	MOVD $0x40100401, R5
	VMOV R2, V0.B16
	BIC $0x1f, R0, R3
	ANDS $0x1f, R0, R9
	BEQ loop
	CMP R0, R3
	BLO 2(PC)
	VLD1.P (R3), [V1.B16, V2.B16]
	SUB $0x20, R9, R4
	VCMEQ V0.B16, V1.B16, V3.B16
	VAND V5.B16, V3.B16, V3.B16
	VADDP V3.B16, V3.B16, V6.B16
	VMOV V6.D[0], R6
	LSL $1, R9, R4
	LSR R4, R6, R6
	CBNZ R6, done
loop:
	EOR R0, R1, R0
	ORR $1, R0, R0
	B done
fail:
	MOVD $-1, R0
done:
	RET

TEXT ·shaAesStub(SB), NOSPLIT, $0-16
	MOVD dig+0(FP), R0
	MOVD p+8(FP), R1
	ADR ·_K(SB), R2
	VLD1 (R0), [V0.S4, V1.S4]
	VLD1.P 16(R2), [V9.S4]
	AESE V1.B16, V0.B16
	AESMC V0.B16, V0.B16
	HASHUPDATE
	REV R1, R3
	VST1 [V0.S4, V1.S4], (R0)
	RET
`
	cfg := Config{
		PkgPath: "crypto/sha256",
		Target:  mustTarget(t, "darwin", "arm64"),
		Sigs: map[string]FuncSig{
			"IndexByte": {
				Params: []Slot{
					{Name: "b_base", Kind: SlotPtr},
					{Name: "b_len", Kind: SlotI64},
					{Name: "b_cap", Kind: SlotI64},
					{Name: "c", Kind: SlotI8},
				},
				Results: []Slot{{Name: "ret", Kind: SlotI64}},
			},
			"IndexByteString": {
				Params: []Slot{
					{Name: "s_base", Kind: SlotPtr},
					{Name: "s_len", Kind: SlotI64},
					{Name: "c", Kind: SlotI8},
				},
				Results: []Slot{{Name: "ret", Kind: SlotI64}},
			},
		},
	}

	cgu, err := Compile(cfg, []SourceFile{{Name: "sha256_arm64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile arm64 idioms failed: %v", err)
	}

	// Verify RODATA table
	kTbl := findGlobal(cgu, "crypto/sha256._K")
	if kTbl == nil || !kTbl.Const || binary.LittleEndian.Uint32(kTbl.Data[0:4]) != 0x428a2f98 {
		t.Fatalf("unexpected _K global: %+v", kTbl)
	}

	// Verify IndexByteString UAL translation
	ibs := cgu.Func("crypto/sha256.IndexByteString")
	if ibs == nil {
		t.Fatal("missing crypto/sha256.IndexByteString")
	}
	ibsAsm, ibsCons, _ := findInlineAsm(t, ibs)
	for _, want := range []string{
		"mov x0, $1", // ABIInternal prologue
		"cbz x1, L1_fail",
		"mov x5, #0x40100401",
		"dup v0.16b, w2",
		"bic x3, x0, #31",
		"b.eq L1_loop",
		"cmp x3, x0", // Reversed Plan 9 CMP R0, R3
		"b.lo L1_pc_",
		"ld1 {v1.16b, v2.16b}, [x3], #32",
		"sub x4, x9, #32",
		"cmeq v3.16b, v1.16b, v0.16b",
		"umov x6, v6.d[0]",
		"lsl x4, x9, #1",
		"lsr x6, x6, x4",
		"cbnz x6, L1_done",
		"eor x0, x1, x0",
		"orr x0, x0, #1",
		"mov $0, x0", // ABIInternal epilogue
	} {
		if !strings.Contains(ibsAsm, want) {
			t.Errorf("IndexByteString arm64 asm missing %q:\n%s", want, ibsAsm)
		}
	}
	for _, clob := range []string{"~{cc}", "~{v0}", "~{v1}", "~{v6}", "~{x3}", "~{x5}"} {
		if !strings.Contains(ibsCons, clob) {
			t.Errorf("IndexByteString constraints missing %s: %s", clob, ibsCons)
		}
	}

	// Verify shaAesStub (ADR -> OpSymAddr, VLD1, VST1, AESE, SHA256H macro, REV)
	stub := cgu.Func("crypto/sha256.shaAesStub")
	if stub == nil || !hasOp(stub, lir.OpSymAddr) {
		t.Fatal("expected shaAesStub with OpSymAddr for _K")
	}
	stubAsm, stubCons, _ := findInlineAsm(t, stub)
	for _, want := range []string{
		"ld1 {v0.4s, v1.4s}, [x0]",
		"ld1 {v9.4s}, [x2], #16",
		"aese v0.16b, v1.16b",
		"aesmc v0.16b, v0.16b",
		"sha256h q2, q3, v9.4s",
		"sha256h2 q3, q8, v9.4s",
		"mov v8.16b, v2.16b",
		"rev x3, x1",
		"st1 {v0.4s, v1.4s}, [x0]",
	} {
		if !strings.Contains(stubAsm, want) {
			t.Errorf("shaAesStub arm64 asm missing %q:\n%s", want, stubAsm)
		}
	}
	if !strings.Contains(stubCons, "~{memory}") || !strings.Contains(stubCons, "~{v0}") || !strings.Contains(stubCons, "~{v8}") {
		t.Errorf("shaAesStub constraints missing expected clobbers: %s", stubCons)
	}
}

func TestNegativeDiagnostics(t *testing.T) {
	amd64Tgt := mustTarget(t, "linux", "amd64")

	cases := []struct {
		name     string
		cfg      Config
		src      string
		wantCode string
		wantLine int
	}{
		{
			name:     "nil_target",
			cfg:      Config{PkgPath: "bad"},
			src:      "TEXT ·F(SB), $0\nRET\n",
			wantCode: "PLAN9001",
		},
		{
			name:     "unsupported_arch_wasm",
			cfg:      Config{PkgPath: "bad", Target: mustTarget(t, "wasip1", "wasm")},
			src:      "TEXT ·F(SB), $0\nRET\n",
			wantCode: "PLAN9002",
		},
		{
			name:     "malformed_TEXT_missing_SB",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "\nTEXT ·Bad, $0\nRET\n",
			wantCode: "PLAN9023",
			wantLine: 2,
		},
		{
			name:     "malformed_TEXT_missing_frame",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "TEXT ·Bad(SB), 4, 16\nRET\n",
			wantCode: "PLAN9023",
			wantLine: 1,
		},
		{
			name:     "unclosed_ifdef",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "#ifdef GOARCH_amd64\nTEXT ·F(SB), $0\nRET\n",
			wantCode: "PLAN9014",
			wantLine: 1,
		},
		{
			name:     "stray_endif",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "TEXT ·F(SB), $0\n#endif\nRET\n",
			wantCode: "PLAN9013",
			wantLine: 2,
		},
		{
			name:     "unclosed_block_comment",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "TEXT ·F(SB), $0\n/* never closed\nRET\n",
			wantCode: "PLAN9010",
			wantLine: 2,
		},
		{
			name:     "missing_closing_paren",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "TEXT ·F(SB), $0\nMOVQ 8(AX, BX\nRET\n",
			wantCode: "PLAN9022",
			wantLine: 2,
		},
		{
			name:     "missing_closing_bracket",
			cfg:      Config{PkgPath: "bad", Target: mustTarget(t, "darwin", "arm64")},
			src:      "TEXT ·F(SB), $0\nVLD1 (R0), [V0.S4, V1.S4\nRET\n",
			wantCode: "PLAN9022",
			wantLine: 2,
		},
		{
			name:     "data_without_globl",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "DATA ·orphan+0(SB)/8, $1\n",
			wantCode: "PLAN9030",
			wantLine: 1,
		},
		{
			name:     "data_out_of_bounds",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "DATA ·small+8(SB)/8, $1\nGLOBL ·small(SB), $8\n",
			wantCode: "PLAN9032",
			wantLine: 1,
		},
		{
			name:     "unknown_include",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "#include \"nonexistent.h\"\n",
			wantCode: "PLAN9015",
			wantLine: 1,
		},
		{
			name:     "duplicate_TEXT",
			cfg:      Config{PkgPath: "bad", Target: amd64Tgt},
			src:      "TEXT ·Dup(SB), $0\nRET\nTEXT ·Dup(SB), $0\nRET\n",
			wantCode: "PLAN9041",
			wantLine: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile(tc.cfg, []SourceFile{{Name: tc.name + ".s", Data: []byte(tc.src)}})
			if err == nil {
				t.Fatalf("expected error with code %s, got nil", tc.wantCode)
			}
			var pErr *Error
			if !errors.As(err, &pErr) {
				t.Fatalf("expected *plan9asm.Error, got %T: %v", err, err)
			}
			found := false
			for _, d := range pErr.Diagnostics {
				if d.Code == tc.wantCode && d.Severity == diag.SeverityError {
					if tc.wantLine > 0 && d.Span.Line != tc.wantLine {
						t.Errorf("diagnostic %s line = %d, want %d (msg: %s)", d.Code, d.Span.Line, tc.wantLine, d.Message)
					}
					found = true
				}
			}
			if !found {
				t.Fatalf("expected diagnostic code %s, got: %v", tc.wantCode, pErr.Diagnostics)
			}
		})
	}
}

func TestDeterminismAndRealGOROOTFiles(t *testing.T) {
	src := `
#include "textflag.h"
DATA tbl<>+0(SB)/8, $0x1122334455667788
GLOBL tbl<>(SB), RODATA|NOPTR, $8
TEXT ·Hash(SB), NOSPLIT, $0-16
	MOVQ x+0(FP), AX
	MOVQ tbl<>(SB), BX
	XORQ BX, AX
	CMPQ AX, $0
	JNE ok
	MOVQ $1, AX
ok:
	MOVQ AX, ret+8(FP)
	RET
`
	cfg := Config{PkgPath: "det/pkg", Target: mustTarget(t, "linux", "amd64")}
	cgu1, err := Compile(cfg, []SourceFile{{Name: "hash_amd64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile 1 failed: %v", err)
	}
	cgu2, err := Compile(cfg, []SourceFile{{Name: "hash_amd64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile 2 failed: %v", err)
	}
	if cgu1.Hash != cgu2.Hash {
		t.Fatalf("non-deterministic CGU hash: %x != %x", cgu1.Hash, cgu2.Hash)
	}
	a1, c1, _ := findInlineAsm(t, cgu1.Func("det/pkg.Hash"))
	a2, c2, _ := findInlineAsm(t, cgu2.Func("det/pkg.Hash"))
	if a1 != a2 || c1 != c2 {
		t.Fatalf("non-deterministic inline asm output:\n1: %s | %s\n2: %s | %s", a1, c1, a2, c2)
	}

	// Smoke-test compiling real unmodified GOROOT stdlib .s files when available.
	goroot := runtime.GOROOT()
	if goroot == "" {
		return
	}
	realCases := []struct {
		rel     string
		pkgPath string
		goos    string
		goarch  string
		headers map[string]string
	}{
		{
			rel: "src/internal/bytealg/indexbyte_amd64.s", pkgPath: "internal/bytealg", goos: "linux", goarch: "amd64",
			headers: map[string]string{"go_asm.h": "#define const_offsetX86HasAVX2 16\n"},
		},
		{rel: "src/internal/bytealg/indexbyte_arm64.s", pkgPath: "internal/bytealg", goos: "darwin", goarch: "arm64"},
		{rel: "src/internal/bytealg/equal_arm64.s", pkgPath: "internal/bytealg", goos: "darwin", goarch: "arm64"},
		{rel: "src/internal/runtime/atomic/atomic_amd64.s", pkgPath: "internal/runtime/atomic", goos: "linux", goarch: "amd64"},
		{rel: "src/math/big/arith_amd64.s", pkgPath: "math/big", goos: "linux", goarch: "amd64"},
		{rel: "src/crypto/internal/fips140/sha256/sha256block_amd64.s", pkgPath: "crypto/internal/fips140/sha256", goos: "linux", goarch: "amd64"},
		{rel: "src/crypto/internal/fips140/sha256/sha256block_arm64.s", pkgPath: "crypto/internal/fips140/sha256", goos: "darwin", goarch: "arm64"},
	}
	for _, rc := range realCases {
		full := filepath.Join(goroot, filepath.FromSlash(rc.rel))
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		rcfg := Config{PkgPath: rc.pkgPath, Target: mustTarget(t, rc.goos, rc.goarch), Headers: rc.headers}
		cgu, err := Compile(rcfg, []SourceFile{{Name: filepath.Base(full), Data: data}})
		if err != nil {
			t.Errorf("failed compiling unmodified GOROOT %s: %v", rc.rel, err)
			continue
		}
		if len(cgu.Funcs) == 0 {
			t.Errorf("compiled GOROOT %s produced 0 functions", rc.rel)
		}
	}
}

func TestMultiResultABIDualAndAddressingModes(t *testing.T) {
	// 1. Multi-result OpInlineAsm (OpSelectN), dual <ABI0>+<ABIInternal>, #elif/#undef, Rel32, pure-LIR ptr load/store.
	amd64Src := `
#include "textflag.h"
#define MODE 2
#if MODE == 1
  #define PICK 11
#elif MODE == 2
  #define PICK 22
#else
  #define PICK 33
#endif
#undef MODE

DATA ·rel32tbl+0(SB)/4, $·Dual<ABI0>(SB)
GLOBL ·rel32tbl(SB), RODATA, $4

TEXT ·LoadStoreOffset(SB), NOSPLIT, $0-24
	MOVQ src+0(FP), SI
	MOVQ dst+8(FP), DI
	MOVQ 8(SI), AX
	ADDQ $PICK, AX
	MOVQ AX, 16(DI)
	MOVQ AX, ret+16(FP)
	RET

TEXT ·AddCarry(SB), NOSPLIT, $0-32
	MOVQ x+0(FP), AX
	MOVQ y+8(FP), BX
	ADDQ BX, AX
	JNC noc
	MOVQ $1, CX
	JMP done
noc:
	MOVQ $0, CX
done:
	MOVQ AX, sum+16(FP)
	MOVQ CX, carry+24(FP)
	RET

TEXT ·Dual<ABI0>(SB), NOSPLIT, $0-16
	MOVQ x+0(FP), AX
	JMP tail
tail:
	MOVQ AX, ret+8(FP)
	RET

TEXT ·Dual<ABIInternal>(SB), NOSPLIT, $0-16
	CMPQ AX, $0
	JNE ok
	MOVQ $1, AX
ok:
	RET
`
	cfg := Config{
		PkgPath: "edge/amd64",
		Target:  mustTarget(t, "linux", "amd64"),
		Sigs: map[string]FuncSig{
			"LoadStoreOffset": {
				Params:  []Slot{{Name: "src", Kind: SlotPtr}, {Name: "dst", Kind: SlotPtr}},
				Results: []Slot{{Name: "ret", Kind: SlotI64}},
			},
			"AddCarry": {
				Params:  []Slot{{Name: "x", Kind: SlotI64}, {Name: "y", Kind: SlotI64}},
				Results: []Slot{{Name: "sum", Kind: SlotI64}, {Name: "carry", Kind: SlotI64}},
			},
			"Dual": {
				Params:  []Slot{{Name: "x", Kind: SlotI64}},
				Results: []Slot{{Name: "ret", Kind: SlotI64}},
			},
		},
	}
	cgu, err := Compile(cfg, []SourceFile{{Name: "edge_amd64.s", Data: []byte(amd64Src)}})
	if err != nil {
		t.Fatalf("Compile edge amd64 failed: %v", err)
	}
	ls := cgu.Func("edge/amd64.LoadStoreOffset")
	if _, _, nAsm := findInlineAsm(t, ls); nAsm != 0 {
		t.Fatalf("expected LoadStoreOffset pure LIR, got %d OpInlineAsm", nAsm)
	}
	if !hasOp(ls, lir.OpGEP) || !hasOp(ls, lir.OpLoad) || !hasOp(ls, lir.OpStore) {
		t.Fatal("expected OpGEP + OpLoad + OpStore in LoadStoreOffset")
	}
	ac := cgu.Func("edge/amd64.AddCarry")
	if !hasOp(ac, lir.OpSelectN) {
		t.Fatal("expected OpSelectN for multi-result AddCarry OpInlineAsm")
	}
	if cgu.Func("edge/amd64.Dual") == nil || cgu.Func("edge/amd64.Dual.abi0") == nil {
		t.Fatal("expected both edge/amd64.Dual (ABIInternal) and edge/amd64.Dual.abi0 (ABI0)")
	}
	dualAsm, _, _ := findInlineAsm(t, cgu.Func("edge/amd64.Dual"))
	if !strings.Contains(dualAsm, "movq $1, %rax") || !strings.Contains(dualAsm, "movq %rax, $0") {
		t.Errorf("expected ABIInternal amd64 prologue/epilogue in Dual:\n%s", dualAsm)
	}
	relTbl := findGlobal(cgu, "edge/amd64.rel32tbl")
	if relTbl == nil || len(relTbl.Relocs) != 1 || relTbl.Relocs[0].Kind != 2 {
		t.Fatalf("expected Rel32 relocation in rel32tbl, got %+v", relTbl)
	}

	// 2. ARM64 pre/post-index MOVD.P / MOVD.W, shifted register R1<<3, TBZ, MOVW/MOVB loads & stores.
	armSrc := `
#include "textflag.h"
TEXT ·ShiftIndex(SB), NOSPLIT, $0-24
	MOVD p+0(FP), R0
	MOVD n+8(FP), R1
	MOVD.P 8(R0), R2
	MOVW.W -4(R0), R3
	MOVB R3, (R0)
	ADD R1<<3, R2, R4
	TBZ $0, R4, zero
	MOVD R4, ret+16(FP)
	RET
zero:
	MOVD ZR, ret+16(FP)
	RET
`
	armCGU, err := Compile(Config{
		PkgPath: "edge/arm64",
		Target:  mustTarget(t, "linux", "arm64"),
		Sigs: map[string]FuncSig{
			"ShiftIndex": {
				Params:  []Slot{{Name: "p", Kind: SlotPtr}, {Name: "n", Kind: SlotI64}},
				Results: []Slot{{Name: "ret", Kind: SlotI64}},
			},
		},
	}, []SourceFile{{Name: "edge_arm64.s", Data: []byte(armSrc)}})
	if err != nil {
		t.Fatalf("Compile edge arm64 failed: %v", err)
	}
	sAsm, _, _ := findInlineAsm(t, armCGU.Func("edge/arm64.ShiftIndex"))
	for _, want := range []string{
		"ldr x2, [x0], #8",
		"ldrsw x3, [x0, #-4]!",
		"strb w3, [x0]",
		"add x4, x2, x1, lsl #3",
		"tbz x4, #0, .L0_zero",
		"b .L0_ret",
		"mov $0, xzr",
	} {
		if !strings.Contains(sAsm, want) {
			t.Errorf("ShiftIndex arm64 asm missing %q:\n%s", want, sAsm)
		}
	}

	// Verify Darwin Mach-O targets emit `L`-prefixed local labels (not ELF `.L`).
	darwinCGU, err := Compile(Config{
		PkgPath: "edge/arm64",
		Target:  mustTarget(t, "darwin", "arm64"),
		Sigs: map[string]FuncSig{
			"ShiftIndex": {
				Params:  []Slot{{Name: "p", Kind: SlotPtr}, {Name: "n", Kind: SlotI64}},
				Results: []Slot{{Name: "ret", Kind: SlotI64}},
			},
		},
	}, []SourceFile{{Name: "edge_arm64.s", Data: []byte(armSrc)}})
	if err != nil {
		t.Fatalf("Compile edge darwin/arm64 failed: %v", err)
	}
	dAsm, _, _ := findInlineAsm(t, darwinCGU.Func("edge/arm64.ShiftIndex"))
	if strings.Contains(dAsm, ".L0_") {
		t.Errorf("darwin/arm64 must not emit ELF .L local labels:\n%s", dAsm)
	}
	for _, want := range []string{"tbz x4, #0, L0_zero", "b L0_ret", "L0_zero:", "L0_ret:"} {
		if !strings.Contains(dAsm, want) {
			t.Errorf("darwin/arm64 asm missing Mach-O local label %q:\n%s", want, dAsm)
		}
	}
}

func assertDiagCode(t *testing.T, err error, wantCode string) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %s, got nil", wantCode)
	}
	var pErr *Error
	if !errors.As(err, &pErr) {
		t.Fatalf("expected *plan9asm.Error, got %T: %v", err, err)
	}
	for _, d := range pErr.Diagnostics {
		if d.Code == wantCode && d.Severity == diag.SeverityError {
			return pErr
		}
	}
	t.Fatalf("expected diagnostic %s, got: %v", wantCode, pErr.Diagnostics)
	return nil
}

func TestReviewDataOverflowAndGloblCap(t *testing.T) {
	amd64Tgt := mustTarget(t, "linux", "amd64")

	t.Run("max_int64_offset_wrap_int", func(t *testing.T) {
		src := `
DATA ·x+9223372036854775800(SB)/8, $1
GLOBL ·x(SB), $16
`
		_, err := Compile(Config{PkgPath: "ovf", Target: amd64Tgt}, []SourceFile{{Name: "ovf.s", Data: []byte(src)}})
		assertDiagCode(t, err, "PLAN9032")
	})

	t.Run("max_int64_offset_wrap_float_and_string", func(t *testing.T) {
		src := `
DATA ·f+9223372036854775804(SB)/4, $1.5
GLOBL ·f(SB), $16
DATA ·s+9223372036854775804(SB)/8, $"abcd"
GLOBL ·s(SB), $16
`
		_, err := Compile(Config{PkgPath: "ovf", Target: amd64Tgt}, []SourceFile{{Name: "ovf_fs.s", Data: []byte(src)}})
		assertDiagCode(t, err, "PLAN9032")
	})

	t.Run("huge_globl_capped", func(t *testing.T) {
		src := `
DATA ·huge+0(SB)/8, $1
GLOBL ·huge(SB), $1073741824
`
		_, err := Compile(Config{PkgPath: "ovf", Target: amd64Tgt}, []SourceFile{{Name: "huge.s", Data: []byte(src)}})
		assertDiagCode(t, err, "PLAN9035")
	})
}

func TestReviewAMD64Clobbers(t *testing.T) {
	src := `
#include "textflag.h"

TEXT ·UseCPUID(SB), NOSPLIT, $0-8
	MOVQ $0, AX
	CPUID
	MOVQ AX, ret+0(FP)
	RET

TEXT ·UseCall(SB), NOSPLIT, $0-8
	CALL ·helper(SB)
	MOVQ AX, ret+0(FP)
	RET

TEXT ·UseRepMovsq(SB), NOSPLIT, $0-24
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	REP; MOVSQ
	RET

TEXT ·UseDiv(SB), NOSPLIT, $0-24
	MOVQ a+0(FP), AX
	MOVQ b+8(FP), BX
	CQO
	IDIVQ BX
	MOVQ AX, ret+16(FP)
	RET

TEXT ·UseAtomicAndStack(SB), NOSPLIT, $0-24
	MOVQ p+0(FP), SI
	MOVQ old+8(FP), AX
	MOVQ new+16(FP), BX
	PUSHQ CX
	LOCK; CMPXCHGQ BX, (SI)
	XCHGQ AX, DX
	XADDQ R8, R9
	POPQ CX
	RET
`
	cfg := Config{
		PkgPath: "clob/amd64",
		Target:  mustTarget(t, "linux", "amd64"),
	}
	cgu, err := Compile(cfg, []SourceFile{{Name: "clob_amd64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile clobbers amd64 failed: %v", err)
	}

	checkClobbers := func(fnName string, wants ...string) {
		t.Helper()
		fn := cgu.Func("clob/amd64." + fnName)
		if fn == nil {
			t.Fatalf("missing func %s", fnName)
		}
		_, cons, n := findInlineAsm(t, fn)
		if n != 1 {
			t.Fatalf("%s: got %d OpInlineAsm, want 1", fnName, n)
		}
		for _, w := range wants {
			if !strings.Contains(cons, w) {
				t.Errorf("%s constraints missing %q: %s", fnName, w, cons)
			}
		}
	}

	checkClobbers("UseCPUID", "~{rax}", "~{rbx}", "~{rcx}", "~{rdx}")
	checkClobbers("UseCall",
		"~{rax}", "~{rcx}", "~{rdx}", "~{rsi}", "~{rdi}",
		"~{r8}", "~{r9}", "~{r10}", "~{r11}",
		"~{xmm0}", "~{xmm7}", "~{xmm15}", "~{cc}", "~{memory}",
	)
	checkClobbers("UseRepMovsq", "~{rsi}", "~{rdi}", "~{rcx}", "~{memory}", "~{cc}")
	checkClobbers("UseDiv", "~{rax}", "~{rdx}", "~{cc}")
	checkClobbers("UseAtomicAndStack", "~{rax}", "~{rbx}", "~{rcx}", "~{rdx}", "~{r8}", "~{r9}", "~{rsp}", "~{cc}", "~{memory}")
}

func TestReviewARM64IndexedMemAndFPAddr(t *testing.T) {
	src := `
#include "textflag.h"

TEXT ·IndexedMem(SB), NOSPLIT, $0-24
	MOVD p+0(FP), R0
	MOVD idx+8(FP), R6
	MOVD (R0)(R6), R4
	MOVD (R0)(R6*8), R5
	MOVD (R0)(R6<<2), R7
	ADD R4, R5, R4
	ADD R7, R4, R4
	VLD1.P (R0)(R6), [V2.B16]
	MOVD R4, ret+16(FP)
	RET

TEXT ·FPAddrResult(SB), NOSPLIT, $0-40
	MOVD b_base+0(FP), R0
	MOVD b_len+8(FP), R1
	MOVBU c+24(FP), R2
	MOVD $ret+32(FP), R8
	MOVD R1, (R8)
	RET
`
	cfg := Config{
		PkgPath: "armidx",
		Target:  mustTarget(t, "linux", "arm64"),
		Sigs: map[string]FuncSig{
			"FPAddrResult": {
				Params: []Slot{
					{Name: "b_base", Kind: SlotPtr},
					{Name: "b_len", Kind: SlotI64},
					{Name: "b_cap", Kind: SlotI64},
					{Name: "c", Kind: SlotI8},
				},
				Results: []Slot{{Name: "ret", Kind: SlotI64}},
			},
		},
	}
	cgu, err := Compile(cfg, []SourceFile{{Name: "idx_arm64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile arm64 indexed mem & $FP failed: %v", err)
	}

	idxAsm, _, _ := findInlineAsm(t, cgu.Func("armidx.IndexedMem"))
	for _, want := range []string{
		"ldr x4, [x0, x6]",
		"ldr x5, [x0, x6, lsl #3]",
		"ldr x7, [x0, x6, lsl #2]",
		"ld1 {v2.16b}, [x0], x6",
	} {
		if !strings.Contains(idxAsm, want) {
			t.Errorf("IndexedMem arm64 asm missing %q:\n%s", want, idxAsm)
		}
	}

	fpFn := cgu.Func("armidx.FPAddrResult")
	if !hasOp(fpFn, lir.OpStackAlloc) || !hasOp(fpFn, lir.OpLoad) {
		t.Fatal("expected OpStackAlloc + OpLoad for arm64 MOVD $ret+32(FP), R8")
	}
	fpAsm, fpCons, _ := findInlineAsm(t, fpFn)
	if !strings.Contains(fpAsm, "mov x8, $4") || !strings.Contains(fpAsm, "str x1, [x8]") {
		t.Errorf("FPAddrResult arm64 asm mismatch:\n%s", fpAsm)
	}
	if !strings.Contains(fpCons, "~{memory}") || !strings.Contains(fpCons, "~{x8}") {
		t.Errorf("FPAddrResult arm64 constraints missing clobbers: %s", fpCons)
	}

	// Non-post-index VLD1 with index register must be rejected cleanly.
	badVld := `
TEXT ·BadVld(SB), $0-8
	MOVD p+0(FP), R0
	VLD1 (R0)(R10), [V2.B16]
	RET
`
	_, err = Compile(Config{PkgPath: "armidx", Target: mustTarget(t, "linux", "arm64")},
		[]SourceFile{{Name: "badvld.s", Data: []byte(badVld)}})
	assertDiagCode(t, err, "PLAN9040")
}

func TestReviewDeterministicMultiAddrOut(t *testing.T) {
	src := `
#include "textflag.h"
TEXT ·MultiAddr(SB), NOSPLIT, $0-32
	MOVQ x+0(FP), AX
	LEAQ r0+8(FP), R8
	LEAQ r1+16(FP), R9
	LEAQ r2+24(FP), R10
	MOVQ AX, (R8)
	MOVQ AX, (R9)
	MOVQ AX, (R10)
	RET
`
	cfg := Config{
		PkgPath: "detaddr",
		Target:  mustTarget(t, "linux", "amd64"),
		Sigs: map[string]FuncSig{
			"MultiAddr": {
				Params: []Slot{{Name: "x", Kind: SlotI64}},
				Results: []Slot{
					{Name: "r0", Kind: SlotI64},
					{Name: "r1", Kind: SlotI64},
					{Name: "r2", Kind: SlotI64},
				},
			},
		},
	}

	var wantSlots []string
	var wantAsm string
	for iter := range 25 {
		cgu, err := Compile(cfg, []SourceFile{{Name: "multi.s", Data: []byte(src)}})
		if err != nil {
			t.Fatalf("iter %d Compile failed: %v", iter, err)
		}
		fn := cgu.Func("detaddr.MultiAddr")
		b0 := fn.Block(fn.EntryBlock())
		var slots []string
		for i := range b0.NumValues() {
			v := fn.Value(b0.ValueID(i))
			if v.Op == lir.OpStackAlloc {
				slots = append(slots, v.AuxSym)
			}
		}
		asm, _, _ := findInlineAsm(t, fn)
		if iter == 0 {
			wantSlots, wantAsm = slots, asm
			if strings.Join(slots, ",") != "r0,r1,r2" {
				t.Fatalf("OpStackAlloc order = %v, want [r0 r1 r2]", slots)
			}
			continue
		}
		if strings.Join(slots, ",") != strings.Join(wantSlots, ",") || asm != wantAsm {
			t.Fatalf("non-deterministic MultiAddr at iter %d: slots=%v want=%v", iter, slots, wantSlots)
		}
	}
}

func TestReviewARM64PureLIRSignVsZeroExtend(t *testing.T) {
	src := `
#include "textflag.h"
TEXT ·LoadS32(SB), NOSPLIT, $0-16
	MOVD p+0(FP), R0
	MOVW (R0), R1
	MOVD R1, ret+8(FP)
	RET
TEXT ·LoadU32(SB), NOSPLIT, $0-16
	MOVD p+0(FP), R0
	MOVWU (R0), R1
	MOVD R1, ret+8(FP)
	RET
TEXT ·LoadS16(SB), NOSPLIT, $0-16
	MOVD p+0(FP), R0
	MOVH (R0), R1
	MOVD R1, ret+8(FP)
	RET
TEXT ·LoadU16(SB), NOSPLIT, $0-16
	MOVD p+0(FP), R0
	MOVHU (R0), R1
	MOVD R1, ret+8(FP)
	RET
TEXT ·LoadS8(SB), NOSPLIT, $0-16
	MOVD p+0(FP), R0
	MOVB (R0), R1
	MOVD R1, ret+8(FP)
	RET
TEXT ·LoadU8(SB), NOSPLIT, $0-16
	MOVD p+0(FP), R0
	MOVBU (R0), R1
	MOVD R1, ret+8(FP)
	RET
`
	cgu, err := Compile(Config{
		PkgPath: "ext/arm64",
		Target:  mustTarget(t, "linux", "arm64"),
	}, []SourceFile{{Name: "ext_arm64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile arm64 ext failed: %v", err)
	}

	for _, name := range []string{"LoadS32", "LoadS16", "LoadS8"} {
		fn := cgu.Func("ext/arm64." + name)
		if _, _, n := findInlineAsm(t, fn); n != 0 {
			t.Fatalf("%s should take pure-LIR fast path", name)
		}
		if !hasOp(fn, lir.OpSExt) || hasOp(fn, lir.OpZExt) {
			t.Errorf("%s must widen with OpSExt (not OpZExt)", name)
		}
	}
	for _, name := range []string{"LoadU32", "LoadU16", "LoadU8"} {
		fn := cgu.Func("ext/arm64." + name)
		if _, _, n := findInlineAsm(t, fn); n != 0 {
			t.Fatalf("%s should take pure-LIR fast path", name)
		}
		if !hasOp(fn, lir.OpZExt) || hasOp(fn, lir.OpSExt) {
			t.Errorf("%s must widen with OpZExt (not OpSExt)", name)
		}
	}
}

func TestReviewSingleOpFPStoreInference(t *testing.T) {
	src := `
#include "textflag.h"
TEXT ·Cas(SB), NOSPLIT, $0-17
	MOVQ ptr+0(FP), BX
	MOVL old+8(FP), AX
	MOVL new+12(FP), CX
	LOCK; CMPXCHGL CX, 0(BX)
	SETEQ ret+16(FP)
	RET
`
	cgu, err := Compile(Config{
		PkgPath: "atomic/demo",
		Target:  mustTarget(t, "linux", "amd64"),
	}, []SourceFile{{Name: "cas_amd64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile Cas failed: %v", err)
	}
	fn := cgu.Func("atomic/demo.Cas")
	if len(fn.Spec.Sig.Params) != 3 || len(fn.Spec.Sig.Results) != 1 {
		t.Fatalf("Cas inferred sig = (%d params, %d results), want (3, 1)",
			len(fn.Spec.Sig.Params), len(fn.Spec.Sig.Results))
	}
	if cgu.Type(fn.Spec.Sig.Results[0]).Kind() != lir.PhysI8 {
		t.Fatalf("Cas result kind = %v, want i8", cgu.Type(fn.Spec.Sig.Results[0]).Kind())
	}
	asm, cons, _ := findInlineAsm(t, fn)
	if !strings.Contains(asm, "sete $0") {
		t.Errorf("expected sete $0 against output slot:\n%s", asm)
	}
	if !strings.HasPrefix(cons, "=&r,") {
		t.Errorf("expected output constraint =&r, got: %s", cons)
	}
}

func TestReviewUnknownFPOffsetError(t *testing.T) {
	amd64Src := `
TEXT ·BadFP(SB), $0-16
	MOVQ a+0(FP), AX
	CMPQ AX, $0
	JNE done
	MOVQ ghost+80(FP), AX
done:
	RET
`
	_, err := Compile(Config{
		PkgPath: "badfp",
		Target:  mustTarget(t, "linux", "amd64"),
		Sigs: map[string]FuncSig{
			"BadFP": {Params: []Slot{{Name: "a", Kind: SlotI64}}},
		},
	}, []SourceFile{{Name: "badfp_amd64.s", Data: []byte(amd64Src)}})
	pErr := assertDiagCode(t, err, "PLAN9040")
	if !strings.Contains(pErr.Error(), "unknown FP slot offset 80") {
		t.Errorf("expected unknown FP slot offset 80 message, got: %v", pErr)
	}

	arm64Src := `
TEXT ·BadFPArm(SB), $0-16
	MOVD a+0(FP), R0
	CBZ R0, done
	MOVD ghost+80(FP), R1
done:
	RET
`
	_, err = Compile(Config{
		PkgPath: "badfp",
		Target:  mustTarget(t, "linux", "arm64"),
		Sigs: map[string]FuncSig{
			"BadFPArm": {Params: []Slot{{Name: "a", Kind: SlotI64}}},
		},
	}, []SourceFile{{Name: "badfp_arm64.s", Data: []byte(arm64Src)}})
	pErr = assertDiagCode(t, err, "PLAN9040")
	if !strings.Contains(pErr.Error(), "unknown FP slot offset 80") {
		t.Errorf("expected arm64 unknown FP slot offset 80 message, got: %v", pErr)
	}
}

func TestReviewARM64AtomicsAndFallbackRejection(t *testing.T) {
	okSrc := `
#include "textflag.h"
TEXT ·AtomicOps(SB), NOSPLIT, $0-24
	MOVD p+0(FP), R0
	MOVW v+8(FP), R1
	LDARW (R0), R2
	LDAR (R0), R3
	STLRW R1, (R0)
	STLXRW R1, (R0), R4
	MOVW R2, ret+16(FP)
	RET
`
	cgu, err := Compile(Config{
		PkgPath: "armatomic",
		Target:  mustTarget(t, "linux", "arm64"),
	}, []SourceFile{{Name: "atomic_arm64.s", Data: []byte(okSrc)}})
	if err != nil {
		t.Fatalf("Compile arm64 atomics failed: %v", err)
	}
	asm, cons, _ := findInlineAsm(t, cgu.Func("armatomic.AtomicOps"))
	for _, want := range []string{
		"ldar w2, [x0]",
		"ldar x3, [x0]",
		"stlr w1, [x0]",
		"stlxr w4, w1, [x0]",
	} {
		if !strings.Contains(asm, want) {
			t.Errorf("arm64 atomic asm missing %q:\n%s", want, asm)
		}
	}
	if !strings.Contains(cons, "~{memory}") || !strings.Contains(cons, "~{x2}") || !strings.Contains(cons, "~{x4}") {
		t.Errorf("arm64 atomic constraints missing clobbers: %s", cons)
	}

	// Unsupported opcode with OpMem must fail instead of emitting raw Plan 9 syntax.
	badMemOp := `
TEXT ·BadOp(SB), $0-8
	MOVD p+0(FP), R0
	MYSTERYOP (R0), R1
	RET
`
	_, err = Compile(Config{PkgPath: "armatomic", Target: mustTarget(t, "linux", "arm64")},
		[]SourceFile{{Name: "badop.s", Data: []byte(badMemOp)}})
	assertDiagCode(t, err, "PLAN9040")

	// ADR with unknown FP slot must fail instead of emitting raw Plan 9 syntax.
	badAdr := `
TEXT ·BadAdr(SB), $0-8
	ADR missing+80(FP), R0
	RET
`
	_, err = Compile(Config{
		PkgPath: "armatomic",
		Target:  mustTarget(t, "linux", "arm64"),
		Sigs:    map[string]FuncSig{"BadAdr": {}},
	}, []SourceFile{{Name: "badadr.s", Data: []byte(badAdr)}})
	assertDiagCode(t, err, "PLAN9040")
}

func TestReviewFuncdataConstants(t *testing.T) {
	src := `
#include "funcdata.h"
#include "textflag.h"

#if FUNCDATA_ArgsPointerMaps == 0 && FUNCDATA_LocalsPointerMaps == 1 && \
    FUNCDATA_StackObjects == 2 && FUNCDATA_InlTree == 3 && \
    FUNCDATA_OpenCodedDeferInfo == 4 && FUNCDATA_ArgInfo == 5 && \
    FUNCDATA_ArgLiveInfo == 6 && FUNCDATA_WrapInfo == 7 && \
    PCDATA_PanicBounds == 4 && ArgsSizeUnknown == -0x80000000
  #define ALL_FUNCDATA_OK 1
#else
  #define ALL_FUNCDATA_OK 0
#endif

TEXT ·CheckFuncdata(SB), NOSPLIT, $0-8
	GO_ARGS
	NO_LOCAL_POINTERS
	GO_RESULTS_INITIALIZED
	MOVQ $ALL_FUNCDATA_OK, ret+0(FP)
	RET
`
	cgu, err := Compile(Config{
		PkgPath: "fd/check",
		Target:  mustTarget(t, "linux", "amd64"),
	}, []SourceFile{{Name: "fd.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile funcdata.h check failed: %v", err)
	}
	fn := cgu.Func("fd/check.CheckFuncdata")
	b0 := fn.Block(fn.EntryBlock())
	foundOne := false
	for i := range b0.NumValues() {
		v := fn.Value(b0.ValueID(i))
		if v.Op == lir.OpConstInt && v.AuxInt == 1 {
			foundOne = true
		}
	}
	if !foundOne {
		t.Fatal("expected ALL_FUNCDATA_OK == 1 from canonical funcdata.h constants")
	}
}

func TestReviewMacroExpansionBudget(t *testing.T) {
	amd64Tgt := mustTarget(t, "linux", "amd64")

	t.Run("billion_laughs_object_macros", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("#define L0 NOP; NOP\n")
		for i := 1; i <= 22; i++ {
			b.WriteString("#define L")
			b.WriteString(strconvItoa(i))
			b.WriteString(" L")
			b.WriteString(strconvItoa(i - 1))
			b.WriteString("; L")
			b.WriteString(strconvItoa(i - 1))
			b.WriteByte('\n')
		}
		b.WriteString("TEXT ·Bomb(SB), $0\nL22\nRET\n")
		_, err := Parse(Config{PkgPath: "bomb", Target: amd64Tgt}, []SourceFile{{Name: "bomb.s", Data: []byte(b.String())}})
		assertDiagCode(t, err, "PLAN9019")
	})

	t.Run("deep_macro_chain", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("#define D0 1\n")
		for i := 1; i <= 40; i++ {
			b.WriteString("#define D")
			b.WriteString(strconvItoa(i))
			b.WriteString(" D")
			b.WriteString(strconvItoa(i - 1))
			b.WriteByte('\n')
		}
		b.WriteString("TEXT ·Deep(SB), $0-8\nMOVQ $D40, ret+0(FP)\nRET\n")
		_, err := Parse(Config{PkgPath: "bomb", Target: amd64Tgt}, []SourceFile{{Name: "deep.s", Data: []byte(b.String())}})
		assertDiagCode(t, err, "PLAN9019")
	})

	t.Run("func_like_exponential_bomb", func(t *testing.T) {
		src := `
#define DUP(x) x x x x
#define E1(x) DUP(DUP(DUP(x)))
#define E2(x) E1(E1(E1(x)))
#define E3(x) E2(E2(E2(x)))
TEXT ·FBomb(SB), $0
	E3(NOP;)
	RET
`
		_, err := Parse(Config{PkgPath: "bomb", Target: amd64Tgt}, []SourceFile{{Name: "fbomb.s", Data: []byte(src)}})
		assertDiagCode(t, err, "PLAN9019")
	})
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
