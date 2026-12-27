package directive

import "testing"

func TestParseGoNoInterfaceDirective(t *testing.T) {
	src := `package p

type T struct{}
type G[E any] struct{}

//go:nointerface
func (T) ValHidden() {}

//go:noinline
//go:nointerface
func (*T) PtrHidden() {}

//go:nointerface
func (G[E]) GenHidden() {}

//go:nointerface
func topLevel() {}

//go:nointerface

func (T) DetachedVisible() {}
`
	file, fd := parseTestSource(t, src, "linux", "amd64", ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected diagnostics: %v", ds)
	}

	checkHasNoInterface := func(declName string, want bool) {
		t.Helper()
		node := findDeclNode(t, file, declName)
		found := false
		for _, d := range fd.ForNode(node) {
			if d.Kind == KindGoNoInterface {
				found = true
			}
		}
		if found != want {
			t.Fatalf("%s: has KindGoNoInterface = %v, want %v (dirs=%+v)", declName, found, want, fd.ForNode(node))
		}
	}

	checkHasNoInterface("T.ValHidden", true)
	checkHasNoInterface("(*T).PtrHidden", true)
	checkHasNoInterface("G.GenHidden", true)
	checkHasNoInterface("topLevel", true)
	checkHasNoInterface("T.DetachedVisible", false)

	// Invalid attachments must emit LLGO0102.
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"on_var", "package p\n//go:nointerface\nvar x int\n"},
		{"on_type", "package p\n//go:nointerface\ntype T struct{}\n"},
		{"in_body", "package p\nfunc f() {\n//go:nointerface\n}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, badFD := parseTestSource(t, tc.src, "linux", "amd64", ScopeUser)
			ds := badFD.Diagnostics()
			if len(ds) != 1 || ds[0].Code != "LLGO0102" {
				t.Fatalf("%s: expected single LLGO0102 diagnostic, got %v", tc.name, ds)
			}
		})
	}
}
