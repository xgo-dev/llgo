package reflectmethod

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/test/go/reflectmethod/embeddep"
)

type Point struct {
	X, Y int
}

func (p Point) Sum() int        { return p.X + p.Y }
func (p Point) Diff() int       { return p.X - p.Y }
func (p Point) Scale(k int) int { return (p.X + p.Y) * k }
func (p Point) Label() string   { return "point" }

// MyPoint embeds Point with 4 value-receiver methods and is NEVER constructed
// or called directly anywhere in this package (regression test for #3655).
type MyPoint struct {
	Point
}

type MyPointPtrWrap struct {
	*embeddep.PtrBase
}

type MyPointCrossPkg struct {
	embeddep.Base
}

type MyPointSliceElem struct {
	Point
}

type MyPointMapVal struct {
	Point
}

type MyPointChanElem struct {
	Point
}

type MyPointStructField struct {
	Point
}

type MyPointFuncParam struct {
	Point
}

type MyPointTypeFor struct {
	Point
}

type MyPointDoublePtr struct {
	Point
}

func assertFourPointMethods(t *testing.T, label string, rt reflect.Type) {
	t.Helper()
	if got := rt.NumMethod(); got != 4 {
		t.Fatalf("%s: NumMethod() = %d, want 4", label, got)
	}
	wantNames := []string{"Diff", "Label", "Scale", "Sum"}
	for i, want := range wantNames {
		m := rt.Method(i)
		if m.Name != want {
			t.Fatalf("%s: Method(%d).Name = %q, want %q", label, i, m.Name, want)
		}
		if _, ok := rt.MethodByName(want); !ok {
			t.Fatalf("%s: MethodByName(%q) returned false", label, want)
		}
	}
}

func TestPromotedEmbeddedMethodsOnUnconstructedBoxedTypes(t *testing.T) {
	// Exact #3655 case: (*MyPoint)(nil) boxed into any, MyPoint never constructed.
	pt := reflect.TypeOf((*MyPoint)(nil)).Elem()
	assertFourPointMethods(t, "(*MyPoint)(nil).Elem()", pt)
	assertFourPointMethods(t, "(*MyPoint)(nil)", reflect.TypeOf((*MyPoint)(nil)))

	// Verify promoted method can be invoked through reflect on a fresh reflect.New value.
	inst := reflect.New(pt)
	inst.Elem().Field(0).Field(0).SetInt(7)
	inst.Elem().Field(0).Field(1).SetInt(3)
	res := inst.Elem().MethodByName("Scale").Call([]reflect.Value{reflect.ValueOf(5)})
	if got := res[0].Int(); got != 50 {
		t.Fatalf("MyPoint.Scale(5) = %d, want 50", got)
	}

	// Composite wrappers carrying never-constructed named embedded types.
	assertFourPointMethods(t, "(**MyPointDoublePtr)(nil)", reflect.TypeOf((**MyPointDoublePtr)(nil)).Elem().Elem())
	assertFourPointMethods(t, "([]MyPointSliceElem)(nil)", reflect.TypeOf(([]MyPointSliceElem)(nil)).Elem())
	assertFourPointMethods(t, "(map[int]MyPointMapVal)(nil)", reflect.TypeOf((map[int]MyPointMapVal)(nil)).Elem())
	assertFourPointMethods(t, "(chan MyPointChanElem)(nil)", reflect.TypeOf((chan MyPointChanElem)(nil)).Elem())
	assertFourPointMethods(t, "struct{ P MyPointStructField }", reflect.TypeOf((*struct{ P MyPointStructField })(nil)).Elem().Field(0).Type)
	assertFourPointMethods(t, "func(MyPointFuncParam)", reflect.TypeOf((func(MyPointFuncParam))(nil)).In(0))
	assertFourPointMethods(t, "reflect.TypeFor[MyPointTypeFor]()", reflect.TypeFor[MyPointTypeFor]())

	// Cross-package embedded value-receiver struct never constructed directly.
	cp := reflect.TypeOf((*MyPointCrossPkg)(nil)).Elem()
	if got := cp.NumMethod(); got != 4 {
		t.Fatalf("MyPointCrossPkg.NumMethod() = %d, want 4", got)
	}
	cpInst := reflect.New(cp)
	cpInst.Elem().Field(0).Field(0).SetInt(10)
	cpInst.Elem().Field(0).Field(1).SetInt(20)
	m4 := cpInst.Elem().MethodByName("M4").Call([]reflect.Value{reflect.ValueOf(5)})
	if got := m4[0].Int(); got != 35 {
		t.Fatalf("MyPointCrossPkg.M4(5) = %d, want 35", got)
	}

	// Cross-package embedded pointer-receiver struct never constructed directly.
	pw := reflect.TypeOf((*MyPointPtrWrap)(nil)).Elem()
	if got := pw.NumMethod(); got != 2 {
		t.Fatalf("MyPointPtrWrap.NumMethod() = %d, want 2", got)
	}
	if _, ok := pw.MethodByName("Inc"); !ok {
		t.Fatal("MyPointPtrWrap missing promoted pointer-receiver method Inc")
	}
	if _, ok := pw.MethodByName("Val"); !ok {
		t.Fatal("MyPointPtrWrap missing promoted pointer-receiver method Val")
	}
}

