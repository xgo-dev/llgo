package target_test

import (
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestResolveBareMetalGOOSAndPresets(t *testing.T) {
	goosCases := []struct {
		goos, goarch string
		wantTriple   string
		wantPtr      int64
		wantWord     int64
		wantCap      target.Caps
	}{
		{"none", "arm", "arm-none-eabi", 4, 4, target.CapEmbedded | target.CapELF},
		{"none", "thumb", "thumbv7em-none-eabihf", 4, 4, target.CapEmbedded | target.CapELF | target.CapThumb},
		{"none", "riscv32", "riscv32-unknown-none-elf", 4, 4, target.CapEmbedded | target.CapELF | target.CapRISCV32},
		{"none", "riscv64", "riscv64-unknown-none-elf", 8, 8, target.CapEmbedded | target.CapELF},
		{"none", "arm64", "aarch64-unknown-none-elf", 8, 8, target.CapEmbedded | target.CapELF | target.CapAArch64},
		{"baremetal", "arm64", "aarch64-unknown-none-elf", 8, 8, target.CapEmbedded | target.CapELF | target.CapAArch64},
		{"baremetal", "riscv32", "riscv32-unknown-none-elf", 4, 4, target.CapEmbedded | target.CapELF | target.CapRISCV32},
	}
	for _, tc := range goosCases {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatalf("Resolve(%s, %s): %v", tc.goos, tc.goarch, err)
		}
		if spec.Triple != tc.wantTriple {
			t.Errorf("Resolve(%s, %s).Triple = %q, want %q", tc.goos, tc.goarch, spec.Triple, tc.wantTriple)
		}
		if spec.PtrSize() != tc.wantPtr || spec.WordSize() != tc.wantWord {
			t.Errorf("Resolve(%s, %s) ptr/word = %d/%d, want %d/%d",
				tc.goos, tc.goarch, spec.PtrSize(), spec.WordSize(), tc.wantPtr, tc.wantWord)
		}
		if !spec.Caps().Has(tc.wantCap) {
			t.Errorf("Resolve(%s, %s) caps = %#x, missing %#x", tc.goos, tc.goarch, spec.Caps(), tc.wantCap)
		}
		if !spec.IsEmbedded() || !spec.IsFreestanding() || spec.UsesDwarfEH() || spec.IsLinux() {
			t.Errorf("Resolve(%s, %s) invalid bare-metal flags: embedded=%v freestanding=%v dwarf=%v linux=%v",
				tc.goos, tc.goarch, spec.IsEmbedded(), spec.IsFreestanding(), spec.UsesDwarfEH(), spec.IsLinux())
		}
		if spec.GC != "none" || spec.Scheduler != "none" {
			t.Errorf("Resolve(%s, %s) bare-metal defaults GC=%q Scheduler=%q, want none/none",
				tc.goos, tc.goarch, spec.GC, spec.Scheduler)
		}
	}

	presetCases := []struct {
		name       string
		wantTriple string
		wantCPU    string
		wantPtr    int64
		wantWord   int64
		wantCap    target.Caps
	}{
		{"thumbv6m-none-eabi", "thumbv6m-none-eabi", "cortex-m0", 4, 4, target.CapEmbedded | target.CapELF | target.CapThumb},
		{"cortex-m0-none", "thumbv6m-none-eabi", "cortex-m0", 4, 4, target.CapEmbedded | target.CapELF | target.CapThumb},
		{"thumbv7m-none-eabi", "thumbv7m-none-eabi", "cortex-m3", 4, 4, target.CapEmbedded | target.CapELF | target.CapThumb},
		{"cortex-m4", "thumbv7em-none-eabi", "cortex-m4", 4, 4, target.CapEmbedded | target.CapELF | target.CapThumb},
		{"thumbv7em-none-eabihf", "thumbv7em-none-eabihf", "cortex-m4", 4, 4, target.CapEmbedded | target.CapELF | target.CapThumb},
		{"cortex-m4f", "thumbv7em-none-eabihf", "cortex-m4", 4, 4, target.CapEmbedded | target.CapELF | target.CapThumb},
		{"riscv32-none", "riscv32-unknown-none-elf", "generic-rv32", 4, 4, target.CapEmbedded | target.CapELF | target.CapRISCV32},
		{"riscv32imac-unknown-none-elf", "riscv32-unknown-none-elf", "generic-rv32", 4, 4, target.CapEmbedded | target.CapELF | target.CapRISCV32},
		{"esp32c3-none", "riscv32-unknown-none-elf", "generic-rv32", 4, 4, target.CapEmbedded | target.CapELF | target.CapRISCV32},
		{"riscv64-none", "riscv64-unknown-none-elf", "generic-rv64", 8, 8, target.CapEmbedded | target.CapELF},
		{"aarch64-none-elf", "aarch64-unknown-none-elf", "generic", 8, 8, target.CapEmbedded | target.CapELF | target.CapAArch64},
		{"arm64-none", "aarch64-unknown-none-elf", "generic", 8, 8, target.CapEmbedded | target.CapELF | target.CapAArch64},
	}
	emptyDir := t.TempDir()
	for _, tc := range presetCases {
		spec, err := target.ResolveWithTargetsDir("", "", tc.name, emptyDir)
		if err != nil {
			t.Fatalf("ResolveWithTargetsDir(%q): %v", tc.name, err)
		}
		if spec.Triple != tc.wantTriple || spec.CPU != tc.wantCPU {
			t.Errorf("preset %q: triple=%q cpu=%q, want %q / %q", tc.name, spec.Triple, spec.CPU, tc.wantTriple, tc.wantCPU)
		}
		if spec.PtrSize() != tc.wantPtr || spec.WordSize() != tc.wantWord {
			t.Errorf("preset %q: ptr/word=%d/%d, want %d/%d", tc.name, spec.PtrSize(), spec.WordSize(), tc.wantPtr, tc.wantWord)
		}
		if !spec.Caps().Has(tc.wantCap) || spec.UsesDwarfEH() || spec.IsLinux() {
			t.Errorf("preset %q: unexpected caps=%#x", tc.name, spec.Caps())
		}
	}

	espSpec, err := target.ResolveWithTargetsDir("", "", "esp32c3-none", emptyDir)
	if err != nil {
		t.Fatal(err)
	}
	if espSpec.Features != "+m,+c,-a" {
		t.Fatalf("esp32c3-none Features = %q, want \"+m,+c,-a\" (RV32IMC without atomics)", espSpec.Features)
	}
	m4Soft, err := target.ResolveWithTargetsDir("", "", "cortex-m4", emptyDir)
	if err != nil {
		t.Fatal(err)
	}
	if m4Soft.Triple != "thumbv7em-none-eabi" {
		t.Fatalf("cortex-m4 Triple = %q, want soft-float thumbv7em-none-eabi", m4Soft.Triple)
	}

	if names := target.BuiltinPresetNames(); len(names) < 6 {
		t.Fatalf("expected at least 6 built-in bare-metal presets, got %v", names)
	}
}

