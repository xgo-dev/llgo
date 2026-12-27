package llvmfmv_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
)

const simdPerfGateARM64Src = `package main

import (
	"simd"
	"simd/archsimd"
)

//go:noinline
func ArchKernelHot(a, b, out *[4]int32, s1, s2, sout *[8]int16, fa, fb, fc, fout *[4]float32) {
	va := archsimd.LoadInt32x4Array(a)
	vb := archsimd.LoadInt32x4Array(b)
	m := va.Greater(vb)
	va.Add(vb).Max(vb).IfElse(m, vb).StoreArray(out)

	vs1 := archsimd.LoadInt16x8Array(s1)
	vs2 := archsimd.LoadInt16x8Array(s2)
	vs1.AddSaturated(vs2).StoreArray(sout)

	vfa := archsimd.LoadFloat32x4Array(fa)
	vfb := archsimd.LoadFloat32x4Array(fb)
	vfc := archsimd.LoadFloat32x4Array(fc)
	vfa.MulAdd(vfb, vfc).Sqrt().StoreArray(fout)
}

//go:noinline
func ArchPMULLBoth(a, b, outEven, outOdd *[2]uint64) {
	va := archsimd.LoadUint64x2Array(a)
	vb := archsimd.LoadUint64x2Array(b)
	va.CarrylessMultiplyEven(vb).StoreArray(outEven)
	va.CarrylessMultiplyOdd(vb).StoreArray(outOdd)
}

//go:noinline
func ArchPMULLGuarded(a, b, out *[2]uint64) {
	if archsimd.ARM64.PMULL() {
		va := archsimd.LoadUint64x2Array(a)
		vb := archsimd.LoadUint64x2Array(b)
		va.CarrylessMultiplyEven(vb).StoreArray(out)
		return
	}
	out[0] = a[0] ^ b[0]
	out[1] = a[1] ^ b[1]
}

//go:noinline
func PortableKernelHot(a, b, out []int32, fa, fb, fc, fout []float32) {
	va := simd.LoadInt32s(a)
	vb := simd.LoadInt32s(b)
	va.Add(vb).Max(vb).Store(out)

	vfa := simd.LoadFloat32s(fa)
	vfb := simd.LoadFloat32s(fb)
	vfc := simd.LoadFloat32s(fc)
	vfa.MulAdd(vfb, vfc).Store(fout)
}

func main() {
	var a, b, out [4]int32
	var s1, s2, sout [8]int16
	var fa, fb, fc, fout [4]float32
	var u1, u2, ue, uo [2]uint64
	ArchKernelHot(&a, &b, &out, &s1, &s2, &sout, &fa, &fb, &fc, &fout)
	ArchPMULLBoth(&u1, &u2, &ue, &uo)
	ArchPMULLGuarded(&u1, &u2, &ue)
	PortableKernelHot(a[:], b[:], out[:], fa[:], fb[:], fc[:], fout[:])
}
`

