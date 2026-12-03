//go:build goexperiment.simd && (amd64 || arm64 || wasm)

package simd_test

import (
	"maps"
	"math"
	"reflect"
	"runtime"
	"simd/archsimd"
	"testing"
)

func mapVectorLanes(i int) [4]int32 {
	x := int32(i)
	return [4]int32{x + 1, -x, x * 7, 99 - x}
}

func checkMapVector(t *testing.T, v archsimd.Int32x4, want [4]int32) {
	t.Helper()
	var got [4]int32
	v.StoreArray(&got)
	if got != want {
		t.Fatalf("map value = %v, want %v", got, want)
	}
}

func TestSIMDMapValues(t *testing.T) {
	for _, size := range []int{1, 100} {
		m := make(map[int]archsimd.Int32x4)
		for i := range size {
			lanes := mapVectorLanes(i)
			m[i] = archsimd.LoadInt32x4Array(&lanes)
		}
		clone := maps.Clone(m)
		runtime.GC()
		for i, v := range clone {
			checkMapVector(t, v, mapVectorLanes(i))
		}
		if len(clone) != size {
			t.Fatalf("clone length = %d, want %d", len(clone), size)
		}
		// Cloning copies the value even when an implementation stores it indirectly.
		lanes := mapVectorLanes(size)
		m[0] = archsimd.LoadInt32x4Array(&lanes)
		checkMapVector(t, clone[0], mapVectorLanes(0))
		clone[0] = archsimd.Int32x4{}
		checkMapVector(t, m[0], lanes)
		delete(m, 0)
		v, ok := m[0]
		if ok {
			t.Fatal("deleted key found")
		}
		checkMapVector(t, v, [4]int32{})
	}
}

func TestSIMDMapCloneIndirectKeys(t *testing.T) {
	type key [17]float64 // Exceeds the inline key size.
	for _, size := range []int{1, 100} {
		m := make(map[key]archsimd.Int32x4)
		for i := range size {
			m[key{float64(i)}] = archsimd.Int32x4{}
		}
		clone := maps.Clone(m)
		for k, v := range m {
			// Equal keys with different bits replace the stored key in the clone.
			k[1] = math.Copysign(0, -1)
			clone[k] = v
		}
		for k := range m {
			if math.Signbit(k[1]) {
				t.Fatalf("updating clone changed original key %g (size %d)", k[0], size)
			}
		}
		for k := range clone {
			if !math.Signbit(k[1]) {
				t.Fatalf("clone retained original key %g (size %d)", k[0], size)
			}
		}
	}
}

func TestSIMDMapZeroSizeValue(t *testing.T) {
	m := make(map[string][0]archsimd.Int32x4)
	m["key"] = [0]archsimd.Int32x4{}
	if _, ok := m["key"]; !ok {
		t.Fatal("missing zero-size vector array")
	}
	delete(m, "key")
	if _, ok := m["key"]; ok {
		t.Fatal("deleted zero-size value found")
	}
}

func TestSIMDMapAggregateValue(t *testing.T) {
	type record struct {
		Tag     byte
		Vectors [2]archsimd.Int32x4
	}
	want := [2][4]int32{mapVectorLanes(5), mapVectorLanes(7)}
	m := map[string]record{"key": {
		Tag: 42,
		Vectors: [2]archsimd.Int32x4{
			archsimd.LoadInt32x4Array(&want[0]),
			archsimd.LoadInt32x4Array(&want[1]),
		},
	}}
	got := m["key"]
	if got.Tag != 42 {
		t.Fatal("map value lost its tag", got.Tag)
	}
	for i, v := range got.Vectors {
		checkMapVector(t, v, want[i])
	}
}

func TestSIMDMapKeyComparability(t *testing.T) {
	key := reflect.TypeFor[archsimd.Int32x4]()
	if key.Comparable() {
		t.Skip("this toolchain supports comparable vectors")
	}
	defer func() {
		if got, want := recover(), "reflect.MapOf: invalid key type "+key.String(); got != want {
			t.Fatalf("reflect.MapOf panic = %v, want %q", got, want)
		}
	}()
	reflect.MapOf(key, reflect.TypeFor[int]())
}

func TestSIMDReflectMapNilElem(t *testing.T) {
	for _, key := range []reflect.Type{reflect.TypeFor[[]int](), reflect.TypeFor[archsimd.Int32x4]()} {
		t.Run(key.String(), func(t *testing.T) {
			defer func() {
				got := recover()
				if _, ok := got.(runtime.Error); !ok {
					t.Fatalf("MapOf panic = %T (%v), want runtime.Error", got, got)
				}
			}()
			reflect.MapOf(key, nil)
		})
	}
}

func TestSIMDReflectMapValues(t *testing.T) {
	// Construct the element type at run time to exercise reflect's bucket layout.
	elem := reflect.StructOf([]reflect.StructField{
		{Name: "Vector", Type: reflect.TypeFor[archsimd.Int32x4]()},
		{Name: "Pointer", Type: reflect.TypeFor[*int]()},
	})
	m := reflect.MakeMap(reflect.MapOf(reflect.TypeFor[int](), elem))
	for i := range 100 {
		v := reflect.New(elem).Elem()
		lanes := mapVectorLanes(i)
		v.Field(0).Set(reflect.ValueOf(archsimd.LoadInt32x4Array(&lanes)))
		v.Field(1).Set(reflect.ValueOf(&i))
		m.SetMapIndex(reflect.ValueOf(i), v)
	}
	runtime.GC()
	iter := m.MapRange()
	count := 0
	for iter.Next() {
		i := int(iter.Key().Int())
		v := iter.Value()
		checkMapVector(t, v.Field(0).Interface().(archsimd.Int32x4), mapVectorLanes(i))
		if v.Field(1).Elem().Int() != int64(i) {
			t.Fatalf("map entry %d lost its pointer", i)
		}
		count++
	}
	if count != 100 {
		t.Fatalf("iterated %d map entries, want 100", count)
	}
	key := reflect.ValueOf(0)
	old := m.MapIndex(key)
	m.SetMapIndex(key, reflect.Zero(elem))
	checkMapVector(t, old.Field(0).Interface().(archsimd.Int32x4), mapVectorLanes(0))
	checkMapVector(t, m.MapIndex(key).Field(0).Interface().(archsimd.Int32x4), [4]int32{})
	m.SetMapIndex(key, reflect.Value{})
	if m.MapIndex(key).IsValid() {
		t.Fatal("deleted key found through reflection")
	}
}
