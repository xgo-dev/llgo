package cl_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/build"
)

// TestC3MainStackPanicEmu runs a deep main-fiber recursion that ends in a Go
// panic with the C3 6 KiB goroutine-stack configuration. The C3 flash target
// uses the same 6144-byte stack size in its net/http demo; the basic target
// here gives the emu suite a bootable image while still exercising the
// 6 KiB stack-size build path and the early-panic stack scan.
func TestC3MainStackPanicEmu(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	elfPath := buildESPEmuELFWithStack(t, esp32c3BasicTarget, "./_testgo/mainstack", t.TempDir(), 6144)
	raw := runEspEmuAnyExit(t, emu, esp32c3BasicTarget, flashImageForELF(t, esp32c3BasicTarget, elfPath))
	for _, want := range []string{
		"llgo panic: mainstack",
		"#0 pc=0x",
		"[panic-park] state frozen for JTAG attach",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("mainstack panic output missing %q\n%s", want, espOutputTail(raw))
		}
	}
}

func buildESPEmuELFWithStack(t *testing.T, tgt espEmuTarget, pkg, dir string, stack int64) string {
	t.Helper()
	elfPath := filepath.Join(dir, "app.elf")
	conf := build.NewDefaultConf(build.ModeBuild)
	conf.Target = tgt.target
	conf.OutFile = elfPath
	conf.PthreadStackSize = stack
	if _, err := build.Do([]string{pkg}, conf); err != nil {
		t.Fatalf("build %s failed: %v", pkg, err)
	}
	return elfPath
}

func flashImageForELF(t *testing.T, tgt espEmuTarget, elfPath string) string {
	t.Helper()
	imgPath := filepath.Join(t.TempDir(), "flash.bin")
	buildESPEmuFlashImage(t, tgt, elfPath, imgPath)
	return imgPath
}
