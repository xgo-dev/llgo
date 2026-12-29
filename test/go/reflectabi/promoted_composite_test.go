package reflectabi

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/test/go/reflectabi/internal/embedbase"
	"github.com/xgo-dev/llgo/test/go/reflectabi/internal/embedmid"
)

type localPoint struct{ embedbase.Point }
type deepPtrPoint struct{ embedbase.Point }
type sliceElemPoint struct{ embedbase.Point }
type mapValPoint struct{ embedbase.Point }
type chanElemPoint struct{ embedbase.Point }
type arrElemPoint struct{ embedbase.Point }
type fieldElemPoint struct{ embedbase.Point }
type funcArgPoint struct{ embedbase.Point }
type fieldHolderPoint struct{ F fieldElemPoint }
type ptrToTargetPoint struct{ embedbase.Point }

func assertPromotedMethods(t *testing.T, name string, typ reflect.Type, wantVal, wantPtr int) {
	t.Helper()
	if got := typ.NumMethod(); got != wantVal {
		t.Fatalf("%s value NumMethod() = %d, want %d", name, got, wantVal)
	}
	pt := reflect.PointerTo(typ)
	if got := pt.NumMethod(); got != wantPtr {
		t.Fatalf("%s pointer NumMethod() = %d, want %d", name, got, wantPtr)
	}
	m, ok := typ.MethodByName("String")
	if !ok {
		t.Fatalf("%s missing promoted value method String", name)
	}
	vPtr := reflect.New(typ)
	vPtr.Elem().FieldByName("X").SetInt(3)
	vPtr.Elem().FieldByName("Y").SetInt(4)
	out := m.Func.Call([]reflect.Value{vPtr.Elem()})
	if got := out[0].String(); got != "(3,4)" {
		t.Fatalf("%s String() = %q, want (3,4)", name, got)
	}
	pm, ok := pt.MethodByName("Sum")
	if !ok {
		t.Fatalf("%s missing promoted pointer method Sum", name)
	}
	pout := pm.Func.Call([]reflect.Value{vPtr})
	if got := pout[0].Int(); got != 7 {
		t.Fatalf("%s Sum() = %d, want 7", name, got)
	}
}

func TestPromotedMethodsCompositeReflectTypes(t *testing.T) {
	assertPromotedMethods(t, "singlePtr", reflect.TypeOf((*localPoint)(nil)).Elem(), 2, 4)
	assertPromotedMethods(t, "typeFor", reflect.TypeFor[localPoint](), 2, 4)
	assertPromotedMethods(t, "deepPtr", reflect.TypeOf((**deepPtrPoint)(nil)).Elem().Elem(), 2, 4)
	assertPromotedMethods(t, "sliceElem", reflect.TypeOf(([]sliceElemPoint)(nil)).Elem(), 2, 4)
	assertPromotedMethods(t, "mapVal", reflect.TypeOf((map[string]mapValPoint)(nil)).Elem(), 2, 4)
	assertPromotedMethods(t, "chanElem", reflect.TypeOf((chan chanElemPoint)(nil)).Elem(), 2, 4)
	assertPromotedMethods(t, "arrElem", reflect.TypeOf((*[2]arrElemPoint)(nil)).Elem().Elem(), 2, 4)
	assertPromotedMethods(t, "structField", reflect.TypeOf((*fieldHolderPoint)(nil)).Elem().Field(0).Type, 2, 4)
	assertPromotedMethods(t, "funcParam", reflect.TypeOf((func(funcArgPoint))(nil)).In(0), 2, 4)
	assertPromotedMethods(t, "ptrTo", reflect.TypeOf(ptrToTargetPoint{}), 2, 4)
	assertPromotedMethods(t, "crossPkgEmbedOnly", reflect.TypeOf((**embedmid.EmbedOnly)(nil)).Elem().Elem(), 2, 4)
	assertPromotedMethods(t, "crossPkgEmbedDirect", reflect.TypeOf(([]embedmid.EmbedWithDirect)(nil)).Elem(), 3, 6)

	tDirect := reflect.TypeOf(([]embedmid.EmbedWithDirect)(nil)).Elem()
	mLabel, ok := tDirect.MethodByName("Label")
	if !ok {
		t.Fatal("crossPkgEmbedDirect missing direct method Label")
	}
	vDirect := reflect.New(tDirect)
	vDirect.Elem().FieldByName("X").SetInt(3)
	vDirect.Elem().FieldByName("Y").SetInt(4)
	vDirect.Elem().FieldByName("Tag").SetString("ok")
	res := mLabel.Func.Call([]reflect.Value{vDirect.Elem()})
	if got := res[0].String(); got != "ok:(3,4)" {
		t.Fatalf("Label() = %q, want ok:(3,4)", got)
	}
}

func TestCrossPkgUnexportedPromotedInterfaceDispatch(t *testing.T) {
	d := embedmid.DerivedList{List: embedbase.List{Tag: 7}}
	var p embedbase.Pointer = d
	if got := embedbase.ExtractUnderlying(p); got != 70 {
		t.Fatalf("ExtractUnderlying(DerivedList) = %d, want 70", got)
	}
	var pp embedbase.Pointer = &d
	if got := embedbase.ExtractUnderlying(pp); got != 70 {
		t.Fatalf("ExtractUnderlying(*DerivedList) = %d, want 70", got)
	}
}

type devirtScannerIface interface {
	Scan(src any) error
}

type devirtTimeStamp struct {
	*time.Time
}

func (ts devirtTimeStamp) Scan(src any) error {
	if s, ok := src.(string); ok && s == "ok" {
		return nil
	}
	return fmt.Errorf("bad src %v", src)
}

func TestDevirtualizedForeignTypeKeepsMethodTable(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	ts := devirtTimeStamp{Time: &now}
	// Exercise fmt.GoStringer formatting alongside runtime interface assertion
	// to verify upstream devirtualization in fmt never shadows this type's RTTI.
	if s := fmt.Sprintf("%#v", ts); s == "" {
		t.Fatal("fmt.Sprintf Go-syntax formatting returned empty string")
	}
	var boxed any = ts
	sc, ok := boxed.(devirtScannerIface)
	if !ok {
		t.Fatalf("devirtTimeStamp failed dynamic interface assertion (NumMethod=%d)", reflect.TypeOf(boxed).NumMethod())
	}
	if err := sc.Scan("ok"); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
}

func TestPureDeclaredModelPreservesEmbeddedStructFields(t *testing.T) {
	mt := reflect.TypeOf(&embedmid.PureModel{}).Elem()
	f, ok := mt.FieldByName("X")
	if !ok {
		t.Fatalf("PureModel missing promoted embedded field X (numFields=%d)", mt.NumField())
	}
	if f.Type.Kind() != reflect.Int {
		t.Fatalf("PureModel.X kind = %v, want int", f.Type.Kind())
	}
}
