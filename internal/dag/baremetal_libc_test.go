package dag

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/target"
)

func TestResolveBaremetalLibcSkipsTargetsWithoutLibc(t *testing.T) {
	hostSpec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}
	bareNoLibc := &target.Spec{Triple: "riscv32-unknown-elf", GOOS: "none", BuildTags: []string{"baremetal"}}

	for _, tc := range []struct {
		name string
		spec *target.Spec
	}{
		{"nil spec", nil},
		{"host target", hostSpec},
		{"baremetal without libc/rtlib", bareNoLibc},
	} {
		got, err := resolveBaremetalLibc(tc.spec, build.Config{}, nil)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if len(got.CFlags) != 0 || len(got.LDFlags) != 0 {
			t.Fatalf("%s: expected zero flags, got %+v", tc.name, got)
		}
	}
}

func TestResolveBaremetalLibcSkipsExplicitCRTNone(t *testing.T) {
	// A target that declares a libc must still stay libc-free when the caller
	// forces -crt=none; the check must return before crosscompile is invoked.
	spec := &target.Spec{Triple: "riscv32-esp-elf", GOOS: "none", Libc: "newlib-esp32", BuildTags: []string{"baremetal"}}
	got, err := resolveBaremetalLibc(spec, build.Config{CRTMode: build.CRTNone}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got.CFlags) != 0 || len(got.LDFlags) != 0 {
		t.Fatalf("expected zero flags for CRTNone, got %+v", got)
	}
}

func TestLibcIncludeFlagsKeepsOnlyHeaderSearchFlags(t *testing.T) {
	in := []string{
		"-Wno-override-module",
		"--target=riscv32-esp-elf",
		"-march=rv32imc",
		"-isystem/tmp/newlib/libc/include",
		"-I/tmp/newlib",
		"-I/tmp/newlib/libc",
		"-idirafter/tmp/include",
		"-O2",
	}
	got := libcIncludeFlags(in)
	want := []string{
		"-isystem/tmp/newlib/libc/include",
		"-I/tmp/newlib",
		"-I/tmp/newlib/libc",
		"-idirafter/tmp/include",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("libcIncludeFlags = %q, want %q", got, want)
	}
	if got := libcIncludeFlags(nil); len(got) != 0 {
		t.Fatalf("libcIncludeFlags(nil) = %q, want empty", got)
	}
}

func TestLibcLinkFlagsKeepsOnlyArchiveLinkFlags(t *testing.T) {
	export := []string{
		"--icf=none",
		"-mllvm", "-mcpu=generic-rv32",
		"-mllvm", "-mattr=+c,+m",
		"-T", "targets/esp32c3.memory.ld",
		"-nostdlib", "-L/tmp/libc", "-lcrt0-riscv32-esp-elf", "-lc", "-lgcc",
		"-L", "/tmp/rt", "-nostdlib", "-lcompiler-rt",
		"--undefined=_printf_float",
	}
	got := libcLinkFlags(export)
	want := []string{
		"-nostdlib", "-L/tmp/libc", "-lcrt0-riscv32-esp-elf", "-lc", "-lgcc",
		"-L", "/tmp/rt", "-nostdlib", "-lcompiler-rt",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("libcLinkFlags = %q, want %q", got, want)
	}
	if got := libcLinkFlags(nil); len(got) != 0 {
		t.Fatalf("libcLinkFlags(nil) = %q, want empty", got)
	}
}

func TestToCrosscompileOptLevel(t *testing.T) {
	for in, want := range map[build.OptLevel]crosscompile.OptLevel{
		build.OptO0: crosscompile.OptO0,
		build.OptO1: crosscompile.OptO1,
		build.OptO2: crosscompile.OptO2,
		build.OptO3: crosscompile.OptO3,
		build.OptOs: crosscompile.OptOs,
		build.OptOz: crosscompile.OptOz,
	} {
		if got := toCrosscompileOptLevel(in); got != want {
			t.Fatalf("toCrosscompileOptLevel(%v) = %v, want %v", in, got, want)
		}
	}
	if got := toCrosscompileOptLevel(build.OptLevel(200)); got != crosscompile.OptDefault {
		t.Fatalf("toCrosscompileOptLevel(unknown) = %v, want OptDefault", got)
	}
}

