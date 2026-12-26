package goir

import "testing"

func TestLocalTypeNamingHelpers(t *testing.T) {
	if base, suf := splitLocalVargenSuffix("main.Box[main.Int\u00b71]"); base != "main.Box[main.Int\u00b71]" || suf != "" {
		t.Fatalf("bracketed vargen split = (%q, %q)", base, suf)
	}
	if base, suf := splitLocalVargenSuffix("main.Keep\u00b7abc"); base != "main.Keep\u00b7abc" || suf != "" {
		t.Fatalf("non-digit vargen split = (%q, %q)", base, suf)
	}
	if base, suf := splitLocalVargenSuffix("main.U\u00b73"); base != "main.U" || suf != "\u00b73" {
		t.Fatalf("valid vargen split = (%q, %q)", base, suf)
	}
	if got := formatLocalTypeName("main", "Pair", []string{"int", "string"}, []string{"bool", "byte"}, 4); got != "main.Pair[int,string;bool,byte]\u00b74" {
		t.Fatalf("formatLocalTypeName = %q", got)
	}
	if isTypeNameInScope(nil, nil) {
		t.Fatal("nil TypeName must not be in scope")
	}
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"pkg/v2", "pkg"},
		{"example.com/v2x", "v2x"},
		{"example.com/mod/v2", "mod"},
		{"gopkg.in/yaml.v3", "yaml"},
	} {
		if got := defaultPkgShortName(tc.in); got != tc.want {
			t.Fatalf("defaultPkgShortName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	p := NewPackage("example.com/p", 8, 8)
	p.SetPkgShortName("", "ignored")
	p.SetPkgShortName("example.com/p", "")
	if p.PkgShortName("example.com/p") != "" {
		t.Fatalf("empty short name should be ignored")
	}
	if (Type{}).PkgShortName("example.com/p") != "" {
		t.Fatalf("zero Type.PkgShortName must be empty")
	}
}
