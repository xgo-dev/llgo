package wasmworkers

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestParseStripAndFSModes(t *testing.T) {
	for _, valid := range []string{"none", "debug", "all"} {
		got, err := ParseStripMode(valid)
		if err != nil || string(got) != valid {
			t.Fatalf("ParseStripMode(%q) = (%q, %v)", valid, got, err)
		}
	}
	for _, invalid := range []string{"", "symbols", "full", "DEBUG"} {
		if _, err := ParseStripMode(invalid); err == nil {
			t.Errorf("ParseStripMode(%q) succeeded, want error", invalid)
		}
	}
	if StripMode("").Effective() != StripNone || StripNone.NeedsStrip() || !StripDebug.NeedsStrip() || !StripAll.NeedsStrip() {
		t.Fatal("StripMode helper predicates mismatch")
	}

	for _, valid := range []string{"full", "auto", "none"} {
		got, err := ParseFSMode(valid)
		if err != nil || string(got) != valid {
			t.Fatalf("ParseFSMode(%q) = (%q, %v)", valid, got, err)
		}
	}
	for _, invalid := range []string{"", "memfs", "off", "FULL"} {
		if _, err := ParseFSMode(invalid); err == nil {
			t.Errorf("ParseFSMode(%q) succeeded, want error", invalid)
		}
	}
	if FSMode("").Effective() != FSFull {
		t.Fatalf("FSMode(\"\").Effective() = %q, want full", FSMode("").Effective())
	}
}

