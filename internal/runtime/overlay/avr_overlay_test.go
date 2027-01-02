package overlay_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func TestAVRRuntimeOverlaySelectionAndMemoryABI(t *testing.T) {
	if !overlay.IsProtectedBuildTag("avr") {
		t.Fatal("IsProtectedBuildTag(\"avr\") = false, want true")
	}

	avrSpec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve(atmega328p): %v", err)
	}
	avrPS, err := overlay.Resolve("runtime", overlay.Config{
		Target:    avrSpec,
		GoMinor:   26,
		GCProfile: "nogc",
		Scheduler: "none",
	})
	if err != nil {
		t.Fatalf("Resolve(atmega328p): %v", err)
	}
	avrNames := sourceNames(avrPS)
	for _, want := range []string{"os_baremetal_avr.go", "freestanding_zero_avr.go", "freestanding_typelinks_stub.go", "baremetal_typelinks_avr.go"} {
		if !slices.Contains(avrNames, want) {
			t.Errorf("atmega328p runtime overlay missing %s", want)
		}
	}
	for _, forbid := range []string{"os_baremetal_other.go", "freestanding_zero_default.go", "typelinks.go"} {
		if slices.Contains(avrNames, forbid) {
			t.Errorf("atmega328p runtime overlay must not include %s", forbid)
		}
	}
	var avrMemSrc string
	for _, sf := range avrPS.Sources {
		if sf.Name == "os_baremetal_avr.go" {
			avrMemSrc = string(sf.Src)
			break
		}
	}
	for _, sig := range []string{
		"func bmMemcpy(dst, src unsafe.Pointer, n uint16)",
		"func bmMemmove(dst, src unsafe.Pointer, n uint16)",
		"func bmMemset(dst unsafe.Pointer, c int16, n uint16)",
	} {
		if !strings.Contains(avrMemSrc, sig) {
			t.Errorf("os_baremetal_avr.go missing AVR 16-bit C ABI signature %q", sig)
		}
	}

	// Non-AVR bare-metal board keeps 4096B fallback heap, 1024B fsZeroVal, and uintptr/int32 C.mem*.
	armSpec, err := target.Resolve("", "", "bluepill")
	if err != nil {
		t.Fatalf("target.Resolve(bluepill): %v", err)
	}
	armPS, err := overlay.Resolve("runtime", overlay.Config{
		Target:    armSpec,
		GoMinor:   26,
		GCProfile: "nogc",
		Scheduler: "none",
	})
	if err != nil {
		t.Fatalf("Resolve(bluepill): %v", err)
	}
	armNames := sourceNames(armPS)
	for _, want := range []string{"os_baremetal_other.go", "freestanding_zero_default.go"} {
		if !slices.Contains(armNames, want) {
			t.Errorf("bluepill runtime overlay missing %s", want)
		}
	}
	for _, forbid := range []string{"os_baremetal_avr.go", "freestanding_zero_avr.go"} {
		if slices.Contains(armNames, forbid) {
			t.Errorf("bluepill runtime overlay must not include %s", forbid)
		}
	}

	// Wasm keeps 1024B fsZeroVal (freestanding_zero_default.go).
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}
	wasmPS, err := overlay.Resolve("runtime", overlay.Config{
		Target:  wasmSpec,
		GoMinor: 26,
	})
	if err != nil {
		t.Fatalf("Resolve(wasip1/wasm): %v", err)
	}
	wasmNames := sourceNames(wasmPS)
	if !slices.Contains(wasmNames, "freestanding_zero_default.go") || slices.Contains(wasmNames, "freestanding_zero_avr.go") {
		t.Errorf("wasip1/wasm runtime overlay must select freestanding_zero_default.go only")
	}
}
