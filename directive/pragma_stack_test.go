package directive

import (
	"strings"
	"testing"
)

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

func TestGoUintptrKeepAliveAndLocalEmbedDiagnostics(t *testing.T) {
	src := `package p

//go:uintptrkeepalive
func okKeepAlive(uintptr) {}

//go:uintptrkeepalive

func detachedKeepAlive(uintptr) {}
`
	_, fd := parseTestSource(t, src, "darwin", "arm64", ScopeStdPatch)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("expected zero diagnostics, got %v", ds)
	}
	all := fd.All()
	if len(all) != 2 || all[0].Kind != KindGoUintptrKeepAlive || all[0].LocalName != "okKeepAlive" ||
		all[1].Kind != KindGoUintptrKeepAlive || all[1].LocalName != "detachedKeepAlive" {
		t.Fatalf("unexpected uintptrkeepalive directives: %+v", all)
	}

	_, fdVarErr := parseTestSource(t, "package p\n//go:uintptrkeepalive\nvar x int\n", "darwin", "arm64", ScopeStdPatch)
	if ds := fdVarErr.Diagnostics(); len(ds) != 1 || ds[0].Code != "LLGO0102" {
		t.Fatalf("expected LLGO0102 for //go:uintptrkeepalive on var, got %v", ds)
	}

	localEmbed := `package p
import _ "embed"
func f() {
	//go:embed x.txt
	var s string
	_ = s
}
`
	_, fdEmb := parseTestSource(t, localEmbed, "darwin", "arm64", ScopeUser)
	if ds := fdEmb.Diagnostics(); len(ds) != 1 || !strings.Contains(ds[0].Message, "go:embed cannot apply to var inside func") {
		t.Fatalf("expected 'go:embed cannot apply to var inside func', got %v", ds)
	}
}
