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

func TestParseGCFlagsConverthash(t *testing.T) {
	cases := []struct {
		name    string
		entries []string
		want    bool
	}{
		{"empty", nil, false},
		{"qy", []string{"-d=converthash=qy"}, true},
		{"y", []string{"-d=converthash=y"}, true},
		{"vy", []string{"-d=converthash=vy"}, true},
		{"q_not_n", []string{"-d=converthash=q!n"}, true},
		{"q0_plus_1", []string{"-d=converthash=q0+1"}, true},
		{"two_bit_cover", []string{"-d=converthash=00+10+1"}, true},
		{"q_not_0_plus_1", []string{"-d=converthash=q!0+1"}, false},
		{"y_minus_y", []string{"-d=converthash=y-y"}, false},
		{"qn", []string{"-d=converthash=qn"}, false},
		{"n", []string{"-d=converthash=n"}, false},
		{"not_y", []string{"-d=converthash=!y"}, false},
		{"space_form", []string{"-d converthash=qy"}, true},
		{"comma_list", []string{"-d=foo=1,converthash=qy,bar=2"}, true},
		{"all_prefix", []string{"all=-d=converthash=qy"}, true},
		{"pkg_prefix_ignored_for_main", []string{"example.com/pkg=-d=converthash=qy"}, false},
		{"last_wins_off", []string{"-d=converthash=qy", "-d=converthash=qn"}, false},
		{"last_wins_on", []string{"-d=converthash=qn", "-d=converthash=qy"}, true},
		{"later_gcflags_replaces_earlier", []string{"-d=converthash=qy", "-l"}, false},
		{"explicit_empty_clears_earlier", []string{"-d=converthash=qy", ""}, false},
		{"explicit_all_empty_clears_earlier", []string{"all=-d=converthash=qy", "all="}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseGCFlagsConverthash(tc.entries); got != tc.want {
				t.Fatalf("ParseGCFlagsConverthash(%q) = %v, want %v", tc.entries, got, tc.want)
			}
		})
	}

	// Malformed bisect syntax must fail ValidateGCFlags immediately.
	for _, badSyntax := range [][]string{
		{"-d=converthash=q"},
		{"-d=converthash=bogus"},
		{"-d=converthash=1-0+1"},
	} {
		if err := ValidateGCFlags(badSyntax); err == nil {
			t.Fatalf("ValidateGCFlags(%q) unexpectedly succeeded", badSyntax)
		}
	}

	// Valid-syntax selective bisect patterns pass ValidateGCFlags and fail only
	// when actually effective on a compiled package.
	mainTgt := GCFlagsPkgTarget{ImportPath: "example.com/app", Dir: "/work/app", WorkDir: "/work/app", IsCmdLine: true, IsMain: true}
	libTgt := GCFlagsPkgTarget{ImportPath: "example.com/app/helper", Dir: "/work/app/helper", WorkDir: "/work/app"}
	stdTgt := GCFlagsPkgTarget{ImportPath: "math", IsStd: true}
	for _, sel := range [][]string{
		{"-d=converthash=q0"},
		{"-d=converthash=00+01+1"},
		{"-d=converthash=q0+1-00"},
		{"-d=converthash=1"},
	} {
		if err := ValidateGCFlags(sel); err != nil {
			t.Fatalf("ValidateGCFlags(%q) rejected valid-syntax selective pattern upfront: %v", sel, err)
		}
		if _, err := ResolveGCFlagsConverthash(sel, mainTgt); err == nil {
			t.Fatalf("ResolveGCFlagsConverthash(%q, main) unexpectedly succeeded", sel)
		}
	}
	// Non-matching or overridden selective patterns must NOT fail.
	if got, err := ResolveGCFlagsConverthash([]string{"nosuchpkg=-d=converthash=q0"}, mainTgt); err != nil || got {
		t.Fatalf("unmatched selective pattern errored or enabled: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"-d=converthash=q0", "-l"}, mainTgt); err != nil || got {
		t.Fatalf("overridden selective pattern errored or enabled: got=%v err=%v", got, err)
	}

	// Per-package matching: omitted pattern matches command-line target only;
	// explicit relative patterns resolve strictly against invocation WorkDir;
	// wildcard patterns with earlier ... before /... match base and subpackages.
	if got, err := ResolveGCFlagsConverthash([]string{"-d=converthash=qy"}, libTgt); err != nil || got {
		t.Fatalf("main-only gcflags bled into lib: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"example.com/app/helper/...=-d=converthash=q0+1"}, libTgt); err != nil || !got {
		t.Fatalf("wildcard package gcflags missed helper: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"example.com/.../helper/...=-d=converthash=qy"}, libTgt); err != nil || !got {
		t.Fatalf("double-ellipsis pattern missed example.com/app/helper: got=%v err=%v", got, err)
	}
	libSubTgt := GCFlagsPkgTarget{ImportPath: "example.com/app/helper/sub", Dir: "/work/app/helper/sub", WorkDir: "/work/app"}
	libOtherTgt := GCFlagsPkgTarget{ImportPath: "example.com/app/helper2", Dir: "/work/app/helper2", WorkDir: "/work/app"}
	if got, err := ResolveGCFlagsConverthash([]string{"example.com/.../helper/...=-d=converthash=qy"}, libSubTgt); err != nil || !got {
		t.Fatalf("double-ellipsis pattern missed subpackage: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"example.com/.../helper/...=-d=converthash=qy"}, libOtherTgt); err != nil || got {
		t.Fatalf("double-ellipsis pattern matched helper2: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"example.com/app/helper/...=-d=converthash=q0+1"}, mainTgt); err != nil || got {
		t.Fatalf("wildcard helper gcflags bled into main: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"std=-d=converthash=qy"}, stdTgt); err != nil || !got {
		t.Fatalf("std gcflags missed math: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"all=-d=converthash=qy", "example.com/app/helper/...=-l"}, libTgt); err != nil || got {
		t.Fatalf("later helper -l must override earlier all=-d=converthash=qy: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"all=-d=converthash=qy", "example.com/app/helper/...=-l"}, mainTgt); err != nil || !got {
		t.Fatalf("helper -l must not override main under all=-d=converthash=qy: got=%v err=%v", got, err)
	}

	// Relative patterns invoked from /work/app/helper building .. (/work/app).
	fromHelperMain := GCFlagsPkgTarget{ImportPath: "example.com/app", Dir: "/work/app", WorkDir: "/work/app/helper", IsCmdLine: true, IsMain: true}
	fromHelperLib := GCFlagsPkgTarget{ImportPath: "example.com/app/helper", Dir: "/work/app/helper", WorkDir: "/work/app/helper"}
	if got, err := ResolveGCFlagsConverthash([]string{".=-d=converthash=qy"}, fromHelperLib); err != nil || !got {
		t.Fatalf("explicit . from helper/ must match helper: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{".=-d=converthash=qy"}, fromHelperMain); err != nil || got {
		t.Fatalf("explicit . from helper/ must NOT match parent main: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"./...=-d=converthash=qy"}, fromHelperMain); err != nil || got {
		t.Fatalf("explicit ./... from helper/ must NOT match parent main: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"..=-d=converthash=qy"}, fromHelperMain); err != nil || !got {
		t.Fatalf("explicit .. from helper/ must match parent main: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"..=-d=converthash=qy"}, fromHelperLib); err != nil || got {
		t.Fatalf("explicit .. from helper/ must NOT match helper: got=%v err=%v", got, err)
	}
	// Internal .. segments in relative wildcard patterns must be cleaned before matching.
	if got, err := ResolveGCFlagsConverthash([]string{"./helper/../helper/...=-d=converthash=qy"}, libTgt); err != nil || !got {
		t.Fatalf("./helper/../helper/... must match helper: got=%v err=%v", got, err)
	}
	if got, err := ResolveGCFlagsConverthash([]string{"./helper/../helper/...=-d=converthash=qy"}, mainTgt); err != nil || got {
		t.Fatalf("./helper/../helper/... must NOT match parent main: got=%v err=%v", got, err)
	}

	// Per-package -l resolution.
	if opts, err := ResolveGCFlagsPkg([]string{"example.com/app/helper=-l -d=converthash=qy"}, libTgt); err != nil || !opts.DisableInline || !opts.SaturatingFloatToInt {
		t.Fatalf("ResolveGCFlagsPkg(helper) = (%+v, %v), want DisableInline=true SaturatingFloatToInt=true", opts, err)
	}

	// ExecDriver: GoVersion must NOT overwrite user -gcflags under last-match-wins.
	args := buildExecArgs("build", Config{
		GoVersion: "go1.27",
		GCFlags:   []string{"-d=converthash=qy"},
	}, []string{"."})
	var forwarded []string
	for _, a := range args {
		if v, ok := cutPrefix(a, "-gcflags="); ok {
			forwarded = append(forwarded, v)
		}
	}
	if lang, err := ParseGCFlagsLang(forwarded); err != nil || lang != "go1.27" {
		t.Fatalf("forwarded %q: ParseGCFlagsLang = (%q, %v), want go1.27", forwarded, lang, err)
	}
	if got, err := ResolveGCFlagsConverthash(forwarded, mainTgt); err != nil || !got {
		t.Fatalf("forwarded %q lost main converthash=qy: got=%v err=%v", forwarded, got, err)
	}
	if got, err := ResolveGCFlagsConverthash(forwarded, libTgt); err != nil || got {
		t.Fatalf("forwarded %q leaked converthash=qy into lib: got=%v err=%v", forwarded, got, err)
	}
}

func cutPrefix(s, p string) (string, bool) {
	if len(s) >= len(p) && s[:len(p)] == p {
		return s[len(p):], true
	}
	return "", false
}
