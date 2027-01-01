package goir

import (
	"reflect"
	"testing"
	"unsafe"
)

func typeHasPointers(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Slice, reflect.String,
		reflect.Map, reflect.Chan, reflect.Func, reflect.Interface:
		return true
	case reflect.Array:
		return typeHasPointers(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			if typeHasPointers(t.Field(i).Type) {
				return true
			}
		}
	}
	return false
}

func TestEdgeCompactNoScan(t *testing.T) {
	if sz := unsafe.Sizeof(Edge{}); sz != 8 {
		t.Fatalf("sizeof(goir.Edge) = %d, want 8", sz)
	}
	if typeHasPointers(reflect.TypeOf(Edge{})) {
		t.Fatalf("goir.Edge must be pointer-free (GC noscan)")
	}
	if typeHasPointers(reflect.TypeOf(valueData{})) {
		t.Fatalf("goir.valueData must be pointer-free (GC noscan)")
	}
}
