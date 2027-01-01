package dag

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/cover"
	"github.com/xgo-dev/llgo/internal/pgo"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func writePGOCoverFile(t *testing.T, dir, rel, content string) string {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func makePGODemoSource() string {
	// hotKernel has ~115 inline cost (> DefaultMaxCost=80, <= DefaultHotMaxCost=320)
	// so it stays out-of-line without PGO and gets inlined when a PGO profile
	// marks main.runHot -> main.hotKernel hot.
	var sb strings.Builder
	sb.WriteString("package main\n\nfunc hotKernel(x int64) int64 {\n\ta := x + 1\n")
	for i := 1; i <= 55; i++ {
		if i%2 == 1 {
			sb.WriteString("\ta = (a + int64(")
			sb.WriteString(string(rune('1' + (i % 9))))
			sb.WriteString(")) ^ (x + 3)\n")
		} else {
			sb.WriteString("\ta = (a ^ int64(")
			sb.WriteString(string(rune('1' + (i % 9))))
			sb.WriteString(")) + (x ^ 7)\n")
		}
	}
	sb.WriteString("\treturn a\n}\n\n")
	sb.WriteString("//go:noinline\nfunc runHot(x int64) int64 {\n\ta := hotKernel(x)\n\treturn a + x*3\n}\n\n")
	sb.WriteString("//go:noinline\nfunc runCold(x int64) int64 {\n\ta := hotKernel(x)\n\treturn a - x*5\n}\n\n")
	sb.WriteString("func main() {\n\tprintln(runHot(7) + runCold(3))\n}\n")
	return sb.String()
}

func newNativePGOCoverDriver(t *testing.T, needClang bool) (*Driver, *target.Spec, *toolchain.GoToolchain, *llvm.Backend) {
	t.Helper()
	return sharedPkgDriver(t, needClang)
}

func extractLLVMFuncBody(ir, funcName string) string {
	marker := `@"` + funcName + `"`
	idx := strings.Index(ir, "define ")
	for idx >= 0 {
		lineEnd := strings.IndexByte(ir[idx:], '\n')
		if lineEnd < 0 {
			break
		}
		header := ir[idx : idx+lineEnd]
		if strings.Contains(header, marker) {
			end := strings.Index(ir[idx:], "\n}\n")
			if end < 0 {
				return ir[idx:]
			}
			return ir[idx : idx+end+3]
		}
		next := strings.Index(ir[idx+lineEnd:], "define ")
		if next < 0 {
			break
		}
		idx = idx + lineEnd + next
	}
	return ""
}

func TestPGOInliningAutoAndCacheInvalidation(t *testing.T) {
	t.Parallel()
	drv, spec, _, be := newNativePGOCoverDriver(t, false)

	modDir := t.TempDir()
	writePGOCoverFile(t, modDir, "go.mod", "module example.com/pgodemo\n\ngo 1.24\n")
	writePGOCoverFile(t, modDir, "main.go", makePGODemoSource())

	hotProfBytes, err := pgo.EncodeSynthetic(pgo.SyntheticSpec{
		Gzip: true,
		Samples: []pgo.SyntheticSample{
			{
				Frames: []pgo.SyntheticFrame{
					{FuncName: "main.hotKernel"},
					{FuncName: "main.runHot"},
					{FuncName: "main.main"},
				},
				Value: 990,
			},
			{
				Frames: []pgo.SyntheticFrame{
					{FuncName: "main.hotKernel"},
					{FuncName: "main.runCold"},
					{FuncName: "main.main"},
				},
				Value: 1,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	coldProfBytes, err := pgo.EncodeSynthetic(pgo.SyntheticSpec{
		Gzip: true,
		Samples: []pgo.SyntheticSample{
			{
				Frames: []pgo.SyntheticFrame{
					{FuncName: "main.main"},
				},
				Value: 1000,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	explicitProf := filepath.Join(modDir, "hot.pprof")
	if err := os.WriteFile(explicitProf, hotProfBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	corruptProf := filepath.Join(modDir, "corrupt.pprof")
	if err := os.WriteFile(corruptProf, []byte("not-a-pprof"), 0o644); err != nil {
		t.Fatal(err)
	}

	onlyMain := map[string]bool{"main": true}
	// 1. Without PGO (-pgo=off): main.hotKernel stays out-of-line in both runHot and runCold.
	artOff, _, err := drv.InspectSelectedPackages(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO0,
		PGOProfile: "off",
	}, false, onlyMain, ".")
	if err != nil {
		t.Fatalf("InspectPackages(off): %v", err)
	}
	runHotOff := extractLLVMFuncBody(artOff["main"].IR, "main.runHot")
	if !strings.Contains(runHotOff, `@"main.hotKernel"`) {
		t.Fatalf("without PGO expected main.runHot to call main.hotKernel:\n%s", runHotOff)
	}

	// 2. Explicit -pgo=hot.pprof: main.hotKernel IS inlined into main.runHot,
	//    while main.runCold (0.1% edge) keeps its call out-of-line.
	artExplicit, _, err := drv.InspectSelectedPackages(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO0,
		PGOProfile: "hot.pprof",
	}, false, onlyMain, ".")
	if err != nil {
		t.Fatalf("InspectPackages(hot.pprof): %v", err)
	}
	runHotPGO := extractLLVMFuncBody(artExplicit["main"].IR, "main.runHot")
	if strings.Contains(runHotPGO, `@"main.hotKernel"`) {
		t.Fatalf("with explicit -pgo expected main.hotKernel inlined into main.runHot:\n%s", runHotPGO)
	}
	runColdPGO := extractLLVMFuncBody(artExplicit["main"].IR, "main.runCold")
	if !strings.Contains(runColdPGO, `@"main.hotKernel"`) {
		t.Fatalf("with explicit -pgo expected cold main.runCold to keep call to main.hotKernel:\n%s", runColdPGO)
	}

	// 3. -pgo=auto with NO default.pgo succeeds without error and does not inline.
	artAutoMiss, _, err := drv.InspectSelectedPackages(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO0,
		PGOProfile: "auto",
	}, false, onlyMain, ".")
	if err != nil {
		t.Fatalf("InspectPackages(auto without default.pgo): %v", err)
	}
	if !strings.Contains(extractLLVMFuncBody(artAutoMiss["main"].IR, "main.runHot"), `@"main.hotKernel"`) {
		t.Fatal("-pgo=auto without default.pgo should not inline main.hotKernel")
	}

	// 4. Write default.pgo in main package dir -> -pgo=auto discovers and inlines!
	defPGO := filepath.Join(modDir, pgo.DefaultProfileFile)
	if err := os.WriteFile(defPGO, hotProfBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	artAutoHit, _, err := drv.InspectSelectedPackages(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO0,
		PGOProfile: "auto",
	}, false, onlyMain, ".")
	if err != nil {
		t.Fatalf("InspectPackages(auto with default.pgo): %v", err)
	}
	if strings.Contains(extractLLVMFuncBody(artAutoHit["main"].IR, "main.runHot"), `@"main.hotKernel"`) {
		t.Fatalf("-pgo=auto with default.pgo failed to inline main.hotKernel:\n%s", extractLLVMFuncBody(artAutoHit["main"].IR, "main.runHot"))
	}

	// 5. Missing and corrupt explicit profiles return clear errors.
	if _, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		PGOProfile: "does_not_exist.pprof",
	}, false, "."); err == nil || !strings.Contains(err.Error(), "-pgo") {
		t.Fatalf("expected error for missing profile, got %v", err)
	}
	if _, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		PGOProfile: "corrupt.pprof",
	}, false, "."); err == nil || !strings.Contains(err.Error(), "-pgo") {
		t.Fatalf("expected error for corrupt profile, got %v", err)
	}

	// 6. Codegen cache key digest distinguishes PGO profile content.
	var dZero, dHot, dCold [32]byte
	dHot[0] = 1
	dCold[0] = 2
	base0 := computeCodegenConfigDigestWithPGO(spec, build.Config{PGOProfile: "off"}, "precise", coro.ModeStackless, dZero, false)
	baseHot := computeCodegenConfigDigestWithPGO(spec, build.Config{PGOProfile: "auto"}, "precise", coro.ModeStackless, dHot, false)
	baseCold := computeCodegenConfigDigestWithPGO(spec, build.Config{PGOProfile: "auto"}, "precise", coro.ModeStackless, dCold, false)
	if base0 == baseHot || baseHot == baseCold {
		t.Fatal("computeCodegenConfigDigestWithPGO failed to distinguish PGO content digests")
	}

	// 7. End-to-end binary build cache invalidation when default.pgo changes.
	if runtime.GOOS == "windows" || be.ClangPath() == "" {
		return
	}
	outBin := filepath.Join(t.TempDir(), "pgodemo")
	buildCfg := build.Config{
		Dir:        modDir,
		CacheDir:   filepath.Join(t.TempDir(), "cache"),
		OutputPath: outBin,
		Target:     spec,
		OptLevel:   build.OptO1,
		PGOProfile: "auto",
	}
	_, m1, err := drv.BuildWithMetrics(context.Background(), buildCfg, ".")
	if err != nil {
		t.Fatalf("Build 1 (default.pgo hot): %v", err)
	}
	out1, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("exec pgodemo: %v\n%s", err, out1)
	}

	// Repeat build with unchanged default.pgo hits L3/L4 cache.
	_, m2, err := drv.BuildWithMetrics(context.Background(), buildCfg, ".")
	if err != nil {
		t.Fatalf("Build 2 (warm cache): %v", err)
	}
	if m2.CGUsRebuilt != 0 || m2.Relinked {
		t.Fatalf("expected full cache hit on unchanged default.pgo, got rebuilt=%d relinked=%v (m1=%+v m2=%+v)",
			m2.CGUsRebuilt, m2.Relinked, m1, m2)
	}

	// Modify default.pgo content -> MUST invalidate L3 cache and rebuild!
	if err := os.WriteFile(defPGO, coldProfBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	_, m3, err := drv.BuildWithMetrics(context.Background(), buildCfg, ".")
	if err != nil {
		t.Fatalf("Build 3 (updated default.pgo): %v", err)
	}
	if m3.CGUsRebuilt == 0 {
		t.Fatalf("updating default.pgo failed to invalidate cached CGUs: m3=%+v", m3)
	}
	out3, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("exec updated pgodemo: %v\n%s", err, out3)
	}
	if string(out1) != string(out3) {
		t.Fatalf("PGO changed program output: hot=%q cold=%q", out1, out3)
	}
}

func TestCoverTestModesPkgProfileAndDefaultTimeout(t *testing.T) {
	t.Parallel()
	drv, spec, goTC, _ := newNativePGOCoverDriver(t, true)

	modDir := t.TempDir()
	writePGOCoverFile(t, modDir, "go.mod", "module example.com/covdemo\n\ngo 1.24\n")
	writePGOCoverFile(t, modDir, "calc/calc.go", `package calc

func Add(a, b int) int {
	return a + b
}

func Sub(a, b int) int {
	return a - b
}

func Classify(x int) string {
	if x < 0 {
		return "neg"
	} else if x == 0 {
		return "zero"
	} else {
		return "pos"
	}
}

func CountLoop(n int) int {
	total := 0
	for i := 0; i < n; i++ {
		total += i
	}
	return total
}
`)
	writePGOCoverFile(t, modDir, "calc/calc_test.go", `package calc

import "testing"

func TestCalcPartial(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatal("Add failed")
	}
	if Classify(-1) != "neg" || Classify(0) != "zero" {
		t.Fatal("Classify failed")
	}
	if CountLoop(3) != 3 {
		t.Fatal("CountLoop failed")
	}
	if mode := testing.CoverMode(); mode != "" {
		if cov := testing.Coverage(); cov <= 0 || cov >= 1 {
			t.Fatalf("unexpected live testing.Coverage() = %v (mode=%s)", cov, mode)
		}
	}
}
`)
	writePGOCoverFile(t, modDir, "util/util.go", `package util

func Double(x int) int {
	return x * 2
}

func Unused(x int) int {
	return x * 3
}
`)
	writePGOCoverFile(t, modDir, "util/util_test.go", `package util

import "testing"

func TestDouble(t *testing.T) {
	if Double(4) != 8 {
		t.Fatal("Double failed")
	}
}
`)
	writePGOCoverFile(t, modDir, "extonly/ext.go", `package extonly

func Inc(x int) int {
	return x + 1
}

func Dec(x int) int {
	return x - 1
}
`)
	writePGOCoverFile(t, modDir, "extonly/ext_test.go", `package extonly_test

import (
	"testing"

	"example.com/covdemo/extonly"
)

func TestIncExternal(t *testing.T) {
	if extonly.Inc(9) != 10 {
		t.Fatal("Inc failed")
	}
}
`)
	writePGOCoverFile(t, modDir, "deadline/deadline_test.go", `package deadline

import (
	"testing"
	"time"
)

func TestDeadlineDefault(t *testing.T) {
	dl, ok := t.Deadline()
	if !ok {
		t.Fatal("test binary has no deadline")
	}
	rem := time.Until(dl)
	if rem <= 5*time.Minute || rem > 11*time.Minute {
		t.Fatalf("unexpected default deadline remaining %v", rem)
	}
}

func TestDeadlineZero(t *testing.T) {
	if dl, ok := t.Deadline(); ok {
		t.Fatalf("expected no deadline with -timeout=0, got %v", dl)
	}
}
`)

	runGoToolCoverFunc := func(t *testing.T, profPath string) string {
		t.Helper()
		goBin := filepath.Join(goTC.GOROOT, "bin", "go")
		cmd := exec.Command(goBin, "tool", "cover", "-func="+profPath)
		cmd.Dir = modDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			raw, _ := os.ReadFile(profPath)
			t.Fatalf("go tool cover -func=%s failed: %v\noutput:\n%s\nprofile:\n%s", profPath, err, out, raw)
		}
		return string(out)
	}

	t.Run("modes", func(t *testing.T) {
		t.Run("set_mode_and_go_tool_cover", func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			profPath := filepath.Join(modDir, "cov_set.out")
			res, err := drv.Test(context.Background(), build.Config{
				Dir:       modDir,
				Target:    spec,
				Toolchain: &toolchain.Set{Go: goTC},
				Cover:     true,
				Test: build.TestOptions{
					CoverProfile: profPath,
					Stdout:       &stdout,
					Stderr:       &stderr,
				},
			}, "./calc")
			if err != nil || len(res) != 1 || !res[0].Passed {
				t.Fatalf("Test(-cover) failed: res=%+v err=%v\nstdout:\n%s\nstderr:\n%s", res, err, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String(), "coverage: ") || !strings.Contains(stdout.String(), "% of statements") {
				t.Fatalf("expected coverage summary in stdout, got:\n%s", stdout.String())
			}
			prof, err := cover.ParseProfileFile(profPath)
			if err != nil {
				t.Fatalf("ParseProfileFile: %v", err)
			}
			if prof.Mode != cover.ModeSet {
				t.Fatalf("profile mode = %q, want set", prof.Mode)
			}
			for _, b := range prof.Blocks {
				if b.Count > 1 {
					t.Fatalf("set mode block has count %d > 1: %+v", b.Count, b)
				}
			}
			funcOut := runGoToolCoverFunc(t, profPath)
			if !strings.Contains(funcOut, "Add") || !strings.Contains(funcOut, "100.0%") ||
				!strings.Contains(funcOut, "Sub") || !strings.Contains(funcOut, "0.0%") {
				t.Fatalf("unexpected go tool cover -func output:\n%s", funcOut)
			}
		})

		t.Run("count_mode_exact_loop_counts", func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			profPath := filepath.Join(modDir, "cov_count.out")
			res, err := drv.Test(context.Background(), build.Config{
				Dir:       modDir,
				Target:    spec,
				Toolchain: &toolchain.Set{Go: goTC},
				Cover:     true,
				CoverMode: "count",
				Test: build.TestOptions{
					CoverProfile: profPath,
					Stdout:       &stdout,
					Stderr:       &stderr,
				},
			}, "./calc")
			if err != nil || len(res) != 1 || !res[0].Passed {
				t.Fatalf("Test(-covermode=count) failed: res=%+v err=%v\nstdout:\n%s\nstderr:\n%s", res, err, stdout.String(), stderr.String())
			}
			prof, err := cover.ParseProfileFile(profPath)
			if err != nil {
				t.Fatalf("ParseProfileFile: %v", err)
			}
			if prof.Mode != cover.ModeCount {
				t.Fatalf("profile mode = %q, want count", prof.Mode)
			}
			foundCount3 := false
			for _, b := range prof.Blocks {
				if b.Count == 3 {
					foundCount3 = true
					break
				}
			}
			if !foundCount3 {
				raw, _ := os.ReadFile(profPath)
				t.Fatalf("expected CountLoop body block count == 3 in count mode:\n%s", raw)
			}
			_ = runGoToolCoverFunc(t, profPath)
		})

		t.Run("atomic_mode_and_coverpkg_merged", func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			profPath := filepath.Join(modDir, "cov_atomic.out")
			res, err := drv.Test(context.Background(), build.Config{
				Dir:       modDir,
				Target:    spec,
				Toolchain: &toolchain.Set{Go: goTC},
				Cover:     true,
				CoverMode: "atomic",
				CoverPkg:  []string{"./calc", "./util"},
				Test: build.TestOptions{
					CoverProfile: profPath,
					Stdout:       &stdout,
					Stderr:       &stderr,
				},
			}, "./calc", "./util")
			if err != nil || len(res) != 2 || !res[0].Passed || !res[1].Passed {
				t.Fatalf("Test(-covermode=atomic -coverpkg) failed: res=%+v err=%v\nstdout:\n%s\nstderr:\n%s", res, err, stdout.String(), stderr.String())
			}
			prof, err := cover.ParseProfileFile(profPath)
			if err != nil {
				t.Fatalf("ParseProfileFile: %v", err)
			}
			if prof.Mode != cover.ModeAtomic {
				t.Fatalf("profile mode = %q, want atomic", prof.Mode)
			}
			funcOut := runGoToolCoverFunc(t, profPath)
			for _, want := range []string{"calc.go:", "Add", "Sub", "util.go:", "Double", "Unused"} {
				if !strings.Contains(funcOut, want) {
					t.Fatalf("merged go tool cover -func output missing %q:\n%s", want, funcOut)
				}
			}
		})

		t.Run("coverpkg_dotdotdot_and_external_only_test", func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			profPath := filepath.Join(modDir, "cov_all.out")
			res, err := drv.Test(context.Background(), build.Config{
				Dir:       modDir,
				Target:    spec,
				Toolchain: &toolchain.Set{Go: goTC},
				Cover:     true,
				CoverMode: "set",
				CoverPkg:  []string{"./..."},
				Test: build.TestOptions{
					CoverProfile: profPath,
					Stdout:       &stdout,
					Stderr:       &stderr,
				},
			}, "./extonly")
			if err != nil || len(res) != 1 || !res[0].Passed {
				t.Fatalf("Test(-coverpkg=./... ./extonly) failed: res=%+v err=%v\nstdout:\n%s\nstderr:\n%s", res, err, stdout.String(), stderr.String())
			}
			funcOut := runGoToolCoverFunc(t, profPath)
			for _, want := range []string{"ext.go:", "Inc", "Dec", "calc.go:", "util.go:"} {
				if !strings.Contains(funcOut, want) {
					t.Fatalf("-coverpkg=./... go tool cover -func output missing %q:\n%s", want, funcOut)
				}
			}
		})
	})

	t.Run("default_timeout_10m_vs_zero", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		res, err := drv.Test(context.Background(), build.Config{
			Dir:       modDir,
			Target:    spec,
			Toolchain: &toolchain.Set{Go: goTC},
			Test: build.TestOptions{
				Run:    "^TestDeadlineDefault$",
				Stdout: &stdout,
				Stderr: &stderr,
			},
		}, "./deadline")
		if err != nil || len(res) != 1 || !res[0].Passed {
			t.Fatalf("default 10m0s deadline test failed: res=%+v err=%v\nstdout:\n%s\nstderr:\n%s", res, err, stdout.String(), stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		resZero, err := drv.Test(context.Background(), build.Config{
			Dir:       modDir,
			Target:    spec,
			Toolchain: &toolchain.Set{Go: goTC},
			Test: build.TestOptions{
				Run:     "^TestDeadlineZero$",
				Timeout: "0",
				Stdout:  &stdout,
				Stderr:  &stderr,
			},
		}, "./deadline")
		if err != nil || len(resZero) != 1 || !resZero[0].Passed {
			t.Fatalf("-timeout=0 test failed: res=%+v err=%v\nstdout:\n%s\nstderr:\n%s", resZero, err, stdout.String(), stderr.String())
		}
	})
}

