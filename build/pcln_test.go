package build

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestParsePCLNModeAndLoadPolicy(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want PCLNMode
		str  string
	}{
		{"", PCLNEmbedded, "embedded"},
		{"embedded", PCLNEmbedded, "embedded"},
		{"external", PCLNExternal, "external"},
		{"none", PCLNNone, "none"},
	} {
		got, err := ParsePCLNMode(tc.raw)
		if err != nil || got != tc.want || got.String() != tc.str || !got.Valid() {
			t.Fatalf("ParsePCLNMode(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
	}
	if _, err := ParsePCLNMode("bogus"); err == nil {
		t.Fatal("expected error for invalid pclntab mode")
	}

	for _, tc := range []struct {
		raw  string
		want PCLNLoadPolicy
		str  string
	}{
		{"", PCLNLoadLazy, "lazy"},
		{"lazy", PCLNLoadLazy, "lazy"},
		{"required", PCLNLoadRequired, "required"},
		{"background", PCLNLoadBackground, "background"},
		{"none", PCLNLoadNone, "none"},
	} {
		got, err := ParsePCLNLoadPolicy(tc.raw)
		if err != nil || got != tc.want || got.String() != tc.str || !got.Valid() {
			t.Fatalf("ParsePCLNLoadPolicy(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}
	if _, err := ParsePCLNLoadPolicy("eager"); err == nil {
		t.Fatal("expected error for invalid pclntab-load policy")
	}
}

func TestValidatePCLNConfig(t *testing.T) {
	darwinArm64, _ := target.Resolve("darwin", "arm64", "")
	linuxAmd64, _ := target.Resolve("linux", "amd64", "")
	winAmd64, _ := target.Resolve("windows", "amd64", "")
	linux386, _ := target.Resolve("linux", "386", "")
	wasi := &target.Spec{Name: "wasi", GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasip1"}
	wasi.Finalize()
	jsWasm := &target.Spec{Name: "js/wasm", GOOS: "js", GOARCH: "wasm", Triple: "wasm32-unknown-emscripten"}
	jsWasm.Finalize()
	namedNative := &target.Spec{Name: "custom-board", GOOS: "linux", GOARCH: "arm64", Triple: "aarch64-unknown-linux-gnu"}
	namedNative.Finalize()
	embedded := &target.Spec{Name: "cortex-m4", GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf"}
	embedded.Finalize()

	validCases := []struct {
		name string
		spec *target.Spec
		mode BuildMode
		pcln PCLNMode
		load PCLNLoadPolicy
		lto  string
		isIR bool
	}{
		{"default_embedded_darwin", darwinArm64, ModeExe, PCLNEmbedded, PCLNLoadLazy, "", false},
		{"embedded_thin_lto", darwinArm64, ModeExe, PCLNEmbedded, PCLNLoadLazy, "thin", false},
		{"none_embedded_target", embedded, ModeExe, PCLNNone, PCLNLoadLazy, "", false},
		{"none_full_lto", linuxAmd64, ModeExe, PCLNNone, PCLNLoadLazy, "full", false},
		{"external_darwin_arm64", darwinArm64, ModeExe, PCLNExternal, PCLNLoadLazy, "", false},
		{"external_darwin_required", darwinArm64, ModeExe, PCLNExternal, PCLNLoadRequired, "", false},
		{"external_darwin_background", darwinArm64, ModeExe, PCLNExternal, PCLNLoadBackground, "", false},
		{"external_darwin_none", darwinArm64, ModeExe, PCLNExternal, PCLNLoadNone, "", false},
		{"external_darwin_lto_off", darwinArm64, ModeExe, PCLNExternal, PCLNLoadLazy, "off", false},
		{"external_linux_amd64", linuxAmd64, ModeExe, PCLNExternal, PCLNLoadLazy, "", false},
		{"external_linux_required", linuxAmd64, ModeExe, PCLNExternal, PCLNLoadRequired, "", false},
		{"external_linux_background", linuxAmd64, ModeExe, PCLNExternal, PCLNLoadBackground, "", false},
		{"external_linux_none", linuxAmd64, ModeExe, PCLNExternal, PCLNLoadNone, "", false},
		{"ir_embedded", darwinArm64, ModeExe, PCLNEmbedded, PCLNLoadLazy, "", true},
		{"ir_none", darwinArm64, ModeExe, PCLNNone, PCLNLoadLazy, "", true},
	}
	for _, tc := range validCases {
		if err := ValidatePCLNConfig(tc.spec, tc.mode, tc.pcln, tc.load, tc.lto, tc.isIR); err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
	}

	invalidCases := []struct {
		name    string
		spec    *target.Spec
		mode    BuildMode
		pcln    PCLNMode
		load    PCLNLoadPolicy
		lto     string
		isIR    bool
		wantErr string
	}{
		{"invalid_mode", darwinArm64, ModeExe, PCLNMode(99), PCLNLoadLazy, "", false, "invalid PCLN mode"},
		{"invalid_load", darwinArm64, ModeExe, PCLNExternal, PCLNLoadPolicy("fast"), "", false, "invalid PCLN loading policy"},
		{"load_wasi_required_unsupported", wasi, ModeExe, PCLNExternal, PCLNLoadRequired, "", false, "Wasm target GOOS=wasip1"},
		{"load_js_background_unsupported", jsWasm, ModeExe, PCLNExternal, PCLNLoadBackground, "", false, "Wasm target GOOS=js"},
		{"load_wasi_none_unsupported", wasi, ModeExe, PCLNExternal, PCLNLoadNone, "", false, "Wasm target GOOS=wasip1"},
		{"load_on_embedded_mode", wasi, ModeExe, PCLNEmbedded, PCLNLoadBackground, "", false, "-pclntab=external"},
		{"load_none_on_none_mode", darwinArm64, ModeExe, PCLNNone, PCLNLoadNone, "", false, "-pclntab=external"},
		{"external_in_ir", darwinArm64, ModeExe, PCLNExternal, PCLNLoadLazy, "", true, "IR mode"},
		{"external_c_archive", darwinArm64, ModeCArchive, PCLNExternal, PCLNLoadLazy, "", false, "c-archive"},
		{"external_c_shared", darwinArm64, ModeCShared, PCLNExternal, PCLNLoadLazy, "", false, "c-shared"},
		{"external_lto_thin", darwinArm64, ModeExe, PCLNExternal, PCLNLoadLazy, "thin", false, "-lto=thin"},
		{"external_lto_full", linuxAmd64, ModeExe, PCLNExternal, PCLNLoadLazy, "full", false, "-lto=full"},
		{"external_wasi", wasi, ModeExe, PCLNExternal, PCLNLoadLazy, "", false, "Wasm target GOOS=wasip1"},
		{"external_js_wasm", jsWasm, ModeExe, PCLNExternal, PCLNLoadLazy, "", false, "Wasm target GOOS=js"},
		{"external_windows", winAmd64, ModeExe, PCLNExternal, PCLNLoadLazy, "", false, "GOOS=windows"},
		{"external_linux_386", linux386, ModeExe, PCLNExternal, PCLNLoadLazy, "", false, "GOARCH=386"},
		{"external_named_native", namedNative, ModeExe, PCLNExternal, PCLNLoadLazy, "", false, "custom-board"},
		{"external_baremetal", embedded, ModeExe, PCLNExternal, PCLNLoadLazy, "", false, "cortex-m4"},
	}
	for _, tc := range invalidCases {
		err := ValidatePCLNConfig(tc.spec, tc.mode, tc.pcln, tc.load, tc.lto, tc.isIR)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestEffectiveOmitDWARF(t *testing.T) {
	darwinArm64, _ := target.Resolve("darwin", "arm64", "")
	linuxAmd64, _ := target.Resolve("linux", "amd64", "")
	wasi := &target.Spec{Name: "wasi", GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasip1"}
	wasi.Finalize()
	embedded := &target.Spec{Name: "cortex-m4", GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf"}
	embedded.Finalize()

	parse := func(raw ...string) LDFlagsSpec {
		t.Helper()
		s, err := ParseLDFlags(raw)
		if err != nil {
			t.Fatalf("ParseLDFlags(%q): %v", raw, err)
		}
		return s
	}

	cases := []struct {
		name      string
		spec      *target.Spec
		mode      BuildMode
		isIR      bool
		debugInfo bool
		ld        LDFlagsSpec
		wantOmit  bool
	}{
		{"native_exe_default_preserves_dwarf", darwinArm64, ModeExe, false, false, parse(), false},
		{"linux_exe_default_preserves_dwarf", linuxAmd64, ModeExe, false, false, parse(), false},
		{"native_exe_minus_w_omits", darwinArm64, ModeExe, false, false, parse("-w"), true},
		{"native_exe_minus_s_implies_w", darwinArm64, ModeExe, false, false, parse("-s"), true},
		{"native_exe_s_then_w_false_preserves", darwinArm64, ModeExe, false, false, parse("-s -w=false"), false},
		{"native_exe_w_false_then_s_preserves", darwinArm64, ModeExe, false, false, parse("-w=false -s"), false},
		{"native_exe_g_with_explicit_w_omits", darwinArm64, ModeExe, false, true, parse("-w"), true},
		{"native_exe_all_prefix", linuxAmd64, ModeExe, false, false, parse("all=-s -w=false"), false},
		{"ir_default_omits", darwinArm64, ModeExe, true, false, parse(), true},
		{"ir_g_preserves", darwinArm64, ModeExe, true, true, parse(), false},
		{"ir_w_false_preserves", darwinArm64, ModeExe, true, false, parse("-w=false"), false},
		{"wasi_default_omits", wasi, ModeExe, false, false, parse(), true},
		{"wasi_w_false_preserves", wasi, ModeExe, false, false, parse("-w=false"), false},
		{"embedded_default_omits", embedded, ModeExe, false, false, parse(), true},
		{"embedded_g_preserves", embedded, ModeExe, false, true, parse(), false},
		{"darwin_cshared_default_omits", darwinArm64, ModeCShared, false, false, parse(), true},
		{"darwin_cshared_w_false_preserves", darwinArm64, ModeCShared, false, false, parse("-w=false"), false},
		{"linux_cshared_default_preserves", linuxAmd64, ModeCShared, false, false, parse(), false},
	}
	for _, tc := range cases {
		if got := EffectiveOmitDWARF(tc.spec, tc.mode, tc.isIR, tc.debugInfo, tc.ld); got != tc.wantOmit {
			t.Errorf("%s: EffectiveOmitDWARF = %v, want %v", tc.name, got, tc.wantOmit)
		}
	}
}
