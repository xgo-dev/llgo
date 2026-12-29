package dag

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestBuildNativeUnitClangArgsFiltersCOnlyFlagsForAsm(t *testing.T) {
	spec, err := target.Resolve("", "", "bluepill")
	if err != nil {
		t.Fatalf("target.Resolve(bluepill): %v", err)
	}

	asmArgs := buildNativeUnitClangArgs(spec, nil, "stm32f103.s", "stm32f103.s.o", []string{"-x", "assembler"}, false)
	for _, forbidden := range []string{
		"-Werror",
		"-fshort-enums",
		"-fomit-frame-pointer",
		"-fno-exceptions",
		"-fno-unwind-tables",
		"-ffunction-sections",
		"-fdata-sections",
		"-ffreestanding",
	} {
		if slices.Contains(asmArgs, forbidden) {
			t.Errorf("asm clang args unexpectedly kept C-only flag %q: %v", forbidden, asmArgs)
		}
	}
	if !slices.Contains(asmArgs, "-mfloat-abi=soft") {
		t.Errorf("asm clang args missing -mfloat-abi=soft: %v", asmArgs)
	}

	cArgs := buildNativeUnitClangArgs(spec, nil, "helper.c", "helper.c.o", nil, false)
	for _, want := range []string{"-ffreestanding", "-Werror", "-fshort-enums", "-mfloat-abi=soft"} {
		if !slices.Contains(cArgs, want) {
			t.Errorf("C clang args missing %q: %v", want, cArgs)
		}
	}

	avrSpec, err := target.Resolve("", "", "atmega328p")
	if err != nil {
		t.Fatalf("target.Resolve(atmega328p): %v", err)
	}
	cgoArgs := buildCgoPreambleClangArgs(avrSpec, nil, "preamble.c", "preamble.o", nil)
	for _, want := range []string{"--target=avr", "-mmcu=atmega328p", "-ffreestanding"} {
		if !slices.Contains(cgoArgs, want) {
			t.Errorf("CGo preamble args for AVR missing %q: %v", want, cgoArgs)
		}
	}
}

func TestDigestTargetExtraIncludesInvalidatesOnIncludedEdit(t *testing.T) {
	dir := t.TempDir()
	incPath := filepath.Join(dir, "common.S")
	mainPath := filepath.Join(dir, "boot.S")

	if err := os.WriteFile(incPath, []byte(".word 0x1111\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainSrc := []byte("#include \"common.S\"\n")
	if err := os.WriteFile(mainPath, mainSrc, 0o644); err != nil {
		t.Fatal(err)
	}

	d1 := digestTargetExtraIncludes(mainPath, mainSrc, "")
	if d1 == ([32]byte{}) {
		t.Fatal("expected non-zero include digest for #include \"common.S\"")
	}

	if err := os.WriteFile(incPath, []byte(".word 0x2222\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d2 := digestTargetExtraIncludes(mainPath, mainSrc, "")
	if d1 == d2 {
		t.Fatal("editing included assembly file did not change include digest")
	}

	// Verify GNU `.include "..."` is also tracked recursively.
	gnuPath := filepath.Join(dir, "vec.s")
	gnuSrc := []byte(".include \"common.S\"\n")
	if err := os.WriteFile(gnuPath, gnuSrc, 0o644); err != nil {
		t.Fatal(err)
	}
	d3 := digestTargetExtraIncludes(gnuPath, gnuSrc, "")
	if d3 != d2 {
		t.Fatalf("expected matching include digest for .include \"common.S\"")
	}
}
