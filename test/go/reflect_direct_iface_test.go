package gotest

import (
	"reflect"
	"testing"
)

type directIfaceGetter interface {
	IsNil() bool
	Val() int
}

type directArr1 [1]*int

func (a directArr1) IsNil() bool { return a[0] == nil }
func (a directArr1) Val() int {
	if a[0] == nil {
		return -1
	}
	return *a[0]
}

type directLeadZero struct {
	_ [0]int
	X [1]*int
}

func (s directLeadZero) IsNil() bool { return s.X[0] == nil }
func (s directLeadZero) Val() int {
	if s.X[0] == nil {
		return -2
	}
	return *s.X[0]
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

//go:noinline
func callDirectGetter(g directIfaceGetter) (bool, int) {
	return g.IsNil(), g.Val()
}

func TestDirectIfaceSinglePointerAggregates(t *testing.T) {
	v := 99

	// Zero-value (nil pointer field) value-receiver calls must NOT trigger nil-wrapper panic.
	if isNil, val := callDirectGetter(directArr1{nil}); !isNil || val != -1 {
		t.Fatalf("directArr1{nil}: got (%v, %d), want (true, -1)", isNil, val)
	}
	if isNil, val := callDirectGetter(directArr1{&v}); isNil || val != 99 {
		t.Fatalf("directArr1{&v}: got (%v, %d), want (false, 99)", isNil, val)
	}

	if isNil, val := callDirectGetter(directLeadZero{}); !isNil || val != -2 {
		t.Fatalf("directLeadZero{}: got (%v, %d), want (true, -2)", isNil, val)
	}
	if isNil, val := callDirectGetter(directLeadZero{X: [1]*int{&v}}); isNil || val != 99 {
		t.Fatalf("directLeadZero{&v}: got (%v, %d), want (false, 99)", isNil, val)
	}

	if isNil, val := callDirectGetter(indirectTrailZero{}); !isNil || val != -3 {
		t.Fatalf("indirectTrailZero{}: got (%v, %d), want (true, -3)", isNil, val)
	}
	if isNil, val := callDirectGetter(indirectTrailZero{P: &v}); isNil || val != 99 {
		t.Fatalf("indirectTrailZero{&v}: got (%v, %d), want (false, 99)", isNil, val)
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
	var a2 any = directLeadZero{X: [1]*int{&v}}
	if got := a2.(directLeadZero); got.X[0] != &v {
		t.Fatalf("type assert directLeadZero: got %p, want %p", got.X[0], &v)
	}
}
