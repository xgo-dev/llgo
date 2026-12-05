//go:build !llgo

package build

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestSIMDX86VBMI2Pack(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module guardedpack\n\ngo 1.27\n")
	var src strings.Builder
	src.WriteString("package main\nimport \"simd/archsimd\"\nfunc main() {}\n")
	types := []struct{ name, mask, insn, reg, op string }{
		{"Int8x16", "Mask8x16", "vpcompressb", "%xmm", "Compress"},
		{"Int8x32", "Mask8x32", "vpcompressb", "%ymm", "Compress"},
		{"Uint8x16", "Mask8x16", "vpcompressb", "%xmm", "Compress"},
		{"Uint8x32", "Mask8x32", "vpcompressb", "%ymm", "Compress"},
		{"Int16x8", "Mask16x8", "vpcompressw", "%xmm", "Compress"},
		{"Int16x16", "Mask16x16", "vpcompressw", "%ymm", "Compress"},
		{"Uint16x8", "Mask16x8", "vpcompressw", "%xmm", "Compress"},
		{"Uint16x16", "Mask16x16", "vpcompressw", "%ymm", "Compress"},
		{"Int8x64", "Mask8x64", "vpexpandb", "%zmm", "Expand"},
		{"Uint8x64", "Mask8x64", "vpexpandb", "%zmm", "Expand"},
		{"Int16x32", "Mask16x32", "vpexpandw", "%zmm", "Expand"},
		{"Uint16x32", "Mask16x32", "vpexpandw", "%zmm", "Expand"},
	}
	for _, tc := range types {
		fmt.Fprintf(&src, `
//go:noinline
func pack%[1]s(x archsimd.%[1]s, mask archsimd.%[2]s) archsimd.%[1]s {
	if archsimd.X86.AVX512VBMI2() { return x.%[3]s(mask) }
	return x
}
`, tc.name, tc.mask, tc.op)
	}
	writeFile(t, filepath.Join(dir, "main.go"), src.String())
	for _, baseline := range []string{"v1", "v4"} {
		t.Run(baseline, func(t *testing.T) {
			conf := NewDefaultConf(ModeGen)
			conf.Goos, conf.Goarch, conf.GOAMD64, conf.GOEXPERIMENT = "linux", "amd64", baseline, "simd"
			pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer pkgs[0].LPkg.Prog.Dispose()
			simdCodegenVariants(t, []string{"O0", "O2"}, pkgs, func(t *testing.T, _ llvm.Module, asm string) {
				for _, tc := range types {
					name := "main.pack" + tc.name + ".__llgo_fmv_guard_avx512vbmi2"
					body, _, _ := strings.Cut(simdInstructionAssembly(t, asm, name), "\n.Lfunc_end")
					_, operands, ok := strings.Cut(body, "\t"+tc.insn+"\t")
					reg := tc.reg
					if baseline == "v1" {
						reg = "%zmm" // VBMI2 can be enabled independently of VL.
					}
					line, _, _ := strings.Cut(operands, "\n")
					if !ok || !strings.Contains(line, reg) || tc.op == "Expand" && !strings.HasPrefix(line, "%zmm") {
						t.Errorf("%s: want %s using %s, got:\n%s", name, tc.insn, reg, body)
					}
				}
			})
		})
	}
}
