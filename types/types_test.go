package types

import (
	gotypes "go/types"
	"testing"
)

func TestNilSafeStdlibTypeAndObjectHandles(t *testing.T) {
	var pkg Package
	intType := gotypes.Typ[gotypes.Int]
	h := pkg.Type(intType)
	if h == nil || h.GoType() != intType || h.HasHostLayout() || h.IsNativeFunc() {
		t.Fatalf("unexpected Type handle for stdlib int: %+v", h)
	}

	varObj := gotypes.NewVar(0, nil, "x", intType)
	oh := pkg.Object(varObj)
	if oh == nil || oh.GoObject() != varObj || oh.IsTLS() || oh.IsGLS() || oh.IsNonBlocking() {
		t.Fatalf("unexpected Object handle for stdlib var: %+v", oh)
	}
	if _, ok := oh.LinkSpec(); ok {
		t.Fatal("expected LinkSpec() ok == false for plain stdlib var")
	}
}
