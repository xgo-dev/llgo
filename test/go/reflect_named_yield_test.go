//go:build go1.23

package gotest

import (
	"reflect"
	"testing"
)

func TestReflectNamedYield(t *testing.T) {
	type yield func(int) bool
	type yield2 func(int, string) bool
	type seq func(yield)
	type seq2 func(yield2)
	one := seq(func(y yield) { y(19) })
	two := seq2(func(y yield2) { y(19, "value") })
	if typ := reflect.TypeOf(one); !typ.CanSeq() || typ.CanSeq2() {
		t.Fatalf("%v: expected only CanSeq", typ)
	}
	if typ := reflect.TypeOf(two); typ.CanSeq() || !typ.CanSeq2() {
		t.Fatalf("%v: expected only CanSeq2", typ)
	}
	got := 0
	reflect.ValueOf(one).Seq()(func(value reflect.Value) bool {
		got += int(value.Int())
		return true
	})
	reflect.ValueOf(two).Seq2()(func(key, value reflect.Value) bool {
		got += int(key.Int())
		if value.String() != "value" {
			t.Fatalf("Seq2 value = %v", value)
		}
		return true
	})
	if got != 38 {
		t.Fatalf("sum = %d, want 38", got)
	}
}