const simdPerfGateAMD64Src = `package main

import (
	"simd"
	"simd/archsimd"
)

//go:noinline
func ArchBaseline128(a, b, out *[4]int32, s1, s2, sout *[8]int16, fa, fout *[4]float32) {
	va := archsimd.LoadInt32x4Array(a)
	vb := archsimd.LoadInt32x4Array(b)
	va.Add(vb).StoreArray(out)

	vs1 := archsimd.LoadInt16x8Array(s1)
	vs2 := archsimd.LoadInt16x8Array(s2)
	vs1.AddSaturated(vs2).StoreArray(sout)

	vfa := archsimd.LoadFloat32x4Array(fa)
	vfa.Sqrt().StoreArray(fout)
}

//go:noinline
func ArchGuardedAVX2(a, b, out *[8]int32) {
	if archsimd.X86.AVX2() {
		va := archsimd.LoadInt32x8Array(a)
		vb := archsimd.LoadInt32x8Array(b)
		va.Add(vb).Max(vb).StoreArray(out)
		return
	}
	for i := range 8 {
		out[i] = a[i] + b[i]
	}
}

//go:noinline
func ArchGuardedAVX512(a, b, out *[16]int32) {
	if archsimd.X86.AVX512() {
		va := archsimd.LoadInt32x16Array(a)
		vb := archsimd.LoadInt32x16Array(b)
		va.Add(vb).Max(vb).StoreArray(out)
		return
	}
	for i := range 16 {
		out[i] = a[i] + b[i]
	}
}

//go:noinline
func ArchGuardedVPCLMUL(a, b, out *[4]uint64) {
	if archsimd.X86.AVX512VPCLMULQDQ() {
		va := archsimd.LoadUint64x4Array(a)
		vb := archsimd.LoadUint64x4Array(b)
		va.CarrylessMultiplyEven(vb).StoreArray(out)
		return
	}
	out[0] = a[0] ^ b[0]
}

//go:noinline
func PortableKernelHot(a, b, out []int32) {
	va := simd.LoadInt32s(a)
	vb := simd.LoadInt32s(b)
	va.Add(vb).Max(vb).Store(out)
}

func main() {
	var a4, b4, o4 [4]int32
	var s1, s2, so [8]int16
	var fa, fo [4]float32
	var a8, b8, o8 [8]int32
	var a16, b16, o16 [16]int32
	var u4a, u4b, u4o [4]uint64
	ArchBaseline128(&a4, &b4, &o4, &s1, &s2, &so, &fa, &fo)
	ArchGuardedAVX2(&a8, &b8, &o8)
	ArchGuardedAVX512(&a16, &b16, &o16)
	ArchGuardedVPCLMUL(&u4a, &u4b, &u4o)
	PortableKernelHot(a16[:], b16[:], o16[:])
}
`

func extractIRFuncBody(ir, sym string) string {
	ir = strings.ReplaceAll(ir, "\r\n", "\n")
	needles := []string{`@"` + sym + `"(`, `@` + sym + `(`}
	offset := 0
	for {
		idx := strings.Index(ir[offset:], "define ")
		if idx < 0 {
			return ""
		}
		start := offset + idx
		lineEnd := strings.IndexByte(ir[start:], '\n')
		if lineEnd < 0 {
			return ""
		}
		header := ir[start : start+lineEnd]
		if start == 0 || ir[start-1] == '\n' {
			for _, needle := range needles {
				if strings.Contains(header, needle) {
					end := strings.Index(ir[start:], "\n}\n")
					if end >= 0 {
						return ir[start : start+end+3]
					}
					if strings.HasSuffix(ir[start:], "\n}") {
						return ir[start:]
					}
					return ir[start:]
				}
			}
		}
		offset = start + lineEnd + 1
	}
}

func assertZeroAllocAndZeroSpillIR(t *testing.T, label, fnIR string) {
	t.Helper()
	if fnIR == "" {
		t.Fatalf("%s: missing IR function body", label)
	}
	for _, forbidden := range []string{
		"alloca ",
		"runtime.gcAlloc",
		"runtime.gcAllocNoScan",
		"runtime.newobject",
		"runtime.makeClosure",
		"runtime.convT",
	} {
		if strings.Contains(fnIR, forbidden) {
			t.Errorf("%s: unexpected %q in -O2 SIMD IR:\n%s", label, forbidden, fnIR)
		}
	}
}

func assertNoBridgeOrArchCallsIR(t *testing.T, label, fnIR string) {
	t.Helper()
	for _, forbidden := range []string{
		"simd/internal/bridge",
		"simd/archsimd.",
	} {
		if strings.Contains(fnIR, forbidden) {
			t.Errorf("%s: portable SIMD failed to inline away %q (abstraction penalty!):\n%s", label, forbidden, fnIR)
		}
	}
}

