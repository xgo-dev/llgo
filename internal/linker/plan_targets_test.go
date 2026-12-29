package linker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestPlanLinkEmbeddedBoardPresets(t *testing.T) {
	t.Parallel()
	targetsDir := filepath.Join("..", "..", "targets")

	for _, board := range []string{"cortex-m-qemu", "cortex-m-mps2"} {
		spec, err := target.ResolveWithTargetsDir("", "", board, targetsDir)
		if err != nil {
			t.Fatalf("Resolve(%s): %v", board, err)
		}
		for _, crt := range []CRTMode{CRTSystem, CRTNone} {
			plan, err := PlanLink(Config{
				Target:  spec,
				Tools:   &toolchain.NativeToolchain{Linker: "ld.lld"},
				Output:  filepath.Join(t.TempDir(), board+".elf"),
				CRTMode: crt,
				Inputs:  []Input{{Path: "main.o", Kind: InputObject}},
			})
			if err != nil {
				t.Fatalf("PlanLink(%s, %s): %v", board, crt, err)
			}
			if !slices.Contains(plan.Args, "-T") || !slices.Contains(plan.Args, "--gc-sections") {
				t.Fatalf("%s (%s) plan missing -T/--gc-sections: %v", board, crt, plan.Args)
			}
		}
	}

	espBoard, err := target.ResolveWithTargetsDir("", "", "esp32c3", targetsDir)
	if err != nil {
		t.Fatalf("Resolve(esp32c3): %v", err)
	}
	if espBoard.Libc != "newlib-esp32" || espBoard.EffectiveTriple() != "riscv32-esp-elf" {
		t.Fatalf("esp32c3 spec mismatch: triple=%q libc=%q", espBoard.EffectiveTriple(), espBoard.Libc)
	}
	for _, crt := range []CRTMode{CRTSystem, CRTNone} {
		plan, err := PlanLink(Config{
			Target:  espBoard,
			Tools:   &toolchain.NativeToolchain{Linker: "ld.lld"},
			Output:  filepath.Join(t.TempDir(), "esp32c3.elf"),
			CRTMode: crt,
			Inputs:  []Input{{Path: "main.o", Kind: InputObject}},
		})
		if err != nil {
			t.Fatalf("PlanLink(esp32c3, %s): %v", crt, err)
		}
		if !slices.Contains(plan.Args, "-T") || !slices.Contains(plan.Args, "-melf32lriscv") || !slices.Contains(plan.Args, "--gc-sections") {
			t.Fatalf("esp32c3 (%s) linker plan missing expected flags: %v", crt, plan.Args)
		}
	}
}

func TestPlanLinkEmscriptenAndMemory64(t *testing.T) {
	t.Parallel()
	targetsDir := filepath.Join("..", "..", "targets")

	cases := []struct {
		name        string
		board       string
		wantPtrSize int64
		wantWasm64  bool
	}{
		{"emscripten_j32", "emscripten", 4, false},
		{"emscripten_memory64_j64", "emscripten-memory64", 8, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec, err := target.ResolveWithTargetsDir("", "", tc.board, targetsDir)
			if err != nil {
				t.Fatalf("Resolve(%s): %v", tc.board, err)
			}
			if spec.PtrSize() != tc.wantPtrSize || spec.WordSize() != 8 {
				t.Fatalf("%s ptr/word = %d/%d, want %d/8", tc.name, spec.PtrSize(), spec.WordSize(), tc.wantPtrSize)
			}
			spec.WasmInitialMemory = 2 << 20
			spec.WasmMaxMemory = 16 << 20
			spec.WasmStackSize = 65536

			plan, err := PlanLink(Config{
				Target:  spec,
				Tools:   &toolchain.NativeToolchain{Linker: "wasm-ld"},
				Output:  filepath.Join(t.TempDir(), tc.name+".wasm"),
				CRTMode: CRTNone,
				Inputs:  []Input{{Path: "main.o", Kind: InputObject}},
			})
			if err != nil {
				t.Fatalf("PlanLink(%s): %v", tc.name, err)
			}
			if slices.Contains(plan.Args, "-mwasm64") != tc.wantWasm64 {
				t.Fatalf("%s -mwasm64 mismatch: args=%v", tc.name, plan.Args)
			}
			for _, wantArg := range []string{"--gc-sections", "--initial-memory=2097152", "--max-memory=16777216", "stack-size=65536"} {
				if !slices.Contains(plan.Args, wantArg) {
					t.Fatalf("%s linker plan missing %q: %v", tc.name, wantArg, plan.Args)
				}
			}
		})
	}
}

