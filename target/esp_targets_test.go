package target_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestESPTargetsBringUpMatrix(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")
	names := []string{
		"esp32c3", "esp32c3-flash", "esp32c3-flash-basic", "esp32c3-emu",
		"esp32s3", "esp32s3-psram",
		"esp32s31", "esp32s31-flash", "esp32s31-f", "esp32s31-f-flash",
		"esp32s31-flash-radio", "esp32s31-f-flash-radio",
	}
	// GOARCH names the CPU family so GOROOT file selection and arch build
	// tags line up with the codegen triple (legacy TinyGo JSONs used "arm").
	wantGOARCH := map[string]string{
		"esp32c3": "riscv32", "esp32c3-flash": "riscv32", "esp32c3-flash-basic": "riscv32", "esp32c3-emu": "riscv32",
		"esp32s3": "xtensa", "esp32s3-psram": "xtensa",
		"esp32s31": "riscv32", "esp32s31-flash": "riscv32", "esp32s31-f": "riscv32", "esp32s31-f-flash": "riscv32",
		"esp32s31-flash-radio": "riscv32", "esp32s31-f-flash-radio": "riscv32",
		"esp32": "xtensa",
	}
	for _, name := range names {
		spec, err := target.ResolveWithTargetsDir("", "", name, targetsDir)
		if err != nil {
			t.Errorf("Resolve(%s): %v", name, err)
			continue
		}
		if !spec.IsBareMetal() {
			t.Errorf("%s: IsBareMetal = false", name)
		}
		if spec.GOARCH != wantGOARCH[name] {
			t.Errorf("%s: GOARCH = %q, want %q", name, spec.GOARCH, wantGOARCH[name])
		}
		if slices.Contains(spec.BuildTags, "arm") {
			t.Errorf("%s: stale arm build tag leaked into %v", name, spec.BuildTags)
		}
		for _, tag := range spec.BuildTags {
			if tag == "llgo.baremetal.fiber" || tag == "llgo.baremetal.stdio" {
				t.Errorf("%s: obsolete build tag %q", name, tag)
			}
		}
		if spec.LinkerScript == "" {
			t.Errorf("%s: empty linker script", name)
			continue
		}
		if _, err := os.Stat(filepath.Join(targetsDir, filepath.Base(spec.LinkerScript))); err != nil {
			// Linker scripts may be in targets/ directly; resolve by repo path.
			path := spec.LinkerScript
			if !filepath.IsAbs(path) {
				path = filepath.Join("..", path)
			}
			if _, err := os.Stat(path); err != nil {
				t.Errorf("%s: linker script %q not found: %v", name, spec.LinkerScript, err)
			}
		}
		for _, ef := range spec.ExtraFiles {
			path := ef
			if !filepath.IsAbs(path) {
				path = filepath.Join("..", path)
			}
			if _, err := os.Stat(path); err != nil {
				t.Errorf("%s: extra file %q not found: %v", name, ef, err)
			}
		}
	}

	s3, err := target.ResolveWithTargetsDir("", "", "esp32s3", targetsDir)
	if err != nil {
		t.Fatal(err)
	}
	if s3.Scheduler != "tasks" {
		t.Errorf("esp32s3 scheduler = %q, want tasks", s3.Scheduler)
	}
	psram, err := target.ResolveWithTargetsDir("", "", "esp32s3-psram", targetsDir)
	if err != nil {
		t.Fatal(err)
	}
	if psram.FlashSize != 16 || psram.FormatDetail() != "16" {
		t.Errorf("esp32s3-psram flash-size/detail = %d/%q, want 16/16", psram.FlashSize, psram.FormatDetail())
	}

	// The dev tree's direct-ROM esp32c3-flash target keeps its own script;
	// the bootloader-based flash layout lives under esp32c3-flash-basic.
	c3Flash, err := target.ResolveWithTargetsDir("", "", "esp32c3-flash", targetsDir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(c3Flash.LinkerScript, "targets/esp32c3-flash.ld") || c3Flash.BinaryFormat != "esp32c3-flash" {
		t.Errorf("esp32c3-flash = (script=%q, format=%q), want dev direct-ROM target", c3Flash.LinkerScript, c3Flash.BinaryFormat)
	}
	c3Basic, err := target.ResolveWithTargetsDir("", "", "esp32c3-flash-basic", targetsDir)
	if err != nil {
		t.Fatal(err)
	}
	if c3Basic.FlashSize != 4 || c3Basic.FormatDetail() != "4" {
		t.Errorf("esp32c3-flash-basic flash-size/detail = %d/%q, want 4/4", c3Basic.FlashSize, c3Basic.FormatDetail())
	}
}

// The S3 stackless runtime nests synchronous C->Go callback steps when
// concurrent goroutines block in lwIP. Keep the S3 linker layouts at the 32K
// stack budget validated against concurrent stdlib net/http clients.
func TestESPS3StackBudgetForNestedCallbacks(t *testing.T) {
	for _, script := range []string{"esp32s3.memory.ld", "esp32s3-psram-flash.memory.ld"} {
		body, err := os.ReadFile(filepath.Join("..", "targets", script))
		if err != nil {
			t.Fatalf("read %s: %v", script, err)
		}
		if !strings.Contains(string(body), "STACK_SIZE = 32K;") {
			t.Errorf("%s does not set STACK_SIZE = 32K", script)
		}
	}
}

// S31 flash images share the same stackless runtime; bounded nested C->Go
// stepping lets the default stack drop back to 16K.
func TestESPS31StackBudgetForNestedCallbacks(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "targets", "esp32s31-flash.app.elf.ld"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "PROVIDE(STACK_SIZE = 16K);") {
		t.Errorf("esp32s31-flash.app.elf.ld does not provide STACK_SIZE = 16K")
	}
	for _, name := range []string{"esp32s31-flash.json", "esp32s31-f-flash.json"} {
		meta, err := os.ReadFile(filepath.Join("..", "targets", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !strings.Contains(string(meta), "\"default-stack-size\": 16384,") {
			t.Errorf("%s default-stack-size does not match the 16K stack", name)
		}
	}
}

// S31 radio targets keep the full 144 KiB OSAL/coex arena and use 16K stack.
func TestESPS31RadioStackFitsArena(t *testing.T) {
	for _, name := range []string{"esp32s31-f-flash-radio.memory.ld", "esp32s31-flash-radio.memory.ld"} {
		body, err := os.ReadFile(filepath.Join("..", "targets", name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "STACK_SIZE = 16K;") {
			t.Errorf("%s does not set STACK_SIZE = 16K", name)
		}
		if !strings.Contains(string(body), "S31_OSAL_ARENA_RESERVE = 86016;") {
			t.Errorf("%s does not keep S31_OSAL_ARENA_RESERVE = 86016", name)
		}
	}
}
