package llvmfmv_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
)

var (
	fmvE2ESharedCacheDir string
	fmvGoExpSIMDOnce     sync.Once
	fmvGoExpSIMDOK       bool
	fmvGoExpSIMDErr      string
	fmvSharedDrvOnce     sync.Once
	fmvSharedDrvInst     *dag.Driver
	fmvSharedDrvBE       *llvm.Backend
	fmvSharedDrvErr      error
)

func TestMain(m *testing.M) {
	var tempCacheDir string
	if envCache := strings.TrimSpace(os.Getenv("LLGO_CACHE")); envCache != "" {
		if absCache, err := filepath.Abs(envCache); err == nil {
			fmvE2ESharedCacheDir = absCache
		} else {
			fmvE2ESharedCacheDir = envCache
		}
		_ = os.MkdirAll(fmvE2ESharedCacheDir, 0o700)
	} else if dir, err := os.MkdirTemp("", "llgo-fmv-e2e-cache-*"); err == nil {
		tempCacheDir = dir
		fmvE2ESharedCacheDir = dir
	}
	probeGoExperimentSIMD()
	if fmvGoExpSIMDOK && os.Getenv("GOEXPERIMENT") == "" {
		_ = os.Setenv("GOEXPERIMENT", "simd")
	}
	code := m.Run()
	if fmvSharedDrvInst != nil {
		_ = fmvSharedDrvInst.Close()
	} else if fmvSharedDrvBE != nil {
		_ = fmvSharedDrvBE.Close()
	}
	if tempCacheDir != "" {
		_ = os.RemoveAll(tempCacheDir)
	}
	os.Exit(code)
}

func sharedFMVDriver(t *testing.T) (*dag.Driver, *llvm.Backend) {
	t.Helper()
	fmvSharedDrvOnce.Do(func() {
		be, err := llvm.New(llvm.Config{})
		if err != nil {
			fmvSharedDrvErr = err
			return
		}
		if be.ClangPath() == "" {
			_ = be.Close()
			return
		}
		drv, err := dag.NewDriver(dag.DriverConfig{
			Backend:   be,
			CacheDir:  fmvE2ESharedCacheDir,
			ClangPath: be.ClangPath(),
		})
		if err != nil {
			_ = be.Close()
			fmvSharedDrvErr = err
			return
		}
		fmvSharedDrvBE = be
		fmvSharedDrvInst = drv
	})
	if fmvSharedDrvErr != nil {
		t.Fatalf("sharedFMVDriver: %v", fmvSharedDrvErr)
	}
	if fmvSharedDrvInst == nil {
		t.Skip("clang not found on PATH")
	}
	return fmvSharedDrvInst, fmvSharedDrvBE
}

func probeGoExperimentSIMD() {
	fmvGoExpSIMDOnce.Do(func() {
		cmd := exec.Command("go", "list", "simd/archsimd")
		cmd.Env = append(os.Environ(), "GOEXPERIMENT=simd")
		out, err := cmd.CombinedOutput()
		if err != nil {
			fmvGoExpSIMDErr = fmt.Sprintf("host Go toolchain lacks GOEXPERIMENT=simd (%v): %s", err, out)
			return
		}
		fmvGoExpSIMDOK = true
	})
}

func sharedFMVE2ECache(t *testing.T) string {
	t.Helper()
	if fmvE2ESharedCacheDir != "" {
		return fmvE2ESharedCacheDir
	}
	return filepath.Join(t.TempDir(), "cache")
}

func execE2ECmd(dir string, env []string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("run %s %v failed: %v\nstdout:\n%s\nstderr:\n%s", name, args, err, stdout.String(), stderr.String())
	}
	return stdout.String(), nil
}

func writeE2EFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func requireHostClangE2E(t *testing.T) *llvm.Backend {
	t.Helper()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	if be.ClangPath() == "" {
		_ = be.Close()
		t.Skip("clang not found on PATH")
	}
	t.Cleanup(func() { _ = be.Close() })
	return be
}

