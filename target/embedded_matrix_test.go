package target_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestEmbeddedTargetMatrix_AllCheckedInJSONs(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")
	files, err := filepath.Glob(filepath.Join(targetsDir, "*.json"))
	if err != nil {
		t.Fatalf("glob targets/*.json: %v", err)
	}
	if len(files) < 150 {
		t.Fatalf("expected >= 150 target JSON descriptors, got %d", len(files))
	}

	var embeddedCount, wasmCount, mixinCount int
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		spec, err := target.ResolveWithTargetsDir("", "", name, targetsDir)
		if err != nil {
			t.Errorf("Resolve(%s): %v", name, err)
			continue
		}
		if spec.PtrSize() == 0 || spec.WordSize() == 0 || spec.Info().I64Align == 0 {
			t.Errorf("%s: invalid ABI widths %+v", name, spec.Info())
		}

		// SoftDevice / fragment mixins do not specify GOOS, GOARCH, or Triple.
		if spec.GOOS == "" && spec.GOARCH == "" && spec.Triple == "" {
			mixinCount++
			continue
		}

		if spec.IsWasm() {
			wasmCount++
			if spec.IsBareMetal() {
				t.Errorf("%s: wasm target must not report IsBareMetal()", name)
			}
			if !spec.IsFreestanding() {
				t.Errorf("%s: wasm target must report IsFreestanding()", name)
			}
			wantPtr := int64(4)
			if strings.HasPrefix(strings.ToLower(spec.Triple), "wasm64") || spec.WasmProfile == "j64" {
				wantPtr = 8
			}
			if spec.PtrSize() != wantPtr || spec.WordSize() != 8 {
				t.Errorf("%s: wasm ptr/word = %d/%d, want %d/8", name, spec.PtrSize(), spec.WordSize(), wantPtr)
			}
			continue
		}

		if !spec.IsBareMetal() {
			t.Errorf("%s: non-wasm checked-in target JSON must report IsBareMetal() (goos=%q triple=%q libc=%q tags=%v)",
				name, spec.GOOS, spec.Triple, spec.Libc, spec.BuildTags)
			continue
		}
		embeddedCount++

		// Zero host-OS / DWARF-EH / NativeGoGC leakage contract on every bare-metal board.
		if !spec.IsEmbedded() || !spec.IsFreestanding() {
			t.Errorf("%s: bare-metal board missing IsEmbedded/IsFreestanding (caps=%#x)", name, spec.Caps())
		}
		if spec.IsLinux() || spec.IsDarwin() || spec.IsWindows() || spec.UsesDwarfEH() || spec.Caps().Has(target.CapNativeGoGC) {
			t.Errorf("%s: bare-metal board leaked host OS/EH/GC caps (%#x)", name, spec.Caps())
		}

		// Verify exact ABI widths per LLVM target architecture family.
		lt := strings.ToLower(spec.EffectiveTriple())
		switch {
		case strings.HasPrefix(lt, "avr"):
			if spec.PtrSize() != 2 || spec.WordSize() != 4 || spec.Info().I64Align != 1 {
				t.Errorf("%s (%s): AVR ptr/word/i64Align = %d/%d/%d, want 2/4/1",
					name, lt, spec.PtrSize(), spec.WordSize(), spec.Info().I64Align)
			}
		case strings.HasPrefix(lt, "riscv64"), strings.HasPrefix(lt, "aarch64"):
			if spec.PtrSize() != 8 || spec.WordSize() != 8 || spec.Info().I64Align != 8 {
				t.Errorf("%s (%s): 64-bit embedded ptr/word/i64Align = %d/%d/%d, want 8/8/8",
					name, lt, spec.PtrSize(), spec.WordSize(), spec.Info().I64Align)
			}
		case strings.HasPrefix(lt, "thumb"):
			if !spec.Caps().Has(target.CapThumb) || spec.PtrSize() != 4 || spec.WordSize() != 4 {
				t.Errorf("%s (%s): Thumb caps=%#x ptr/word=%d/%d, want CapThumb + 4/4",
					name, lt, spec.Caps(), spec.PtrSize(), spec.WordSize())
			}
		case strings.HasPrefix(lt, "riscv32"):
			if !spec.Caps().Has(target.CapRISCV32) || spec.PtrSize() != 4 || spec.WordSize() != 4 {
				t.Errorf("%s (%s): RISC-V32 caps=%#x ptr/word=%d/%d, want CapRISCV32 + 4/4",
					name, lt, spec.Caps(), spec.PtrSize(), spec.WordSize())
			}
		case strings.HasPrefix(lt, "xtensa"):
			if !spec.Caps().Has(target.CapXtensa) || spec.PtrSize() != 4 || spec.WordSize() != 4 {
				t.Errorf("%s (%s): Xtensa caps=%#x ptr/word=%d/%d, want CapXtensa + 4/4",
					name, lt, spec.Caps(), spec.PtrSize(), spec.WordSize())
			}
		case strings.HasPrefix(lt, "arm"):
			if spec.PtrSize() != 4 || spec.WordSize() != 4 {
				t.Errorf("%s (%s): ARM ptr/word=%d/%d, want 4/4", name, lt, spec.PtrSize(), spec.WordSize())
			}
		}
	}

	if embeddedCount < 150 {
		t.Fatalf("expected >= 150 bare-metal embedded targets, got %d", embeddedCount)
	}
	if wasmCount < 4 {
		t.Fatalf("expected >= 4 wasm targets (wasi, wasip1, wasm, emscripten, emscripten-memory64), got %d", wasmCount)
	}
	t.Logf("validated %d target JSONs: %d embedded bare-metal, %d wasm, %d mixin fragments",
		len(files), embeddedCount, wasmCount, mixinCount)
}

