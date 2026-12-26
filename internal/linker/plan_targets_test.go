package linker

import (
	"path/filepath"
	"slices"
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
