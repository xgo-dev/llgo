package typelayout_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
)

func TestLowerCallConvSpecSync(t *testing.T) {
	for _, dcc := range directive.AllCallConvs() {
		lcc := typelayout.LowerCallConv(dcc)
		spec, ok := lcc.LookupSpec()
		if !ok {
			t.Fatalf("LowerCallConv(%v) returned invalid lir.CallConv %d", dcc, lcc)
		}
		if spec.DirectiveAlias != dcc.String() {
			t.Fatalf("LowerCallConv(%v) -> %s has DirectiveAlias %q, want %q", dcc, spec.Name, spec.DirectiveAlias, dcc.String())
		}
		if spec.NeedsCABI != dcc.IsNative() {
			t.Fatalf("LowerCallConv(%v) -> %s NeedsCABI=%v, want %v", dcc, spec.Name, spec.NeedsCABI, dcc.IsNative())
		}
		if spec.IsForeign != dcc.IsNative() {
			t.Fatalf("LowerCallConv(%v) -> %s IsForeign=%v, want %v", dcc, spec.Name, spec.IsForeign, dcc.IsNative())
		}
		if spec.SupportsVariadic != dcc.SupportsNativeVariadic() {
			t.Fatalf("LowerCallConv(%v) -> %s SupportsVariadic=%v, want %v", dcc, spec.Name, spec.SupportsVariadic, dcc.SupportsNativeVariadic())
		}
	}

	if got := typelayout.LowerCallConv(directive.CallConv(99)); got != lir.CCGo {
		t.Fatalf("LowerCallConv(unknown) = %v, want CCGo", got)
	}
}
