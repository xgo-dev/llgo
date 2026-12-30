package crosscompile

import (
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
