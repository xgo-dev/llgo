package dag

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestSanitizerCFlagsAndNativeClangArgs(t *testing.T) {
	base, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	base.CFlags = []string{"-DEXISTING=1"}

	// No sanitizer flags -> returns original pointer unchanged.
	if got := applySanitizerCFlags(base, build.Config{}); got != base {
		t.Fatal("applySanitizerCFlags without flags must return original spec")
	}
	if got := applySanitizerCFlags(nil, build.Config{ASan: true}); got != nil {
		t.Fatal("applySanitizerCFlags(nil) must return nil")
	}

	// Combining -asan and -race is mutually exclusive and must be rejected.
	if err := validateBuildConfig(build.Config{ASan: true, Race: true}); err == nil || !strings.Contains(err.Error(), "-asan and -race") {
		t.Fatalf("validateBuildConfig(ASan+Race) = %v, want mutual-exclusion error", err)
	}
	if err := validateBuildConfig(build.Config{ASan: true}); err != nil {
		t.Fatalf("validateBuildConfig(ASan) unexpected error: %v", err)
	}
	if err := validateBuildConfig(build.Config{Race: true}); err != nil {
		t.Fatalf("validateBuildConfig(Race) unexpected error: %v", err)
	}

	natTC := &toolchain.NativeToolchain{SDKPath: "/fake/sdk"}
	cm := &cgoPkgMeta{pkgDir: "/tmp/p", cppFlags: []string{"-I."}, cFlags: []string{"-O1"}, companionC: []byte("int x;")}
	kBase := computeCgoPreambleCacheKey("clang", base, natTC, "example.com/p", cm, false)

	for _, tc := range []struct {
		name      string
		cfg       build.Config
		wantFlag  string
		otherFlag string
	}{
		{"asan", build.Config{ASan: true}, "-fsanitize=address", "-fsanitize=thread"},
		{"race", build.Config{Race: true}, "-fsanitize=thread", "-fsanitize=address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sanSpec := applySanitizerCFlags(base, tc.cfg)
			if sanSpec == base || len(base.CFlags) != 1 {
				t.Fatalf("base.CFlags mutated: %v", base.CFlags)
			}
			for _, want := range []string{"-DEXISTING=1", tc.wantFlag} {
				if !slices.Contains(sanSpec.CFlags, want) {
					t.Fatalf("sanSpec.CFlags %v missing %s", sanSpec.CFlags, want)
				}
			}
			if slices.Contains(sanSpec.CFlags, tc.otherFlag) {
				t.Fatalf("sanSpec.CFlags %v unexpectedly contains %s", sanSpec.CFlags, tc.otherFlag)
			}

			// Native .c unit gets sanitizer flag, -g, -isysroot.
			cArgs := buildNativeUnitClangArgs(sanSpec, natTC, "foo.c", "foo.o", []string{"-I", "inc"}, true)
			for _, want := range []string{"-g", "-funwind-tables", "--target=" + base.Triple, "-DEXISTING=1", tc.wantFlag, "-isysroot", "/fake/sdk", "foo.c"} {
				if !slices.Contains(cArgs, want) {
					t.Fatalf("native .c args %v missing %s", cArgs, want)
				}
			}

			// Assembly .S unit strips -fsanitize=* flags while preserving non-sanitizer CFlags.
			asmArgs := buildNativeUnitClangArgs(sanSpec, natTC, "vec.S", "vec.o", nil, false)
			if slices.Contains(asmArgs, tc.wantFlag) {
				t.Fatalf("assembly .S args must strip -fsanitize=* flags: %v", asmArgs)
			}
			if !slices.Contains(asmArgs, "-DEXISTING=1") {
				t.Fatalf("assembly .S args missing non-sanitizer CFlag: %v", asmArgs)
			}

			// CGo preamble args + cache key isolation under sanitizer CFlags.
			cgoArgsDarwin := buildCgoPreambleClangArgs(sanSpec, natTC, "pre.c", "pre.o", []string{"-Wall"})
			for _, want := range []string{"--target=" + base.Triple, tc.wantFlag, "-isysroot", "/fake/sdk", "-Wall", "pre.c"} {
				if !slices.Contains(cgoArgsDarwin, want) {
					t.Fatalf("cgo preamble darwin args %v missing %s", cgoArgsDarwin, want)
				}
			}
			kSan := computeCgoPreambleCacheKey("clang", sanSpec, natTC, "example.com/p", cm, false)
			if kBase == kSan {
				t.Fatalf("computeCgoPreambleCacheKey must differ when spec.CFlags adds %s", tc.wantFlag)
			}
		})
	}

	// Bare-metal Linux/ELF sysroot + target ABI + section flags.
	bmSpec, err := target.Resolve("", "", "riscv32-unknown-none-elf")
	if err != nil {
		t.Fatal(err)
	}
	bmArgs := buildNativeUnitClangArgs(bmSpec, natTC, "board.c", "board.o", nil, false)
	for _, want := range []string{"-ffunction-sections", "-fdata-sections", "--sysroot=/fake/sdk"} {
		if !slices.Contains(bmArgs, want) {
			t.Fatalf("bare-metal args %v missing %s", bmArgs, want)
		}
	}

	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	linSpec = applySanitizerCFlags(linSpec, build.Config{ASan: true})
	cgoArgsLinux := buildCgoPreambleClangArgs(linSpec, natTC, "pre.c", "pre.o", nil)
	if !slices.Contains(cgoArgsLinux, "--sysroot=/fake/sdk") || !slices.Contains(cgoArgsLinux, "-fsanitize=address") {
		t.Fatalf("cgo preamble linux args unexpected: %v", cgoArgsLinux)
	}
}