func requireGoExperimentSIMD(t *testing.T) {
	t.Helper()
	probeGoExperimentSIMD()
	if !fmvGoExpSIMDOK {
		t.Skip(fmvGoExpSIMDErr)
	}
}

func runE2ECmd(t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	out, err := execE2ECmd(dir, env, name, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func extractAsmFunc(asm, sym string) string {
	asm = strings.ReplaceAll(asm, "\r\n", "\n")
	for _, label := range []string{sym + ":", "_" + sym + ":"} {
		idx := strings.Index(asm, "\n"+label)
		start := -1
		if idx >= 0 {
			start = idx + 1
		} else if strings.HasPrefix(asm, label) {
			start = 0
		}
		if start < 0 {
			continue
		}
		rest := asm[start:]
		if end := strings.Index(rest, "\n.Lfunc_end"); end > 0 {
			return rest[:end]
		}
		if end := strings.Index(rest, "\n\t.cfi_endproc"); end > 0 {
			return rest[:end]
		}
		return rest
	}
	return ""
}

func clangCompileIR(t *testing.T, clangPath, triple, ir string, emitAsm bool) string {
	t.Helper()
	tmp := t.TempDir()
	inPath := filepath.Join(tmp, "mod.ll")
	if err := os.WriteFile(inPath, []byte(ir), 0o644); err != nil {
		t.Fatalf("write ir: %v", err)
	}
	args := []string{"-x", "ir", "-O2", "--target=" + triple}
	outPath := filepath.Join(tmp, "mod.o")
	if emitAsm {
		outPath = filepath.Join(tmp, "mod.s")
		args = append(args, "-S")
	} else {
		args = append(args, "-c")
	}
	args = append(args, inPath, "-o", outPath)
	cmd := exec.Command(clangPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clang %v failed: %v\n%s", args, err, out)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read clang output: %v", err)
	}
	if emitAsm {
		return strings.ReplaceAll(string(raw), "\r\n", "\n")
	}
	return string(raw)
}

// TestE2E_ArchSIMDNativeExecution compiles and executes a comprehensive Go 1.27
// simd/archsimd workload with llgo (at both -O2 and -O0) and cross-checks every
// output line byte-for-byte against the host Go compiler's output.
func TestE2E_ArchSIMDNativeExecution(t *testing.T) {
	t.Parallel()
	if runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" {
		t.Skipf("simd/archsimd native test requires arm64 or amd64, got %s", runtime.GOARCH)
	}
	requireGoExperimentSIMD(t)
	drv, _ := sharedFMVDriver(t)

	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	modDir := t.TempDir()
	writeE2EFile(t, modDir, "go.mod", "module example.com/archsimde2e\n\ngo 1.27\n")
	writeE2EFile(t, modDir, "main.go", nativeArchSIMDMainSrc)
	writeE2EFile(t, modDir, "extra_arm64.go", nativeArchSIMDArm64ExtraSrc)
	writeE2EFile(t, modDir, "extra_amd64.go", nativeArchSIMDAmd64ExtraSrc)

	goEnv := append(os.Environ(), "GOEXPERIMENT=simd")

	var refOut string
	var refErr error
	var refWG sync.WaitGroup
	refWG.Add(1)
	go func() {
		defer refWG.Done()
		refOut, refErr = execE2ECmd(modDir, goEnv, "go", "run", ".")
	}()

	cases := []struct {
		name string
		opt  build.OptLevel
	}{
		{"O2", build.OptO2},
		{"O0", build.OptO0},
	}
	gotOuts := make([]string, len(cases))
	gotErrs := make([]error, len(cases))
	outDir := t.TempDir()
	var buildWG sync.WaitGroup
	for i, tc := range cases {
		buildWG.Add(1)
		go func(idx int, opt build.OptLevel, name string) {
			defer buildWG.Done()
			binPath := filepath.Join(outDir, "archsimd_"+name)
			if runtime.GOOS == "windows" {
				binPath += ".exe"
			}
			res, err := drv.Build(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: binPath,
				Target:     spec,
				OptLevel:   opt,
			}, ".")
			if err != nil {
				gotErrs[idx] = fmt.Errorf("llgo Build(%s): %w", name, err)
				return
			}
			gotOuts[idx], gotErrs[idx] = execE2ECmd(modDir, nil, res.OutputPath)
		}(i, tc.opt, tc.name)
	}
	buildWG.Wait()
	refWG.Wait()

	if refErr != nil {
		t.Fatal(refErr)
	}
	if !strings.Contains(refOut, "ALL_COMMON_OK") {
		t.Fatalf("reference go run output missing sentinel:\n%s", refOut)
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if gotErrs[i] != nil {
				t.Fatal(gotErrs[i])
			}
			if gotOuts[i] != refOut {
				t.Fatalf("llgo(%s) output mismatch vs host Go:\n--- got ---\n%s\n--- want ---\n%s", tc.name, gotOuts[i], refOut)
			}
		})
	}
}

