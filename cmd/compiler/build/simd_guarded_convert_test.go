//go:build !llgo

package build

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

// Use ordinary pointer signatures so the width of the test kernel itself
// does not grant the instruction it is supposed to select under the guard.
func TestSIMDX86GuardedRoundAndConvert(t *testing.T) {
	type testCase struct{ fn, guard, opcode string }
	var cases []testCase
	var src strings.Builder
	src.WriteString("package main\nimport a \"simd/archsimd\"\nfunc main(){}\n")
	for _, inputBits := range []int{32, 64} {
		for _, width := range []int{128, 256, 512} {
			lanes := width / inputBits
			input := fmt.Sprintf("Float%dx%d", inputBits, lanes)
			fp := "ps"
			if inputBits == 64 {
				fp = "pd"
			}
			add := func(method, guard, opcode, output string) {
				fn := input + method
				cases = append(cases, testCase{fn, strings.ToLower(guard), opcode})
				fmt.Fprintf(&src, "func %s(out *%s, in *[%d]float%d) { if a.X86.%s() { a.Load%sArray(in).%s().StoreArray(out) } }\n", fn, output, lanes, inputBits, guard, input, method)
			}
			if width < 512 {
				add("Round", "AVX", "vround"+fp, fmt.Sprintf("[%d]float%d", lanes, inputBits))
			}
			for _, target := range []struct {
				bits     int
				name, op string
			}{
				{32, "Int32", "dq"}, {32, "Uint32", "udq"}, {64, "Int64", "qq"}, {64, "Uint64", "uqq"},
			} {
				if target.bits*lanes > 512 {
					continue
				}
				guard := "AVX512"
				if target.name == "Int32" && width < 512 {
					guard = "AVX"
				}
				output := fmt.Sprintf("[%d]%s", max(128/target.bits, lanes), strings.ToLower(target.name))
				add("ConvertTo"+target.name, guard, "vcvtt"+fp+"2"+target.op, output)
			}
		}
	}
	src.WriteString(`
func weak(out *[4]uint32, in *[4]float64) {
	if a.X86.AVX2() { a.LoadFloat64x4Array(in).ConvertToUint32().StoreArray(out) }
}
`)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module roundconvert\n\ngo 1.27\n")
	writeFile(t, filepath.Join(dir, "main.go"), src.String())
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			conf := NewDefaultConf(ModeGen)
			conf.Goos, conf.Goarch, conf.GOAMD64, conf.GOEXPERIMENT = goos, "amd64", "v1", "simd"
			pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer pkgs[0].LPkg.Prog.Dispose()
			simdCodegenVariants(t, []string{"O2"}, pkgs, func(t *testing.T, m llvm.Module, asm string) {
				for _, tc := range cases {
					fn := "main." + tc.fn + ".__llgo_fmv_guard_" + tc.guard
					body := simdInstructionAssembly(t, asm, fn)
					if strings.Count(body, "\t"+tc.opcode) != 1 || strings.Contains(body, "\tvcmp") {
						t.Errorf("%s did not use a single %s without range checks: %s", fn, tc.opcode, body)
					}
				}
				for fn := m.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
					if !fn.IsDeclaration() && strings.HasPrefix(fn.Name(), "main.weak") &&
						strings.Contains(simdInstructionAssembly(t, asm, fn.Name()), "vcvttpd2udq") {
						t.Errorf("%s selected an AVX512 conversion with only AVX2", fn.Name())
					}
				}
			})
		})
	}
}
