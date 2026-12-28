package linker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestEmbeddedScriptDefaultsWorkDirDefsymAndProvide(t *testing.T) {
	dir := t.TempDir()
	// Script references _stack_size (unassigned) and PROVIDE(_bootloader_size = 512).
	scriptText := `
MEMORY { FLASH (rx) : ORIGIN = 0, LENGTH = 0x8000 - _bootloader_size }
PROVIDE(_bootloader_size = 512);
SECTIONS { .stack : { . += _stack_size; } }
`
	if err := os.WriteFile(filepath.Join(dir, "board.ld"), []byte(scriptText), 0o644); err != nil {
		t.Fatal(err)
	}

	spec := &target.Spec{DefaultStackSize: 256}
	ldFlag := func(f string) string { return f }

	// 1. Relative script path must resolve against cfg.WorkDir (not process CWD),
	//    synthesize _stack_size, and NOT override PROVIDE(_bootloader_size = 512).
	args := appendEmbeddedScriptDefaults(nil, Config{Target: spec, WorkDir: dir}, []string{"board.ld"}, ldFlag)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--defsym=_stack_size=256") {
		t.Fatalf("expected --defsym=_stack_size=256, got %q", joined)
	}
	if strings.Contains(joined, "_bootloader_size") {
		t.Fatalf("must not override PROVIDE(_bootloader_size = 512), got %q", joined)
	}

	// 2. All --defsym forms suppress synthesized defaults.
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{"eq", []string{"--defsym=_stack_size=1024"}},
		{"split", []string{"--defsym", "_stack_size=1024"}},
		{"wl_eq", []string{"-Wl,--defsym=_stack_size=1024"}},
		{"wl_comma", []string{"-Wl,--defsym,_stack_size=1024"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := appendEmbeddedScriptDefaults(nil, Config{
				Target:     spec,
				WorkDir:    dir,
				ExtraFlags: tc.flags,
			}, []string{"board.ld"}, ldFlag)
			if len(got) != 0 {
				t.Fatalf("flags %v should suppress synthesized _stack_size, got %v", tc.flags, got)
			}
		})
	}
}