// TestE2E_ArchSIMDCrossTargetFMVAndASM compiles real Go 1.27 simd/archsimd FMV
// workloads across linux/amd64, windows/amd64, linux/arm64, and darwin/arm64,
// verifying pure-Go FMV IR emission, zero hoisting on baseline functions, COFF
// object compilation, and real hardware vector instructions in clang assembly.
func TestE2E_ArchSIMDCrossTargetFMVAndASM(t *testing.T) {
	t.Parallel()
	requireGoExperimentSIMD(t)
	drv, be := sharedFMVDriver(t)

	emitMainIR := func(t *testing.T, goos, goarch, src string) string {
		t.Helper()
		spec, err := target.Resolve(goos, goarch, "")
		if err != nil {
			t.Fatalf("target.Resolve(%s/%s): %v", goos, goarch, err)
		}
		modDir := t.TempDir()
		writeE2EFile(t, modDir, "go.mod", "module example.com/fmvxtarget\n\ngo 1.27\n")
		writeE2EFile(t, modDir, "main.go", src)
		artifacts, _, err := drv.InspectPackages(context.Background(), build.Config{
			Dir:      modDir,
			Target:   spec,
			OptLevel: build.OptO2,
		}, false, ".")
		if err != nil {
			t.Fatalf("InspectPackages(%s/%s): %v", goos, goarch, err)
		}
		art, ok := artifacts["main"]
		if !ok || art == nil || art.IR == "" {
			t.Fatalf("main package IR not found in InspectPackages(%s/%s)", goos, goarch)
		}
		return art.IR
	}

	t.Run("linux_amd64_fmv_and_asm", func(t *testing.T) {
		t.Parallel()
		mainIR := emitMainIR(t, "linux", "amd64", crossAmd64FMVSrc)
		for _, want := range []string{
			`"target-features"="+avx,+avx2"`,
			`"target-features"="+avx,+avx2,+avx512f,+avx512cd,+avx512bw,+avx512dq,+avx512vl"`,
			`"target-features"="+avx,+avx512f,+pclmul,+vpclmulqdq"`,
			`"target-features"="+avx,+avx2,+avx512f,+avx512cd,+avx512bw,+avx512dq,+avx512vl,+avx512vbmi2"`,
		} {
			if !strings.Contains(mainIR, want) {
				t.Errorf("linux/amd64 main IR missing %s", want)
			}
		}

		for _, sym := range []string{
			"main.Add256",
			"main.Add256.__llgo_fmv_guard_base",
			"main.TieredAdd",
			"main.TieredAdd.__llgo_fmv_guard_base",
			"main.Clmul512",
			"main.Clmul512.__llgo_fmv_guard_base",
			"main.CompressVBMI2",
			"main.CompressVBMI2.__llgo_fmv_guard_base",
		} {
			body := extractLLVMFunc(mainIR, sym)
			if body == "" {
				t.Fatalf("missing function %s in linux/amd64 IR", sym)
			}
			for _, wide := range []string{"<8 x i32>", "<16 x i32>", "<8 x i64>", "<16 x i16>", "llvm.x86.pclmulqdq", "vector.compress"} {
				if strings.Contains(body, wide) {
					t.Errorf("baseline function %s leaked %q:\n%s", sym, wide, body)
				}
			}
		}

		asm := clangCompileIR(t, be.ClangPath(), "x86_64-unknown-linux-gnu", mainIR, true)
		for _, c := range []struct {
			fn   string
			want string
		}{
			{"main.Add256.__llgo_fmv_guard_avx2", "vpaddd"},
			{"main.TieredAdd.__llgo_fmv_guard_avx2_avx512", "zmm"},
			{"main.TieredAdd.__llgo_fmv_guard_avx2", "ymm"},
			{"main.Clmul512.__llgo_fmv_guard_avx512vpclmulqdq", "vpclmulqdq"},
			{"main.CompressVBMI2.__llgo_fmv_guard_avx512vbmi2", "vpcompressw"},
		} {
			fnAsm := extractAsmFunc(asm, c.fn)
			if !strings.Contains(fnAsm, c.want) {
				t.Errorf("x86-64 asm for %s missing %q:\n%s", c.fn, c.want, fnAsm)
			}
		}
		for _, baseFn := range []string{"main.Add256", "main.Add256.__llgo_fmv_guard_base", "main.TieredAdd", "main.TieredAdd.__llgo_fmv_guard_base"} {
			fnAsm := extractAsmFunc(asm, baseFn)
			for _, bad := range []string{"ymm", "zmm", "vpaddd", "vpclmulqdq", "vpcompressw"} {
				if strings.Contains(fnAsm, bad) {
					t.Errorf("baseline x86-64 asm for %s hoisted %q:\n%s", baseFn, bad, fnAsm)
				}
			}
		}
	})

	t.Run("windows_amd64_coff_obj", func(t *testing.T) {
		t.Parallel()
		mainIR := emitMainIR(t, "windows", "amd64", crossAmd64FMVSrc)
		if !strings.Contains(mainIR, `target triple = "x86_64-pc-windows-msvc"`) {
			t.Errorf("expected windows-msvc triple in IR")
		}
		if !strings.Contains(mainIR, "main.TieredAdd.__llgo_fmv_guard_avx2_avx512") {
			t.Errorf("missing FMV clone in windows/amd64 IR")
		}
		obj := clangCompileIR(t, be.ClangPath(), "x86_64-pc-windows-msvc", mainIR, false)
		if len(obj) == 0 {
			t.Fatalf("empty COFF object for windows/amd64")
		}
	})

	t.Run("linux_arm64_pmull_fmv", func(t *testing.T) {
		t.Parallel()
		mainIR := emitMainIR(t, "linux", "arm64", crossArm64FMVSrc)
		baseIR := extractLLVMFunc(mainIR, "main.PmullKernel.__llgo_fmv_guard_base")
		fastIR := extractLLVMFunc(mainIR, "main.PmullKernel.__llgo_fmv_guard_pmull")
		if baseIR == "" || fastIR == "" {
			t.Fatalf("linux/arm64 missing PMULL FMV clones")
		}
		if strings.Contains(baseIR, "pmull64") {
			t.Errorf("linux/arm64 guard_base leaked pmull64:\n%s", baseIR)
		}
		if !strings.Contains(fastIR, `"llvm.aarch64.neon.pmull64"`) {
			t.Errorf("linux/arm64 guard_pmull missing inline pmull64:\n%s", fastIR)
		}
		asm := clangCompileIR(t, be.ClangPath(), "aarch64-unknown-linux-gnu", mainIR, true)
		if !strings.Contains(extractAsmFunc(asm, "main.PmullKernel.__llgo_fmv_guard_pmull"), "pmull") {
			t.Errorf("linux/arm64 guard_pmull asm missing pmull instruction")
		}
		if strings.Contains(extractAsmFunc(asm, "main.PmullKernel.__llgo_fmv_guard_base"), "pmull") {
			t.Errorf("linux/arm64 guard_base asm hoisted pmull instruction")
		}
	})

	t.Run("darwin_arm64_pmull_inline", func(t *testing.T) {
		t.Parallel()
		mainIR := emitMainIR(t, "darwin", "arm64", crossArm64FMVSrc)
		if strings.Contains(mainIR, "main.PmullKernel.__llgo_fmv_guard_") {
			t.Errorf("darwin/arm64 should fold baseline PMULL inline without FMV clones")
		}
		asm := clangCompileIR(t, be.ClangPath(), "arm64-apple-macosx14.0.0", mainIR, true)
		if !strings.Contains(extractAsmFunc(asm, "main.PmullKernel"), "pmull") {
			t.Errorf("darwin/arm64 PmullKernel asm missing inline pmull instruction")
		}
	})
}

