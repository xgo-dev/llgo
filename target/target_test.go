package target

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDecodeAllCheckedInTargetJSONs(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "targets", "*.json"))
	if err != nil {
		t.Fatalf("glob targets/*.json: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("expected checked-in targets/*.json files")
	}

	var resetTrue, resetFalse, wasmWithProvider int
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		j, err := DecodeJSON(raw)
		if err != nil {
			t.Errorf("decode %s failed: %v", filepath.Base(f), err)
			continue
		}
		if j.Flash1200BpsReset != nil {
			if *j.Flash1200BpsReset {
				resetTrue++
			} else {
				resetFalse++
			}
		}
		if j.WasmProvider != "" {
			wasmWithProvider++
		}
	}
	if resetTrue == 0 || resetFalse == 0 {
		t.Fatalf("expected both true and false flash-1200-bps-reset boards, got true=%d false=%d", resetTrue, resetFalse)
	}
	if wasmWithProvider == 0 {
		t.Fatal("expected at least one checked-in Wasm target with wasm-provider")
	}
}

func TestJSONInheritanceFalseOverrideAndWasmProvider(t *testing.T) {
	parent, err := DecodeJSON([]byte(`{
		"flash-1200-bps-reset": "true",
		"rp2040-boot-patch": true,
		"wasm-profile": "j32",
		"wasm-provider": "emscripten"
	}`))
	if err != nil {
		t.Fatalf("decode parent: %v", err)
	}

	childInherit, err := DecodeJSON([]byte(`{
		"wasm-provider": "gojs"
	}`))
	if err != nil {
		t.Fatalf("decode childInherit: %v", err)
	}

	var inherited Spec
	parent.ApplyTo(&inherited)
	childInherit.ApplyTo(&inherited)
	if !inherited.Flash1200BpsReset {
		t.Fatal("expected omitted flash-1200-bps-reset to inherit true from parent")
	}
	if !inherited.RP2040BootPatch {
		t.Fatal("expected omitted rp2040-boot-patch to inherit true from parent")
	}
	if inherited.WasmProfile != "j32" || inherited.WasmProvider != "gojs" {
		t.Fatalf("expected wasm-profile=j32 and wasm-provider=gojs, got profile=%q provider=%q",
			inherited.WasmProfile, inherited.WasmProvider)
	}

	childFalseOverride, err := DecodeJSON([]byte(`{
		"flash-1200-bps-reset": "false",
		"rp2040-boot-patch": false
	}`))
	if err != nil {
		t.Fatalf("decode childFalseOverride: %v", err)
	}

	var overridden Spec
	parent.ApplyTo(&overridden)
	childFalseOverride.ApplyTo(&overridden)
	if overridden.Flash1200BpsReset {
		t.Fatal("expected explicit \"false\" flash-1200-bps-reset to override inherited true")
	}
	if overridden.RP2040BootPatch {
		t.Fatal("expected explicit false rp2040-boot-patch to override inherited true")
	}
}

func TestJSONWasmMemoryZeroInheritsParent(t *testing.T) {
	parent, err := DecodeJSON([]byte(`{
		"wasm-initial-memory": 16777216,
		"wasm-max-memory": 134217728,
		"wasm-stack-size": 65536
	}`))
	if err != nil {
		t.Fatalf("decode parent: %v", err)
	}
	childExplicitZero, err := DecodeJSON([]byte(`{
		"wasm-initial-memory": 0,
		"wasm-max-memory": 0,
		"wasm-stack-size": 0
	}`))
	if err != nil {
		t.Fatalf("decode child: %v", err)
	}

	var merged Spec
	parent.ApplyTo(&merged)
	childExplicitZero.ApplyTo(&merged)
	if merged.WasmInitialMemory != 16777216 {
		t.Fatalf("WasmInitialMemory = %d, want 16777216", merged.WasmInitialMemory)
	}
	if merged.WasmMaxMemory != 134217728 {
		t.Fatalf("WasmMaxMemory = %d, want 134217728 (128 MiB)", merged.WasmMaxMemory)
	}
	if merged.WasmStackSize != 65536 {
		t.Fatalf("WasmStackSize = %d, want 65536", merged.WasmStackSize)
	}
}

func TestJSONInheritanceAppendsDeviceSlicesM5StampC3(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")
	var resolve func(name string, dst *Spec) error
	resolve = func(name string, dst *Spec) error {
		raw, err := os.ReadFile(filepath.Join(targetsDir, name+".json"))
		if err != nil {
			return err
		}
		j, err := DecodeJSON(raw)
		if err != nil {
			return err
		}
		for _, parent := range j.Inherits {
			if err := resolve(parent, dst); err != nil {
				return err
			}
		}
		j.ApplyTo(dst)
		return nil
	}

	var m5 Spec
	if err := resolve("m5stamp-c3", &m5); err != nil {
		t.Fatalf("resolve m5stamp-c3 inheritance chain: %v", err)
	}
	if !slices.Contains(m5.SerialPort, "303a:1001") {
		t.Fatalf("m5stamp-c3 lost parent esp32c3 serial-port 303a:1001: got %v", m5.SerialPort)
	}
	if !slices.Contains(m5.SerialPort, "1a86:55d4") {
		t.Fatalf("m5stamp-c3 missing own serial-port 1a86:55d4: got %v", m5.SerialPort)
	}

	// Verify GDB and MSDVolumeName also append rather than replace.
	parent, err := DecodeJSON([]byte(`{
		"gdb": ["arm-none-eabi-gdb"],
		"msd-volume-name": ["PARENTBOOT"]
	}`))
	if err != nil {
		t.Fatalf("decode parent: %v", err)
	}
	child, err := DecodeJSON([]byte(`{
		"gdb": ["gdb-multiarch"],
		"msd-volume-name": ["CHILDBOOT"]
	}`))
	if err != nil {
		t.Fatalf("decode child: %v", err)
	}
	var merged Spec
	parent.ApplyTo(&merged)
	child.ApplyTo(&merged)
	if !slices.Equal(merged.GDB, []string{"arm-none-eabi-gdb", "gdb-multiarch"}) {
		t.Fatalf("GDB = %v, want appended slice", merged.GDB)
	}
	if !slices.Equal(merged.MSDVolumeName, []string{"PARENTBOOT", "CHILDBOOT"}) {
		t.Fatalf("MSDVolumeName = %v, want appended slice", merged.MSDVolumeName)
	}
}

func TestDecodeJSONRejectsTrailingData(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"trailing garbage", `{"cpu":"generic"} broken`},
		{"concatenated objects", `{"cpu":"generic"}{"cpu":"cortex-m4"}`},
	}
	for _, tc := range cases {
		if _, err := DecodeJSON([]byte(tc.raw)); err == nil {
			t.Errorf("%s: expected DecodeJSON to fail, got nil error", tc.name)
		}
	}
}

func TestJSONCRTModeAndWindowsCRTInheritance(t *testing.T) {
	parent, err := DecodeJSON([]byte(`{
		"crt-mode": "system",
		"windows-crt": "static"
	}`))
	if err != nil {
		t.Fatalf("decode parent: %v", err)
	}
	child, err := DecodeJSON([]byte(`{
		"crt-mode": "host-owned",
		"windows-crt": "dynamic"
	}`))
	if err != nil {
		t.Fatalf("decode child: %v", err)
	}
	var spec Spec
	parent.ApplyTo(&spec)
	if spec.CRTMode != "system" || spec.WindowsCRT != "static" {
		t.Fatalf("parent ApplyTo = (%q, %q), want (system, static)", spec.CRTMode, spec.WindowsCRT)
	}
	child.ApplyTo(&spec)
	if spec.CRTMode != "host-owned" || spec.WindowsCRT != "dynamic" {
		t.Fatalf("child ApplyTo = (%q, %q), want (host-owned, dynamic)", spec.CRTMode, spec.WindowsCRT)
	}
}

func TestSpecIsWasmAndUsesDwarfEHNilAndUnfinalized(t *testing.T) {
	var nilSpec *Spec
	if nilSpec.IsWasm() || nilSpec.UsesDwarfEH() {
		t.Fatal("nil *Spec must return false for IsWasm and UsesDwarfEH")
	}

	wasmCases := []*Spec{
		{GOOS: "wasip1", GOARCH: "wasm"},
		{GOOS: "js", GOARCH: "wasm"},
		{GOARCH: "wasm32"},
		{GOARCH: "wasm64"},
		{Triple: "wasm32-unknown-unknown"},
	}
	for _, s := range wasmCases {
		if !s.IsWasm() {
			t.Errorf("unfinalized IsWasm(%+v) = false, want true", s)
		}
		if s.UsesDwarfEH() {
			t.Errorf("unfinalized UsesDwarfEH(%+v) = true on Wasm, want false", s)
		}
		if s.IsBareMetal() || !s.IsFreestanding() {
			t.Errorf("unfinalized Wasm(%+v) IsBareMetal=%v IsFreestanding=%v, want false/true", s, s.IsBareMetal(), s.IsFreestanding())
		}
		cp := *s
		cp.Finalize()
		if !cp.IsWasm() || cp.UsesDwarfEH() || cp.IsBareMetal() || !cp.IsFreestanding() {
			t.Errorf("finalized Wasm(%+v) wasm=%v dwarf=%v bare=%v free=%v", s, cp.IsWasm(), cp.UsesDwarfEH(), cp.IsBareMetal(), cp.IsFreestanding())
		}
	}

	ehCases := []struct {
		spec Spec
		want bool
	}{
		{Spec{GOOS: "linux", GOARCH: "amd64"}, true},
		{Spec{GOOS: "darwin", GOARCH: "arm64"}, true},
		{Spec{GOOS: "freebsd", GOARCH: "amd64"}, true},
		{Spec{GOOS: "netbsd", GOARCH: "amd64"}, true},
		{Spec{GOOS: "openbsd", GOARCH: "arm64"}, true},
		{Spec{Triple: "x86_64-apple-macosx"}, true},
		{Spec{GOOS: "windows", GOARCH: "amd64"}, false},
		{Spec{Triple: "x86_64-w64-mingw32"}, false},
		{Spec{GOOS: "linux", GOARCH: "arm", BuildTags: []string{"baremetal"}}, false},
		{Spec{GOOS: "none", GOARCH: "riscv32"}, false},
	}
	for _, tc := range ehCases {
		s := tc.spec
		if got := s.UsesDwarfEH(); got != tc.want {
			t.Errorf("unfinalized UsesDwarfEH(%+v) = %v, want %v", tc.spec, got, tc.want)
		}
		if s.IsWasm() {
			t.Errorf("unfinalized IsWasm(%+v) = true, want false", tc.spec)
		}
		s.Finalize()
		if got := s.UsesDwarfEH(); got != tc.want {
			t.Errorf("finalized UsesDwarfEH(%+v) = %v, want %v", tc.spec, got, tc.want)
		}
		if s.IsWasm() {
			t.Errorf("finalized IsWasm(%+v) = true, want false", tc.spec)
		}
	}
}

func TestLLVMI64AlignAndReturnFlagEH(t *testing.T) {
	cases := []struct {
		goos, goarch     string
		wantGoI64Align   int64
		wantLLVMI64Align int64
		wantReturnFlagEH bool
	}{
		{"darwin", "arm64", 8, 8, false},
		{"linux", "amd64", 8, 8, false},
		{"linux", "386", 4, 4, false},
		{"linux", "arm", 4, 8, false},
		{"windows", "amd64", 8, 8, false},
		{"windows", "386", 4, 8, true},
		{"windows", "arm64", 8, 8, true},
		{"wasip1", "wasm", 8, 8, true},
		{"none", "avr", 1, 1, true},
		{"none", "riscv32", 4, 8, true},
	}
	for _, tc := range cases {
		spec, err := Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatalf("Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		info := spec.Info()
		if info.I64Align != tc.wantGoI64Align || info.LLVMI64Align != tc.wantLLVMI64Align {
			t.Errorf("%s/%s: I64Align=%d LLVMI64Align=%d, want %d/%d",
				tc.goos, tc.goarch, info.I64Align, info.LLVMI64Align, tc.wantGoI64Align, tc.wantLLVMI64Align)
		}
		if got := spec.UsesReturnFlagEH(); got != tc.wantReturnFlagEH {
			t.Errorf("%s/%s: UsesReturnFlagEH() = %v, want %v", tc.goos, tc.goarch, got, tc.wantReturnFlagEH)
		}
	}
}
