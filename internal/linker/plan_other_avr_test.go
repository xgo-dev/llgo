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

	// 3. Inline PROVIDE / assignment anywhere on a line suppresses defaults,
	//    while comments containing PROVIDE or symbol names are ignored.
	inlineScript := `
/* _bootloader_size = 0; PROVIDE(_stack_size = 999); */
// _stack_size = 999;
SECTIONS { PROVIDE(_bootloader_size = 512); .stack : { . += _stack_size; } }
`
	if err := os.WriteFile(filepath.Join(dir, "inline.ld"), []byte(inlineScript), 0o644); err != nil {
		t.Fatal(err)
	}
	inlineArgs := appendEmbeddedScriptDefaults(nil, Config{Target: spec, WorkDir: dir}, []string{"inline.ld"}, ldFlag)
	inlineJoined := strings.Join(inlineArgs, " ")
	if !strings.Contains(inlineJoined, "--defsym=_stack_size=256") {
		t.Fatalf("expected _stack_size default when only commented out, got %q", inlineJoined)
	}
	if strings.Contains(inlineJoined, "_bootloader_size") {
		t.Fatalf("inline PROVIDE(_bootloader_size = 512) must not be overridden, got %q", inlineJoined)
	}

	commentOnlyScript := `/* _stack_size _bootloader_size */`
	if err := os.WriteFile(filepath.Join(dir, "comment.ld"), []byte(commentOnlyScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := appendEmbeddedScriptDefaults(nil, Config{Target: spec, WorkDir: dir}, []string{"comment.ld"}, ldFlag); len(got) != 0 {
		t.Fatalf("comment-only symbol mentions must not trigger defaults, got %v", got)
	}

	// 4. Split ["--defsym", "k=v"] pairs must forward together through Clang driver as "-Wl,--defsym,k=v".
	gotDriver := appendTargetLDFlags(nil, []string{"--defsym", "_stack_size=256", "--defsym=_bootloader_size=0"}, false, true)
	wantDriver := []string{"-Wl,--defsym,_stack_size=256", "-Wl,--defsym=_bootloader_size=0"}
	if strings.Join(gotDriver, "|") != strings.Join(wantDriver, "|") {
		t.Fatalf("appendTargetLDFlags(driver) = %v, want %v", gotDriver, wantDriver)
	}
}
