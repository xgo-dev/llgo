//go:build !llgo

package build

import (
	"bytes"
	"debug/elf"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestSIMDX86GuardedCarrylessMultiply(t *testing.T) {
	widths := []struct {
		lanes     int
		guard     string
		reg       string
		intrinsic string
	}{
		{2, "AVX", "%xmm", "llvm.x86.pclmulqdq"},
		{4, "AVX2", "%ymm", "llvm.x86.pclmulqdq.256"},
		{8, "AVX512", "%zmm", "llvm.x86.pclmulqdq.512"},
	}
	var source strings.Builder
	source.WriteString("package main\nimport \"simd/archsimd\"\n")
	for _, w := range widths {
		fmt.Fprintf(&source, `
//go:noinline
func guarded%[1]d(out *[4][%[1]d]uint64, a, b *[%[1]d]uint64) {
	if !archsimd.X86.AVX512VPCLMULQDQ() { return }
	x, y := archsimd.LoadUint64x%[1]dArray(a), archsimd.LoadUint64x%[1]dArray(b)
	x.CarrylessMultiplyEven(y).StoreArray(&out[0])
	x.CarrylessMultiplyOdd(y).StoreArray(&out[1])
	x.CarrylessMultiplyOddEven(y).StoreArray(&out[2])
	x.CarrylessMultiplyEvenOdd(y).StoreArray(&out[3])
}

//go:noinline
func widthOnly%[1]d(x, y archsimd.Uint64x%[1]d) archsimd.Uint64x%[1]d {
	if archsimd.X86.%[2]s() { return x.CarrylessMultiplyEven(y) }
	return y
}
`, w.lanes, w.guard)
	}
	source.WriteString(`
//go:noinline
func combined(out, a, b *[8]uint64) {
	if archsimd.X86.AVX512() && archsimd.X86.AVX512VPCLMULQDQ() {
		x, y := archsimd.LoadUint64x8Array(a), archsimd.LoadUint64x8Array(b)
		x.CarrylessMultiplyEven(y).StoreArray(out)
	}
}

//go:noinline
func mixed(out2 *[2]uint64, out4 *[4]uint64, out8, a, b *[8]uint64, w *[8]int32) {
	if archsimd.X86.AVX2() {
		v := archsimd.LoadInt32x8Array(w)
		v.Add(v).StoreArray(w)
	}
	if archsimd.X86.AVX512VPCLMULQDQ() {
		x2, y2 := archsimd.LoadUint64x2(a[:]), archsimd.LoadUint64x2(b[:])
		x2.CarrylessMultiplyOddEven(y2).StoreArray(out2)
		x4, y4 := archsimd.LoadUint64x4(a[:]), archsimd.LoadUint64x4(b[:])
		x4.CarrylessMultiplyOddEven(y4).StoreArray(out4)
		x8, y8 := archsimd.LoadUint64x8Array(a), archsimd.LoadUint64x8Array(b)
		x8.CarrylessMultiplyOddEven(y8).StoreArray(out8)
	}
}

func main() {}
`)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module clmultest\n\ngo 1.27\n")
	writeFile(t, filepath.Join(dir, "main.go"), source.String())
	// Even v4 guarantees the register width but not VPCLMULQDQ. Win64 passes
	// ordinary 128-bit arguments indirectly and wider ones in vector registers.
	for _, target := range []struct{ goos, baseline string }{
		{"linux", "v1"}, {"linux", "v3"}, {"linux", "v4"}, {"windows", "v1"},
	} {
		t.Run(target.goos+"/"+target.baseline, func(t *testing.T) {
			baseline := target.baseline
			conf := NewDefaultConf(ModeGen)
			conf.Goos, conf.Goarch, conf.GOAMD64, conf.GOEXPERIMENT = target.goos, "amd64", baseline, "simd"
			pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer pkgs[0].LPkg.Prog.Dispose()
			mod := pkgs[0].LPkg.Module()
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}

			const suffix = ".__llgo_fmv_guard_avx512vpclmulqdq"
			combined := mod.NamedFunction("main.combined" + suffix)
			assertDirectSIMDCall(t, combined, "llvm.x86.pclmulqdq.512")
			if baseline != "v4" {
				assertDirectSIMDCall(t, combined, "simd/archsimd.X86Features.AVX512")
			}
			if baseline == "v1" {
				mixed := mod.NamedFunction("main.mixed" + suffix)
				assertDirectSIMDCall(t, mixed, "simd/archsimd.X86Features.AVX2")
				both := mod.NamedFunction("main.mixed.__llgo_fmv_guard_avx2_avx512vpclmulqdq")
				if both.IsNil() {
					t.Fatal("missing mixed AVX2 and VPCLMULQDQ implementation")
				}
				body := both.String()
				if strings.Contains(body, "simd/archsimd.X86Features.AVX2") || !strings.Contains(body, "add <8 x i32>") {
					t.Fatalf("combined fast path did not specialize AVX2 addition:\n%s", body)
				}
			}
			for _, w := range widths {
				fast := fmt.Sprintf("main.guarded%d%s", w.lanes, suffix)
				assertCarrylessSelectors(t, mod.NamedFunction(fast), w.intrinsic, 0, 1, 16, 17)
			}
			var mixedFast []string
			for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
				if !strings.HasPrefix(fn.Name(), "main.mixed.__llgo_fmv_guard_") {
					continue
				}
				if strings.HasSuffix(fn.Name(), "_avx512vpclmulqdq") {
					mixedFast = append(mixedFast, fn.Name())
					for _, w := range widths {
						assertCarrylessSelectors(t, fn, w.intrinsic, 1)
					}
					continue
				}
				assertDirectSIMDCall(t, fn, "simd/archsimd.X86Features.AVX512VPCLMULQDQ")
				// Wide calls may pass the source method to a register ABI adapter.
				body := fn.String()
				for _, w := range widths {
					method := fmt.Sprintf(`@"simd/archsimd.Uint64x%d.CarrylessMultiplyOddEven"`, w.lanes)
					if !strings.Contains(body, method) {
						t.Errorf("%s lost the portable call to %s", fn.Name(), method)
					}
				}
			}
			if len(mixedFast) == 0 {
				t.Fatal("missing mixed VPCLMULQDQ implementation")
			}
			// The fallback must still execute the source operations when the Go
			// query is true but the independent PCLMULQDQ capability is disabled.
			base := mod.NamedFunction("main.guarded2.__llgo_fmv_guard_base")
			assertDirectSIMDCall(t, base, "simd/archsimd.X86Features.AVX512VPCLMULQDQ")
			for _, selection := range []string{"Even", "Odd", "OddEven", "EvenOdd"} {
				name := "simd/archsimd.Uint64x2.CarrylessMultiply" + selection
				assertDirectSIMDCall(t, base, name)
				assertDirectSIMDCall(t, mod.NamedFunction(name), "llvm.clmul.i128")
			}
			simdCodegenVariants(t, []string{"O0", "O2"}, pkgs, func(t *testing.T, m llvm.Module, asm string) {
				for _, w := range widths {
					fast := fmt.Sprintf("main.guarded%d%s", w.lanes, suffix)
					assertCarrylessInstructions(t, asm, fast, w.reg, 4)
					for _, name := range mixedFast {
						assertCarrylessInstructions(t, asm, name, w.reg, 1)
					}
					if w.lanes == 2 && target.goos == "linux" && baseline == "v1" {
						assertCarrylessVEX128(t, m, pkgs[0].LPkg.Prog.TargetMachine(), fast)
					}
				}
				// Neither width-only source guards nor width-only copies of the strong
				// guard authorize polynomial instructions.
				for fn := m.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
					name := fn.Name()
					guarded := (strings.HasPrefix(name, "main.guarded") || strings.HasPrefix(name, "main.mixed")) && !strings.HasSuffix(name, "_avx512vpclmulqdq")
					if fn.IsDeclaration() || !(guarded || strings.HasPrefix(name, "main.widthOnly")) {
						continue
					}
					body := simdInstructionAssembly(t, asm, name)
					if strings.Contains(body, "\tvpclmul") || strings.Contains(body, "\tpclmul") {
						t.Errorf("%s selected carryless multiply without its feature", name)
					}
				}
			})
		})
	}
}