func TestEmbeddedTargetMatrix_KeyPresetsAndWasmProfiles(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")

	cases := []struct {
		name         string
		wantTriple   string
		wantPtr      int64
		wantWord     int64
		wantEmbedded bool
		wantWasm     bool
		wantLibc     string
		wantTag      string
	}{
		{"cortex-m-qemu", "thumbv7m-unknown-unknown-eabi", 4, 4, true, false, "picolibc", "lm3s6965"},
		{"cortex-m-mps2", "thumbv7m-unknown-unknown-eabi", 4, 4, true, false, "picolibc", "mps2_an385"},
		{"cortex-m0", "thumbv6m-unknown-unknown-eabi", 4, 4, true, false, "picolibc", "cortexm"},
		{"cortex-m4", "thumbv7em-unknown-unknown-eabi", 4, 4, true, false, "picolibc", "cortexm"},
		{"cortex-m33", "thumbv8m.main-unknown-unknown-eabi", 4, 4, true, false, "picolibc", "cortexm"},
		{"riscv-qemu", "riscv32-unknown-none", 4, 4, true, false, "picolibc", "virt"},
		{"riscv64", "riscv64-unknown-none", 8, 8, true, false, "picolibc", "tinygo.riscv64"},
		{"k210", "riscv64-unknown-none", 8, 8, true, false, "picolibc", "k210"},
		{"esp32c3", "riscv32-esp-elf", 4, 4, true, false, "newlib-esp32", "esp32c3"},
		{"xiao-esp32c3", "riscv32-esp-elf", 4, 4, true, false, "newlib-esp32", "esp32c3"},
		{"avr", "avr", 2, 4, true, false, "picolibc", "avr"},
		{"atmega328p", "avr", 2, 4, true, false, "picolibc", "avr"},
		{"arduino", "avr", 2, 4, true, false, "picolibc", "arduino"},
		{"esp32", "xtensa", 4, 4, true, false, "newlib-esp32", "esp32"},
		{"nintendoswitch", "aarch64", 8, 8, true, false, "picolibc", "nintendoswitch"},
		{"wasi", "wasm32-unknown-wasip1", 4, 8, false, true, "", "llgo.wasm.wasi"},
		{"wasip1", "wasm32-unknown-wasip1", 4, 8, false, true, "", "llgo.wasm.wasi"},
		{"emscripten", "wasm32-unknown-emscripten", 4, 8, false, true, "", "llgo.wasm.emscripten"},
		{"emscripten-memory64", "wasm64-unknown-emscripten", 8, 8, false, true, "", "llgo.wasm.emscripten.memory64"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.ResolveWithTargetsDir("", "", tc.name, targetsDir)
			if err != nil {
				t.Fatalf("Resolve(%s): %v", tc.name, err)
			}
			if spec.EffectiveTriple() != tc.wantTriple {
				t.Errorf("EffectiveTriple = %q, want %q", spec.EffectiveTriple(), tc.wantTriple)
			}
			if spec.PtrSize() != tc.wantPtr || spec.WordSize() != tc.wantWord {
				t.Errorf("ptr/word = %d/%d, want %d/%d", spec.PtrSize(), spec.WordSize(), tc.wantPtr, tc.wantWord)
			}
			if spec.IsEmbedded() != tc.wantEmbedded || spec.IsWasm() != tc.wantWasm {
				t.Errorf("embedded=%v wasm=%v, want %v/%v", spec.IsEmbedded(), spec.IsWasm(), tc.wantEmbedded, tc.wantWasm)
			}
			if tc.wantLibc != "" && spec.Libc != tc.wantLibc {
				t.Errorf("Libc = %q, want %q", spec.Libc, tc.wantLibc)
			}
			if tc.wantTag != "" && !slices.Contains(spec.BuildTags, tc.wantTag) {
				t.Errorf("BuildTags = %v, missing %q", spec.BuildTags, tc.wantTag)
			}
		})
	}
}
