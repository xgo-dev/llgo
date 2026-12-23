//go:build llgo

package reflect_test

import (
	"reflect"
	"structs"
	"testing"
)

type structOfHostMarker structs.HostLayout
type structOfHostMarkerAlias = structs.HostLayout

type structOfHostWideInner struct {
	_ structs.HostLayout
	B byte
	F float64
	P *byte
}

func TestHostLayoutStructOf(t *testing.T) {
	for _, value := range []any{
		struct {
			_    structs.HostLayout
			Tag  byte
			I16  int16
			I32  int32
			Int  int
			I    int64
			U    uint64
			F32  float32
			F    float64
			C64  complex64
			C    complex128
			A    [2]float64
			Tail byte
		}{},
		struct {
			_    structOfHostMarker
			Tag  byte
			F    float64
			Tail struct{}
		}{},
		struct {
			Tag    byte
			Marker structOfHostMarkerAlias
			F      float64
		}{},
		struct {
			Tag byte
			F   float64
			_   structs.HostLayout
		}{},
		struct {
			_     structs.HostLayout
			P     *byte
			U     uintptr
			Words [2]uintptr
			Tail  uint32
		}{},
		struct {
			_     structs.HostLayout
			Inner struct {
				B byte
				I int32
			}
			F float64
		}{},
		// Mark nested host records independently. Their descriptors already
		// describe their own host layout, including on ARM and Windows/386.
		struct {
			_     structs.HostLayout
			Inner structOfHostWideInner
			Tail  byte
		}{},
		struct {
			_     structs.HostLayout
			Items [2]structOfHostWideInner
			Tail  byte
		}{},
	} {
		want := reflect.TypeOf(value)
		fields := make([]reflect.StructField, want.NumField())
		for i := range fields {
			fields[i] = want.Field(i)
		}
		got := reflect.StructOf(fields)
		if got.Size() != want.Size() || got.Align() != want.Align() {
			t.Fatalf("%s: dynamic size/align=%d/%d, compiled=%d/%d", want, got.Size(), got.Align(), want.Size(), want.Align())
		}
		for i := range fields {
			if got.Field(i).Offset != want.Field(i).Offset {
				t.Fatalf("%s field %d: dynamic offset=%d, compiled=%d", want, i, got.Field(i).Offset, want.Field(i).Offset)
			}
		}
	}
}