func clangOptIRToOptimizedLLAndAsm(t *testing.T, clangPath, triple, ir string) (optIR, asm string) {
	t.Helper()
	tmp := t.TempDir()
	inPath := filepath.Join(tmp, "mod.ll")
	optPath := filepath.Join(tmp, "mod.opt.ll")
	asmPath := filepath.Join(tmp, "mod.s")
	if err := os.WriteFile(inPath, []byte(ir), 0o644); err != nil {
		t.Fatalf("write ir: %v", err)
	}
	for _, pass := range []struct {
		out  string
		args []string
	}{
		{optPath, []string{"-x", "ir", "-O2", "-S", "-emit-llvm", "--target=" + triple, "-Wno-override-module", inPath, "-o", optPath}},
		{asmPath, []string{"-x", "ir", "-O2", "-S", "--target=" + triple, "-Wno-override-module", inPath, "-o", asmPath}},
	} {
		cmd := exec.Command(clangPath, pass.args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("clang %v failed: %v\n%s", pass.args, err, out)
		}
	}
	bIR, err := os.ReadFile(optPath)
	if err != nil {
		t.Fatalf("read opt IR: %v", err)
	}
	bAsm, err := os.ReadFile(asmPath)
	if err != nil {
		t.Fatalf("read asm: %v", err)
	}
	return strings.ReplaceAll(string(bIR), "\r\n", "\n"), strings.ReplaceAll(string(bAsm), "\r\n", "\n")
}

