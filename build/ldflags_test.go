package build

import (
	"slices"
	"testing"
)

func TestParseLDFlags(t *testing.T) {
	spec, err := ParseLDFlags([]string{
		`-s -w -X example.com/dep.Version=1.2.3`,
		`-X "main.Banner=hello world"`,
		`-X`, `example.com/other.Tag=beta`,
		`-X=example.com/eq.Mode=fast`,
		`-X=example.com/empty.Val=`,
		`-rpath`, `/opt/lib`,
		`-Wl,--gc-sections`,
	})
	if err != nil {
		t.Fatalf("ParseLDFlags failed: %v", err)
	}
	if !spec.Strip || !spec.StripDebug {
		t.Fatalf("expected Strip=true StripDebug=true, got strip=%v stripDebug=%v", spec.Strip, spec.StripDebug)
	}
	wantOverrides := map[string]string{
		"example.com/dep.Version": "1.2.3",
		"main.Banner":             "hello world",
		"example.com/other.Tag":   "beta",
		"example.com/eq.Mode":     "fast",
		"example.com/empty.Val":   "",
	}
	if len(spec.StringOverrides) != len(wantOverrides) {
		t.Fatalf("StringOverrides len = %d, want %d: %v", len(spec.StringOverrides), len(wantOverrides), spec.StringOverrides)
	}
	for k, want := range wantOverrides {
		if got := spec.StringOverrides[k]; got != want {
			t.Fatalf("StringOverrides[%q] = %q, want %q", k, got, want)
		}
	}
	if !slices.Equal(spec.Extra, []string{"-rpath", "/opt/lib", "-Wl,--gc-sections"}) {
		t.Fatalf("Extra = %q, want [-rpath /opt/lib -Wl,--gc-sections]", spec.Extra)
	}
}

func TestParseLDFlagsErrors(t *testing.T) {
	cases := [][]string{
		{"-X"},
		{"-X", "main.Version"},
		{"-X", "main.Version", "1.0"},
		{"-X main.Version -s"},
		{"-X", "=value"},
		{"-X=main.Version"},
		{"-X==value"},
		{`-X "main.Version=unterminated`},
		{"@response.rsp"},
		{"--plugin", "/tmp/evil.so"},
		{"--plugin=/tmp/evil.so"},
		{"-plugin", "/tmp/evil.so"},
		{"-plugin=/tmp/evil.so"},
		{"-fplugin=/tmp/evil.so"},
		{"-Wl,@response.rsp"},
		{"-Wl,--gc-sections,@response.rsp"},
		{"-Wl,--plugin,/tmp/evil.so"},
		{"-Wl,--plugin=/tmp/evil.so"},
		{"-Wl,-plugin,/tmp/evil.so"},
		{"-Wl,-plugin=/tmp/evil.so"},
		{"-o", "/tmp/override"},
		{"-o/tmp/override"},
		{"--output", "/tmp/override"},
		{"--output=/tmp/override"},
		{"-Wl,-o,/tmp/override"},
		{"-Wl,--output=/tmp/override"},
		{"/OUT:evil.exe"},
		{"-out:evil.exe"},
		{"-rpath\x00/opt/lib"},
		{`"-rpath` + "\n" + `/opt/lib"`},
		{`"-rpath` + "\x1b" + `/opt/lib"`},
	}
	for _, tc := range cases {
		if _, err := ParseLDFlags(tc); err == nil {
			t.Fatalf("expected ParseLDFlags(%q) to fail", tc)
		}
	}
}

func TestPartitionStringOverrides(t *testing.T) {
	overrides := map[string]string{
		"example.com/app/cmd.Build": "r1",
		"main.Extra":                "r2",
		"example.com/dep.Ver":       "v9",
		"malformed":                 "skip",
	}
	got := PartitionStringOverrides(overrides, "example.com/app/cmd", true, "main")
	if got["main"]["main.Build"] != "r1" || got["main"]["main.Extra"] != "r2" {
		t.Fatalf("unexpected main partition: %v", got["main"])
	}
	if got["example.com/dep"]["example.com/dep.Ver"] != "v9" {
		t.Fatalf("unexpected dep partition: %v", got["example.com/dep"])
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 partitioned packages, got %d: %v", len(got), got)
	}
}
