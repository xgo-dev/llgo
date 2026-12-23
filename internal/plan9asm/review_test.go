package plan9asm

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/internal/lir"
)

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