func TestSIMDPerfInstructionAndZeroAllocGates(t *testing.T) {
	requireGoExperimentSIMD(t)
	be := requireHostClangE2E(t)
	t.Setenv("GOEXPERIMENT", "simd")
	clangPath := be.ClangPath()
	cacheDir := sharedFMVE2ECache(t)

	t.Run("arm64_neon_pmull_and_portable_zero_penalty", func(t *testing.T) {
		dir := t.TempDir()
		writeE2EFile(t, dir, "go.mod", "module example.com/simdperfarm64\n\ngo 1.27\n")
		writeE2EFile(t, dir, "main.go", simdPerfGateARM64Src)

		for _, tc := range []struct {
			goos      string
			triple    string
			inlineAll bool
		}{
			{"darwin", "arm64-apple-macosx14.0.0", true},
			{"linux", "aarch64-unknown-linux-gnu", false},
		} {
			t.Run(tc.goos+"/arm64", func(t *testing.T) {
				spec, err := target.Resolve(tc.goos, "arm64", "")
				if err != nil {
					t.Fatalf("target.Resolve: %v", err)
				}
				drv, err := dag.NewDriver(dag.DriverConfig{
					Backend:   be,
					CacheDir:  cacheDir,
					ClangPath: clangPath,
				})
				if err != nil {
					t.Fatalf("NewDriver: %v", err)
				}
				arts, _, err := drv.InspectPackages(context.Background(), build.Config{
					Dir:      dir,
					Target:   spec,
					OptLevel: build.OptO2,
				}, false, ".")
				if err != nil {
					t.Fatalf("InspectPackages(%s/arm64): %v", tc.goos, err)
				}
				optIR, asm := clangOptIRToOptimizedLLAndAsm(t, clangPath, tc.triple, arts["main"].IR)

				// 1. Hot archsimd kernel: zero alloc, zero spill, exact NEON instructions.
				archIR := extractIRFuncBody(optIR, "main.ArchKernelHot")
				assertZeroAllocAndZeroSpillIR(t, tc.goos+"/ArchKernelHot", archIR)
				archAsm := extractAsmFunc(asm, "main.ArchKernelHot")
				for _, re := range []string{
					`add\.4s|add\s+v[0-9]+\.4s`,
					`smax\.4s|smax\s+v[0-9]+\.4s`,
					`sqadd\.8h|sqadd\s+v[0-9]+\.8h`,
					`fmla\.4s|fmla\s+v[0-9]+\.4s`,
					`fsqrt\.4s|fsqrt\s+v[0-9]+\.4s`,
				} {
					if !regexp.MustCompile(re).MatchString(archAsm) {
						t.Errorf("%s/ArchKernelHot ASM missing NEON pattern %q:\n%s", tc.goos, re, archAsm)
					}
				}

				// 2. ARM64 PMULL / PMULL2 gates.
				if tc.inlineAll {
					pmullIR := extractIRFuncBody(optIR, "main.ArchPMULLBoth")
					assertZeroAllocAndZeroSpillIR(t, "darwin/ArchPMULLBoth", pmullIR)
					if strings.Contains(pmullIR, "__llgo_simd_arm64_pmull64") {
						t.Errorf("darwin/ArchPMULLBoth must inline pmull64, found helper call:\n%s", pmullIR)
					}
					pmullAsm := extractAsmFunc(asm, "main.ArchPMULLBoth")
					if !regexp.MustCompile(`\bpmull\b`).MatchString(pmullAsm) {
						t.Errorf("darwin/ArchPMULLBoth ASM missing pmull:\n%s", pmullAsm)
					}
					if !regexp.MustCompile(`\bpmull2\b|\bpmull\b.*\n[\s\S]*\bpmull\b`).MatchString(pmullAsm) {
						t.Errorf("darwin/ArchPMULLBoth ASM missing second/pmull2 instruction:\n%s", pmullAsm)
					}
				} else {
					fastAsm := extractAsmFunc(asm, "main.ArchPMULLGuarded.__llgo_fmv_guard_pmull")
					baseAsm := extractAsmFunc(asm, "main.ArchPMULLGuarded.__llgo_fmv_guard_base")
					if !regexp.MustCompile(`\bpmull\b`).MatchString(fastAsm) {
						t.Errorf("linux/arm64 FMV PMULL clone missing pmull:\n%s", fastAsm)
					}
					if regexp.MustCompile(`\bpmull\b`).MatchString(baseAsm) {
						t.Errorf("linux/arm64 FMV base clone hoisted pmull:\n%s", baseAsm)
					}
				}

				// 3. Portable simd zero-abstraction-penalty gate vs archsimd.
				portIR := extractIRFuncBody(optIR, "main.PortableKernelHot__llgo_simd128")
				assertZeroAllocAndZeroSpillIR(t, tc.goos+"/PortableKernelHot__llgo_simd128", portIR)
				assertNoBridgeOrArchCallsIR(t, tc.goos+"/PortableKernelHot__llgo_simd128", portIR)
				portAsm := extractAsmFunc(asm, "main.PortableKernelHot__llgo_simd128")
				for _, re := range []string{
					`add\.4s|add\s+v[0-9]+\.4s`,
					`smax\.4s|smax\s+v[0-9]+\.4s`,
					`fmla\.4s|fmla\s+v[0-9]+\.4s`,
				} {
					if !regexp.MustCompile(re).MatchString(portAsm) {
						t.Errorf("%s/PortableKernelHot__llgo_simd128 ASM missing NEON pattern %q:\n%s", tc.goos, re, portAsm)
					}
				}
			})
		}
	})

	t.Run("amd64_sse_avx2_avx512_vpclmul_and_portable_zero_penalty", func(t *testing.T) {
		dir := t.TempDir()
		writeE2EFile(t, dir, "go.mod", "module example.com/simdperfamd64\n\ngo 1.27\n")
		writeE2EFile(t, dir, "main.go", simdPerfGateAMD64Src)

		spec, err := target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatalf("target.Resolve(linux/amd64): %v", err)
		}
		drv, err := dag.NewDriver(dag.DriverConfig{
			Backend:   be,
			CacheDir:  cacheDir,
			ClangPath: clangPath,
		})
		if err != nil {
			t.Fatalf("NewDriver: %v", err)
		}
		arts, _, err := drv.InspectPackages(context.Background(), build.Config{
			Dir:      dir,
			Target:   spec,
			OptLevel: build.OptO2,
		}, false, ".")
		if err != nil {
			t.Fatalf("InspectPackages(linux/amd64): %v", err)
		}
		optIR, asm := clangOptIRToOptimizedLLAndAsm(t, clangPath, "x86_64-unknown-linux-gnu", arts["main"].IR)

		// 1. Baseline SSE2 128-bit kernel: xmm regs, zero ymm/zmm, zero alloc/spill.
		base128IR := extractIRFuncBody(optIR, "main.ArchBaseline128")
		assertZeroAllocAndZeroSpillIR(t, "amd64/ArchBaseline128", base128IR)
		base128Asm := extractAsmFunc(asm, "main.ArchBaseline128")
		for _, want := range []string{"paddd", "paddsw", "sqrtps", "%xmm"} {
			if !strings.Contains(base128Asm, want) {
				t.Errorf("amd64/ArchBaseline128 ASM missing %q:\n%s", want, base128Asm)
			}
		}
		for _, bad := range []string{"%ymm", "%zmm"} {
			if strings.Contains(base128Asm, bad) {
				t.Errorf("amd64/ArchBaseline128 ASM leaked wide register %q:\n%s", bad, base128Asm)
			}
		}

		// 2. Guarded AVX2, AVX-512, and VPCLMULQDQ FMV gates.
		avx2Fast := extractAsmFunc(asm, "main.ArchGuardedAVX2.__llgo_fmv_guard_avx2")
		avx2Base := extractAsmFunc(asm, "main.ArchGuardedAVX2.__llgo_fmv_guard_base")
		if !strings.Contains(avx2Fast, "vpaddd") || !strings.Contains(avx2Fast, "%ymm") {
			t.Errorf("amd64 AVX2 FMV clone missing vpaddd/ymm:\n%s", avx2Fast)
		}
		if strings.Contains(avx2Base, "%ymm") || strings.Contains(avx2Base, "%zmm") {
			t.Errorf("amd64 AVX2 FMV base clone hoisted wide vector regs:\n%s", avx2Base)
		}

		avx512Fast := extractAsmFunc(asm, "main.ArchGuardedAVX512.__llgo_fmv_guard_avx512")
		avx512Base := extractAsmFunc(asm, "main.ArchGuardedAVX512.__llgo_fmv_guard_base")
		if !strings.Contains(avx512Fast, "vpaddd") || !strings.Contains(avx512Fast, "%zmm") {
			t.Errorf("amd64 AVX512 FMV clone missing vpaddd/zmm:\n%s", avx512Fast)
		}
		if strings.Contains(avx512Base, "%ymm") || strings.Contains(avx512Base, "%zmm") {
			t.Errorf("amd64 AVX512 FMV base clone hoisted wide vector regs:\n%s", avx512Base)
		}

		clmulFast := extractAsmFunc(asm, "main.ArchGuardedVPCLMUL.__llgo_fmv_guard_avx512vpclmulqdq")
		clmulBase := extractAsmFunc(asm, "main.ArchGuardedVPCLMUL.__llgo_fmv_guard_base")
		if !strings.Contains(clmulFast, "vpclmulqdq") {
			t.Errorf("amd64 VPCLMULQDQ FMV clone missing vpclmulqdq:\n%s", clmulFast)
		}
		if strings.Contains(clmulBase, "vpclmulqdq") {
			t.Errorf("amd64 VPCLMULQDQ FMV base clone hoisted vpclmulqdq:\n%s", clmulBase)
		}

		// 3. Portable simd zero-abstraction-penalty gate across 128/256/512 widths.
		for _, w := range []struct {
			suf      string
			wantReg  string
			wantInst string
		}{
			{"__llgo_simd128", "%xmm", "vpaddd"},
			{"__llgo_simd256", "%ymm", "vpaddd"},
			{"__llgo_simd512", "%zmm", "vpaddd"},
		} {
			sym := "main.PortableKernelHot" + w.suf
			pIR := extractIRFuncBody(optIR, sym)
			assertZeroAllocAndZeroSpillIR(t, "amd64/"+sym, pIR)
			assertNoBridgeOrArchCallsIR(t, "amd64/"+sym, pIR)
			pAsm := extractAsmFunc(asm, sym)
			if !strings.Contains(pAsm, w.wantInst) || !strings.Contains(pAsm, w.wantReg) {
				t.Errorf("amd64/%s ASM missing %s/%s:\n%s", sym, w.wantInst, w.wantReg, pAsm)
			}
		}
	})
}
