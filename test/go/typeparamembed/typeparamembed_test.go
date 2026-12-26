package typeparamembed

import (
	"reflect"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/test/go/typeparamembed/internal/embed0"
)

type PI interface{ p.I }

type X4 struct{ p.M1 }
type X6 struct{ p.M2 }
type X7 struct{ p.M2 }

var x7LocalCalled int

func (X7) foo() {
	x7LocalCalled++
}

type intish interface{ ~int }
type Int int
type GlobalInt = Int

type nestedEntry struct {
	args [2]reflect.Type
	inst reflect.Type
}

var nestedEntries []nestedEntry

func collectNested[A intish]() {
	add := func(b, inst any) {
		nestedEntries = append(nestedEntries, nestedEntry{
			args: [2]reflect.Type{reflect.TypeOf(A(0)), reflect.TypeOf(b)},
			inst: reflect.TypeOf(inst),
		})
	}
	type Int int
	type T[B intish] struct{}
	type U[_ any] int
	type V U[int]
	type W V

	add(int(0), T[int]{})
	add(Int(0), T[Int]{})
	add(GlobalInt(0), T[GlobalInt]{})
	add(A(0), T[A]{})
	add(U[int](0), T[U[int]]{})
	add(U[A](0), T[U[A]]{})
	add(V(0), T[V]{})
	add(W(0), T[W]{})
}

func TestUnreachedBoxedEmbedAndDeclaredPkgName(t *testing.T) {
	var pi PI
	var pt p.T
	pi = pt
	if pi == nil {
		t.Fatal("boxed p.T into PI produced nil interface")
	}
	if got, want := reflect.TypeOf((*p.I)(nil)).Elem().String(), "p.I"; got != want {
		t.Fatalf("p.I type string = %q, want %q", got, want)
	}
	if got, want := reflect.TypeOf(pt).String(), "p.T"; got != want {
		t.Fatalf("p.T type string = %q, want %q", got, want)
	}
	if got, want := reflect.TypeOf((*p.I2)(nil)).Elem().String(), "p.I2"; got != want {
		t.Fatalf("p.I2 type string = %q, want %q", got, want)
	}

	var a4 any = X4{}
	var a6 any = X6{}
	var a7 any = X7{}
	if _, ok := a4.(p.I2); ok {
		t.Fatal("X4 unexpectedly satisfied p.I2")
	}
	if _, ok := a6.(p.I2); !ok {
		t.Fatal("X6 failed to satisfy p.I2 via embedded foreign unexported method")
	}
	if _, ok := a7.(p.I2); !ok {
		t.Fatal("X7 failed to satisfy p.I2 via embedded foreign unexported method")
	}
	x7LocalCalled = 0
	X7{}.foo()
	if x7LocalCalled != 1 {
		t.Fatalf("X7{}.foo() called %d times, want 1", x7LocalCalled)
	}
}

func TestNestedGenericLocalTypeIdentityAndString(t *testing.T) {
	nestedEntries = nil

	type Int int
	collectNested[int]()
	collectNested[Int]()
	collectNested[GlobalInt]()

	type U[_ any] int
	type X[A any] U[X[A]]
	collectNested[X[int]]()
	collectNested[X[Int]]()
	collectNested[X[GlobalInt]]()

	var dupPairs [][2]int
	for j, ej := range nestedEntries {
		for i, ei := range nestedEntries[:j+1] {
			if (ei.args == ej.args) != (ei.inst == ej.inst) {
				t.Fatalf("mismatch (%d,%d): args=%v/%v inst=%v/%v", i, j, ei.args, ej.args, ei.inst, ej.inst)
			}
			if i != j && ei.inst == ej.inst {
				dupPairs = append(dupPairs, [2]int{i, j})
			}
		}
	}

	wantDups := [][2]int{
		{0, 3},
		{4, 5},
		{18, 19},
	}
	if len(dupPairs) != len(wantDups) {
		t.Fatalf("duplicate pairs = %v, want %v", dupPairs, wantDups)
	}
	for idx, want := range wantDups {
		if dupPairs[idx] != want {
			t.Fatalf("dupPairs[%d] = %v, want %v", idx, dupPairs[idx], want)
		}
	}

	if got, want := nestedEntries[0].inst.String(), "typeparamembed.T[int;int]"; got != want {
		t.Fatalf("nestedEntries[0].inst.String() = %q, want %q", got, want)
	}
	if got, want := nestedEntries[18].inst.String(), "typeparamembed.T[github.com/xgo-dev/llgo/test/go/typeparamembed.Int;github.com/xgo-dev/llgo/test/go/typeparamembed.Int]"; got != want {
		t.Fatalf("nestedEntries[18].inst.String() = %q, want %q", got, want)
	}
	uName := nestedEntries[4].inst.String()
	const wantPrefix = "typeparamembed.T[int;github.com/xgo-dev/llgo/test/go/typeparamembed.U[int;int]\u00b7"
	if !strings.HasPrefix(uName, wantPrefix) || !strings.HasSuffix(uName, "]") {
		t.Fatalf("nestedEntries[4].inst.String() = %q, want prefix %q and trailing ']'", uName, wantPrefix)
	}
}