func TestPlanLinkSanitizerContracts(t *testing.T) {
	t.Parallel()
	validIn := []Input{{Path: "main.o", Kind: InputObject}}

	for _, tc := range []struct {
		name     string
		spec     *target.Spec
		race     bool
		asan     bool
		wantFlag string
	}{
		{"darwin_asan", &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, false, true, "-fsanitize=address"},
		{"darwin_race", &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, true, false, "-fsanitize=thread"},
		{"linux_asan", &target.Spec{GOOS: "linux", GOARCH: "amd64"}, false, true, "-fsanitize=address"},
		{"linux_race", &target.Spec{GOOS: "linux", GOARCH: "amd64"}, true, false, "-fsanitize=thread"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan, err := PlanLink(Config{
				Target: tc.spec,
				Tools:  &toolchain.NativeToolchain{Clang: "clang", SDKPath: "/fake/sdk"},
				Output: "app",
				Inputs: validIn,
				Race:   tc.race,
				ASan:   tc.asan,
			})
			if err != nil {
				t.Fatalf("PlanLink(%s): %v", tc.name, err)
			}
			if !slices.Contains(plan.Args, tc.wantFlag) {
				t.Fatalf("PlanLink(%s) args %v missing %s", tc.name, plan.Args, tc.wantFlag)
			}
		})
	}

	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"win_asan", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: validIn, ASan: true}},
		{"win_race", Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: validIn, Race: true}},
		{"wasm_asan", Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, Output: "a.wasm", Inputs: validIn, ASan: true}},
		{"carchive_race", Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Output: "liba.a", BuildMode: BuildModeCArchive, Inputs: validIn, Race: true}},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := PlanLink(tc.cfg); err == nil {
				t.Fatalf("PlanLink(%s) expected rejection error, got nil", tc.name)
			}
		})
	}
}

