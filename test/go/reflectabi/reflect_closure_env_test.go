package reflectabi

import (
	"reflect"
	"testing"
)

type closureEnvReceiver struct {
	base int
}

func (r closureEnvReceiver) Sum(a, b, c, d, e, f, g, h, i int) int {
	return r.base + a + b + c + d + e + f + g + h + i
}

func makeNineIntSum(base int) func(int, int, int, int, int, int, int, int, int) int {
	return func(a, b, c, d, e, f, g, h, i int) int {
		return base + a + b + c + d + e + f + g + h + i
	}
}

func makeNineFloatSum(base float64) func(float64, float64, float64, float64, float64, float64, float64, float64, float64) float64 {
	return func(a, b, c, d, e, f, g, h, i float64) float64 {
		return base + a + b + c + d + e + f + g + h + i
	}
}

func makeNestedNineIntSum(base int) func(int, int, int, int, int, int, int, int, int) int {
	return func(a, b, c, d, e, f, g, h, i int) int {
		args := []reflect.Value{
			reflect.ValueOf(a), reflect.ValueOf(b), reflect.ValueOf(c),
			reflect.ValueOf(d), reflect.ValueOf(e), reflect.ValueOf(f),
			reflect.ValueOf(g), reflect.ValueOf(h), reflect.ValueOf(i),
		}
		return int(reflect.ValueOf(makeNineIntSum(base)).Call(args)[0].Int())
	}
}

func TestReflectNineArgClosuresMakeFuncAndBoundMethod(t *testing.T) {
	ints := make([]reflect.Value, 9)
	floats := make([]reflect.Value, 9)
	for i := range ints {
		ints[i] = reflect.ValueOf(i + 1)
		floats[i] = reflect.ValueOf(float64(i + 1))
	}

	checkInt := func(label string, value reflect.Value) {
		t.Helper()
		if got := value.Call(ints)[0].Int(); got != 55 {
			t.Fatalf("%s = %d, want 55", label, got)
		}
	}

	checkInt("direct closure", reflect.ValueOf(makeNineIntSum(10)))
	checkInt("nested reflect closure", reflect.ValueOf(makeNestedNineIntSum(10)))

	ft := reflect.TypeOf(func(int, int, int, int, int, int, int, int, int) int { return 0 })
	made := reflect.MakeFunc(ft, func(args []reflect.Value) []reflect.Value {
		var sum int64 = 10
		for _, arg := range args {
			sum += arg.Int()
		}
		return []reflect.Value{reflect.ValueOf(int(sum))}
	})
	checkInt("MakeFunc", made)

	method := reflect.ValueOf(closureEnvReceiver{base: 10}).MethodByName("Sum")
	checkInt("MethodByName", method)
	bound := method.Interface().(func(int, int, int, int, int, int, int, int, int) int)
	if got := bound(1, 2, 3, 4, 5, 6, 7, 8, 9); got != 55 {
		t.Fatalf("bound method = %d, want 55", got)
	}

	if got := reflect.ValueOf(makeNineFloatSum(10)).Call(floats)[0].Float(); got != 55 {
		t.Fatalf("float closure = %v, want 55", got)
	}
}