func TestBoardJSONBareMetalStripsHostLinuxAndDwarfCaps(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")
	for _, board := range []string{"cortex-m0", "cortex-m3", "cortex-m4", "cortex-m-qemu", "riscv-qemu", "m5stamp-c3"} {
		spec, err := target.ResolveWithTargetsDir("", "", board, targetsDir)
		if err != nil {
			t.Fatalf("Resolve(%s): %v", board, err)
		}
		if !spec.IsEmbedded() || !spec.IsFreestanding() {
			t.Errorf("%s: expected IsEmbedded & IsFreestanding", board)
		}
		if spec.IsLinux() || spec.UsesDwarfEH() {
			t.Errorf("%s: bare-metal board must not retain CapLinux or CapDwarfEH (caps=%#x)", board, spec.Caps())
		}
		if spec.PtrSize() != 4 || spec.WordSize() != 4 {
			t.Errorf("%s: expected 32-bit ptr/word=4/4, got %d/%d", board, spec.PtrSize(), spec.WordSize())
		}
	}

	// Verify Spec.Finalize recomputes widths/caps after CLI-style field override.
	s, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	s.GOOS = "none"
	s.GOARCH = "arm"
	s.Triple = "thumbv6m-none-eabi"
	s.Finalize()
	if !s.IsEmbedded() || s.PtrSize() != 4 || s.WordSize() != 4 || !s.Caps().Has(target.CapThumb) {
		t.Fatalf("Finalize after override failed: %+v info=%+v", s, s.Info())
	}
}

func TestTargetBareMetalFreestandingAndFinalizeHelpers(t *testing.T) {
	var nilSpec *target.Spec
	if nilSpec.IsBareMetal() || nilSpec.IsFreestanding() {
		t.Fatal("nil *Spec must return false for IsBareMetal/IsFreestanding")
	}
	nilSpec.Finalize()

	wasm := &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}
	if wasm.IsBareMetal() || !wasm.IsFreestanding() {
		t.Fatalf("wasip1/wasm IsBareMetal=%v IsFreestanding=%v, want false/true", wasm.IsBareMetal(), wasm.IsFreestanding())
	}

	manual := &target.Spec{GOOS: "none", GOARCH: "riscv32", Triple: "riscv32-unknown-none-elf"}
	if !manual.IsBareMetal() || !manual.IsFreestanding() {
		t.Fatal("manual GOOS=none Spec should report IsBareMetal && IsFreestanding before Finalize")
	}
	manual.Finalize()
	if manual.PtrSize() != 4 || !manual.IsEmbedded() {
		t.Fatalf("Finalize failed on manual riscv32 spec: ptr=%d emb=%v", manual.PtrSize(), manual.IsEmbedded())
	}

	// Un-finalized legacy board spec (GOOS="linux" + "baremetal" build tag) and
	// bare-metal triple must report IsBareMetal() == true even before Finalize().
	legacyUnfinalized := &target.Spec{GOOS: "linux", GOARCH: "arm", BuildTags: []string{"baremetal"}}
	if !legacyUnfinalized.IsBareMetal() || !legacyUnfinalized.IsFreestanding() {
		t.Fatal("unfinalized GOOS=linux + baremetal tag spec must report IsBareMetal && IsFreestanding")
	}
	tripleUnfinalized := &target.Spec{Triple: "thumbv6m-none-eabi"}
	if !tripleUnfinalized.IsBareMetal() || !tripleUnfinalized.IsFreestanding() {
		t.Fatal("unfinalized thumbv6m-none-eabi spec must report IsBareMetal && IsFreestanding")
	}
	for _, arch := range []string{"wasm32", "wasm64"} {
		w := &target.Spec{GOARCH: arch}
		if w.IsBareMetal() || !w.IsFreestanding() {
			t.Fatalf("unfinalized GOARCH=%s IsBareMetal=%v IsFreestanding=%v, want false/true", arch, w.IsBareMetal(), w.IsFreestanding())
		}
	}
}
