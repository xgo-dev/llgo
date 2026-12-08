//go:build !llgo

package build

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmfmv"
	"github.com/xgo-dev/llgo/cmd/compiler/lto"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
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
	src.WriteString(`
//go:noinline
func packed(x, y a.Int8x16) a.Int8x16 {
	if a.X86.AVX() { return x.MulSign(y) }
	return x
}
`)
	cases = append(cases, expectation{"packed", "AVX", "vpsignb"})
	writeFile(t, filepath.Join(dir, "main.go"), src.String())
	for _, tc := range []struct {
		os, level string
		opt       optlevel.Level
		lto       lto.Mode
	}{
		{"linux", "v1", optlevel.O0, lto.Off},
		{"linux", "v1", optlevel.O2, lto.Off},
		{"linux", "v1", optlevel.O2, lto.Full},
		{"linux", "v4", optlevel.O2, lto.Off},
		{"windows", "v1", optlevel.O2, lto.Off},
	} {
		name := tc.os + "/" + tc.level
		if tc.opt == optlevel.O0 {
			name += "/unoptimized"
		}
		if tc.lto == lto.Full {
			name += "/full"
		}
		t.Run(name, func(t *testing.T) {
			conf := NewDefaultConf(ModeGen)
			conf.OptLevel, conf.LTO = tc.opt, tc.lto
			conf.Goos, conf.Goarch, conf.GOAMD64, conf.GOEXPERIMENT = tc.os, "amd64", tc.level, "simd"
			pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer pkgs[0].LPkg.Prog.Dispose()
			// The importer needs the FMV marker even when it only has a declaration.
			wantBody := tc.opt != optlevel.O0 && tc.lto != lto.Full
			for _, method := range []struct{ recv, name, attr string }{
				{"Uint8x16", "Permute", llvmfmv.X86PermuteAttribute},
				{"Int8x16", "MulSign", llvmfmv.X86PackedAttribute},
			} {
				fn := pkgs[0].LPkg.Module().NamedFunction("simd/archsimd." + method.recv + "." + method.name)
				if fn.IsNil() {
					t.Fatalf("missing method %s.%s", method.recv, method.name)
				}
				marker := fn.GetStringAttributeAtIndex(-1, method.attr)
				if marker.IsNil() || marker.GetStringValue() != method.name {
					t.Fatalf("%s lacks %s=%s", fn.Name(), method.attr, method.name)
				}
				if imported := !fn.IsDeclaration(); imported != wantBody {
					t.Errorf("%s imported body = %t, want %t", fn.Name(), imported, wantBody)
				} else if imported && fn.Linkage() != llvm.AvailableExternallyLinkage {
					t.Errorf("%s imported with unexpected linkage %v", fn.Name(), fn.Linkage())
				}
			}
			simdCodegenVariants(t, []string{tc.opt.String()}, pkgs, func(t *testing.T, m llvm.Module, asm string) {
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