func TestXtensaCPUFlagOnlyForXtensaTargets(t *testing.T) {
	xtensa := &target.Spec{Triple: "xtensa", CPU: "esp32s3", Features: "+bool,+windowed"}
	if got, want := xtensaCPUFlag(xtensa), "-mcpu=esp32s3"; got != want {
		t.Fatalf("xtensaCPUFlag(xtensa) = %q, want %q", got, want)
	}
	if got := xtensaCPUFlag(&target.Spec{Triple: "riscv32-esp-elf", CPU: "generic-rv32", Features: "+c"}); got != "" {
		t.Fatalf("xtensaCPUFlag(riscv) = %q, want empty", got)
	}
	if got := xtensaCPUFlag(&target.Spec{Triple: "xtensa", CPU: "generic"}); got != "" {
		t.Fatalf("xtensaCPUFlag(generic cpu) = %q, want empty", got)
	}
	if got := xtensaCPUFlag(nil); got != "" {
		t.Fatalf("xtensaCPUFlag(nil) = %q, want empty", got)
	}
}

func TestBuildNativeUnitClangArgsCarriesXtensaCPU(t *testing.T) {
	spec := &target.Spec{Triple: "xtensa", CPU: "esp32s3", Features: "+bool,+windowed", GOOS: "none", BuildTags: []string{"baremetal"}}
	args := buildNativeUnitClangArgs(spec, nil, "board.c", "board.o", nil, false)
	joined := strings.Join(args, " ")
	for _, want := range []string{"--target=xtensa", "-mcpu=esp32s3"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("buildNativeUnitClangArgs missing %q: %q", want, joined)
		}
	}
	// esp-clang rejects -mattr=... on compile steps; the chip feature set
	// comes from -mcpu instead.
	if strings.Contains(joined, "-mattr") {
		t.Fatalf("buildNativeUnitClangArgs must not pass -mattr to clang: %q", joined)
	}
	// Assembly units need -mcpu as well (esp32s3.S uses chip-specific
	// instructions such as `wsr a2, EPC1`).
	asmArgs := buildNativeUnitClangArgs(spec, nil, "board.S", "board.S.o", nil, false)
	if !strings.Contains(strings.Join(asmArgs, " "), "-mcpu=esp32s3") {
		t.Fatalf("buildNativeUnitClangArgs(asm) missing -mcpu: %q", asmArgs)
	}
}

func TestComputeNativeUnitCacheKeyIncludesLibcFlags(t *testing.T) {
	spec := &target.Spec{Triple: "riscv32-esp-elf", GOOS: "none", BuildTags: []string{"baremetal"}}
	base := computeNativeUnitCacheKey("/fake/bin/clang", spec, nil, "example.com/p", "/tmp", "a.c",
		[]byte("int f(void){return 0;}"), [32]byte{}, nil, nil, false, false, false, nil)
	withFlags := computeNativeUnitCacheKey("/fake/bin/clang", spec, nil, "example.com/p", "/tmp", "a.c",
		[]byte("int f(void){return 0;}"), [32]byte{}, nil, nil, false, false, false,
		[]string{"-isystem/tmp/newlib/include"})
	otherFlags := computeNativeUnitCacheKey("/fake/bin/clang", spec, nil, "example.com/p", "/tmp", "a.c",
		[]byte("int f(void){return 0;}"), [32]byte{}, nil, nil, false, false, false,
		[]string{"-isystem/tmp/other/include"})
	if base == withFlags {
		t.Fatalf("libc include flags did not change the native unit cache key")
	}
	if withFlags == otherFlags {
		t.Fatalf("different libc include flags produced the same native unit cache key")
	}
}
