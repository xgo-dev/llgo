package linker

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestPlanLinkPreserveDebugWithStripAndDarwinMapFile(t *testing.T) {
	// Darwin direct ld: Strip + PreserveDebug emits -x WITHOUT -S, and -map canonicalizes.
	d1, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		Tools:         &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
		Output:        "/tmp/a",
		Inputs:        []Input{{Path: "main.o"}},
		Strip:         true,
		PreserveDebug: true,
		MapFile:       "/tmp/run1/out.map",
	})
	if err != nil {
		t.Fatalf("PlanLink darwin preserve debug: %v", err)
	}
	if !slices.Contains(d1.Args, "-x") || slices.Contains(d1.Args, "-S") {
		t.Fatalf("darwin Strip+PreserveDebug args = %v, want -x without -S", d1.Args)
	}
	assertContainsSeq(t, d1.Args, "-map", "/tmp/run1/out.map")

	d2, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		Tools:         &toolchain.NativeToolchain{SDKPath: "/SDKs/MacOSX.sdk"},
		Output:        "/tmp/b",
		Inputs:        []Input{{Path: "main.o"}},
		Strip:         true,
		PreserveDebug: true,
		MapFile:       "/tmp/run2/other.map",
	})
	if err != nil {
		t.Fatalf("PlanLink darwin map2: %v", err)
	}
	if ConfigDigest(d1) != ConfigDigest(d2) {
		t.Fatal("ConfigDigest must ignore transient MapFile paths")
	}

	// Linux clang driver: Strip + PreserveDebug emits -Wl,-x WITHOUT -Wl,-s or -Wl,-S.
	lin, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		Tools:         &toolchain.NativeToolchain{Clang: "/usr/bin/clang", Linker: "ld.lld"},
		Output:        "/tmp/app",
		Inputs:        []Input{{Path: "main.o"}},
		Strip:         true,
		PreserveDebug: true,
	})
	if err != nil {
		t.Fatalf("PlanLink linux preserve debug: %v", err)
	}
	if !slices.Contains(lin.Args, "-Wl,-x") || slices.Contains(lin.Args, "-Wl,-s") || slices.Contains(lin.Args, "-Wl,-S") {
		t.Fatalf("linux Strip+PreserveDebug args = %v, want -Wl,-x without -Wl,-s/-Wl,-S", lin.Args)
	}

	// Windows lld-link: Strip + PreserveDebug omits /DEBUG:NONE.
	win, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "windows", GOARCH: "amd64"},
		Output:        "app.exe",
		Inputs:        []Input{{Path: "main.obj"}},
		Strip:         true,
		PreserveDebug: true,
	})
	if err != nil {
		t.Fatalf("PlanLink windows preserve debug: %v", err)
	}
	if slices.Contains(win.Args, "/DEBUG:NONE") {
		t.Fatalf("windows Strip+PreserveDebug unexpectedly emitted /DEBUG:NONE: %v", win.Args)
	}

	// Wasm: Strip + PreserveDebug omits --strip-all and --strip-debug, enables
	// post-link custom "name" stripping, and changes ConfigDigest.
	wasm, err := PlanLink(Config{
		Target:        &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
		Output:        "app.wasm",
		Inputs:        []Input{{Path: "main.o"}},
		Strip:         true,
		PreserveDebug: true,
	})
	if err != nil {
		t.Fatalf("PlanLink wasm preserve debug: %v", err)
	}
	if slices.Contains(wasm.Args, "--strip-all") || slices.Contains(wasm.Args, "--strip-debug") {
		t.Fatalf("wasm Strip+PreserveDebug unexpectedly emitted strip flag: %v", wasm.Args)
	}
	if !wasm.stripWasmNames {
		t.Fatal("wasm Strip+PreserveDebug must set stripWasmNames=true")
	}
	wasmPlain, err := PlanLink(Config{
		Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
		Output: "app.wasm",
		Inputs: []Input{{Path: "main.o"}},
	})
	if err != nil {
		t.Fatalf("PlanLink wasm plain: %v", err)
	}
	if wasmPlain.stripWasmNames {
		t.Fatal("plain wasm plan unexpectedly set stripWasmNames=true")
	}
	if ConfigDigest(wasm) == ConfigDigest(wasmPlain) {
		t.Fatal("ConfigDigest must distinguish Wasm Strip+PreserveDebug from unstripped Wasm")
	}
}

func makeTestWasmSection(id byte, payload []byte) []byte {
	var buf []byte
	buf = append(buf, id)
	buf = binary.AppendUvarint(buf, uint64(len(payload)))
	return append(buf, payload...)
}

func makeTestWasmCustomSection(name string, data []byte) []byte {
	var payload []byte
	payload = binary.AppendUvarint(payload, uint64(len(name)))
	payload = append(payload, name...)
	payload = append(payload, data...)
	return makeTestWasmSection(0, payload)
}

func TestStripWasmNameSectionPreservesDWARFAndCustomSections(t *testing.T) {
	codeSec := makeTestWasmSection(10, []byte{0x01, 0x02, 0x00, 0x0b})
	nameSec := makeTestWasmCustomSection("name", []byte{0x01, 0x04, 'm', 'a', 'i', 'n'})
	dwarfInfo := makeTestWasmCustomSection(".debug_info", []byte("dwarf-payload"))
	srcMap := makeTestWasmCustomSection("sourceMappingURL", []byte("app.wasm.map"))
	producers := makeTestWasmCustomSection("producers", []byte("llgo"))

	var raw []byte
	raw = append(raw, wasmBinaryHeader...)
	raw = append(raw, codeSec...)
	raw = append(raw, nameSec...)
	raw = append(raw, dwarfInfo...)
	raw = append(raw, srcMap...)
	raw = append(raw, producers...)

	stripped, changed, err := stripWasmNameSection(raw)
	if err != nil {
		t.Fatalf("stripWasmNameSection: %v", err)
	}
	if !changed {
		t.Fatal("expected stripWasmNameSection to report changed=true")
	}
	var want []byte
	want = append(want, wasmBinaryHeader...)
	want = append(want, codeSec...)
	want = append(want, dwarfInfo...)
	want = append(want, srcMap...)
	want = append(want, producers...)
	if !bytes.Equal(stripped, want) {
		t.Fatalf("stripped wasm mismatch:\ngot:  %x\nwant: %x", stripped, want)
	}

	// Stripping a binary with no name section is a clean no-op.
	again, changed2, err := stripWasmNameSection(stripped)
	if err != nil || changed2 || !bytes.Equal(again, stripped) {
		t.Fatalf("second strip = (changed=%v, err=%v), want no-op", changed2, err)
	}

	// Malformed header fails cleanly.
	if _, _, err := stripWasmNameSection([]byte("not-wasm")); err == nil {
		t.Fatal("expected error for invalid wasm header")
	}
}
