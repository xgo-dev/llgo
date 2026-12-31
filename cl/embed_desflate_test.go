package cl_test

import (
	"debug/elf"
	"testing"
)

// TestDESFlateLazyTableEmu runs the baremetal DES/flate lazy-table fixture on
// the S3 emulator. The fixture checks the standard DES vector and a
// fixed-Huffman DEFLATE stream from several goroutines, exercising the
// sync.Once publication paths; the ELF check pins that the static 2 KiB
// tables were replaced by small pointer holders.
func TestDESFlateLazyTableEmu(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	elfPath := buildESPEmuELF(t, esp32s3ConsoleTarget, "./_testgo/desflate_lazy", t.TempDir())
	assertDESFlateLazyTableELF(t, elfPath)
	runESPEmuImage(t, emu, esp32s3ConsoleTarget, elfPath, []string{"desflate_lazy ok"})
}

func assertDESFlateLazyTableELF(t *testing.T, elfPath string) {
	t.Helper()
	f, err := elf.Open(elfPath)
	if err != nil {
		t.Fatalf("open %s: %v", elfPath, err)
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		t.Fatalf("read symbols from %s: %v", elfPath, err)
	}
	want := map[string]bool{
		"crypto/des.feistelBoxTable":              false,
		"compress/flate.fixedHuffmanDecoderTable": false,
	}
	for _, s := range syms {
		if _, ok := want[s.Name]; !ok {
			continue
		}
		want[s.Name] = true
		if s.Size > 64 {
			t.Errorf("%s has size %d; expected a small Once+pointer holder, not the static table", s.Name, s.Size)
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("missing %s in %s", name, elfPath)
		}
	}
}
