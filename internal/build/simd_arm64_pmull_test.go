//go:build !llgo

package build

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestSIMDARM64PMULLLLVM(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module pmulltest\n\ngo 1.27\n")
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import "simd"
import "simd/archsimd"

//go:noinline
func guarded(x, y archsimd.Uint64x2) archsimd.Uint64x2 {
	if !archsimd.ARM64.PMULL() { return y }
	return x.CarrylessMultiplyOdd(y)
}
//go:noinline
func raw(x, y archsimd.Uint64x2) archsimd.Uint64x2 { return x.CarrylessMultiplyEven(y) }
//go:noinline
func query() bool { return archsimd.ARM64.PMULL() }
//go:noinline
func portable(x, y archsimd.Uint64x2) archsimd.Uint64x2 {
	var v simd.Uint64s
	_ = v
	if archsimd.ARM64.PMULL() { return x.CarrylessMultiplyEven(y) }
	return y
}
//go:noinline
func product(out, x, y []uint64) {
	simd.LoadUint64s(x).CarrylessMultiplyOdd(simd.LoadUint64s(y)).Store(out)
}
func main() {}
`)
	for _, target := range []string{"v8.0", "v8.1,crypto"} {
		t.Run(target, func(t *testing.T) {
			conf := NewDefaultConf(ModeGen)
			conf.Goos, conf.Goarch, conf.GOARM64, conf.GOEXPERIMENT = "linux", "arm64", target, "simd"
			pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer pkgs[0].LPkg.Prog.Dispose()
			mod := pkgs[0].LPkg.Module()
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			const fastSuffix = ".__llgo_fmv_guard_pmull"
			const intrinsic = "llvm.aarch64.neon.pmull64"
			body := func(name string) string {
				t.Helper()
				fn := mod.NamedFunction(name)
				if fn.IsNil() || fn.IsDeclaration() {
					t.Fatalf("missing definition for %s", name)
				}
				return fn.String()
			}
			for _, name := range []string{"main.query", "main.raw", "main.portable@simd128"} {
				if !mod.NamedFunction(name + fastSuffix).IsNil() {
					t.Errorf("redundant PMULL specialization of %s", name)
				}
			}
			native := body("main.portable@simd128")
			if !strings.Contains(native, intrinsic) || !strings.Contains(native, "br i1") {
				t.Fatalf("native Midway body must lower the multiply and preserve its Go guard:\n%s", native)
			}
			optimized := "main.guarded"
			if target == "v8.0" {
				optimized += fastSuffix
				if !strings.Contains(body("main.guarded"), "load atomic ptr") ||
					strings.Contains(body("main.guarded.__llgo_fmv_guard_base"), intrinsic) ||
					strings.Contains(body("main.raw"), intrinsic) {
					t.Fatal("expected a baseline-safe dispatcher, baseline body and raw call")
				}
				if strings.Contains(body(optimized), "br i1") {
					t.Fatal("the selected PMULL implementation still queries its feature")
				}
			} else if !mod.NamedFunction(optimized+fastSuffix).IsNil() ||
				!strings.Contains(body("main.raw"), intrinsic) || !strings.Contains(body(optimized), "br i1") {
				t.Fatal("static crypto code should lower raw operations directly and retain explicit Go guards")
			}
			if !strings.Contains(body(optimized), intrinsic) {
				t.Fatalf("expected an in-place PMULL operation:\n%s", body(optimized))
			}
			simdCodegenVariants(t, []string{"O0", "O2"}, pkgs, func(t *testing.T, _ llvm.Module, asm string) {
				// High x high can use one PMULL2 once the lane selection and
				// multiply are visible to the same instruction selector.
				if strings.HasSuffix(t.Name(), "/O2") {
					for _, want := range []struct{ name, opcode string }{
						{optimized, "\tpmull2"},
						// The bridge may already have extracted the high lanes into
						// scalar registers. Both PMULL forms are valid in that case.
						{"main.product@simd128", "\tpmull"},
					} {
						code, _, _ := strings.Cut(simdInstructionAssembly(t, asm, want.name), "\n.Lfunc_end")
						if !strings.Contains(code, want.opcode) || strings.Contains(strings.ToLower(code), "carrylessmultiply") {
							t.Errorf("expected in-place %s in %s:\n%s", strings.TrimSpace(want.opcode), want.name, code)
						}
					}
				}
			})
		})
	}
}
