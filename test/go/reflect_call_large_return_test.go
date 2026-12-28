package gotest

import (
	"reflect"
	"testing"
)

type reflectCallLargeReturnPair struct {
	Integer int64
	Float   float64
}

func reflectCallLargeReturn() (int64, float64, complex128, reflectCallLargeReturnPair) {
	return 47, 5.25, complex(4.5, -1.25), reflectCallLargeReturnPair{Integer: 16, Float: 5.5}
}

func reflectCallMixed3i4f() (int64, int64, int64, float64, float64, float64, float64) {
	return 11, 22, 33, 1.25, -2.5, 3.75, -4.125
}

func reflectCallMixed1i4f32() (int64, float32, float32, float32, float32) {
	return 99, 1.5, -2.25, 3.75, -4.5
}

func reflectCallMixed1i3fMixed() (int64, float64, complex64) {
	return 77, 6.25, complex(float32(-1.5), float32(2.75))
}

func TestReflectCallLargeReturnBuffer(t *testing.T) {
	got := reflect.ValueOf(reflectCallLargeReturn).Call(nil)
	if len(got) != 4 || got[0].Int() != 47 || got[1].Float() != 5.25 ||
		got[2].Complex() != complex(4.5, -1.25) ||
		got[3].Interface().(reflectCallLargeReturnPair) != (reflectCallLargeReturnPair{Integer: 16, Float: 5.5}) {
		t.Fatalf("reflect call returned %#v", got)
	}
	got3i4f := reflect.ValueOf(reflectCallMixed3i4f).Call(nil)
	if len(got3i4f) != 7 || got3i4f[0].Int() != 11 || got3i4f[1].Int() != 22 || got3i4f[2].Int() != 33 ||
		got3i4f[3].Float() != 1.25 || got3i4f[4].Float() != -2.5 || got3i4f[5].Float() != 3.75 || got3i4f[6].Float() != -4.125 {
		t.Fatalf("reflectCallMixed3i4f returned %#v", got3i4f)
	}
	got1i4f32 := reflect.ValueOf(reflectCallMixed1i4f32).Call(nil)
	if len(got1i4f32) != 5 || got1i4f32[0].Int() != 99 ||
		float32(got1i4f32[1].Float()) != 1.5 || float32(got1i4f32[2].Float()) != -2.25 ||
		float32(got1i4f32[3].Float()) != 3.75 || float32(got1i4f32[4].Float()) != -4.5 {
		t.Fatalf("reflectCallMixed1i4f32 returned %#v", got1i4f32)
	}
	got1i3f := reflect.ValueOf(reflectCallMixed1i3fMixed).Call(nil)
	if len(got1i3f) != 3 || got1i3f[0].Int() != 77 || got1i3f[1].Float() != 6.25 ||
		complex64(got1i3f[2].Complex()) != complex(float32(-1.5), float32(2.75)) {
		t.Fatalf("reflectCallMixed1i3fMixed returned %#v", got1i3f)
	}
}
