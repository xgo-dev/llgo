package gotest

import (
	"reflect"
	"testing"
)

type directIfaceGetter interface {
	IsNil() bool
	Val() int
	RecoverMsg(out *any)
	RecoverPair(out *any) (int, int)
}

type directStruct struct {
	P *int
}

func (s directStruct) IsNil() bool { return s.P == nil }
func (s directStruct) Val() int {
	if s.P == nil {
		return -4
	}
	return *s.P
}
func (s directStruct) RecoverMsg(out *any) {
	*out = recover()
}
func (s directStruct) RecoverPair(out *any) (int, int) {
	*out = recover()
	return s.Val(), 7
}

type directArr1 [1]*int

func (a directArr1) IsNil() bool { return a[0] == nil }
func (a directArr1) Val() int {
	if a[0] == nil {
		return -1
	}
	return *a[0]
}
func (a directArr1) RecoverMsg(out *any) {
	*out = recover()
}
func (a directArr1) RecoverPair(out *any) (int, int) {
	*out = recover()
	return a.Val(), 8
}

type indirectLeadZero struct {
	Z struct{}
	P *int
}

func (s indirectLeadZero) IsNil() bool { return s.P == nil }
func (s indirectLeadZero) Val() int {
	if s.P == nil {
		return -2
	}
	return *s.P
}
func (s indirectLeadZero) RecoverMsg(out *any) {
	*out = recover()
}
func (s indirectLeadZero) RecoverPair(out *any) (int, int) {
	*out = recover()
	return s.Val(), 9
}

type indirectTrailZero struct {
	P *int
	_ [0]int
}

func (s indirectTrailZero) IsNil() bool { return s.P == nil }
func (s indirectTrailZero) Val() int {
	if s.P == nil {
		return -3
	}
	return *s.P
}
func (s indirectTrailZero) RecoverMsg(out *any) {
	*out = recover()
}
func (s indirectTrailZero) RecoverPair(out *any) (int, int) {
	*out = recover()
	return s.Val(), 10
}

//go:noinline
func callDirectGetter(g directIfaceGetter) (bool, int) {
	return g.IsNil(), g.Val()
}

//go:noinline
func deferRecoverOnGetter(g directIfaceGetter, payload string) (got any) {
	defer g.RecoverMsg(&got)
	panic(payload)
}

//go:noinline
func deferRecoverPairOnGetter(g directIfaceGetter, payload string) (got any) {
	defer g.RecoverPair(&got)
	panic(payload)
}