type secretIface interface {
	secretTag() int
}

type secretImpl struct {
	v int
}

func (s secretImpl) secretTag() int { return s.v }

func TestReflectImplementsUnexportedMethodInterface(t *testing.T) {
	st := reflect.TypeOf(secretImpl{v: 9})
	it := reflect.TypeOf((*secretIface)(nil)).Elem()
	if !st.Implements(it) {
		t.Fatal("secretImpl must implement secretIface via reflect.Type.Implements")
	}
}

func TestForeignOverriddenEmbeddedIfaceMethod(t *testing.T) {
	var c embeddep.Coder = embeddep.PrefixCoder{
		Prefix: "v1",
		Coder:  embeddep.RawCoder{},
	}
	if got := c.Encode("pod"); got != "v1:raw:pod" {
		t.Fatalf("PrefixCoder.Encode = %q, want %q", got, "v1:raw:pod")
	}
}

type shadowInner struct {
	Secret string
}

func (s shadowInner) String() string   { return "inner-string" }
func (s shadowInner) GoString() string { return "inner-gostring" }

type shadowOuter struct {
	Host string
	shadowInner
}

func (o *shadowOuter) String() string   { return "outer-string:" + o.Host }
func (o *shadowOuter) GoString() string { return "outer-gostring:" + o.Host }

func TestPointerReceiverShadowsEmbeddedValueStringer(t *testing.T) {
	if got := reflect.TypeOf(shadowOuter{}).NumMethod(); got != 0 {
		t.Fatalf("shadowOuter.NumMethod() = %d, want 0", got)
	}
	val := shadowOuter{Host: "localhost", shadowInner: shadowInner{Secret: "ok"}}
	if got := fmt.Sprintf("%#v", val); !strings.Contains(got, "shadowOuter") || strings.Contains(got, "inner-gostring") {
		t.Fatalf("fmt.Sprintf(%%#v, shadowOuter) = %q, want struct syntax without inner-gostring", got)
	}
	if got := fmt.Sprintf("%v", val); strings.Contains(got, "inner-string") {
		t.Fatalf("fmt.Sprintf(%%v, shadowOuter) = %q, must not invoke shadowed inner String()", got)
	}
	if got := fmt.Sprintf("%v", &val); got != "outer-string:localhost" {
		t.Fatalf("fmt.Sprintf(%%v, &shadowOuter) = %q, want outer-string:localhost", got)
	}
	if got := fmt.Sprintf("%#v", &val); got != "outer-gostring:localhost" {
		t.Fatalf("fmt.Sprintf(%%#v, &shadowOuter) = %q, want outer-gostring:localhost", got)
	}

	// Cross-package foreign struct with pointer-receiver shadowing embedded value methods.
	if got := reflect.TypeOf((**embeddep.ShadowConfig)(nil)).Elem().Elem().NumMethod(); got != 0 {
		t.Fatalf("embeddep.ShadowConfig.NumMethod() = %d, want 0", got)
	}
	fcfg := embeddep.ShadowConfig{Host: "api", ShadowTLS: embeddep.ShadowTLS{Token: "ok"}}
	if got, want := fmt.Sprintf("%#v", fcfg), `embeddep.ShadowConfig{Host:"api", ShadowTLS:tls-gostring}`; got != want {
		t.Fatalf("fmt.Sprintf(%%#v, embeddep.ShadowConfig) = %q, want %q", got, want)
	}
	if got, want := fmt.Sprintf("%v", fcfg), `{api tls-string}`; got != want {
		t.Fatalf("fmt.Sprintf(%%v, embeddep.ShadowConfig) = %q, want %q", got, want)
	}
}