func TestPlanLinkLTOOptLevelForwarding(t *testing.T) {
	t.Parallel()
	bcIn := []Input{{Path: "main.bc", Kind: InputBitcode}}

	t.Run("linux_clang_full_Os", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:   &target.Spec{GOOS: "linux", GOARCH: "arm64"},
			Tools:    &toolchain.NativeToolchain{Clang: "clang", Linker: "ld.lld"},
			Output:   "app",
			Inputs:   bcIn,
			LTOMode:  LTOFull,
			OptLevel: "Os",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(plan.Args, "-flto=full") || !slices.Contains(plan.Args, "-Os") {
			t.Fatalf("expected -flto=full and -Os in %v", plan.Args)
		}
	})

	t.Run("linux_direct_lld_thin_O3", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:   &target.Spec{GOOS: "linux", GOARCH: "amd64"},
			Tools:    &toolchain.NativeToolchain{Linker: "ld.lld"},
			Output:   "app",
			CRTMode:  CRTNone,
			Inputs:   bcIn,
			LTOMode:  LTOThin,
			OptLevel: "O3",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(plan.Args, "--lto-O3") {
			t.Fatalf("expected --lto-O3 in %v", plan.Args)
		}
	})

	t.Run("wasm_lld_full_Oz", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:   &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
			Tools:    &toolchain.NativeToolchain{Linker: "wasm-ld"},
			Output:   "app.wasm",
			CRTMode:  CRTNone,
			Inputs:   bcIn,
			LTOMode:  LTOFull,
			OptLevel: "Oz",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(plan.Args, "--lto-O2") {
			t.Fatalf("expected --lto-O2 for Oz on wasm-ld in %v", plan.Args)
		}
	})

	t.Run("windows_lld_link_full_O1", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:   &target.Spec{GOOS: "windows", GOARCH: "amd64"},
			Tools:    &toolchain.NativeToolchain{Linker: "lld-link"},
			Output:   "app.exe",
			CRTMode:  CRTNone,
			Inputs:   bcIn,
			LTOMode:  LTOFull,
			OptLevel: "O1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(plan.DirectArgs, "/opt:lldlto=1") {
			t.Fatalf("expected /opt:lldlto=1 in %v", plan.DirectArgs)
		}
	})

	t.Run("lto_off_omits_opt_flag", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:   &target.Spec{GOOS: "linux", GOARCH: "amd64"},
			Tools:    &toolchain.NativeToolchain{Clang: "clang", Linker: "ld.lld"},
			Output:   "app",
			Inputs:   []Input{{Path: "main.o", Kind: InputObject}},
			LTOMode:  LTOOff,
			OptLevel: "Os",
		})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(plan.Args, "-Os") {
			t.Fatalf("did not expect -Os when LTOMode==LTOOff in %v", plan.Args)
		}
	})

	t.Run("darwin_direct_ld64_full_Os", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:   &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
			Tools:    &toolchain.NativeToolchain{SDKPath: "/fake/sdk"},
			Output:   "app",
			Inputs:   bcIn,
			LTOMode:  LTOFull,
			OptLevel: "Os",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !hasAdjacentArgs(plan.DirectArgs, "-mllvm", "-O2") {
			t.Fatalf("expected direct ld64 args to include -mllvm -O2, got %v", plan.DirectArgs)
		}
	})

	t.Run("darwin_direct_ld64_full_O0", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:   &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
			Tools:    &toolchain.NativeToolchain{SDKPath: "/fake/sdk"},
			Output:   "app",
			Inputs:   bcIn,
			LTOMode:  LTOFull,
			OptLevel: "O0",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !hasAdjacentArgs(plan.DirectArgs, "-mllvm", "-O0") {
			t.Fatalf("expected direct ld64 args to include -mllvm -O0, got %v", plan.DirectArgs)
		}
	})

	t.Run("darwin_clang_full_O0", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:   &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
			Tools:    &toolchain.NativeToolchain{Clang: "clang"},
			Output:   "app",
			Inputs:   bcIn,
			LTOMode:  LTOFull,
			OptLevel: "O0",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(plan.Args, "-Wl,-mllvm,-O0") {
			t.Fatalf("expected darwin clang LTO args to include -Wl,-mllvm,-O0, got %v", plan.Args)
		}
	})

	t.Run("darwin_direct_ld64_lld_thin_O3", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:   &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
			Tools:    &toolchain.NativeToolchain{SDKPath: "/fake/sdk", Linker: "ld64.lld"},
			Output:   "app",
			Inputs:   bcIn,
			LTOMode:  LTOThin,
			OptLevel: "O3",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(plan.DirectArgs, "--lto-O3") {
			t.Fatalf("expected direct ld64.lld args to include --lto-O3, got %v", plan.DirectArgs)
		}
	})
}

func hasAdjacentArgs(args []string, a, b string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == a && args[i+1] == b {
			return true
		}
	}
	return false
}

