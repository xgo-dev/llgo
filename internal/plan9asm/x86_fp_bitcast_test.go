package plan9asm_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/target"
)

func verifyLLVMIRWithClang(t *testing.T, triple, irText string) {
	t.Helper()
	clang, err := exec.LookPath("clang")
	if err != nil {
		return
	}
	cmd := exec.Command(clang, "--target="+triple, "-x", "ir", "-", "-S", "-o", "-")
	cmd.Stdin = strings.NewReader(irText)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clang rejected IR for %s: %v\n%s\n--- IR ---\n%s", triple, err, out, irText)
	}
}

func TestX86FPBitcast_I32ToFloatAndFloatToI32(t *testing.T) {
	specAMD64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve linux/amd64: %v", err)
	}
	spec386, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatalf("resolve linux/386: %v", err)
	}

	t.Run("amd64_copysignf_movl_to_float_result", func(t *testing.T) {
		const midDot = "\u00b7"
		src := "\n" +
			"TEXT " + midDot + "Y__builtin_copysignf(SB),$24-20\n" +
			"\tMOVQ t+0(FP), AX\n" +
			"\tMOVQ AX, 0(SP)\n" +
			"\tMOVL x+8(FP), AX\n" +
			"\tMOVL AX, 8(SP)\n" +
			"\tMOVL y+12(FP), AX\n" +
			"\tMOVL AX, 12(SP)\n" +
			"\tCALL " + midDot + "X__builtin_copysignf(SB)\n" +
			"\tMOVL 16(SP), AX\n" +
			"\tMOVL AX, _2+16(FP)\n" +
			"\tRET\n"
		sig := plan9asm.FuncSig{
			Params: []plan9asm.Slot{
				{Name: "t", Kind: plan9asm.SlotPtr, Offset: 0, HasOffset: true},
				{Name: "x", Kind: plan9asm.SlotF32, Offset: 8, HasOffset: true},
				{Name: "y", Kind: plan9asm.SlotF32, Offset: 12, HasOffset: true},
			},
			Results: []plan9asm.Slot{
				{Name: "_2", Kind: plan9asm.SlotF32, Offset: 16, HasOffset: true},
			},
		}
		unit, err := plan9asm.Compile(plan9asm.Config{
			PkgPath: "modernc.org/libc",
			Target:  specAMD64,
			Sigs: map[string]plan9asm.FuncSig{
				"modernc.org/libc.Y__builtin_copysignf": sig,
				"modernc.org/libc.X__builtin_copysignf": sig,
			},
		}, []plan9asm.SourceFile{{Name: "abi0_linux_amd64.s", Data: []byte(src)}})
		if err != nil {
			t.Fatalf("Compile amd64 copysignf failed: %v", err)
		}
		ir := unit.Files[0].IR
		for _, want := range []string{
			`define internal i32 @"modernc.org/libc.Y__builtin_copysignf.__llgo_fpcast"(ptr %arg0, float %arg1, float %arg2)`,
			`define float @"modernc.org/libc.Y__builtin_copysignf"(ptr %arg0, float %arg1, float %arg2)`,
			`bitcast i32 %raw to float`,
			`ret float %ret`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("IR missing %q:\n%s", want, ir)
			}
		}
		verifyLLVMIRWithClang(t, specAMD64.EffectiveTriple(), ir)
	})

	t.Run("amd64_movss_to_i32_result_and_multi_return", func(t *testing.T) {
		const midDot = "\u00b7"
		src := "\n" +
			"TEXT " + midDot + "FloatBits(SB),0,$0-12\n" +
			"\tMOVL x+0(FP), AX\n" +
			"\tMOVD AX, X0\n" +
			"\tMOVSS X0, ret+8(FP)\n" +
			"\tRET\n\n" +
			"TEXT " + midDot + "PairResult(SB),0,$0-16\n" +
			"\tMOVL a+0(FP), AX\n" +
			"\tMOVL AX, r0+8(FP)\n" +
			"\tMOVL b+4(FP), BX\n" +
			"\tMOVL BX, r1+12(FP)\n" +
			"\tRET\n\n" +
			"TEXT " + midDot + "CallPair(SB),0,$16-16\n" +
			"\tMOVL a+0(FP), AX\n" +
			"\tMOVL AX, 0(SP)\n" +
			"\tMOVL b+4(FP), AX\n" +
			"\tMOVL AX, 4(SP)\n" +
			"\tCALL " + midDot + "PairResult(SB)\n" +
			"\tMOVL 8(SP), AX\n" +
			"\tMOVL AX, r0+8(FP)\n" +
			"\tMOVL 12(SP), AX\n" +
			"\tMOVL AX, r1+12(FP)\n" +
			"\tRET\n"
		pairSig := plan9asm.FuncSig{
			Params: []plan9asm.Slot{
				{Name: "a", Kind: plan9asm.SlotI32, Offset: 0, HasOffset: true},
				{Name: "b", Kind: plan9asm.SlotF32, Offset: 4, HasOffset: true},
			},
			Results: []plan9asm.Slot{
				{Name: "r0", Kind: plan9asm.SlotI32, Offset: 8, HasOffset: true},
				{Name: "r1", Kind: plan9asm.SlotF32, Offset: 12, HasOffset: true},
			},
		}
		unit, err := plan9asm.Compile(plan9asm.Config{
			PkgPath: "example.com/fpcast",
			Target:  specAMD64,
			Sigs: map[string]plan9asm.FuncSig{
				"example.com/fpcast.FloatBits": {
					Params:  []plan9asm.Slot{{Name: "x", Kind: plan9asm.SlotF32, Offset: 0, HasOffset: true}},
					Results: []plan9asm.Slot{{Name: "ret", Kind: plan9asm.SlotI32, Offset: 8, HasOffset: true}},
				},
				"example.com/fpcast.PairResult": pairSig,
				"example.com/fpcast.CallPair":   pairSig,
			},
		}, []plan9asm.SourceFile{{Name: "fpcast_amd64.s", Data: []byte(src)}})
		if err != nil {
			t.Fatalf("Compile amd64 multi-case failed: %v", err)
		}
		ir := unit.Files[0].IR
		for _, want := range []string{
			`bitcast float %raw to i32`,
			`define { i32, float } @"example.com/fpcast.PairResult"(i32 %arg0, float %arg1)`,
			`bitcast i32 %e1 to float`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("IR missing %q:\n%s", want, ir)
			}
		}
		if strings.Contains(ir, `declare { i32, float } @"example.com/fpcast.PairResult"`) {
			t.Fatalf("IR emitted duplicate declare alongside define for PairResult:\n%s", ir)
		}
		verifyLLVMIRWithClang(t, specAMD64.EffectiveTriple(), ir)
	})

	t.Run("386_movl_to_float_result", func(t *testing.T) {
		const midDot = "\u00b7"
		src := "\n" +
			"TEXT " + midDot + "BitsToFloat32(SB),0,$0-8\n" +
			"\tMOVL x+0(FP), AX\n" +
			"\tMOVL AX, ret+4(FP)\n" +
			"\tRET\n"
		unit, err := plan9asm.Compile(plan9asm.Config{
			PkgPath: "example.com/fp386",
			Target:  spec386,
			Sigs: map[string]plan9asm.FuncSig{
				"example.com/fp386.BitsToFloat32": {
					Params:  []plan9asm.Slot{{Name: "x", Kind: plan9asm.SlotI32, Offset: 0, HasOffset: true}},
					Results: []plan9asm.Slot{{Name: "ret", Kind: plan9asm.SlotF32, Offset: 4, HasOffset: true}},
				},
			},
		}, []plan9asm.SourceFile{{Name: "fp_386.s", Data: []byte(src)}})
		if err != nil {
			t.Fatalf("Compile 386 BitsToFloat32 failed: %v", err)
		}
		ir := unit.Files[0].IR
		if !strings.Contains(ir, `bitcast i32 %raw to float`) {
			t.Fatalf("386 IR missing float bitcast:\n%s", ir)
		}
		verifyLLVMIRWithClang(t, spec386.EffectiveTriple(), ir)
	})
}

