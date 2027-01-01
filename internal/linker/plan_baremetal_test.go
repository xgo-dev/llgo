package linker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestPlanLinkXtensaDirectLLDAndTripleNormalization(t *testing.T) {
	espBin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(espBin, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeClang := filepath.Join(espBin, "clang")
	fakeLLD := filepath.Join(espBin, "ld.lld")
	for _, p := range []string{fakeClang, fakeLLD} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	spec := &target.Spec{
		Name:      "esp32",
		GOOS:      "linux",
		GOARCH:    "arm",
		Triple:    "xtensa",
		CPU:       "esp32",
		Linker:    "ld.lld",
		BuildTags: []string{"xtensa", "baremetal", "esp32", "esp"},
		LDFlags:   []string{"--gc-sections"},
	}
	spec.Finalize()

	plan, err := PlanLink(Config{
		Target: spec,
		Tools:  &toolchain.NativeToolchain{EspClang: fakeClang},
		Output: "firmware.elf",
		Inputs: []Input{{Path: "main.o"}},
	})
	if err != nil {
		t.Fatalf("PlanLink(xtensa ld.lld): %v", err)
	}
	if plan.Tool != fakeLLD {
		t.Fatalf("Tool = %q, want sibling ld.lld %q", plan.Tool, fakeLLD)
	}
	assertContainsAll(t, plan.Args, "--gc-sections", "-o", "firmware.elf", "main.o")

	// When Linker is not ld.lld, clang driver fallback normalizes bare "xtensa".
	specDriver := *spec
	specDriver.Linker = ""
	specDriver.Finalize()
	planDriver, err := PlanLink(Config{
		Target: &specDriver,
		Tools:  &toolchain.NativeToolchain{EspClang: fakeClang},
		Output: "firmware.elf",
		Inputs: []Input{{Path: "main.o"}},
	})
	if err != nil {
		t.Fatalf("PlanLink(xtensa clang driver): %v", err)
	}
	if planDriver.Tool != fakeClang {
		t.Fatalf("Tool = %q, want %q", planDriver.Tool, fakeClang)
	}
	assertContainsAll(t, planDriver.Args, "--target=xtensa-esp32-elf", "-nostdlib")
}
