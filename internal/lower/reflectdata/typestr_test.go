package reflectdata_test

import (
	"encoding/binary"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
)

// TestReflectdataGoSyntaxTypeNamesAndPkgPath verifies that abi.Type.Str emits
// standard Go reflect syntax (never internal canonical N("...") encodings),
// sets TFlagNamed on both named and predeclared basic types, and emits
// UncommonType.PkgPath even for methodless named types.
func TestReflectdataGoSyntaxTypeNamesAndPkgPath(t *testing.T) {
	const (
		tflagUncommon uint8 = 1 << 0
		tflagNamed    uint8 = 1 << 2
	)

	pkg := goir.NewPackage("example.com/fmtstr", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	u8T := pkg.AddBasicType(goir.TypeUint8)
	strT := pkg.AddBasicType(goir.TypeString)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)

	personID := pkg.AddStructType("encoding/binary.Person", []goir.FieldDesc{
		{Name: "Age", TypeID: intT},
	})
	ptrPersonID := pkg.AddPointerType(personID)
	slicePersonID := pkg.AddSliceType(personID)
	arrPersonID := pkg.AddArrayType(personID, 3)

	v2TypeID := pkg.AddStructType("math/rand/v2.Rand", []goir.FieldDesc{
		{Name: "Seed", TypeID: intT},
	})
	topV2TypeID := pkg.AddStructType("pkg/v2.Thing", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	nonVerTypeID := pkg.AddStructType("example.com/v2x.Item", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	dotVerTypeID := pkg.AddStructType("gopkg.in/yaml.v3.Node", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	localTypeID := pkg.AddStructType("encoding/binary.TestNoFixedSize.Local#2", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	methodLocalID := pkg.AddStructType("(*encoding/binary.Foo).Bar.Local#2", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	genMethodLocalID := pkg.AddStructType("(*encoding/binary.Foo[int]).Bar.Local#2", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	directMethodLocalID := pkg.AddStructType("(encoding/binary.Foo).Local", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	nonDigitHashID := pkg.AddStructType("example.com/fmtstr.Keep#abc", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	bracketHashID := pkg.AddStructType("example.com/fmtstr.Box[T#1]", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	unexportedID := pkg.AddStructType("example.com/fmtstr.hidden", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	ptrUnexportedID := pkg.AddPointerType(unexportedID)
	ptrUnsafeID := pkg.AddPointerType(uptrT)
	genTypeID := pkg.AddStructType("example.com/fmtstr.Box[int]", []goir.FieldDesc{
		{Name: "V", TypeID: intT},
	})
	genCrossPkgID := pkg.AddStructType("example.com/fmtstr.Future[example.com/sub.Item]", []goir.FieldDesc{
		{Name: "V", TypeID: intT},
	})
	genNestedPtrID := pkg.AddStructType("example.com/fmtstr.Future[*example.com/fmtstr.Tuple[error]]", []goir.FieldDesc{
		{Name: "V", TypeID: intT},
	})
	mapID := pkg.AddMapType(strT, ptrPersonID)
	chBothID := pkg.AddChanType(intT, 3)
	chRecvID := pkg.AddChanType(intT, 1)
	chSendID := pkg.AddChanType(intT, 2)
	chOfRecvID := pkg.AddChanType(chRecvID, 3)
	namedRecvChID := pkg.DeclareNamedType("example.com/fmtstr.MyRecvChan")
	pkg.CompleteChanType(namedRecvChID, intT, 1)
	chOfNamedRecvID := pkg.AddChanType(namedRecvChID, 3)

	errSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
	errIfaceID := pkg.AddInterfaceType("error", []goir.MethodDesc{{Name: "Error", SigID: errSig}})
	emptyIfaceID := pkg.AddInterfaceType("", nil)
	anonIfaceSig := pkg.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{strT, errIfaceID}, directive.CallConvGo, false)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	anonIfaceID := pkg.AddInterfaceType("", []goir.MethodDesc{
		{Name: "Foo", SigID: anonIfaceSig},
		{Name: "bar", PkgPath: "example.com/fmtstr", SigID: voidSig},
	})

	fnZeroID := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	fnOneID := pkg.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{strT}, directive.CallConvGo, false)
	strSliceID := pkg.AddSliceType(strT)
	fnVarID := pkg.AddFuncType([]goir.TypeID{intT, strSliceID}, []goir.TypeID{intT, errIfaceID}, directive.CallConvGo, true)

	emptyStructID := pkg.AddStructType("", nil)
	anonStructID := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "A", TypeID: intT},
		{Name: "b", PkgPath: "example.com/fmtstr", TypeID: strT, Tag: `json:"b"`},
		{Name: "Person", TypeID: personID, Embedded: true},
	})
	_ = u8T
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/fmtstr", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{PruneMethodTables: true}); err != nil {
		t.Fatalf("Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	ws, cs := int64(8), int64(48)
	cases := []struct {
		label      string
		tid        goir.TypeID
		wantStr    string
		wantNamed  bool
		wantPkg    string
		kindSize   int64
		wantExport bool
	}{
		{"int", intT, "int", true, "", cs, false},
		{"unsafe.Pointer", uptrT, "unsafe.Pointer", true, "unsafe", cs, true},
		{"binary.Person", personID, "binary.Person", true, "encoding/binary", cs + 4*ws, true},
		{"*binary.Person", ptrPersonID, "*binary.Person", false, "", cs + ws, true},
		{"[]binary.Person", slicePersonID, "[]binary.Person", false, "", cs + ws, false},
		{"[3]binary.Person", arrPersonID, "[3]binary.Person", false, "", cs + 3*ws, false},
		{"rand.Rand", v2TypeID, "rand.Rand", true, "math/rand/v2", cs + 4*ws, true},
		{"pkg/v2.Thing", topV2TypeID, "pkg.Thing", true, "pkg/v2", cs + 4*ws, true},
		{"v2x.Item", nonVerTypeID, "v2x.Item", true, "example.com/v2x", cs + 4*ws, true},
		{"yaml.Node", dotVerTypeID, "yaml.Node", true, "gopkg.in/yaml.v3", cs + 4*ws, true},
		{"local type", localTypeID, "binary.Local", true, "encoding/binary", cs + 4*ws, true},
		{"method local", methodLocalID, "binary.Local", true, "encoding/binary", cs + 4*ws, true},
		{"generic method local", genMethodLocalID, "binary.Local", true, "encoding/binary", cs + 4*ws, true},
		{"direct method local", directMethodLocalID, "binary.Local", true, "encoding/binary", cs + 4*ws, true},
		{"non-digit hash", nonDigitHashID, "fmtstr.Keep#abc", true, "example.com/fmtstr", cs + 4*ws, true},
		{"bracket hash", bracketHashID, "fmtstr.Box[T#1]", true, "example.com/fmtstr", cs + 4*ws, true},
		{"unexported", unexportedID, "fmtstr.hidden", true, "example.com/fmtstr", cs + 4*ws, false},
		{"*unexported", ptrUnexportedID, "*fmtstr.hidden", false, "", cs + ws, false},
		{"*unsafe.Pointer", ptrUnsafeID, "*unsafe.Pointer", false, "", cs + ws, true},
		{"generic Box[int]", genTypeID, "fmtstr.Box[int]", true, "example.com/fmtstr", cs + 4*ws, true},
		{"generic Future[sub.Item]", genCrossPkgID, "fmtstr.Future[example.com/sub.Item]", true, "example.com/fmtstr", cs + 4*ws, true},
		{"generic Future[*Tuple[error]]", genNestedPtrID, "fmtstr.Future[*example.com/fmtstr.Tuple[error]]", true, "example.com/fmtstr", cs + 4*ws, true},
		{"map", mapID, "map[string]*binary.Person", false, "", cs, false},
		{"chan int", chBothID, "chan int", false, "", cs + 2*ws, false},
		{"<-chan int", chRecvID, "<-chan int", false, "", cs + 2*ws, false},
		{"chan<- int", chSendID, "chan<- int", false, "", cs + 2*ws, false},
		{"chan (<-chan int)", chOfRecvID, "chan (<-chan int)", false, "", cs + 2*ws, false},
		{"chan named recv", chOfNamedRecvID, "chan fmtstr.MyRecvChan", false, "", cs + 2*ws, false},
		{"error", errIfaceID, "error", true, "", cs + 4*ws, false},
		{"empty iface", emptyIfaceID, "interface {}", false, "", cs + 4*ws, false},
		{"anon iface", anonIfaceID, "interface { Foo(int) (string, error); fmtstr.bar() }", false, "", cs + 4*ws, false},
		{"func()", fnZeroID, "func()", false, "", cs + ws, false},
		{"func(int) string", fnOneID, "func(int) string", false, "", cs + ws, false},
		{"func variadic", fnVarID, "func(int, ...string) (int, error)", false, "", cs + ws, false},
		{"struct {}", emptyStructID, "struct {}", false, "", cs + 4*ws, false},
		{"anon struct", anonStructID, `struct { A int; b string "json:\"b\""; binary.Person }`, false, "", cs + 4*ws, false},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			g := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(tc.tid)))
			if g == nil {
				t.Fatalf("missing descriptor for %s", tc.label)
			}
			strOff := int32(binary.LittleEndian.Uint32(g.Data[4*ws+8 : 4*ws+12]))
			gotStr, gotExp := decodeABINameAt(g.Data, strOff)
			if gotStr != tc.wantStr {
				t.Fatalf("Str = %q, want %q", gotStr, tc.wantStr)
			}
			if gotExp != tc.wantExport {
				t.Fatalf("Str exported = %v, want %v", gotExp, tc.wantExport)
			}
			tflag := g.Data[2*ws+4]
			if (tflag&tflagNamed != 0) != tc.wantNamed {
				t.Fatalf("TFlagNamed = %v, want %v", tflag&tflagNamed != 0, tc.wantNamed)
			}
			if tc.wantPkg != "" {
				if tflag&tflagUncommon == 0 {
					t.Fatalf("expected TFlagUncommon for named type with PkgPath %q", tc.wantPkg)
				}
				pkgOff := int32(binary.LittleEndian.Uint32(g.Data[tc.kindSize : tc.kindSize+4]))
				gotPkg, _ := decodeABINameAt(g.Data, pkgOff)
				if gotPkg != tc.wantPkg {
					t.Fatalf("UncommonType.PkgPath = %q, want %q", gotPkg, tc.wantPkg)
				}
			}
		})
	}
}
