package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
	"github.com/xgo-dev/llgo/target"
)

func TestGoIR_ExternalGlobalAliasesDeduplicated(t *testing.T) {
	src := `package extalias

import _ "unsafe"

//go:linkname scalarA C.shared_ext_scalar
var scalarA int32

//llgo:link scalarB C.shared_ext_scalar
var scalarB int32

//llgo:link wideA C.shared_ext_wide
var wideA int32

//go:linkname wideB C.shared_ext_wide
var wideB [2]int64

func ReadBoth() (int32, int32, int64) {
	return scalarA, scalarB, wideB[0] + int64(wideA)
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve linux/amd64: %v", err)
	}
	pkg := buildFromSource(t, "example.com/extalias", src, spec, directive.ScopeUser, nil, nil)

	counts := make(map[string]int)
	var wideSize int64
	var wideAlign int32
	for gi := range pkg.NumGlobals() {
		g := pkg.Global(gi)
		counts[g.Sym]++
		if g.Sym == "shared_ext_scalar" && !g.External {
			t.Fatalf("shared_ext_scalar expected External=true, got %+v", g)
		}
		if g.Sym == "shared_ext_wide" {
			wideSize = pkg.Type(g.TypeID).Size()
			wideAlign = g.Align
		}
	}
	if counts["shared_ext_scalar"] != 1 {
		t.Fatalf("shared_ext_scalar emitted %d globals, want 1", counts["shared_ext_scalar"])
	}
	if counts["shared_ext_wide"] != 1 {
		t.Fatalf("shared_ext_wide emitted %d globals, want 1", counts["shared_ext_wide"])
	}
	if wideSize != 16 || wideAlign < 8 {
		t.Fatalf("shared_ext_wide merged size=%d align=%d, want size=16 align>=8", wideSize, wideAlign)
	}

	cgu := lir.NewCGU("example.com/extalias", spec.PtrSize())
	if err := staticdata.Lower(pkg, cgu, staticdata.Options{}); err != nil {
		t.Fatalf("staticdata.Lower failed on aliased external globals: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify failed: %v", err)
	}
}
