package target_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestWASIMemoryConfigValidationAndInheritance(t *testing.T) {
	dir := t.TempDir()
	parent := `{"goos":"wasip1","goarch":"wasm","wasm-profile":"w32","wasm-provider":"wasi",
		"wasm-initial-memory":16777216,"wasm-max-memory":536870912,"wasm-stack-size":10485760}`
	if err := os.WriteFile(filepath.Join(dir, "parent.json"), []byte(parent), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, fields, wantError string
	}{
		{"inherit", ``, ""},
		{"override", `,"wasm-initial-memory":8388608,"wasm-stack-size":1048576`, ""},
		{"max_4gib_allowed", `,"wasm-max-memory":4294967296`, ""},
		{"initial_alignment", `,"wasm-initial-memory":65537`, "wasm-initial-memory"},
		{"maximum_alignment", `,"wasm-max-memory":65537`, "wasm-max-memory"},
		{"initial_overflow", `,"wasm-initial-memory":4295032832`, "wasm-initial-memory"},
		{"maximum_overflow", `,"wasm-max-memory":4295032832`, "wasm-max-memory"},
		{"stack_alignment", `,"wasm-stack-size":17`, "wasm-stack-size"},
		{"stack_overflow", `,"wasm-stack-size":4294967296`, "wasm-stack-size"},
		{"inherited_conflict_deferred_to_linker", `,"wasm-max-memory":8388608`, ""},
		{"negative", `,"wasm-initial-memory":-65536`, "cannot unmarshal"},
		{"other_profile", `,"wasm-profile":"j32","wasm-provider":"emscripten"`, "w32/wasi"},
		{"other_os", `,"goos":"js"`, "w32/wasi"},
		{"other_arch", `,"goarch":"amd64"`, "w32/wasi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := `{"inherits":["parent"]` + tc.fields + `}`
			if err := os.WriteFile(filepath.Join(dir, "child.json"), []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
			spec, err := target.ResolveWithTargetsDir("", "", "child", dir)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("Resolve error = %v, want substring %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve failed: %v", err)
			}
			initial, stack, maximum := uint64(16<<20), uint64(10<<20), uint64(512<<20)
			switch tc.name {
			case "override":
				initial, stack = 8<<20, 1<<20
			case "max_4gib_allowed":
				maximum = 1 << 32
			case "inherited_conflict_deferred_to_linker":
				maximum = 8 << 20
			}
			if spec.WasmInitialMemory != initial || spec.WasmMaxMemory != maximum || spec.WasmStackSize != stack {
				t.Fatalf("memory settings = (%d, %d, %d), want (%d, %d, %d)",
					spec.WasmInitialMemory, spec.WasmMaxMemory, spec.WasmStackSize, initial, maximum, stack)
			}
		})
	}

	var nilSpec *target.Spec
	if err := nilSpec.Validate(); err == nil {
		t.Fatal("nil Spec.Validate() should return an error")
	}
	if !nilSpec.IsEmpty() || !(&target.Spec{}).IsEmpty() {
		t.Fatal("nil or zero Spec must report IsEmpty() == true")
	}
	if nilSpec.FormatDetail() != "" {
		t.Fatal("nil Spec.FormatDetail() must be empty")
	}
}

