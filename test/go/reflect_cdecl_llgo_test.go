//go:build llgo && !wasm && !baremetal

package gotest

import (
	"reflect"
	"testing"

	pa "github.com/xgo-dev/llgo/test/go/internal/cdecldup/a/p"
	pb "github.com/xgo-dev/llgo/test/go/internal/cdecldup/b/p"
)

type cdeclPair32 struct {
	A int32
	B int32
}

//llgo:cdecl
type cdeclPairFn func(cdeclPair32) int32

//llgo:cdecl
type cdeclScalarFn func(int, *int, float64, string) (bool, int)

func cdeclPairImpl(p cdeclPair32) int32 { return p.A + p.B }

func cdeclScalarImpl(n int, p *int, f float64, s string) (bool, int) {
	return f > 1.0, n + *p + len(s)
}

func TestReflectCdeclIdentityAssignabilityAndCABIGuard(t *testing.T) {
	// 1. Two distinct packages both named "p" define type F func(int) int:
	//    pa.F is a Go funcval, pb.F is a //llgo:cdecl raw function pointer.
	//    reflect.Value.Call MUST distinguish them unambiguously via exact
	//    funcLayout descriptor identity (never colliding by display name "p.F").
	var goF pa.F = pa.Impl
	var cF pb.F = pb.Impl

	goOut := reflect.ValueOf(goF).Call([]reflect.Value{reflect.ValueOf(5)})
	if len(goOut) != 1 || goOut[0].Int() != 105 {
		t.Fatalf("pa.F reflect.Call(5) = %v, want [105]", goOut)
	}
	cOut := reflect.ValueOf(cF).Call([]reflect.Value{reflect.ValueOf(5)})
	if len(cOut) != 1 || cOut[0].Int() != 205 {
		t.Fatalf("pb.F reflect.Call(5) = %v, want [205]", cOut)
	}

	// 2. Unnamed Go func must NOT be assignable/convertible/settable to //llgo:cdecl slot.
	unnamed := func(x int) int { return x + 1 }
	uTyp := reflect.TypeOf(unnamed)
	cTyp := reflect.TypeOf(cF)
	if uTyp.AssignableTo(cTyp) || cTyp.AssignableTo(uTyp) {
		t.Fatalf("unnamed Go func %v and //llgo:cdecl %v must not be AssignableTo", uTyp, cTyp)
	}
	if uTyp.ConvertibleTo(cTyp) || cTyp.ConvertibleTo(uTyp) {
		t.Fatalf("unnamed Go func %v and //llgo:cdecl %v must not be ConvertibleTo", uTyp, cTyp)
	}
	slot := reflect.New(cTyp).Elem()
	var setPanic any
	func() {
		defer func() { setPanic = recover() }()
		slot.Set(reflect.ValueOf(unnamed))
	}()
	if setPanic == nil {
		t.Fatal("reflect.Value.Set must panic when assigning unnamed Go func to //llgo:cdecl slot")
	}

	// 3. Supported native C ABI scalar/pointer/float/string/(bool,int) call succeeds.
	k := 7
	var sFn cdeclScalarFn = cdeclScalarImpl
	sOut := reflect.ValueOf(sFn).Call([]reflect.Value{
		reflect.ValueOf(10),
		reflect.ValueOf(&k),
		reflect.ValueOf(2.5),
		reflect.ValueOf("abc"),
	})
	if len(sOut) != 2 || !sOut[0].Bool() || sOut[1].Int() != 20 {
		t.Fatalf("cdeclScalarFn reflect.Call = %v, want [true 20]", sOut)
	}

	// 4. Aggregate struct C ABI shape (struct{A, B int32}) whose C ABI packs
	//    differently from CCGo MUST fail closed with a clear panic.
	var pFn cdeclPairFn = cdeclPairImpl
	var aggPanic any
	func() {
		defer func() { aggPanic = recover() }()
		_ = reflect.ValueOf(pFn).Call([]reflect.Value{reflect.ValueOf(cdeclPair32{A: 3, B: 4})})
	}()
	if aggPanic == nil {
		t.Fatal("reflect.Value.Call on unsupported //llgo:cdecl aggregate struct shape must fail closed with panic")
	}
}