func TestCanonicalSymMultiMiddleDotAndABI0Forwarder(t *testing.T) {
	sym, abi, local := plan9asm.CanonicalSym("modernc.org/libc", "modernc\u00b7org\u2215libc\u00b7TLSAlloc")
	if sym != "modernc.org/libc.TLSAlloc" || abi != plan9asm.ABIDefault || local {
		t.Fatalf("CanonicalSym(multi middle dot) = (%q, %v, %v), want (modernc.org/libc.TLSAlloc, default, false)", sym, abi, local)
	}
	sym2, _, _ := plan9asm.CanonicalSym("example.com/p", `""`+"\u00b7(*T)\u00b7Method")
	if sym2 != "example.com/p.(*T).Method" {
		t.Fatalf("CanonicalSym(quoted multi middle dot) = %q, want example.com/p.(*T).Method", sym2)
	}

	specAMD64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve linux/amd64: %v", err)
	}
	const midDot = "\u00b7"
	src := "\n" +
		"TEXT " + midDot + "Y__libc_sigaction(SB),$40-36\n" +
		"\tMOVQ tls+0(FP), AX\n" +
		"\tMOVQ AX, 0(SP)\n" +
		"\tMOVL sig+8(FP), AX\n" +
		"\tMOVL AX, 8(SP)\n" +
		"\tMOVQ sa+16(FP), AX\n" +
		"\tMOVQ AX, 16(SP)\n" +
		"\tMOVQ old+24(FP), AX\n" +
		"\tMOVQ AX, 24(SP)\n" +
		"\tCALL " + midDot + "X__libc_sigaction(SB)\n" +
		"\tMOVL 32(SP), AX\n" +
		"\tMOVL AX, r1+32(FP)\n" +
		"\tRET\n"
	sig := plan9asm.FuncSig{
		Params: []plan9asm.Slot{
			{Name: "tls", Kind: plan9asm.SlotPtr, Offset: 0, HasOffset: true},
			{Name: "sig", Kind: plan9asm.SlotI32, Offset: 8, HasOffset: true},
			{Name: "sa", Kind: plan9asm.SlotUintptr, Offset: 16, HasOffset: true},
			{Name: "old", Kind: plan9asm.SlotUintptr, Offset: 24, HasOffset: true},
		},
		Results: []plan9asm.Slot{
			{Name: "r1", Kind: plan9asm.SlotI32, Offset: 32, HasOffset: true},
		},
	}
	unit, err := plan9asm.Compile(plan9asm.Config{
		PkgPath: "modernc.org/libc",
		Target:  specAMD64,
		Sigs: map[string]plan9asm.FuncSig{
			"modernc.org/libc.Y__libc_sigaction": sig,
		},
	}, []plan9asm.SourceFile{{Name: "abi0_linux_amd64.s", Data: []byte(src)}})
	if err != nil {
		t.Fatalf("Compile dead ABI0 forwarder failed: %v", err)
	}
	ir := unit.Files[0].IR
	if !strings.Contains(ir, `declare i32 @"modernc.org/libc.X__libc_sigaction"(ptr, i32, i64, i64)`) {
		t.Fatalf("IR missing forwarded external call declaration:\n%s", ir)
	}
	verifyLLVMIRWithClang(t, specAMD64.EffectiveTriple(), ir)
}
