package dag

import (
	"slices"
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

	// Both ASan and Race -> clones spec without mutating base, deduplicates flags.
	asanSpec := applySanitizerCFlags(base, build.Config{ASan: true, Race: true})
	if asanSpec == base || len(base.CFlags) != 1 {
		t.Fatalf("base.CFlags mutated: %v", base.CFlags)
	}
	for _, want := range []string{"-DEXISTING=1", "-fsanitize=address", "-fsanitize=thread"} {
		if !slices.Contains(asanSpec.CFlags, want) {
			t.Fatalf("asanSpec.CFlags %v missing %s", asanSpec.CFlags, want)
		}
	}

	// Native .c unit gets -fsanitize=address, -fsanitize=thread, -g, -isysroot.
	natTC := &toolchain.NativeToolchain{SDKPath: "/fake/sdk"}
	cArgs := buildNativeUnitClangArgs(asanSpec, natTC, "foo.c", "foo.o", []string{"-I", "inc"}, true)
	for _, want := range []string{"-g", "-funwind-tables", "--target=" + base.Triple, "-DEXISTING=1", "-fsanitize=address", "-fsanitize=thread", "-isysroot", "/fake/sdk", "foo.c"} {
		if !slices.Contains(cArgs, want) {
			t.Fatalf("native .c args %v missing %s", cArgs, want)
		}
	}

	// Assembly .S unit strips -fsanitize=* flags while preserving non-sanitizer CFlags.
	asmArgs := buildNativeUnitClangArgs(asanSpec, natTC, "vec.S", "vec.o", nil, false)
	if slices.Contains(asmArgs, "-fsanitize=address") || slices.Contains(asmArgs, "-fsanitize=thread") {
		t.Fatalf("assembly .S args must strip -fsanitize=* flags: %v", asmArgs)
	}
	if !slices.Contains(asmArgs, "-DEXISTING=1") {
		t.Fatalf("assembly .S args missing non-sanitizer CFlag: %v", asmArgs)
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

	// CGo preamble args + cache key isolation under sanitizer CFlags.
	cgoArgsDarwin := buildCgoPreambleClangArgs(asanSpec, natTC, "pre.c", "pre.o", []string{"-Wall"})
	for _, want := range []string{"--target=" + base.Triple, "-fsanitize=address", "-fsanitize=thread", "-isysroot", "/fake/sdk", "-Wall", "pre.c"} {
		if !slices.Contains(cgoArgsDarwin, want) {
			t.Fatalf("cgo preamble darwin args %v missing %s", cgoArgsDarwin, want)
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

	cm := &cgoPkgMeta{pkgDir: "/tmp/p", cppFlags: []string{"-I."}, cFlags: []string{"-O1"}, companionC: []byte("int x;")}
	kBase := computeCgoPreambleCacheKey("clang", base, natTC, "example.com/p", cm, false)
	kASan := computeCgoPreambleCacheKey("clang", asanSpec, natTC, "example.com/p", cm, false)
	if kBase == kASan {
		t.Fatal("computeCgoPreambleCacheKey must differ when spec.CFlags adds sanitizer flags")
	}
}
