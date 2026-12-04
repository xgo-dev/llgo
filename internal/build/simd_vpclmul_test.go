//go:build !llgo

package build

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestSIMDX86GuardedCarrylessMultiply512(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module clmultest\n\ngo 1.27\n")
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import "simd/archsimd"

//go:noinline
func guarded(out *[4][8]uint64, a, b *[8]uint64) {
	if !archsimd.X86.AVX512VPCLMULQDQ() { return }
	x, y := archsimd.LoadUint64x8Array(a), archsimd.LoadUint64x8Array(b)
	x.CarrylessMultiplyEven(y).StoreArray(&out[0])
	x.CarrylessMultiplyOdd(y).StoreArray(&out[1])
	x.CarrylessMultiplyOddEven(y).StoreArray(&out[2])
	x.CarrylessMultiplyEvenOdd(y).StoreArray(&out[3])
}

//go:noinline
func widthOnly(x, y archsimd.Uint64x8) archsimd.Uint64x8 {
	if archsimd.X86.AVX512() { return x.CarrylessMultiplyEven(y) }
	return y
}

//go:noinline
func combined(out, a, b *[8]uint64) {
	if archsimd.X86.AVX512() && archsimd.X86.AVX512VPCLMULQDQ() {
		x, y := archsimd.LoadUint64x8Array(a), archsimd.LoadUint64x8Array(b)
		x.CarrylessMultiplyEven(y).StoreArray(out)
	}
}

//go:noinline
func mixed(out, a, b *[8]uint64, f *[4]float32) {
	if archsimd.X86.FMA() {
		v := archsimd.LoadFloat32x4Array(f)
		v.MulAdd(v, v).StoreArray(f)
	}
	if archsimd.X86.AVX512VPCLMULQDQ() {
		x, y := archsimd.LoadUint64x8Array(a), archsimd.LoadUint64x8Array(b)
		x.CarrylessMultiplyOddEven(y).StoreArray(out)
	}
}

func main() {}
`)
	// Even v4 guarantees the register width but not VPCLMULQDQ.
	for _, baseline := range []string{"v1", "v3", "v4"} {
		t.Run(baseline, func(t *testing.T) {
			conf := NewDefaultConf(ModeGen)
			conf.Goos, conf.Goarch, conf.GOAMD64, conf.GOEXPERIMENT = "linux", "amd64", baseline, "simd"
			pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer pkgs[0].LPkg.Prog.Dispose()
			mod := pkgs[0].LPkg.Module()
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			const fast = "main.guarded.__llgo_fmv_guard_avx512vpclmulqdq"
			if fn := mod.NamedFunction(fast); fn.IsNil() || fn.IsDeclaration() {
				t.Fatal("missing guarded VPCLMULQDQ specialization")
			}
			const intrinsic = "llvm.x86.pclmulqdq.512"
			const suffix = ".__llgo_fmv_guard_avx512vpclmulqdq"
			combined := mod.NamedFunction("main.combined" + suffix)
			assertDirectSIMDCall(t, combined, intrinsic)
			if baseline != "v4" {
				assertDirectSIMDCall(t, combined, "simd/archsimd.X86Features.AVX512")
			}
			product := "main.mixed" + suffix
			if baseline == "v1" {
				product = assertMixedCarrylessOutline(t, mod, mod.NamedFunction(intrinsic))
			}
			simdCodegenVariants(t, []string{"O0", "O2"}, pkgs, func(t *testing.T, m llvm.Module, asm string) {
				mixed, _, _ := strings.Cut(simdInstructionAssembly(t, asm, product), "\n.Lfunc_end")
				if !strings.Contains(mixed, "\tvpclmulqdq\t$1,") || !strings.Contains(mixed, "%zmm") {
					t.Errorf("expected a ZMM VPCLMULQDQ with selector 1 in %s", product)
				}
				code, _, _ := strings.Cut(simdInstructionAssembly(t, asm, fast), "\n.Lfunc_end")
				if n := strings.Count(code, "\tvpclmulqdq\t"); n != 4 {
					t.Errorf("%s contains %d VPCLMULQDQ instructions, want one per operation", fast, n)
				}
				for _, imm := range []string{"0", "17", "1", "16"} {
					op := "\tvpclmulqdq\t$" + imm + ","
					_, operands, ok := strings.Cut(code, op)
					line, _, _ := strings.Cut(operands, "\n")
					if !ok || !strings.Contains(line, "%zmm") {
						t.Errorf("%s lacks a 512-bit VPCLMULQDQ with selector %s", fast, imm)
					}
				}
				// The dispatcher, width-only clones and unguarded v4 paths may
				// all use the ZMM register file without the optional instruction.
				for fn := m.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
					name := fn.Name()
					if name == fast || fn.IsDeclaration() || !(strings.HasPrefix(name, "main.guarded") || strings.HasPrefix(name, "main.widthOnly")) {
						continue
					}
					body, _, _ := strings.Cut(simdInstructionAssembly(t, asm, name), "\n.Lfunc_end")
					if strings.Contains(body, "\tvpclmul") {
						t.Errorf("%s selected VPCLMULQDQ without its feature", name)
					}
				}
			})
		})
	}
}

func assertMixedCarrylessOutline(t *testing.T, mod llvm.Module, intrinsic llvm.Value) string {
	t.Helper()
	// Only the two ZMM profiles can call the shared hardware leaf.
	var product string
	for use := intrinsic.FirstUse(); !use.IsNil(); use = use.NextUse() {
		fn := use.User().InstructionParent().Parent()
		if fn.GlobalValueType().ReturnType().TypeKind() == llvm.VectorTypeKind {
			product = fn.Name()
			break
		}
	}
	if product == "" {
		t.Fatal("missing outlined VPCLMULQDQ for mixed families")
	}
	var wide int
	for body := mod.FirstFunction(); !body.IsNil(); body = llvm.NextFunction(body) {
		profile, ok := strings.CutPrefix(body.Name(), "main.mixed.__llgo_fmv_guard_")
		if !ok {
			continue
		}
		switch profile {
		case "zmm", "zmm_fma":
			assertDirectSIMDCall(t, body, product)
			wide++
		case "base", "ymm", "fma":
			if strings.Contains(body.String(), product) {
				t.Errorf("%s calls a ZMM hardware leaf", body.Name())
			}
		default:
			t.Errorf("unexpected whole-function profile %s", profile)
		}
	}
	if wide != 2 {
		t.Fatalf("found %d ZMM profiles, want with and without FMA", wide)
	}
	return product
}
