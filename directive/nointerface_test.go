package directive

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/diag"
)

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
	checkHasNoInterface("T.DetachedVisible", true)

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

func TestFilterDiagnosticsAndGoDirectiveParsingEdgeCases(t *testing.T) {
	// FilterDiagnostics returns a filtered snapshot without mutating the original.
	_, fd := parseTestSource(t, "package p\n//go:nointerface\nvar x int\n", "linux", "amd64", ScopeUser)
	if len(fd.Diagnostics()) != 1 {
		t.Fatalf("expected 1 diagnostic before filtering, got %v", fd.Diagnostics())
	}
	filtered := fd.FilterDiagnostics(func(d diag.Diagnostic) bool {
		return d.Code != "LLGO0102"
	})
	if len(filtered.Diagnostics()) != 0 {
		t.Fatalf("expected 0 diagnostics after filtering, got %v", filtered.Diagnostics())
	}
	if len(fd.Diagnostics()) != 1 {
		t.Fatalf("FilterDiagnostics mutated original snapshot: got %v", fd.Diagnostics())
	}

	// //go:cgo_ldflag allows at most one stray trailing quote.
	for _, tc := range []struct {
		name    string
		src     string
		wantErr bool
	}{
		{"single_quoted", "package rt\n//go:cgo_ldflag \"-lm\"\n", false},
		{"one_stray_quote", "package rt\n//go:cgo_ldflag \"-lm\"\"\n", false},
		{"two_stray_quotes", "package rt\n//go:cgo_ldflag \"-lm\"\"\"\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cfd := parseTestSource(t, tc.src, "linux", "amd64", ScopeStdPatch)
			ds := cfd.Diagnostics()
			if tc.wantErr {
				if len(ds) != 1 || !strings.Contains(ds[0].Message, `usage: //go:cgo_ldflag "arg"`) {
					t.Fatalf("%s: expected usage diagnostic, got %v", tc.name, ds)
				}
			} else if len(ds) != 0 {
				t.Fatalf("%s: unexpected diagnostics %v", tc.name, ds)
			}
		})
	}

	// Non-ASCII Unicode whitespace (NBSP \u00a0) immediately after "//go:" is a
	// normal comment, never a directive.
	_, nbspFD := parseTestSource(t, "package p\n//go:\u00a0noinline\n//go:\u00a0cgo_ldflag bad\nvar x int\n", "linux", "amd64", ScopeUser)
	if ds := nbspFD.Diagnostics(); len(ds) != 0 {
		t.Fatalf("expected NBSP comments to be ignored, got diagnostics %v", ds)
	}
	if all := nbspFD.All(); len(all) != 0 {
		t.Fatalf("expected 0 parsed directives for NBSP comments, got %+v", all)
	}

	// Tab immediately after pragma name (`//go:noinline\textra`) is not a
	// recognized pragma in Go's cmd/compile (only ASCII space terminates the name).
	if name, ok := ParseGoCommentDirective("//go:noinline\textra"); !ok || name != "noinline\textra" || IsGoFuncPragma(name, true) {
		t.Fatalf("expected //go:noinline\\textra not to match noinline pragma, got name=%q ok=%v", name, ok)
	}
	if !IsGoFuncPragma("nocheckptr", false) || !IsGoFuncPragma("registerparams", false) {
		t.Fatal("expected nocheckptr and registerparams to be recognized Go function pragmas")
	}

	// //line directives resetting the logical line to 1 must not prevent a
	// blank-line-separated pragma on a later physical line from binding to func.
	lineSrc := "package p\n\n//line generated.go:1\n//go:noescape\n\nfunc f(p *int) {}\n"
	_, lineFD := parseTestSource(t, lineSrc, "linux", "amd64", ScopeUser)
	if ds := lineFD.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected diagnostics with //line before blank-line pragma: %v", ds)
	}
	lineAll := lineFD.All()
	if len(lineAll) != 1 || lineAll[0].Kind != KindGoNoEscape || lineAll[0].LocalName != "f" || lineAll[0].Target == nil {
		t.Fatalf("expected blank-line //go:noescape after //line to bind to f, got %+v", lineAll)
	}

	// Tab-separated //go:embed must still parse as KindGoEmbed (agreeing with
	// packages.LoadGraph's TestLoadGraphEmbedTabAndBuildConstraints), while
	// tab-separated //go:noinline\textra remains ignored as a plain comment.
	embedTabSrc := "package p\nimport _ \"embed\"\n//go:embed\tdata/hello.txt\nvar msg string\n//go:noinline\textra\nvar x int\n"
	_, embedTabFD := parseTestSource(t, embedTabSrc, "linux", "amd64", ScopeUser)
	if ds := embedTabFD.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected diagnostics for tab-separated //go:embed: %v", ds)
	}
	embedAll := embedTabFD.All()
	if len(embedAll) != 1 || embedAll[0].Kind != KindGoEmbed || len(embedAll[0].Patterns) != 1 || embedAll[0].Patterns[0] != "data/hello.txt" {
		t.Fatalf("expected single KindGoEmbed with pattern data/hello.txt, got %+v", embedAll)
	}
}