func TestResolveStripModeAndLinkArgs(t *testing.T) {
	wasi := &target.Spec{GOOS: "wasip1", GOARCH: "wasm", WasmProfile: "w32", WasmProvider: "wasi"}
	wasi.Finalize()
	native := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	native.Finalize()

	for _, tc := range []struct {
		name        string
		mode        StripMode
		spec        *target.Spec
		omitSym     bool
		embedDWARF  bool
		want        StripMode
		wantErrPart string
	}{
		{"default_wasm", "", wasi, false, false, StripNone, ""},
		{"debug_wasm", StripDebug, wasi, false, false, StripDebug, ""},
		{"all_wasm", StripAll, wasi, false, false, StripAll, ""},
		{"ldflags_s_defaults_to_debug", "", wasi, true, false, StripDebug, ""},
		{"ldflags_s_with_embedded_dwarf_stays_none", "", wasi, true, true, StripNone, ""},
		{"ldflags_s_conflicts_with_none", StripNone, wasi, true, false, "", "conflicts with -ldflags=-s"},
		{"debug_conflicts_with_embedded_dwarf", StripDebug, wasi, false, true, "", "conflicts with embedded DWARF"},
		{"all_conflicts_with_embedded_dwarf", StripAll, wasi, false, true, "", "conflicts with embedded DWARF"},
		{"debug_requires_wasm", StripDebug, native, false, false, "", "requires a WebAssembly"},
		{"native_unset_allowed", "", native, true, false, StripNone, ""},
		{"invalid_mode", StripMode("bogus"), wasi, false, false, "", "invalid wasm-strip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveStripMode(tc.mode, tc.spec, tc.omitSym, tc.embedDWARF)
			if tc.wantErrPart != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrPart) {
					t.Fatalf("error = %v, want substring %q", err, tc.wantErrPart)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	if got := StripNone.LinkArgs("wasm-ld"); got != nil {
		t.Fatalf("StripNone.LinkArgs = %v, want nil", got)
	}
	if got := StripDebug.LinkArgs("wasm-ld"); !slices.Equal(got, []string{"--strip-debug"}) {
		t.Fatalf("StripDebug.LinkArgs(wasm-ld) = %v", got)
	}
	if got := StripAll.LinkArgs(""); !slices.Equal(got, []string{"--strip-all"}) {
		t.Fatalf("StripAll.LinkArgs('') = %v", got)
	}
	if got := StripDebug.LinkArgs("emcc"); !slices.Equal(got, []string{"-Wl,--strip-debug"}) {
		t.Fatalf("StripDebug.LinkArgs(emcc) = %v", got)
	}
	if got := StripAll.LinkArgs("/usr/bin/clang"); !slices.Equal(got, []string{"-Wl,--strip-all"}) {
		t.Fatalf("StripAll.LinkArgs(clang) = %v", got)
	}
}

func TestValidateFSModeAndArtifactConfig(t *testing.T) {
	emsc := &target.Spec{GOOS: "js", GOARCH: "wasm", WasmProfile: "j32", WasmProvider: "emscripten"}
	emsc.Finalize()
	wasi := &target.Spec{GOOS: "wasip1", GOARCH: "wasm", WasmProfile: "w32", WasmProvider: "wasi"}
	wasi.Finalize()

	for _, mode := range []FSMode{"", FSFull, FSAuto, FSNone} {
		if err := ValidateFSMode(mode, emsc, Config{Count: 1}); err != nil {
			t.Fatalf("ValidateFSMode(%q, emsc, 1) failed: %v", mode, err)
		}
	}
	if err := ValidateFSMode(FSNone, emsc, Config{Count: 2}); err == nil || !strings.Contains(err.Error(), "multi-worker") {
		t.Fatalf("ValidateFSMode(none, workers=2) = %v, want multi-worker error", err)
	}
	if err := ValidateFSMode(FSFull, emsc, Config{Count: 2}); err != nil {
		t.Fatalf("ValidateFSMode(full, workers=2) failed: %v", err)
	}
	if err := ValidateFSMode(FSAuto, wasi, Config{Count: 1}); err == nil || !strings.Contains(err.Error(), "Emscripten") {
		t.Fatalf("ValidateFSMode(auto, wasi) = %v, want Emscripten error", err)
	}
	if err := ValidateFSMode(FSMode("bad"), emsc, Config{Count: 1}); err == nil {
		t.Fatal("ValidateFSMode(bad) must fail")
	}

	resolved, err := (ArtifactConfig{Workers: Config{Count: 1}}).Validate(emsc, true, false)
	if err != nil {
		t.Fatalf("ArtifactConfig.Validate failed: %v", err)
	}
	if resolved.Strip != StripDebug || resolved.FS != FSFull {
		t.Fatalf("resolved = %+v, want Strip=debug FS=full", resolved)
	}
}

func TestApplyFSLinkArgsAndCheckNoFilesystemSettings(t *testing.T) {
	base := []string{
		"-sASYNCIFY=1",
		"-sMALLOC=none",
		"-sFILESYSTEM=1",
		"-sEXPORTED_RUNTIME_METHODS=cwrap,FS,ENV",
		"--pre-js", "/llgo/targets/wasm_fs.js",
		"--js-library", "/llgo/internal/wasmworkers/browser_fs.js",
		"--js-library", "/llgo/internal/wasmworkers/browser_fs_snapshot.js",
		EmscriptenBrowserFSRoot,
	}

	noneArgs := ApplyFSLinkArgs(FSNone, base, "/llgo", false)
	wantNone := []string{
		"-sASYNCIFY=1",
		"-sMALLOC=none",
		"-sEXPORTED_RUNTIME_METHODS=cwrap,ENV",
		"-sFILESYSTEM=0",
	}
	if !slices.Equal(noneArgs, wantNone) {
		t.Fatalf("ApplyFSLinkArgs(none) =\n%v\nwant:\n%v", noneArgs, wantNone)
	}
	if err := CheckNoFilesystemSettings(noneArgs, ""); err != nil {
		t.Fatalf("CheckNoFilesystemSettings(noneArgs) failed: %v", err)
	}

	// Bracketed single-method FS export is dropped completely.
	bracketed := StripFilesystemLinkArgs([]string{"-sEXPORTED_RUNTIME_METHODS=['FS']"})
	if !slices.Equal(bracketed, []string{"-sFILESYSTEM=0"}) {
		t.Fatalf("StripFilesystemLinkArgs(bracketed FS) = %v", bracketed)
	}
	bracketedMulti := StripFilesystemLinkArgs([]string{"-sEXPORTED_RUNTIME_METHODS=['cwrap','FS','UTF8ToString']"})
	if !slices.Equal(bracketedMulti, []string{"-sEXPORTED_RUNTIME_METHODS=['cwrap','UTF8ToString']", "-sFILESYSTEM=0"}) {
		t.Fatalf("StripFilesystemLinkArgs(bracketed multi) = %v", bracketedMulti)
	}

	// Auto mode with omitFS=false attaches browser FS hooks if missing.
	autoFull := ApplyFSLinkArgs(FSAuto, []string{"-sASYNCIFY=1"}, "/llgo", false)
	if !slices.Contains(autoFull, EmscriptenBrowserFSRoot) {
		t.Fatalf("ApplyFSLinkArgs(auto, omit=false) missing browser FS root: %v", autoFull)
	}
	// Auto mode with omitFS=true omits filesystem.
	autoNone := ApplyFSLinkArgs(FSAuto, base, "/llgo", true)
	if !slices.Equal(autoNone, wantNone) {
		t.Fatalf("ApplyFSLinkArgs(auto, omit=true) = %v, want %v", autoNone, wantNone)
	}

	for _, tc := range []struct {
		name    string
		args    []string
		env     string
		wantErr string
	}{
		{"clean", []string{"-sFILESYSTEM=0", "-sNO_FILESYSTEM=1"}, "", ""},
		{"response_file", []string{"@flags.rsp"}, "", "response file"},
		{"force_fs_arg", []string{"-s", "FORCE_FILESYSTEM=1"}, "", "-sFORCE_FILESYSTEM"},
		{"wasmfs_unassigned", []string{"-sWASMFS"}, "", "-sWASMFS"},
		{"noderawfs_env", nil, "-sNODERAWFS=1", "-sNODERAWFS"},
		{"inverted_no_fs_zero", []string{"-sNO_FILESYSTEM=0"}, "", "-sNO_FILESYSTEM"},
		{"exported_fs_env", nil, "-sEXPORTED_RUNTIME_METHODS=cwrap,FS", "-sEXPORTED_RUNTIME_METHODS"},
		{"quoted_override_env", nil, "'-sFILESYSTEM=1'", "-sFILESYSTEM"},
		{"bad_quoting_env", nil, "'-sFILESYSTEM=1", "invalid EMCC_CFLAGS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckNoFilesystemSettings(tc.args, tc.env)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func encodeTestULEB32(v uint32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func makeTestWasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, encodeTestULEB32(uint32(len(payload)))...)
	return append(out, payload...)
}

func makeTestCustomSection(name string, data []byte) []byte {
	payload := encodeTestULEB32(uint32(len(name)))
	payload = append(payload, name...)
	payload = append(payload, data...)
	return makeTestWasmSection(0, payload)
}

func TestStripMetadataModes(t *testing.T) {
	codeSec := makeTestWasmSection(10, []byte{0x01, 0x02, 0x00, 0x0b})
	nameSec := makeTestCustomSection("name", []byte{0x01, 0x04, 'm', 'a', 'i', 'n'})
	dwarfInfo := makeTestCustomSection(".debug_info", []byte("dwarf-info"))
	dwarfLine := makeTestCustomSection(".debug_line", []byte("dwarf-line"))
	srcMap := makeTestCustomSection("sourceMappingURL", []byte("app.wasm.map"))
	producers := makeTestCustomSection("producers", []byte("llgo"))
	targetFeatures := makeTestCustomSection("target_features", []byte{0x01, '+', 0x04, 's', 'i', 'm', 'd'})
	runtimePCLN := makeTestCustomSection("llgo.pclntab", []byte("pcln-payload"))

	var full []byte
	full = append(full, wasmMagicHeader...)
	full = append(full, codeSec...)
	full = append(full, nameSec...)
	full = append(full, dwarfInfo...)
	full = append(full, dwarfLine...)
	full = append(full, srcMap...)
	full = append(full, producers...)
	full = append(full, targetFeatures...)
	full = append(full, runtimePCLN...)

	gotNone, err := StripMetadata(full, StripNone)
	if err != nil || !bytes.Equal(gotNone, full) {
		t.Fatalf("StripMetadata(none) err=%v equal=%v", err, bytes.Equal(gotNone, full))
	}

	// StripDebug keeps code, producers, target_features, and llgo.pclntab; drops name, .debug_*, sourceMappingURL.
	var wantDebug []byte
	wantDebug = append(wantDebug, wasmMagicHeader...)
	wantDebug = append(wantDebug, codeSec...)
	wantDebug = append(wantDebug, producers...)
	wantDebug = append(wantDebug, targetFeatures...)
	wantDebug = append(wantDebug, runtimePCLN...)
	gotDebug, err := StripMetadata(full, StripDebug)
	if err != nil || !bytes.Equal(gotDebug, wantDebug) {
		t.Fatalf("StripMetadata(debug) err=%v mismatch", err)
	}

	// StripAll also drops producers while retaining target_features and llgo.pclntab.
	var wantAll []byte
	wantAll = append(wantAll, wasmMagicHeader...)
	wantAll = append(wantAll, codeSec...)
	wantAll = append(wantAll, targetFeatures...)
	wantAll = append(wantAll, runtimePCLN...)
	gotAll, err := StripMetadata(full, StripAll)
	if err != nil || !bytes.Equal(gotAll, wantAll) {
		t.Fatalf("StripMetadata(all) err=%v mismatch", err)
	}

	// Reject malformed Wasm or invalid mode.
	if _, err := StripMetadata([]byte("not-wasm"), StripDebug); err == nil {
		t.Fatal("expected error for invalid Wasm header")
	}
	if _, err := StripMetadata(full, StripMode("bogus")); err == nil {
		t.Fatal("expected error for invalid StripMode")
	}
	truncated := append(slices.Clone(wasmMagicHeader), 0, 10, 1, 'a')
	if _, err := StripMetadata(truncated, StripDebug); err == nil {
		t.Fatal("expected error for truncated Wasm section")
	}
}
