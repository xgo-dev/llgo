//go:build !llgo

package build

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestSIMDGuardedX86Arithmetic(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module guardedarithmetic\n\ngo 1.27\n")
	writeFile(t, filepath.Join(dir, "main.go"), `package main
import a "simd/archsimd"
func word(x,y,count a.Uint16x8) a.Uint16x8 {
	if a.X86.AVX512VBMI2() { return x.ShiftLeftConcatMod16(y,count) }
	return x
}
func dword(x,y a.Uint32x8) a.Uint32x8 {
	if a.X86.AVX512VBMI2() { return x.ShiftAllRightConcatMod32(y,3) }
	return x
}
func qword(x,y,count a.Uint64x8) a.Uint64x8 {
	if a.X86.AVX512VBMI2() { return x.ShiftRightConcatMod64(y,count) }
	return x
}
func rotate(x,count a.Uint32x4) a.Uint32x4 {
	if a.X86.AVX512VBMI2() { return x.RotateLeft(count) }
	return x
}
func rotate512(x,count a.Uint32x4) a.Uint32x4 {
	if a.X86.AVX512() { return x.RotateLeft(count) }
	return x
}
func leadingZeros(x a.Int64x4) a.Int64x4 {
	if a.X86.AVX512() { return x.LeadingZeros() }
	return x
}
func widthOnly(x,y,count a.Uint32x4) a.Uint32x4 {
	if a.X86.AVX512() { return x.ShiftLeftConcatMod32(y,count) }
	return x
}
func wordShuffle(x a.Uint16x32) a.Uint16x32 {
	if a.X86.AVX512() { return x.PermuteScalarsLoGrouped(2,0,3,1) }
	return x
}
func shrink(x a.Int32x16) (out a.Int8x16) {
	if a.X86.AVX512() { return x.TruncToInt8() }
	return
}
func widenedFloat(x a.Int64x4) (out a.Float64x4) {
	if a.X86.AVX512() { return x.ConvertToFloat64() }
	return
}
func extend(x a.Int8x16) (out a.Int32x4) {
	if a.X86.AVX() { return x.ExtendLo4ToInt32() }
	return
}
func queryOnly() bool { return a.X86.AVX512() }
func copyOnly(dst, src *[4]uint32) {
	if a.X86.AVX512() { a.LoadUint32x4Array(src).StoreArray(dst) }
}
//go:noinline
func callee(x a.Uint32x8) a.Uint32x8 { return x }
func wideForward(x a.Uint32x8) a.Uint32x8 {
	if a.X86.AVX512() { return callee(x) }
	return x
}
func baselineFloat(x a.Int32x4) (out a.Float32x4) {
	if a.X86.AVX512() { return x.ConvertToFloat32() }
	return
}
func optionalWord(x a.Uint16x32) a.Uint16x32 {
	if a.X86.AVX512BITALG() { return x.PermuteScalarsLoGrouped(2,0,3,1) }
	return x
}
func unguardedWord(x a.Uint16x32) a.Uint16x32 { return x.PermuteScalarsLoGrouped(2,0,3,1) }
func addSub(x,y,z a.Float32x4) a.Float32x4 {
	if a.X86.FMA() { return x.MulAddEvenSubOdd(y,z) }
	return x
}
func subAdd(x,y,z a.Float64x4) a.Float64x4 {
	if a.X86.FMA() { return x.MulAddOddSubEven(y,z) }
	return x
}
func unguardedAddSub(x,y,z a.Float32x8) a.Float32x8 { return x.MulAddEvenSubOdd(y,z) }
func unguardedSubAdd(x,y,z a.Float64x2) a.Float64x2 { return x.MulAddOddSubEven(y,z) }
func signShuffle(x,y a.Int8x16) a.Int8x16 {
	if a.X86.AVX() { return x.MulSign(y).PermuteOrZero(y) }
	return x
}
func alternating(x,y a.Float32x8) a.Float32x8 {
	if a.X86.AVX() { return x.AddOddSubEven(y) }
	return x
}
func pairs(x,y a.Int16x8) a.Int16x8 {
	if a.X86.AVX() { return x.ConcatAddPairs(y).ConcatSubPairsSaturated(y) }
	return x
}
func dot(x a.Uint8x32, y a.Int8x32) (out a.Int16x16) {
	if a.X86.AVX2() { return x.DotProductPairsSaturated(y) }
	return
}
func grouped(x a.Uint8x64, indices a.Int8x64) a.Uint8x64 {
	if a.X86.AVX512() { return x.PermuteOrZeroGrouped(indices) }
	return x
}
func packU128(x,y a.Int32x4) (out a.Uint16x8) {
	if a.X86.AVX() { return x.SaturateToUint16Concat(y) }
	return
}
func packU512(x,y a.Int32x16) (out a.Uint16x32) {
	if a.X86.AVX512() { return x.SaturateToUint16ConcatGrouped(y) }
	return
}
func packS512(x,y a.Int32x16) (out a.Int16x32) {
	if a.X86.AVX512() { return x.SaturateToInt16ConcatGrouped(y) }
	return
}
func regular(x,y,z a.Float32x4) a.Float32x4 {
	if a.X86.FMA() { return x.MulAdd(y,z) }
	return x
}
func unguarded(x,y,z a.Float32x4) a.Float32x4 { return x.MulAdd(y,z) }
func main(){}
`)
	for _, target := range []struct{ os, level string }{{"linux", "v1"}, {"linux", "v2"}, {"windows", "v1"}, {"windows", "v2"}, {"windows", "v3"}, {"windows", "v4"}} {
		t.Run(target.os+"/"+target.level, func(t *testing.T) {
			conf := NewDefaultConf(ModeGen)
			conf.Goos, conf.Goarch, conf.GOAMD64, conf.GOEXPERIMENT = target.os, "amd64", target.level, "simd"
			pkgs, err := Build(Invocation{Args: []string{"."}, Config: conf, Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer pkgs[0].LPkg.Prog.Dispose()
			if slot := pkgs[0].LPkg.Module().NamedGlobal("simd/archsimd.Uint8x32.DotProductPairsSaturated.__llgo_fmv_slot"); !slot.IsNil() {
				t.Fatal("importing a portable archsimd body created another FMV dispatcher")
			}
			const vbmi2 = ".__llgo_fmv_guard_avx512vbmi2"
			const avx512 = ".__llgo_fmv_guard_avx512"
			const avx = ".__llgo_fmv_guard_avx"
			const avx2 = ".__llgo_fmv_guard_avx2"
			const fma = ".__llgo_fmv_guard_fma"
			simdCodegenVariants(t, []string{"O2"}, pkgs, func(t *testing.T, m llvm.Module, asm string) {
				if target.level == "v3" || target.level == "v4" {
					for _, tc := range []struct{ fn, opcode string }{
						{"unguarded", "vfmadd"}, {"addSub", "vfmaddsub"}, {"subAdd", "vfmsubadd"},
					} {
						body := simdInstructionAssembly(t, asm, "main."+tc.fn)
						if !strings.Contains(body, "\t"+tc.opcode) || strings.Contains(body, "runtime.SIMDFMA") {
							t.Errorf("%s lacks baseline hardware FMA:\n%s", tc.fn, body)
						}
					}
					return
				}
				for _, tc := range []struct{ fn, opcode string }{
					// A constant shift can use the complementary immediate and direction.
					{"wordShuffle" + avx512, "vpshuflw[^\n]*%zmm"},
					{"shrink" + avx512, "vpmovdb"}, {"widenedFloat" + avx512, "vcvtqq2pd"}, {"extend" + avx, "vpmovsxbd"},
					{"word" + vbmi2, "vpshldvw"}, {"dword" + vbmi2, "vpsh(ld|rd)d"},
					{"qword" + vbmi2, "vpshrdvq"}, {"addSub" + fma, "vfmaddsub"},
					{"subAdd" + fma, "vfmsubadd"}, {"regular" + fma, "vfmadd"},
					{"signShuffle" + avx, "vpsignb"}, {"signShuffle" + avx, "vpshufb"},
					{"alternating" + avx, "vaddsubps"}, {"pairs" + avx, "vphaddw"}, {"pairs" + avx, "vphsubsw"},
					{"packU128" + avx, "vpackusdw"}, {"packU512" + avx512, "vpackusdw"}, {"packS512" + avx512, "vpackssdw"},
					{"dot" + avx2, "vpmaddubsw"}, {"grouped" + avx512, "vpshufb"},
					{"rotate512" + avx512, "vprolvd"}, {"leadingZeros" + avx512, "vplzcntq"},
				} {
					body := simdInstructionAssembly(t, asm, "main."+tc.fn)
					if !regexp.MustCompile("\t" + tc.opcode).MatchString(body) {
						t.Errorf("%s lacks %s", tc.fn, tc.opcode)
					}
				}
				if target.os == "windows" {
					fallback := simdInstructionAssembly(t, asm, "main.unguarded")
					if !strings.Contains(fallback, "runtime.SIMDFMA32") || strings.Contains(fallback, "\tvfmadd") {
						t.Fatalf("unguarded low-baseline Windows FMA lost its fused Go fallback:\n%s", fallback)
					}
				} else {
					// Alternating lane signs still need only one scalar FMA per lane.
					for _, tc := range []struct {
						name, libcall string
						lanes         int
					}{{"unguardedAddSub", "fmaf", 8}, {"unguardedSubAdd", "fma", 2}} {
						body, _, _ := strings.Cut(simdInstructionAssembly(t, asm, "main."+tc.name), "\n.Lfunc_end")
						call := regexp.MustCompile(`(?m)^\s*callq?\s+` + tc.libcall + `(?:@PLT)?$`)
						if got := len(call.FindAllStringIndex(body, -1)); got != tc.lanes {
							t.Errorf("%s has %d calls to %s, want %d:\n%s", tc.name, got, tc.libcall, tc.lanes, body)
						}
					}
				}
				for _, fn := range []string{"main.queryOnly", "main.copyOnly", "main.wideForward", "main.baselineFloat", "main.optionalWord", "main.unguardedWord"} {
					if !m.NamedFunction(fn + avx512).IsNil() {
						t.Errorf("%s unexpectedly acquired an AVX512 specialization", fn)
					}
				}
				if !m.NamedFunction("main.optionalWord.__llgo_fmv_guard_avx512bitalg").IsNil() {
					t.Error("word shuffle unexpectedly requested BITALG")
				}
				for _, fn := range []string{"main.rotate", "main.widthOnly"} {
					if !m.NamedFunction(fn + vbmi2).IsNil() {
						t.Errorf("%s unexpectedly acquired a VBMI2 specialization", fn)
					}
				}
			})
		})
	}
}