func TestRealBoardMetadataParity(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")

	resolve := func(name string) *target.Spec {
		t.Helper()
		spec, err := target.ResolveWithTargetsDir("", "", name, targetsDir)
		if err != nil {
			t.Fatalf("Resolve(%s): %v", name, err)
		}
		if spec.IsEmpty() {
			t.Fatalf("Resolve(%s) returned empty spec", name)
		}
		return spec
	}

	t.Run("pico_rp2040_uf2_and_boot_patch", func(t *testing.T) {
		pico := resolve("pico")
		if pico.BinaryFormat != "uf2" || pico.UF2FamilyID != "0xe48bff56" || pico.FormatDetail() != "0xe48bff56" {
			t.Fatalf("pico format = (%q, %q, detail=%q)", pico.BinaryFormat, pico.UF2FamilyID, pico.FormatDetail())
		}
		if !pico.RP2040BootPatch {
			t.Fatal("pico must inherit rp2040-boot-patch=true")
		}
		if pico.FlashMethod != "msd" || !pico.Flash1200BpsReset || pico.Serial != "usb" {
			t.Fatalf("pico flash/serial = (%q, reset=%v, serial=%q)", pico.FlashMethod, pico.Flash1200BpsReset, pico.Serial)
		}
		if !slices.Contains(pico.MSDVolumeName, "RPI-RP2") || pico.MSDFirmwareName != "firmware.uf2" {
			t.Fatalf("pico MSD = (%v, %q)", pico.MSDVolumeName, pico.MSDFirmwareName)
		}
		if !slices.Contains(pico.SerialPort, "2e8a:000A") {
			t.Fatalf("pico SerialPort = %v, missing 2e8a:000A", pico.SerialPort)
		}
		if pico.OpenOCDInterface != "picoprobe" || pico.OpenOCDTransport != "swd" || pico.OpenOCDTarget != "rp2040" {
			t.Fatalf("pico OpenOCD = (%q, %q, %q)", pico.OpenOCDInterface, pico.OpenOCDTransport, pico.OpenOCDTarget)
		}
		if !slices.Contains(pico.GDB, "arm-none-eabi-gdb") {
			t.Fatalf("pico GDB = %v, missing arm-none-eabi-gdb", pico.GDB)
		}
		if pico.DefaultStackSize != 8192 {
			t.Fatalf("pico DefaultStackSize = %d, want 8192", pico.DefaultStackSize)
		}
	})

	t.Run("rp2350_uf2_without_rp2040_patch", func(t *testing.T) {
		rp2350 := resolve("rp2350")
		if rp2350.BinaryFormat != "uf2" || rp2350.FormatDetail() != "0xe48bff59" || rp2350.RP2040BootPatch {
			t.Fatalf("rp2350 = (fmt=%q, detail=%q, bootPatch=%v)", rp2350.BinaryFormat, rp2350.FormatDetail(), rp2350.RP2040BootPatch)
		}
		if !slices.Contains(rp2350.MSDVolumeName, "RP2350") {
			t.Fatalf("rp2350 MSDVolumeName = %v", rp2350.MSDVolumeName)
		}
	})

	t.Run("pca10059_nrf_dfu", func(t *testing.T) {
		pca := resolve("pca10059")
		if pca.BinaryFormat != "nrf-dfu" || pca.FormatDetail() != "" {
			t.Fatalf("pca10059 format = (%q, detail=%q)", pca.BinaryFormat, pca.FormatDetail())
		}
		if !strings.Contains(pca.FlashCommand, "{zip}") {
			t.Fatalf("pca10059 FlashCommand = %q, want {zip}", pca.FlashCommand)
		}
	})

	t.Run("esp32_and_esp32c3_flash", func(t *testing.T) {
		esp32 := resolve("esp32")
		if esp32.BinaryFormat != "esp32" || !strings.Contains(esp32.FlashCommand, "{bin}") || !strings.Contains(esp32.Emulator, "{img}") {
			t.Fatalf("esp32 = (fmt=%q, flash=%q, emu=%q)", esp32.BinaryFormat, esp32.FlashCommand, esp32.Emulator)
		}
		c3Flash := resolve("esp32c3-flash")
		if c3Flash.BinaryFormat != "esp32c3-flash" || len(c3Flash.OpenOCDCommands) == 0 {
			t.Fatalf("esp32c3-flash = (fmt=%q, openocdCmds=%v)", c3Flash.BinaryFormat, c3Flash.OpenOCDCommands)
		}
	})

	t.Run("openocd_jlink_debug_server_and_stack_override", func(t *testing.T) {
		bp := resolve("bluepill-clone")
		if len(bp.OpenOCDCommands) == 0 || !strings.Contains(bp.OpenOCDCommands[0], "CPUTAPID") {
			t.Fatalf("bluepill-clone OpenOCDCommands = %v", bp.OpenOCDCommands)
		}
		wio := resolve("wioterminal")
		if !wio.OpenOCDVerify {
			t.Fatal("wioterminal expected OpenOCDVerify=true")
		}
		hf := resolve("hifive1b")
		if hf.JLinkDevice != "fe310" {
			t.Fatalf("hifive1b JLinkDevice = %q, want fe310", hf.JLinkDevice)
		}
		f405 := resolve("feather-stm32f405")
		if f405.AutomaticStackSize {
			t.Fatal("feather-stm32f405 expected explicit AutomaticStackSize=false override")
		}
		cm := resolve("cortex-m-qemu")
		if !cm.AutomaticStackSize || cm.DebugServer == "" || cm.Emulator == "" {
			t.Fatalf("cortex-m-qemu = (autoStack=%v, debugServer=%q, emu=%q)", cm.AutomaticStackSize, cm.DebugServer, cm.Emulator)
		}
	})

	t.Run("list_named_targets", func(t *testing.T) {
		names, err := target.ListNamedTargets(targetsDir)
		if err != nil {
			t.Fatalf("ListNamedTargets: %v", err)
		}
		for _, want := range []string{"wasi", "emscripten", "pico", "esp32", "pca10059"} {
			if !slices.Contains(names, want) {
				t.Errorf("ListNamedTargets missing %q", want)
			}
		}
	})
}