func TestDirectIfaceSinglePointerAggregates(t *testing.T) {
	v := 99

	// Zero-value (nil pointer field) value-receiver calls must NOT trigger nil-wrapper panic.
	if isNil, val := callDirectGetter(directStruct{nil}); !isNil || val != -4 {
		t.Fatalf("directStruct{nil}: got (%v, %d), want (true, -4)", isNil, val)
	}
	if isNil, val := callDirectGetter(directStruct{&v}); isNil || val != 99 {
		t.Fatalf("directStruct{&v}: got (%v, %d), want (false, 99)", isNil, val)
	}
	// Pointer *directStruct boxed as interface: non-nil must deref cleanly, typed-nil must panic.
	if isNil, val := callDirectGetter(&directStruct{nil}); !isNil || val != -4 {
		t.Fatalf("&directStruct{nil}: got (%v, %d), want (true, -4)", isNil, val)
	}
	if isNil, val := callDirectGetter(&directStruct{&v}); isNil || val != 99 {
		t.Fatalf("&directStruct{&v}: got (%v, %d), want (false, 99)", isNil, val)
	}
	// Also test local concrete MakeIface -> IfaceCall path (devirtualization candidate).
	var localPtr directIfaceGetter = &directStruct{&v}
	if localPtr.IsNil() || localPtr.Val() != 99 {
		t.Fatalf("local *directStruct devirt: got (%v, %d), want (false, 99)", localPtr.IsNil(), localPtr.Val())
	}
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"opaque_nil_ptr", func() { callDirectGetter((*directStruct)(nil)) }},
		{"local_nil_ptr", func() {
			var g directIfaceGetter = (*directStruct)(nil)
			_ = g.Val()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rec any
			func() {
				defer func() { rec = recover() }()
				tc.fn()
			}()
			if rec == nil {
				t.Fatalf("%s: expected nil-receiver panic calling value method on (*directStruct)(nil)", tc.name)
			}
		})
	}

	if isNil, val := callDirectGetter(directArr1{nil}); !isNil || val != -1 {
		t.Fatalf("directArr1{nil}: got (%v, %d), want (true, -1)", isNil, val)
	}
	if isNil, val := callDirectGetter(directArr1{&v}); isNil || val != 99 {
		t.Fatalf("directArr1{&v}: got (%v, %d), want (false, 99)", isNil, val)
	}

	// Leading zero-sized field struct{Z struct{}; P *int} MUST remain indirect
	// matching Go's single-field IsDirectIface rule and reflect.Value.Field(0).
	lz := indirectLeadZero{P: &v}
	if isNil, val := callDirectGetter(indirectLeadZero{}); !isNil || val != -2 {
		t.Fatalf("indirectLeadZero{}: got (%v, %d), want (true, -2)", isNil, val)
	}
	if isNil, val := callDirectGetter(lz); isNil || val != 99 {
		t.Fatalf("indirectLeadZero{&v}: got (%v, %d), want (false, 99)", isNil, val)
	}
	rvLZ := reflect.ValueOf(lz)
	if rvLZ.Field(0).Type() != reflect.TypeOf(struct{}{}) {
		t.Fatalf("reflect.ValueOf(indirectLeadZero).Field(0).Type() = %v, want struct{}", rvLZ.Field(0).Type())
	}
	if got := rvLZ.Field(1).Interface().(*int); got != &v || *got != 99 {
		t.Fatalf("reflect.ValueOf(indirectLeadZero).Field(1) = %v, want &v(99)", got)
	}

	if isNil, val := callDirectGetter(indirectTrailZero{}); !isNil || val != -3 {
		t.Fatalf("indirectTrailZero{}: got (%v, %d), want (true, -3)", isNil, val)
	}
	if isNil, val := callDirectGetter(indirectTrailZero{P: &v}); isNil || val != 99 {
		t.Fatalf("indirectTrailZero{&v}: got (%v, %d), want (false, 99)", isNil, val)
	}

	// Non-devirtualized defer i.M() direct-recover() must succeed for BOTH
	// direct-iface aggregate values T and pointer-to-direct-iface *T.
	for _, tc := range []struct {
		name string
		g    directIfaceGetter
	}{
		{"val_directStruct", directStruct{&v}},
		{"val_directStruct_nilfield", directStruct{nil}},
		{"ptr_directStruct", &directStruct{&v}},
		{"val_directArr1", directArr1{&v}},
		{"ptr_directArr1", &directArr1{&v}},
	} {
		t.Run("defer_recover_"+tc.name, func(t *testing.T) {
			if got := deferRecoverOnGetter(tc.g, "boom-"+tc.name); got != "boom-"+tc.name {
				t.Fatalf("deferRecoverOnGetter(%s) = %v, want %q", tc.name, got, "boom-"+tc.name)
			}
			if got := deferRecoverPairOnGetter(tc.g, "pair-"+tc.name); got != "pair-"+tc.name {
				t.Fatalf("deferRecoverPairOnGetter(%s) = %v, want %q", tc.name, got, "pair-"+tc.name)
			}
		})
	}

	// reflect.ArrayOf(1, *byte) must agree with compiler direct-iface layout for nil and non-nil elements.
	var b byte = 7
	arrType := reflect.ArrayOf(1, reflect.TypeOf((*byte)(nil)))
	arrNil := reflect.New(arrType).Elem().Interface()
	arrSet := reflect.New(arrType).Elem()
	arrSet.Index(0).Set(reflect.ValueOf(&b))

	if got := reflect.ValueOf(arrNil).Index(0).Interface().(*byte); got != nil {
		t.Fatalf("ArrayOf(1, *byte) nil element: got %p, want nil", got)
	}
	if got := reflect.ValueOf(arrSet.Interface()).Index(0).Interface().(*byte); got != &b || *got != 7 {
		t.Fatalf("ArrayOf(1, *byte) non-nil element: got %p, want %p", got, &b)
	}

	// Interface round-trip via empty interface and type assertion.
	var a1 any = directArr1{nil}
	if got := a1.(directArr1); got[0] != nil {
		t.Fatalf("type assert directArr1{nil}: got %p, want nil", got[0])
	}
	var a2 any = indirectLeadZero{P: &v}
	if got := a2.(indirectLeadZero); got.P != &v {
		t.Fatalf("type assert indirectLeadZero: got %p, want %p", got.P, &v)
	}
}
