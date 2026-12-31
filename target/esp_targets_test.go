package target_test

import (
	"os"
	"path/filepath"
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
}
