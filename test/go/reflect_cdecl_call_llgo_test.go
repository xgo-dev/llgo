//go:build llgo

package gotest

import (
	"reflect"
	"testing"
)

//llgo:cdecl
type namedCDeclFn func(int, string) (bool, int)

func cdeclTarget(n int, s string) (bool, int) {
	return len(s) == n, n + len(s)
}

func TestReflectCallNamedCDeclFunc(t *testing.T) {
	var fn namedCDeclFn = cdeclTarget
	rv := reflect.ValueOf(fn)
	out := rv.Call([]reflect.Value{reflect.ValueOf(3), reflect.ValueOf("abc")})
	if len(out) != 2 || !out[0].Bool() || out[1].Int() != 6 {
		t.Fatalf("namedCDeclFn Call = (%v, %v), want (true, 6)", out[0].Interface(), out[1].Interface())
	}
	out2 := rv.Call([]reflect.Value{reflect.ValueOf(2), reflect.ValueOf("abcd")})
	if len(out2) != 2 || out2[0].Bool() || out2[1].Int() != 6 {
		t.Fatalf("namedCDeclFn Call2 = (%v, %v), want (false, 6)", out2[0].Interface(), out2[1].Interface())
	}
}
