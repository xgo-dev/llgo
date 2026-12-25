package directive

import "testing"

func TestStackedGoRegisterParamsAndNoInline(t *testing.T) {
	src := `package p

//go:registerparams
//go:noinline
func G(x *int) { _ = x }
`
	_, fd := parseTestSource(t, src, "darwin", "arm64", ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("expected zero diagnostics for stacked //go:registerparams + //go:noinline, got %v", ds)
	}
	if len(fd.All()) != 1 || fd.All()[0].Kind != KindGoNoInline || fd.All()[0].LocalName != "G" {
		t.Fatalf("unexpected stacked directives: %+v", fd.All())
	}
}
