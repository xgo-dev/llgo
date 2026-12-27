package build

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestParseDebugArtifactMode(t *testing.T) {
	cases := []struct {
		raw  string
		want DebugArtifactMode
		str  string
	}{
		{"", DebugArtifactDefault, "default"},
		{"embedded", DebugArtifactEmbedded, "embedded"},
		{"EMBEDDED", DebugArtifactEmbedded, "embedded"},
		{"external", DebugArtifactExternal, "external"},
		{"host", DebugArtifactHost, "host"},
		{"none", DebugArtifactNone, "none"},
	}
	for _, tc := range cases {
		got, err := ParseDebugArtifactMode(tc.raw)
		if err != nil || got != tc.want || got.String() != tc.str || !got.Valid() {
			t.Fatalf("ParseDebugArtifactMode(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{"default", "bogus", "dsym"} {
		if _, err := ParseDebugArtifactMode(bad); err == nil {
			t.Fatalf("ParseDebugArtifactMode(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestValidateDebugArtifactConfigAndEffectiveOmitDWARF(t *testing.T) {
	darwinArm64, _ := target.Resolve("darwin", "arm64", "")
	wasi := &target.Spec{Name: "wasi", GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasip1"}
	wasi.Finalize()
	embedded := &target.Spec{Name: "cortex-m4", GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf"}
	embedded.Finalize()

	parse := func(raw ...string) LDFlagsSpec {
		t.Helper()
		s, err := ParseLDFlags(raw)
		if err != nil {
			t.Fatalf("ParseLDFlags(%q): %v", raw, err)
		}
		return s
	}

	valid := []struct {
		name string
		spec *target.Spec
		mode BuildMode
		da   DebugArtifactMode
		ld   LDFlagsSpec
		isIR bool
	}{
		{"default", darwinArm64, ModeExe, DebugArtifactDefault, parse(), false},
		{"none_with_w", darwinArm64, ModeExe, DebugArtifactNone, parse("-w"), false},
		{"external_wasm", wasi, ModeExe, DebugArtifactExternal, parse(), false},
		{"external_darwin", darwinArm64, ModeExe, DebugArtifactExternal, parse(), false},
		{"host_embedded", embedded, ModeExe, DebugArtifactHost, parse(), false},
		{"embedded_wasm", wasi, ModeExe, DebugArtifactEmbedded, parse(), false},
	}
	for _, tc := range valid {
		if err := ValidateDebugArtifactConfig(tc.spec, tc.mode, tc.da, tc.ld, tc.isIR); err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
	}

	invalid := []struct {
		name string
		spec *target.Spec
		mode BuildMode
		da   DebugArtifactMode
		ld   LDFlagsSpec
		isIR bool
		sub  string
	}{
		{"invalid_enum", darwinArm64, ModeExe, DebugArtifactMode(99), parse(), false, "invalid debug artifact"},
		{"none_conflicts_w_false", darwinArm64, ModeExe, DebugArtifactNone, parse("-w=false"), false, "conflicts with -ldflags=-w=false"},
		{"external_in_ir", wasi, ModeExe, DebugArtifactExternal, parse(), true, "executable build"},
		{"external_cshared", darwinArm64, ModeCShared, DebugArtifactExternal, parse(), false, "executable build"},
		{"external_conflicts_w", wasi, ModeExe, DebugArtifactExternal, parse("-w"), false, "conflicts with -ldflags=-w/-s"},
		{"external_baremetal", embedded, ModeExe, DebugArtifactExternal, parse(), false, "not supported"},
		{"host_on_wasm", wasi, ModeExe, DebugArtifactHost, parse(), false, "non-WebAssembly"},
		{"host_conflicts_s", embedded, ModeExe, DebugArtifactHost, parse("-s"), false, "conflicts with -ldflags=-w/-s"},
		{"embedded_in_ir", darwinArm64, ModeExe, DebugArtifactEmbedded, parse(), true, "IR mode"},
		{"embedded_conflicts_w", darwinArm64, ModeExe, DebugArtifactEmbedded, parse("-w"), false, "conflicts with -ldflags=-w/-s"},
	}
	for _, tc := range invalid {
		err := ValidateDebugArtifactConfig(tc.spec, tc.mode, tc.da, tc.ld, tc.isIR)
		if err == nil || !strings.Contains(err.Error(), tc.sub) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.sub)
		}
	}

	if !EffectiveOmitDWARFWithArtifact(darwinArm64, ModeExe, false, true, parse(), DebugArtifactNone) {
		t.Fatal("DebugArtifactNone must omit DWARF")
	}
	if EffectiveOmitDWARFWithArtifact(wasi, ModeExe, false, false, parse(), DebugArtifactExternal) {
		t.Fatal("DebugArtifactExternal must preserve DWARF on Wasm")
	}
	if EffectiveOmitDWARFWithArtifact(embedded, ModeExe, false, false, parse(), DebugArtifactHost) {
		t.Fatal("DebugArtifactHost must preserve DWARF on embedded")
	}
	if EffectiveOmitDWARFWithArtifact(wasi, ModeExe, false, false, parse(), DebugArtifactEmbedded) {
		t.Fatal("DebugArtifactEmbedded must preserve DWARF on Wasm")
	}
}

func TestParseByteSize(t *testing.T) {
	good := []struct {
		raw  string
		want int64
	}{
		{"0", 0},
		{"4096", 4096},
		{"256B", 256},
		{"64K", 64 << 10},
		{"64kb", 64 << 10},
		{"64KiB", 64 << 10},
		{"2M", 2 << 20},
		{"2MB", 2 << 20},
		{"2MiB", 2 << 20},
		{"1G", 1 << 30},
		{"1GB", 1 << 30},
		{"1GiB", 1 << 30},
	}
	for _, tc := range good {
		got, err := ParseByteSize(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ParseByteSize(%q) = (%d, %v), want (%d, nil)", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "   ", "-1", "2TB", "abc", "99999999999GB"} {
		if _, err := ParseByteSize(bad); err == nil {
			t.Errorf("ParseByteSize(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestBuildExecArgsNewToolingFlags(t *testing.T) {
	args := buildExecArgs("build", Config{
		DebugArtifact:    DebugArtifactExternal,
		MSan:             true,
		PthreadStackSize: 4 << 20,
		ForceEspClang:    true,
		PCLNMode:         PCLNExternal,
		PCLNLoad:         PCLNLoadRequired,
	}, []string{"."})
	for _, want := range []string{
		"-debug-artifact=external",
		"-msan",
		"-pthread-stack-size=4194304",
		"-force-esp-clang",
		"-pclntab=external",
		"-pclntab-load=required",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("buildExecArgs missing %q in %v", want, args)
		}
	}
}
