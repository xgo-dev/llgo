package reflectdata_test

import (
	"encoding/binary"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
)

func TestReflectdataNestedVargenAndDeclaredPkgShortName(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	pkg.SetPkgShortName("test/embed0", "p")
	intT := pkg.AddBasicType(goir.TypeInt)

	nestedSimpleID := pkg.AddStructType("main.T[int;int]\u00b72", nil)
	nestedArgID := pkg.AddStructType("main.T[int;main.U[int;int]\u00b73]\u00b72", nil)
	localIntID := pkg.DeclareNamedType("main.Int\u00b76")
	pkg.CompleteBasicType(localIntID, goir.TypeInt)
	argOnlyVargenID := pkg.AddStructType("main.Box[main.Int\u00b76]", nil)
	nonDigitVargenID := pkg.AddStructType("main.Keep\u00b7abc", nil)

	fooSig := pkg.AddFuncType([]goir.TypeID{intT}, nil, directive.CallConvGo, false)
	embedI1ID := pkg.AddInterfaceType("test/embed0.I1", []goir.MethodDesc{
		{Name: "Foo", SigID: fooSig},
	})
	embedI2ID := pkg.AddInterfaceType("test/embed0.I2", []goir.MethodDesc{
		{Name: "foo", PkgPath: "test/embed0", SigID: fooSig},
	})
	anonEmbedIfaceID := pkg.AddInterfaceType("", []goir.MethodDesc{
		{Name: "foo", PkgPath: "test/embed0", SigID: fooSig},
	})
	pkg.Freeze()

	cgu := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{PruneMethodTables: true}); err != nil {
		t.Fatalf("Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	const ws = int64(8)
	const cs = int64(48)
	cases := []struct {
		label    string
		tid      goir.TypeID
		wantStr  string
		wantPkg  string
		kindSize int64
	}{
		{"nested T[int;int]", nestedSimpleID, "main.T[int;int]", "main", cs + 4*ws},
		{"nested T[int;U[int;int] vargen 3]", nestedArgID, "main.T[int;main.U[int;int]\u00b73]", "main", cs + 4*ws},
		{"local Int vargen 6", localIntID, "main.Int", "main", cs},
		{"arg-only vargen preserved", argOnlyVargenID, "main.Box[main.Int\u00b76]", "main", cs + 4*ws},
		{"non-digit middle-dot kept", nonDigitVargenID, "main.Keep\u00b7abc", "main", cs + 4*ws},
		{"declared pkg name p.I1", embedI1ID, "p.I1", "test/embed0", cs + 4*ws},
		{"declared pkg name p.I2", embedI2ID, "p.I2", "test/embed0", cs + 4*ws},
		{"anon iface unexported p.foo", anonEmbedIfaceID, "interface { p.foo(int) }", "", cs + 4*ws},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			g := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(tc.tid)))
			if g == nil {
				t.Fatalf("missing descriptor for %s", tc.label)
			}
			strOff := int32(binary.LittleEndian.Uint32(g.Data[4*ws+8 : 4*ws+12]))
			gotStr, _ := decodeABINameAt(g.Data, strOff)
			if gotStr != tc.wantStr {
				t.Fatalf("Str = %q, want %q", gotStr, tc.wantStr)
			}
			if tc.wantPkg != "" {
				pkgOff := int32(binary.LittleEndian.Uint32(g.Data[tc.kindSize : tc.kindSize+4]))
				gotPkg, _ := decodeABINameAt(g.Data, pkgOff)
				if gotPkg != tc.wantPkg {
					t.Fatalf("UncommonType.PkgPath = %q, want %q", gotPkg, tc.wantPkg)
				}
			}
		})
	}
}
