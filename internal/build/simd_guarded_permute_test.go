//go:build !llgo

package build

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llvm"
)

// Use the real archsimd declarations so this also covers Win64 indirect XMM
// arguments and the integer index vectors paired with floating-point data.
func TestSIMDX86GuardedPermuteCodegen(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module guardedpermute\n\ngo 1.27\n")
	var src strings.Builder
	src.WriteString("package main\nimport a \"simd/archsimd\"\nfunc main(){}\n")
	type expectation struct{ name, feature, opcode string }
	var cases []expectation
	for _, shape := range []struct {
		prefix string
		bits   int
	}{{"Int", 8}, {"Uint", 8}, {"Int", 16}, {"Uint", 16}, {"Int", 32}, {"Uint", 32}, {"Float", 32}, {"Int", 64}, {"Uint", 64}, {"Float", 64}} {
		for _, width := range []int{128, 256, 512} {
			suffix := fmt.Sprintf("%dx%d", shape.bits, width/shape.bits)
			data, idx := shape.prefix+suffix, "Uint"+suffix
			for _, concat := range []bool{false, true} {
				method, args, operands := "Permute", "x a."+data, "i"
				if concat {
					method, args, operands = "ConcatPermute", "x,y a."+data, "y,i"
				} else if width == 128 && shape.bits >= 32 {
					continue
				}
				name := method + data
				feature, opcode := "AVX512", map[int]string{8: "b", 16: "w", 32: "(d|ps)", 64: "(q|pd)"}[shape.bits]
				if shape.bits == 8 {
					feature = "AVX512VBMI"
				} else if shape.bits == 32 && width == 256 && !concat {
					feature = "AVX2"
				}
				switch {
				case concat && shape.bits == 8 && width < 512:
					opcode = "vperm([it]2)?b" // without VL, the two short tables fit in one ZMM
				case concat:
					opcode = "vperm[it]2" + opcode
				default:
					opcode = "vperm" + opcode
				}
				fmt.Fprintf(&src, "//go:noinline\nfunc %s(%s,i a.%s) a.%s { if a.X86.%s() { return x.%s(%s) }; return x }\n", name, args, idx, data, feature, method, operands)
				cases = append(cases, expectation{name, feature, opcode})
			}
		}
	}
	writeFile(t, filepath.Join(dir, "main.go"), src.String())
	for _, tc := range []struct {
		os, level string
		lto       lto.Mode
	}{{"linux", "v1", lto.Off}, {"linux", "v1", lto.Full}, {"linux", "v4", lto.Off}, {"windows", "v1", lto.Off}} {
		name := tc.os + "/" + tc.level
		if tc.lto == lto.Full {
			name += "/full"
		}
		t.Run(name, func(t *testing.T) {
			conf := NewDefaultConf(ModeGen)
			conf.LTO = tc.lto
			conf.Goos, conf.Goarch, conf.GOAMD64, conf.GOEXPERIMENT = tc.os, "amd64", tc.level, "simd"
			pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer pkgs[0].LPkg.Prog.Dispose()
			// Full LTO owns cross-package inlining. The guarded callers below
			// must still select the packed instructions from a declaration.
			method := pkgs[0].LPkg.Module().NamedFunction("simd/archsimd.Uint8x16.Permute")
			if method.IsNil() || method.IsDeclaration() != (tc.lto == lto.Full) {
				t.Fatalf("unexpected Permute body import with LTO %s", tc.lto)
			}
			simdCodegenVariants(t, []string{"O2"}, pkgs, func(t *testing.T, m llvm.Module, asm string) {
				for _, c := range cases {
					name := "main." + c.name
					entry := name + ".__llgo_fmv_guard_" + strings.ToLower(c.feature)
					if m.NamedFunction(entry).IsNil() && tc.level == "v4" && c.feature != "AVX512VBMI" {
						entry = name
					}
					body, _, _ := strings.Cut(simdInstructionAssembly(t, asm, entry), "\n.Lfunc_end")
					if !regexp.MustCompile("\t" + c.opcode + "\t").MatchString(body) {
						t.Errorf("%s lacks %s:\n%s", entry, c.opcode, body)
					}
				}
			})
		})
	}
}
