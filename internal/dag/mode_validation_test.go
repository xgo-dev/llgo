package dag

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func TestParseGCProfileAndCoroModeValidation(t *testing.T) {
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	bmSpec, err := target.Resolve("", "", "thumbv7em-none-eabi")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		spec     *target.Spec
		raw      string
		wantProf gc.Profile
		wantName string
	}{
		{"linux_default", linuxSpec, "", gc.ProfilePrecise, "precise"},
		{"linux_precise", linuxSpec, "precise", gc.ProfilePrecise, "precise"},
		{"wasm_default", wasmSpec, "", gc.ProfileLinear, "linear"},
		{"wasm_precise", wasmSpec, "precise", gc.ProfilePrecise, "precise"},
		{"wasm_linear", wasmSpec, "linear", gc.ProfileLinear, "linear"},
		{"wasm_tiny", wasmSpec, "tiny", gc.ProfileTiny, "tiny"},
		{"bm_default", bmSpec, "", gc.ProfileNoGC, "nogc"},
		{"bm_nogc", bmSpec, "nogc", gc.ProfileNoGC, "nogc"},
		{"bm_tiny", bmSpec, "tiny", gc.ProfileTiny, "tiny"},
		{"bm_precise", bmSpec, "precise", gc.ProfilePrecise, "precise"},
	} {
		prof, name, err := parseGCProfile(tc.raw, tc.spec)
		if err != nil || prof != tc.wantProf || name != tc.wantName {
			t.Errorf("%s: parseGCProfile(%q) = (%v, %q, %v), want (%v, %q, nil)",
				tc.name, tc.raw, prof, name, err, tc.wantProf, tc.wantName)
		}
	}

	for _, bad := range []string{"bdwgc", "arena"} {
		if _, _, err := parseGCProfile(bad, linuxSpec); err == nil || !strings.Contains(err.Error(), "not yet implemented") {
			t.Errorf("parseGCProfile(%q) err = %v, want not-yet-implemented diagnostic", bad, err)
		}
	}
	for _, bad := range []string{"none", "nogc", "tiny", "linear"} {
		if _, _, err := parseGCProfile(bad, linuxSpec); err == nil {
			t.Errorf("parseGCProfile(%q, linux/amd64) = nil, want unsupported target diagnostic", bad)
		}
	}
	if _, _, err := parseGCProfile("none", wasmSpec); err == nil {
		t.Error("parseGCProfile(\"none\", wasip1/wasm) = nil, want unsupported target diagnostic")
	}

	for _, tc := range []struct {
		name string
		spec *target.Spec
		raw  string
		want coro.Mode
	}{
		{"linux_default", linuxSpec, "", coro.ModeStackless},
		{"linux_stackless", linuxSpec, "stackless", coro.ModeStackless},
		{"wasm_default", wasmSpec, "", coro.ModeStackless},
		{"bm_default", bmSpec, "", coro.ModeNone},
		{"bm_none", bmSpec, "none", coro.ModeNone},
		{"bm_cooperative", bmSpec, "cooperative", coro.ModeStackless},
	} {
		mode, err := parseCoroMode(tc.raw, tc.spec)
		if err != nil || mode != tc.want {
			t.Errorf("%s: parseCoroMode(%q) = (%v, %v), want (%v, nil)", tc.name, tc.raw, mode, err, tc.want)
		}
	}
	if _, err := parseCoroMode("none", linuxSpec); err == nil {
		t.Error("parseCoroMode(\"none\", linux/amd64) = nil, want unsupported target diagnostic")
	}
	if _, err := parseCoroMode("none", wasmSpec); err == nil {
		t.Error("parseCoroMode(\"none\", wasip1/wasm) = nil, want unsupported target diagnostic")
	}

	for _, bad := range []string{"stackful", "pthread"} {
		if _, err := parseCoroMode(bad, linuxSpec); err == nil || !strings.Contains(err.Error(), "not yet implemented") {
			t.Errorf("parseCoroMode(%q) err = %v, want not-yet-implemented diagnostic", bad, err)
		}
	}
}
