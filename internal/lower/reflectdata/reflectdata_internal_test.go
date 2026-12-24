package reflectdata

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func TestGoirToABIKindCoversAllDataKindsAndCallConv(t *testing.T) {
	for k := goir.TypeBool; k <= goir.TypeVector; k++ {
		if int(k) >= len(goirToABIKind) || goirToABIKind[k] == 0 {
			t.Fatalf("goirToABIKind[%s] = 0, want non-zero abi.Kind", k)
		}
	}
	if goirToABIKind[goir.TypeVector] != abiKindVector {
		t.Fatalf("goirToABIKind[TypeVector] = %d, want %d", goirToABIKind[goir.TypeVector], abiKindVector)
	}
	if got := lowerCallConv(directive.CallConvGo); got != lir.CCGo {
		t.Fatalf("lowerCallConv(Go) = %v, want CCGo", got)
	}
	if got := lowerCallConv(directive.CallConvCdecl); got != lir.CCC {
		t.Fatalf("lowerCallConv(Cdecl) = %v, want CCC", got)
	}
	if got := lowerCallConv(directive.CallConvStdcall); got != lir.CCStdcall {
		t.Fatalf("lowerCallConv(Stdcall) = %v, want CCStdcall", got)
	}
}

func TestTypeStrHelpersEdgeCases(t *testing.T) {
	if got := shortPkgName(""); got != "" {
		t.Fatalf("shortPkgName(\"\") = %q, want empty", got)
	}
	if got := shortPkgName("pkg/v2"); got != "pkg" {
		t.Fatalf("shortPkgName(\"pkg/v2\") = %q, want pkg", got)
	}
	if got := shortPkgName("gopkg.in/yaml.v3"); got != "yaml" {
		t.Fatalf("shortPkgName(\"gopkg.in/yaml.v3\") = %q, want yaml", got)
	}
	if got := isMajorVersionSegment("v2x"); got {
		t.Fatal("isMajorVersionSegment(\"v2x\") = true, want false")
	}
	if p, s, n := parseNamedTypeIdentity(""); p != "" || s != "" || n != "" {
		t.Fatalf("parseNamedTypeIdentity(\"\") = (%q,%q,%q), want empty", p, s, n)
	}
	var invalid goir.Type
	if got := formatGoTypeString(invalid, nil); got != "invalid" {
		t.Fatalf("formatGoTypeString(invalid) = %q, want invalid", got)
	}
	if isPredeclaredBasicType(invalid) {
		t.Fatal("isPredeclaredBasicType(invalid) = true, want false")
	}
	if isTypeNameExported(invalid) {
		t.Fatal("isTypeNameExported(invalid) = true, want false")
	}

	// Verify cycle guard returns "@<depth>" when active already contains t.ID().
	pkg := goir.NewPackage("example.com/cyc", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	sID := pkg.AddStructType("", []goir.FieldDesc{{Name: "A", TypeID: intT}})
	pkg.Freeze()
	st := pkg.Type(sID)
	if got := formatGoTypeString(st, map[goir.TypeID]int{sID: 3}); got != "@3" {
		t.Fatalf("formatGoTypeString(active cycle) = %q, want @3", got)
	}
}
