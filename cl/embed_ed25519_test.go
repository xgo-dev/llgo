package cl_test

import (
	"debug/elf"
	"testing"
)

// TestEd25519LazyTableEmu runs the baremetal Ed25519 lazy-basepoint-table
// fixture on the S3 emulator. The fixture signs the RFC 8032 vector 1 and
// verifies it from several goroutines, exercising the sync.Once publication
// path; the ELF check pins that the 38,400-byte static tables were replaced
// by the small Once+pointer holders (the lazy allocation itself happens at
// first use inside the fixture).
func TestEd25519LazyTableEmu(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	elfPath := buildESPEmuELF(t, esp32s3ConsoleTarget, "./_testgo/ed25519lazy", t.TempDir())
	assertEd25519LazyTableELF(t, elfPath)
	runESPEmuImage(t, emu, esp32s3ConsoleTarget, elfPath, []string{"ed25519lazy ok"})
}

func assertEd25519LazyTableELF(t *testing.T, elfPath string) {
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
	const prefix = "crypto/internal/fips140/edwards25519."
	want := map[string]bool{
		prefix + "basepointTablePrecomp":    false,
		prefix + "basepointNafTablePrecomp": false,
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
