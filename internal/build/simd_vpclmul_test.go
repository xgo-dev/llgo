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
		{2, "AVX", "%ymm", "llvm.x86.pclmulqdq.256"},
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
			type product struct{ name, intrinsic, reg string }
			products := make(map[product][]uint64)
			for _, w := range widths {
				fast := fmt.Sprintf("main.guarded%d%s", w.lanes, suffix)
				assertCarrylessSelectors(t, mod.NamedFunction(fast), w.intrinsic, 0, 1, 16, 17)
				name := "main.mixed" + suffix
				if baseline == "v1" {
					name = assertMixedCarrylessOutline(t, mod, mod.NamedFunction(w.intrinsic), w.lanes)
				}
				p := product{name, w.intrinsic, w.reg}
				products[p] = append(products[p], 1)
			}
			for p, selectors := range products {
				assertCarrylessSelectors(t, mod.NamedFunction(p.name), p.intrinsic, selectors...)
			}
			simdCodegenVariants(t, []string{"O0", "O2"}, pkgs, func(t *testing.T, m llvm.Module, asm string) {
				for p, selectors := range products {
					assertCarrylessInstructions(t, asm, p.name, p.reg, len(selectors))
				}
				for _, w := range widths {
					fast := fmt.Sprintf("main.guarded%d%s", w.lanes, suffix)
					assertCarrylessInstructions(t, asm, fast, w.reg, 4)
					if w.lanes == 2 && target.goos == "linux" && baseline == "v1" {
						assertCarrylessVEX256(t, m, pkgs[0].LPkg.Prog.TargetMachine(), fast)
					}
				}
				// Neither width-only source guards nor width-only copies of the strong
				// guard authorize polynomial instructions.
				for fn := m.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
					name := fn.Name()
					guarded := strings.HasPrefix(name, "main.guarded") && !strings.HasSuffix(name, suffix)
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

// A YMM operand rules out VEX.128. For a baseline without AVX512VL, also
// verify the encoding is VEX.256: EVEX.256 would require VL.
func assertCarrylessVEX256(t *testing.T, mod llvm.Module, tm llvm.TargetMachine, name string) {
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
		// 3-byte VEX prefix, 0F3A opcode map, L=1 (256 bits), 66 prefix, opcode 44.
		if code[i] == 0xc4 && code[i+1]&0x1f == 3 && code[i+2]&7 == 5 && code[i+3] == 0x44 {
			count++
		}
	}
	if count != 4 {
		t.Errorf("%s: got %d VEX.256 polynomial multiplies, want 4:\n%x", name, count, code)
	}
}

func assertMixedCarrylessOutline(t *testing.T, mod llvm.Module, intrinsic llvm.Value, lanes int) string {
	t.Helper()
	if intrinsic.IsNil() {
		t.Fatalf("missing %d-bit VPCLMULQDQ intrinsic", lanes*64)
	}
	var product string
	for use := intrinsic.FirstUse(); !use.IsNil(); use = use.NextUse() {
		fn := use.User().InstructionParent().Parent()
		ft := fn.GlobalValueType()
		if ft.ReturnType().TypeKind() == llvm.VectorTypeKind && ft.ReturnType().VectorSize() == lanes {
			if params := ft.ParamTypes(); len(params) != 2 || params[0] != ft.ReturnType() || params[1] != ft.ReturnType() {
				t.Fatalf("%s does not transport both operands as vectors: %s", fn.Name(), ft.String())
			}
			product = fn.Name()
			break
		}
	}
	if product == "" {
		t.Fatalf("missing outlined %d-bit VPCLMULQDQ for mixed families", lanes*64)
	}
	// The same five function versions serve every operation. Only versions
	// with a large enough register file can call a leaf of the given width.
	versionLanes := map[string]int{"base": 2, "ymm": 4, "avx2": 4, "zmm": 8, "zmm_avx2": 8}
	var versions int
	for body := mod.FirstFunction(); !body.IsNil(); body = llvm.NextFunction(body) {
		profile, ok := strings.CutPrefix(body.Name(), "main.mixed.__llgo_fmv_guard_")
		if !ok {
			continue
		}
		versions++
		available, ok := versionLanes[profile]
		switch {
		case !ok:
			t.Errorf("unexpected whole-function profile %s", profile)
		case available >= lanes:
			assertDirectSIMDCall(t, body, product)
		case strings.Contains(body.String(), product):
			t.Errorf("%s calls a %d-bit hardware leaf", body.Name(), lanes*64)
		}
	}
	if versions != len(versionLanes) {
		t.Fatalf("found %d mixed-function versions, want %d", versions, len(versionLanes))
	}
	return product
}
