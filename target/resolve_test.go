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

func TestResolveDiamondInheritanceDeduplicatesParentAndSlashPaths(t *testing.T) {
	dir := t.TempDir()
	// Diamond: leaf -> [left, right], both -> base.
	// Base slices (build-tags, cflags, ldflags, serial-port) must appear ONCE.
	files := map[string]string{
		"base.json":  `{"llvm-target": "riscv32-unknown-elf", "build-tags": ["base"], "cflags": ["-DBASE"], "ldflags": ["-Lbase"], "serial-port": ["1111:2222"]}`,
		"left.json":  `{"inherits": ["base"], "build-tags": ["left"], "cflags": ["-DLEFT"]}`,
		"right.json": `{"inherits": ["base"], "build-tags": ["right"], "ldflags": ["-Lright"]}`,
		"leaf.json":  `{"inherits": ["left", "right"], "build-tags": ["leaf"], "serial-port": ["3333:4444"]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	spec, err := target.ResolveWithTargetsDir("", "", "leaf", dir)
	if err != nil {
		t.Fatalf("Resolve diamond failed: %v", err)
	}
	count := func(s []string, want string) int {
		n := 0
		for _, v := range s {
			if v == want {
				n++
			}
		}
		return n
	}
	if count(spec.BuildTags, "base") != 1 || count(spec.CFlags, "-DBASE") != 1 ||
		count(spec.LDFlags, "-Lbase") != 1 || count(spec.SerialPort, "1111:2222") != 1 {
		t.Fatalf("diamond ancestor applied more than once: tags=%v cflags=%v ldflags=%v serial=%v",
			spec.BuildTags, spec.CFlags, spec.LDFlags, spec.SerialPort)
	}

	// Slash-separated relative path without ".json" suffix should resolve via path detection.
	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "custom.json"), []byte(`{"inherits": ["base"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	spec2, err := target.ResolveWithTargetsDir("", "", "sub/custom.json", dir)
	if err != nil {
		t.Fatalf("Resolve slash-separated path failed: %v", err)
	}
	if !slices.Contains(spec2.BuildTags, "base") {
		t.Fatalf("slash-separated path lost inherited base tags: %v", spec2.BuildTags)
	}
}

func TestEffectiveTripleAndFreeBSDCaps(t *testing.T) {
	cases := []struct {
		spec target.Spec
		want string
	}{
		{target.Spec{GOOS: "darwin", GOARCH: "arm64"}, "aarch64-apple-macosx"},
		{target.Spec{GOOS: "linux", GOARCH: "386"}, "i686-unknown-linux-gnu"},
		{target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, "wasm32-unknown-wasip1"},
		{target.Spec{GOOS: "js", GOARCH: "wasm", WasmProfile: "j64", WasmProvider: "emscripten"}, "wasm64-unknown-emscripten"},
		{target.Spec{GOOS: "js", GOARCH: "wasm"}, "wasm32-unknown-unknown"},
		{target.Spec{GOOS: "freebsd", GOARCH: "amd64"}, "x86_64-unknown-freebsd"},
		{target.Spec{Triple: "thumbv7em-none-eabihf"}, "thumbv7em-none-eabihf"},
	}
	for _, tc := range cases {
		if got := tc.spec.EffectiveTriple(); got != tc.want {
			t.Errorf("EffectiveTriple(%+v) = %q, want %q", tc.spec, got, tc.want)
		}
	}
	fb, err := target.Resolve("freebsd", "amd64", "")
	if err != nil {
		t.Fatalf("Resolve(freebsd/amd64): %v", err)
	}
	wantCaps := target.CapELF | target.CapDwarfEH | target.CapNativeGoGC | target.CapX86_64
	if !fb.Caps().Has(wantCaps) {
		t.Fatalf("freebsd/amd64 caps = %v, want %v", fb.Caps(), wantCaps)
	}
}
