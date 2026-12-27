package build

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseLDFlagsExtLDAndCompressDWARF(t *testing.T) {
	spec, err := ParseLDFlags([]string{
		`-extld=/opt/cc/my-clang`,
		`-extldflags "-Wl,--as-needed -lm"`,
		`-compressdwarf=false`,
		`-L/opt/lib`,
	})
	if err != nil {
		t.Fatalf("ParseLDFlags: %v", err)
	}
	if spec.ExtLD != "/opt/cc/my-clang" {
		t.Fatalf("ExtLD = %q, want /opt/cc/my-clang", spec.ExtLD)
	}
	if !slices.Equal(spec.ExtLDFlags, []string{"-Wl,--as-needed", "-lm"}) {
		t.Fatalf("ExtLDFlags = %q", spec.ExtLDFlags)
	}
	if !slices.Equal(spec.DirectExtra, []string{"-L/opt/lib"}) {
		t.Fatalf("DirectExtra = %q", spec.DirectExtra)
	}
	if !spec.CompressDWARFSet || spec.CompressDWARF || spec.EffectiveCompressDWARF() {
		t.Fatalf("CompressDWARF = (%v, set=%v), want (false, true)", spec.CompressDWARF, spec.CompressDWARFSet)
	}

	spec2, err := ParseLDFlags([]string{`--extld`, `gcc`, `--compressdwarf`})
	if err != nil {
		t.Fatalf("ParseLDFlags(spec2): %v", err)
	}
	if spec2.ExtLD != "gcc" || !spec2.CompressDWARFSet || !spec2.CompressDWARF || !spec2.EffectiveCompressDWARF() {
		t.Fatalf("unexpected spec2: %+v", spec2)
	}

	for _, bad := range [][]string{
		{"-extld"},
		{"-extld="},
		{"-extld=bad\x00cc"},
		{"-compressdwarf=notabool"},
	} {
		if _, err := ParseLDFlags(bad); err == nil {
			t.Fatalf("ParseLDFlags(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestLoadOverlayFileAndMerge(t *testing.T) {
	dir := t.TempDir()
	replacementFile := filepath.Join(dir, "repl.go")
	if err := os.WriteFile(replacementFile, []byte("package main\nfunc msg() string { return \"overlaid\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ovJSON := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(ovJSON, []byte(`{
		"Replace": {
			"main.go": "repl.go",
			"deleted.go": ""
		}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := LoadOverlayFile(dir, "overlay.json")
	if err != nil {
		t.Fatalf("LoadOverlayFile: %v", err)
	}
	mainKey := filepath.Join(dir, "main.go")
	delKey := filepath.Join(dir, "deleted.go")
	if string(got[mainKey]) != "package main\nfunc msg() string { return \"overlaid\" }\n" {
		t.Fatalf("got[%s] = %q", mainKey, string(got[mainKey]))
	}
	if v, ok := got[delKey]; !ok || v != nil {
		t.Fatalf("got[%s] = (%v, %v), want (nil, true)", delKey, v, ok)
	}

	// Unknown JSON fields and missing targets must fail.
	badJSON := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSON, []byte(`{"Unknown": {}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOverlayFile(dir, badJSON); err == nil {
		t.Fatal("expected unknown field error")
	}
	missingTarget := filepath.Join(dir, "missing.json")
	if err := os.WriteFile(missingTarget, []byte(`{"Replace":{"a.go":"does-not-exist.go"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOverlayFile(dir, missingTarget); err == nil {
		t.Fatal("expected missing overlay target error")
	}
}

func TestParseGCFlagsLang(t *testing.T) {
	got, err := ParseGCFlagsLang([]string{"-N -lang=go1.21", "all=-lang go1.22"})
	if err != nil {
		t.Fatalf("ParseGCFlagsLang: %v", err)
	}
	if got != "go1.22" {
		t.Fatalf("lang = %q, want go1.22", got)
	}
	if got2, err := ParseGCFlagsLang([]string{"-N -l"}); err != nil || got2 != "" {
		t.Fatalf("ParseGCFlagsLang(-N -l) = (%q, %v), want (\"\", nil)", got2, err)
	}
	for _, bad := range [][]string{
		{"-lang=1.21"},
		{"-lang=bogus"},
		{"-lang"},
	} {
		if _, err := ParseGCFlagsLang(bad); err == nil {
			t.Fatalf("ParseGCFlagsLang(%q) unexpectedly succeeded", bad)
		}
	}
}