func TestCoverBuildExecutableAndCacheIsolation(t *testing.T) {
	t.Parallel()
	drv, spec, goTC, _ := newNativePGOCoverDriver(t, true)

	modDir := t.TempDir()
	writePGOCoverFile(t, modDir, "go.mod", "module example.com/covbuild\n\ngo 1.24\n")
	writePGOCoverFile(t, modDir, "main.go", `package main

func sum(n int) int {
	s := 0
	for i := 1; i <= n; i++ {
		s += i
	}
	return s
}

func main() {
	println("sum=", sum(10))
}
`)

	coverCacheDir := filepath.Join(t.TempDir(), "cache")
	runCase := func(t *testing.T, name string, cover bool, mode string) {
		t.Helper()
		binPath := filepath.Join(t.TempDir(), name)
		cfg := build.Config{
			Dir:        modDir,
			CacheDir:   coverCacheDir,
			OutputPath: binPath,
			Target:     spec,
			Toolchain:  &toolchain.Set{Go: goTC},
			Cover:      cover,
			CoverMode:  mode,
		}
		_, m1, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
		if err != nil {
			t.Fatalf("Build(%s): %v", name, err)
		}
		out, err := exec.Command(binPath).CombinedOutput()
		if err != nil {
			t.Fatalf("exec %s: %v\n%s", name, err, out)
		}
		if !strings.Contains(string(out), "sum= 55") {
			t.Fatalf("%s output = %q, want sum= 55", name, out)
		}
		if cover && m1.CGUsRebuilt == 0 {
			t.Fatalf("%s unexpectedly reused plain non-cover cache", name)
		}
		// Second build with identical cover config must hit cache cleanly.
		_, m2, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
		if err != nil {
			t.Fatalf("warm Build(%s): %v", name, err)
		}
		if m2.CGUsRebuilt != 0 || m2.Relinked {
			t.Fatalf("warm Build(%s) missed cache: rebuilt=%d relinked=%v", name, m2.CGUsRebuilt, m2.Relinked)
		}
	}
	// Populate plain non-cover cache first, then verify all 3 cover modes in parallel.
	t.Run("plain", func(t *testing.T) {
		runCase(t, "plain", false, "")
	})
	t.Run("cover_modes", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mode string
		}{
			{"cover_set", "set"},
			{"cover_count", "count"},
			{"cover_atomic", "atomic"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				runCase(t, tc.name, true, tc.mode)
			})
		}
	})
}