// TestE2E_X86RuntimeCPUFeatureInitIR verifies that x86-64 builds wire runtime.init
// to internal/cpu.doinit (CPUID/XGETBV) + derived HasAVX512 calculation and
// that archsimd.X86.* predicates load runtime internal/cpu.X86 flags rather
// than folding to false.
func TestE2E_X86RuntimeCPUFeatureInitIR(t *testing.T) {
	t.Parallel()
	requireGoExperimentSIMD(t)
	drv, _ := sharedFMVDriver(t)

	modDir := t.TempDir()
	writeE2EFile(t, modDir, "go.mod", "module example.com/x86cpuinit\n\ngo 1.27\n")
	writeE2EFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"simd/archsimd"
)

func main() {
	runtime.GC()
	println(archsimd.X86.AVX(), archsimd.X86.AVX2(), archsimd.X86.AVX512())
}
`)

	for _, goos := range []string{"linux", "windows", "darwin"} {
		goos := goos
		t.Run(goos+"_amd64", func(t *testing.T) {
			t.Parallel()
			spec, err := target.Resolve(goos, "amd64", "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/amd64): %v", goos, err)
			}
			artifacts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir:      modDir,
				Target:   spec,
				OptLevel: build.OptO2,
			}, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s/amd64): %v", goos, err)
			}

			rtArt := artifacts["runtime"]
			if rtArt == nil || rtArt.IR == "" {
				t.Fatalf("%s/amd64 missing runtime IR", goos)
			}
			if !strings.Contains(rtArt.IR, `call void @"internal/cpu.doinit"(ptr swiftself nonnull dereferenceable(64)`) {
				t.Errorf("%s/amd64 runtime IR does not call internal/cpu.doinit()", goos)
			}
			if !strings.Contains(rtArt.IR, `define hidden void @"runtime.cpuInitDerivedX86"(ptr swiftself nonnull dereferenceable(64)`) {
				t.Errorf("%s/amd64 runtime IR missing runtime.cpuInitDerivedX86()", goos)
			}

			cpuArt := artifacts["internal/cpu"]
			if cpuArt == nil || cpuArt.IR == "" {
				t.Fatalf("%s/amd64 missing internal/cpu IR", goos)
			}
			if !strings.Contains(cpuArt.IR, `call { i32, i32, i32, i32 } @"internal/cpu.cpuid"(i32 1, i32 0, ptr swiftself nonnull dereferenceable(64)`) {
				t.Errorf("%s/amd64 internal/cpu IR missing cpuid(1, 0) call", goos)
			}
			if !strings.Contains(cpuArt.IR, `call { i32, i32 } @"internal/cpu.xgetbv"(ptr swiftself nonnull dereferenceable(64)`) {
				t.Errorf("%s/amd64 internal/cpu IR missing xgetbv() call", goos)
			}

			simdArt := artifacts["simd/archsimd"]
			if simdArt == nil || simdArt.IR == "" {
				t.Fatalf("%s/amd64 missing simd/archsimd IR", goos)
			}
			for _, pred := range []string{"AVX", "AVX2", "AVX512"} {
				fnIR := extractLLVMFunc(simdArt.IR, "(simd/archsimd.X86Features)."+pred)
				if !strings.Contains(fnIR, `@"internal/cpu.X86"`) {
					t.Errorf("%s/amd64 X86Features.%s does not read internal/cpu.X86:\n%s", goos, pred, fnIR)
				}
			}
		})
	}
}
