package target

import (
	"os"
	"path/filepath"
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
