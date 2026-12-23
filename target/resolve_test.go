package target_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestResolveNativeTargets(t *testing.T) {
	cases := []struct {
		goos, goarch string
		wantPtr      int64
		wantWord     int64
		wantCap      target.Caps
	}{
		{"darwin", "arm64", 8, 8, target.CapDarwin | target.CapMachO | target.CapAArch64 | target.CapDwarfEH},
		{"linux", "amd64", 8, 8, target.CapLinux | target.CapELF | target.CapX86_64 | target.CapSysVAmd64 | target.CapDwarfEH},
		{"linux", "386", 4, 4, target.CapLinux | target.CapELF | target.CapX86_32},
		{"windows", "386", 4, 4, target.CapWindows | target.CapCOFF | target.CapX86_32},
		{"windows", "amd64", 8, 8, target.CapWindows | target.CapCOFF | target.CapX86_64},
		{"wasip1", "wasm", 4, 8, target.CapWasm},
	}
	for _, tc := range cases {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatalf("Resolve(%s, %s): %v", tc.goos, tc.goarch, err)
		}
		if spec.PtrSize() != tc.wantPtr || spec.WordSize() != tc.wantWord {
			t.Errorf("Resolve(%s, %s): ptr/word = %d/%d, want %d/%d",
				tc.goos, tc.goarch, spec.PtrSize(), spec.WordSize(), tc.wantPtr, tc.wantWord)
		}
		if spec.Caps()&tc.wantCap != tc.wantCap {
			t.Errorf("Resolve(%s, %s): caps = %#x, missing %#x", tc.goos, tc.goarch, spec.Caps(), tc.wantCap)
		}
	}
}

func TestResolveNamedTargetsFromRepo(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")

	wasi, err := target.ResolveWithTargetsDir("", "", "wasi", targetsDir)
	if err != nil {
		t.Fatalf("Resolve wasi: %v", err)
	}
	if !wasi.IsWasm() || wasi.PtrSize() != 4 || wasi.WordSize() != 8 || wasi.WasmProvider != "wasi" {
		t.Fatalf("wasi spec mismatch: %+v info=%+v", wasi, wasi.Info())
	}

	j64, err := target.ResolveWithTargetsDir("", "", "emscripten-memory64", targetsDir)
	if err != nil {
		t.Fatalf("Resolve emscripten-memory64: %v", err)
	}
	if !j64.IsWasm() || j64.PtrSize() != 8 || j64.WordSize() != 8 || j64.WasmProfile != "j64" {
		t.Fatalf("j64 spec mismatch: %+v info=%+v", j64, j64.Info())
	}

	m5, err := target.ResolveWithTargetsDir("", "", "m5stamp-c3", targetsDir)
	if err != nil {
		t.Fatalf("Resolve m5stamp-c3: %v", err)
	}
	if !m5.IsEmbedded() || m5.PtrSize() != 4 || m5.WordSize() != 4 {
		t.Fatalf("m5stamp-c3 spec mismatch: embedded=%v ptr=%d word=%d", m5.IsEmbedded(), m5.PtrSize(), m5.WordSize())
	}
	if !slices.Contains(m5.SerialPort, "303a:1001") || !slices.Contains(m5.SerialPort, "1a86:55d4") {
		t.Fatalf("m5stamp-c3 lost inherited serial ports: %v", m5.SerialPort)
	}
}

func TestResolveAllCheckedInBoardJSONs(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")
	files, err := filepath.Glob(filepath.Join(targetsDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("expected checked-in targets/*.json files")
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		spec, err := target.ResolveWithTargetsDir("", "", name, targetsDir)
		if err != nil {
			t.Errorf("Resolve(%s): %v", name, err)
			continue
		}
		if spec.PtrSize() == 0 || spec.WordSize() == 0 {
			t.Errorf("Resolve(%s): invalid ABI info %+v", name, spec.Info())
		}
	}
}

func TestResolveRejectsCyclicInheritance(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(`{"inherits": ["b"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.json"), []byte(`{"inherits": ["a"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := target.ResolveWithTargetsDir("", "", "a", dir); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("expected cyclic inheritance error, got %v", err)
	}
}
