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

func main() {}
`)
	// Even v4 guarantees the register width but not VPCLMULQDQ.
	for _, baseline := range []string{"v1", "v4"} {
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
			simdCodegenVariants(t, []string{"O0", "O2"}, pkgs, func(t *testing.T, m llvm.Module, asm string) {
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