func assertCarrylessSelectors(t *testing.T, fn llvm.Value, target string, want ...uint64) {
	t.Helper()
	if fn.IsNil() {
		t.Fatalf("missing function using %s", target)
	}
	var got []uint64
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if !inst.IsACallInst().IsNil() && inst.CalledValue().Name() == target {
				imm := inst.Operand(2)
				if imm.IsAConstantInt().IsNil() {
					t.Fatalf("%s: nonconstant %s selector", fn.Name(), target)
				}
				got = append(got, imm.ZExtValue())
			}
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("%s: %s selectors = %v, want %v", fn.Name(), target, got, want)
	}
}

func assertCarrylessInstructions(t *testing.T, asm, name, reg string, want int) {
	t.Helper()
	// LLVM can swap the machine operands and exchange immediate 1 with 16.
	// Verify the source selector in IR and the hardware width after selection.
	body, _, _ := strings.Cut(simdInstructionAssembly(t, asm, name), "\n.Lfunc_end")
	n := 0
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "\tvpclmulqdq\t") && strings.Contains(line, reg) {
			n++
		}
	}
	if n != want {
		t.Errorf("%s: %d VPCLMULQDQ instructions in %s registers, want %d", name, n, reg, want)
	}
}

// The fast path checks PCLMULQDQ and can use VEX.128. EVEX.128 would
// additionally require AVX512VL, which the Go feature query does not guarantee.
func assertCarrylessVEX128(t *testing.T, mod llvm.Module, tm llvm.TargetMachine, name string) {
	t.Helper()
	const section = ".text.clmul128"
	mod.NamedFunction(name).SetSection(section)
	buf, err := tm.EmitToMemoryBuffer(mod, llvm.ObjectFile)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Dispose()
	obj, err := elf.NewFile(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	text := obj.Section(section)
	if text == nil {
		t.Fatalf("missing section for %s", name)
	}
	code, err := text.Data()
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for i := 0; i+4 <= len(code); i++ {
		// 3-byte VEX prefix, 0F3A opcode map, L=0 (128 bits), 66 prefix, opcode 44.
		if code[i] == 0xc4 && code[i+1]&0x1f == 3 && code[i+2]&7 == 1 && code[i+3] == 0x44 {
			count++
		}
	}
	if count != 4 {
		t.Errorf("%s: got %d VEX.128 polynomial multiplies, want 4:\n%x", name, count, code)
	}
}