func TestDarwinDirectLD_LTOOptLevelEffect(t *testing.T) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("Darwin arm64 Apple ld LTO verification")
	}
	llvmAs, err := exec.LookPath("llvm-as")
	if err != nil {
		t.Skip("llvm-as not on PATH")
	}
	objdump, err := exec.LookPath("objdump")
	if err != nil {
		t.Skip("objdump not on PATH")
	}
	sdkOut, err := exec.Command("xcrun", "--show-sdk-path").Output()
	if err != nil {
		t.Skip("xcrun --show-sdk-path unavailable")
	}
	sdkPath := strings.TrimSpace(string(sdkOut))
	ltoLib := filepath.Join(filepath.Dir(filepath.Dir(llvmAs)), "lib", "libLTO.dylib")
	if _, err := os.Stat(ltoLib); err != nil {
		t.Skipf("matching libLTO.dylib not found at %s", ltoLib)
	}

	dir := t.TempDir()
	aLL := filepath.Join(dir, "a.ll")
	bLL := filepath.Join(dir, "b.ll")
	aBC := filepath.Join(dir, "a.bc")
	bBC := filepath.Join(dir, "b.bc")
	const header = "target datalayout = \"e-m:o-p270:32:32-p271:32:32-p272:64:64-i64:64-i128:128-n32:64-S128-Fn32\"\ntarget triple = \"arm64-apple-macosx14.0.0\"\n"
	if err := os.WriteFile(aLL, []byte(header+"define i32 @helper(i32 %x) {\n  %m = mul i32 %x, 3\n  %r = add i32 %m, 7\n  ret i32 %r\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bLL, []byte(header+"declare i32 @helper(i32)\ndefine i32 @main(i32 %argc, ptr %argv) {\n  %r = call i32 @helper(i32 %argc)\n  ret i32 %r\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{aLL, aBC}, {bLL, bBC}} {
		if out, err := exec.Command(llvmAs, pair[0], "-o", pair[1]).CombinedOutput(); err != nil {
			t.Fatalf("llvm-as %s: %v\n%s", pair[0], err, string(out))
		}
	}

	linkAndCheck := func(optLevel string) bool {
		outBin := filepath.Join(dir, "app_"+optLevel)
		cfg := Config{
			Target:     &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"},
			Tools:      &toolchain.NativeToolchain{SDKPath: sdkPath, Linker: "/usr/bin/ld"},
			Output:     outBin,
			Inputs:     []Input{{Path: aBC, Kind: InputBitcode}, {Path: bBC, Kind: InputBitcode}},
			LTOMode:    LTOFull,
			OptLevel:   optLevel,
			ExtraFlags: []string{"-lto_library", ltoLib},
		}
		plan, err := PlanLink(cfg)
		if err != nil {
			t.Fatalf("PlanLink(%s): %v", optLevel, err)
		}
		if _, err := LinkWithPlan(context.Background(), cfg, plan); err != nil {
			t.Fatalf("LinkWithPlan(%s): %v", optLevel, err)
		}
		dis, err := exec.Command(objdump, "-d", outBin).CombinedOutput()
		if err != nil {
			t.Fatalf("objdump(%s): %v\n%s", optLevel, err, string(dis))
		}
		_, afterMain, ok := strings.Cut(string(dis), "<_main>:")
		if !ok {
			t.Fatalf("missing <_main> in disassembly for %s", optLevel)
		}
		mainBody, _, _ := strings.Cut(afterMain, "\n\n")
		return strings.Contains(mainBody, "<_helper>")
	}

	if !linkAndCheck("O0") {
		t.Fatal("expected Apple ld LTO at O0 (-mllvm -O0) to preserve call to <_helper>")
	}
	if linkAndCheck("O2") {
		t.Fatal("expected Apple ld LTO at O2 (-mllvm -O2) to inline <_helper> into <_main>")
	}
}

func TestPlanLinkWasmDefaultStackSize(t *testing.T) {
	in := []Input{{Path: "main.o", Kind: InputObject}}
	tools := &toolchain.NativeToolchain{Linker: "wasm-ld"}

	t.Run("default_1mib", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
			Tools:  tools, Output: "app.wasm", Inputs: in,
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		assertContainsSeq(t, plan.Args, "-z", "stack-size=1048576")
	})

	t.Run("explicit_wasm_stack_preserved", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm", WasmStackSize: 131072},
			Tools:  tools, Output: "app.wasm", Inputs: in,
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		assertContainsSeq(t, plan.Args, "-z", "stack-size=131072")
		if slices.Contains(plan.Args, "stack-size=1048576") {
			t.Fatalf("unexpected default stack-size=1048576 in %v", plan.Args)
		}
	})

	t.Run("extra_flags_stack_size_preserved", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
			Tools:  tools, Output: "app.wasm", Inputs: in,
			ExtraFlags: []string{"-z", "stack-size=262144"},
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		if slices.Contains(plan.Args, "stack-size=1048576") {
			t.Fatalf("unexpected default stack-size=1048576 when ExtraFlags sets stack-size: %v", plan.Args)
		}
	})

	t.Run("small_initial_memory_skips_default", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm", WasmInitialMemory: 262144},
			Tools:  tools, Output: "app.wasm", Inputs: in,
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		if slices.Contains(plan.Args, "stack-size=1048576") {
			t.Fatalf("unexpected 1 MiB stack for 256 KiB initial memory: %v", plan.Args)
		}
	})

	t.Run("pthread_stack_size_skips_default", func(t *testing.T) {
		plan, err := PlanLink(Config{
			Target:           &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
			PthreadStackSize: 131072,
			Tools:            tools, Output: "app.wasm", Inputs: in,
		})
		if err != nil {
			t.Fatalf("PlanLink: %v", err)
		}
		assertContainsSeq(t, plan.Args, "-z", "stack-size=131072")
		if slices.Contains(plan.Args, "stack-size=1048576") {
			t.Fatalf("unexpected default stack-size when PthreadStackSize is set: %v", plan.Args)
		}
	})
}
