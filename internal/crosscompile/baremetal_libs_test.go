package crosscompile

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestBareMetalClangTripleNormalization(t *testing.T) {
	cases := []struct {
		triple string
		cpu    string
		want   string
	}{
		{"xtensa", "esp32", "xtensa-esp32-elf"},
		{"xtensa", "esp32s3", "xtensa-esp32s3-elf"},
		{"xtensa", "", "xtensa-esp32-elf"},
		{"XTENSA", "generic", "xtensa-esp32-elf"},
		{"thumbv7m-unknown-unknown-eabi", "cortex-m3", "thumbv7m-unknown-unknown-eabi"},
		{"riscv32-esp-elf", "generic-rv32", "riscv32-esp-elf"},
	}
	for _, tc := range cases {
		if got := bareMetalClangTriple(tc.triple, tc.cpu); got != tc.want {
			t.Errorf("bareMetalClangTriple(%q, %q) = %q, want %q", tc.triple, tc.cpu, got, tc.want)
		}
	}
}

func TestBareMetalArchAndArchiveNameHelpers(t *testing.T) {
	archCases := []struct {
		triple string
		want   string
	}{
		{"arm64-apple-darwin", "aarch64"},
		{"armv7-none-eabi", "arm"},
		{"thumbv6m-unknown-unknown-eabi", "arm"},
		{"mipsel-unknown-linux-gnu", "mips"},
		{"riscv32-esp-elf", "riscv32"},
		{"xtensa-esp32-elf", "xtensa"},
	}
	for _, tc := range archCases {
		if got := getCanonicalArchName(tc.triple); got != tc.want {
			t.Errorf("getCanonicalArchName(%q) = %q, want %q", tc.triple, got, tc.want)
		}
	}

	libCases := []struct {
		file string
		want string
	}{
		{"libc-thumbv6m.a", "c-thumbv6m"},
		{"libclang_builtins-xtensa.a", "clang_builtins-xtensa"},
		{"custom.a", "custom"},
	}
	for _, tc := range libCases {
		if got := ldFlagsFromFileName(tc.file); got != tc.want {
			t.Errorf("ldFlagsFromFileName(%q) = %q, want %q", tc.file, got, tc.want)
		}
	}
}

func TestResolveBareMetalLibsNoOpGuards(t *testing.T) {
	cfg := EnvConfig{CacheDir: t.TempDir()}

	if got, err := ResolveBareMetalLibs(cfg, nil, BareMetalLibOptions{}); err != nil || len(got.CFlags) != 0 || len(got.LDFlags) != 0 {
		t.Fatalf("nil spec: got (%+v, %v), want empty nil", got, err)
	}

	nativeSpec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu", RTLib: "compiler-rt"}
	nativeSpec.Finalize()
	if nativeSpec.IsBareMetal() {
		t.Fatal("expected linux/amd64 spec to be non-bare-metal")
	}
	if got, err := ResolveBareMetalLibs(cfg, nativeSpec, BareMetalLibOptions{}); err != nil || len(got.CFlags) != 0 || len(got.LDFlags) != 0 {
		t.Fatalf("native spec: got (%+v, %v), want empty nil", got, err)
	}

	noLibSpec := &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7m-none-eabi", BuildTags: []string{"baremetal"}, Libc: "none", RTLib: "none"}
	noLibSpec.Finalize()
	if got, err := ResolveBareMetalLibs(cfg, noLibSpec, BareMetalLibOptions{}); err != nil || len(got.CFlags) != 0 || len(got.LDFlags) != 0 {
		t.Fatalf("baremetal none libc/rtlib: got (%+v, %v), want empty nil", got, err)
	}
}

func writeFakeTool(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		name += ".exe"
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestResolveArchiverForCCFallback(t *testing.T) {
	// 1. Sibling llvm-ar next to CC wins over PATH candidates.
	t.Run("sibling_preferred", func(t *testing.T) {
		ccDir := t.TempDir()
		pathDir := t.TempDir()
		cc := writeFakeTool(t, ccDir, "clang")
		sibAr := writeFakeTool(t, ccDir, "llvm-ar")
		writeFakeTool(t, pathDir, "llvm-ar-23")
		writeFakeTool(t, pathDir, "ar")
		t.Setenv("PATH", pathDir)

		if got := resolveArchiverForCC(cc); got != sibAr {
			t.Fatalf("resolveArchiverForCC(%q) = %q, want sibling %q", cc, got, sibAr)
		}
	})

	// 2. When sibling llvm-ar is absent, probe llvm-ar-23 -> llvm-ar -> ar in order.
	t.Run("fallback_llvm_ar_23", func(t *testing.T) {
		ccDir := t.TempDir()
		pathDir := t.TempDir()
		cc := writeFakeTool(t, ccDir, "clang")
		ar23 := writeFakeTool(t, pathDir, "llvm-ar-23")
		writeFakeTool(t, pathDir, "llvm-ar")
		writeFakeTool(t, pathDir, "ar")
		t.Setenv("PATH", pathDir)

		if got := resolveArchiverForCC(cc); got != ar23 {
			t.Fatalf("resolveArchiverForCC(%q) = %q, want %q", cc, got, ar23)
		}
	})

	t.Run("fallback_llvm_ar", func(t *testing.T) {
		ccDir := t.TempDir()
		pathDir := t.TempDir()
		cc := writeFakeTool(t, ccDir, "clang")
		llvmAr := writeFakeTool(t, pathDir, "llvm-ar")
		writeFakeTool(t, pathDir, "ar")
		t.Setenv("PATH", pathDir)

		if got := resolveArchiverForCC(cc); got != llvmAr {
			t.Fatalf("resolveArchiverForCC(%q) = %q, want %q", cc, got, llvmAr)
		}
	})

	t.Run("fallback_system_ar", func(t *testing.T) {
		ccDir := t.TempDir()
		pathDir := t.TempDir()
		cc := writeFakeTool(t, ccDir, "clang")
		// A directory named llvm-ar next to CC must be ignored.
		if err := os.Mkdir(filepath.Join(ccDir, "llvm-ar"), 0o755); err != nil {
			t.Fatal(err)
		}
		sysAr := writeFakeTool(t, pathDir, "ar")
		t.Setenv("PATH", pathDir)

		if got := resolveArchiverForCC(cc); got != sysAr {
			t.Fatalf("resolveArchiverForCC(%q) = %q, want %q", cc, got, sysAr)
		}
	})

	t.Run("none_found", func(t *testing.T) {
		ccDir := t.TempDir()
		cc := writeFakeTool(t, ccDir, "clang")
		t.Setenv("PATH", t.TempDir())

		if got := resolveArchiverForCC(cc); got != "" {
			t.Fatalf("resolveArchiverForCC(%q) = %q, want empty", cc, got)
		}
	})
}

func TestRiscv32MarchFlagLastWins(t *testing.T) {
	if got := riscv32MarchFlag(nil); got != "" {
		t.Fatalf(" nil = %q, want empty", got)
	}
	flags := []string{"-Werror", "-march=rv32imc", "-fno-pic", "-march=rv32imafc_zicsr_zifencei_zaamo"}
	if got := riscv32MarchFlag(flags); got != "rv32imafc_zicsr_zifencei_zaamo" {
		t.Fatalf("last -march = %q, want rv32imafc_zicsr_zifencei_zaamo", got)
	}
}
