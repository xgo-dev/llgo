//go:build llgo && !wasm && !baremetal

package gotest

import (
	"reflect"
	"runtime"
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
type cdeclThreeArgSRetFn func(int, *int, string) (bool, int)

//llgo:cdecl
type cdeclFourArgScalarFn func(int, *int, float64, int8) int

//llgo:cdecl
type cdeclFourArgSRetFn func(int, *int, float64, string) (bool, int)

func cdeclPairImpl(p cdeclPair32) int32 { return p.A + p.B }

func cdeclThreeArgSRetImpl(n int, p *int, s string) (bool, int) {
	return len(s) > 0, n + *p + len(s)
}

func cdeclFourArgScalarImpl(n int, p *int, f float64, b int8) int {
	return n + *p + int(f) + int(b)
}

func cdeclFourArgSRetImpl(n int, p *int, f float64, s string) (bool, int) {
	return f > 1.0, n + *p + len(s)
}

func assertReflectCallPanics(t *testing.T, desc string, fn func()) {
	t.Helper()
	var got any
	func() {
		defer func() { got = recover() }()
		fn()
	}()
	if got == nil {
		t.Fatalf("%s: expected panic, got none", desc)
	}
}

func TestReflectCdeclIdentityAssignabilityAndCABIGuard(t *testing.T) {
	// 1. Unnamed Go func must NOT be assignable/convertible/settable to //llgo:cdecl slot.
	var goF pa.F = pa.Impl
	var cF pb.F = pb.Impl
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
	assertReflectCallPanics(t, "reflect.Value.Set unnamed Go func to //llgo:cdecl", func() {
		slot.Set(reflect.ValueOf(unnamed))
	})

	// 2. Normal Go func pa.F always works via reflect.Value.Call.
	goOut := reflect.ValueOf(goF).Call([]reflect.Value{reflect.ValueOf(5)})
	if len(goOut) != 1 || goOut[0].Int() != 105 {
		t.Fatalf("pa.F reflect.Call(5) = %v, want [105]", goOut)
	}

	// On 32-bit architectures, native //llgo:cdecl reflection fails closed cleanly.
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		assertReflectCallPanics(t, "32-bit native //llgo:cdecl reflect.Call", func() {
			_ = reflect.ValueOf(cF).Call([]reflect.Value{reflect.ValueOf(5)})
		})
		return
	}

	// 3. Two distinct packages both named "p" define type F func(int) int:
	//    pa.F is a Go funcval, pb.F is a //llgo:cdecl raw function pointer.
	cOut := reflect.ValueOf(cF).Call([]reflect.Value{reflect.ValueOf(5)})
	if len(cOut) != 1 || cOut[0].Int() != 205 {
		t.Fatalf("pb.F reflect.Call(5) = %v, want [205]", cOut)
	}

	// 4. Real C callees verify narrow signed/unsigned integer sign/zero extension
	//    and float32/float64 register marshaling & returns across C ABIs.
	var widenS8 pb.WidenS8Fn = pb.WidenS8
	if out := reflect.ValueOf(widenS8).Call([]reflect.Value{reflect.ValueOf(int8(-1))}); len(out) != 1 || out[0].Int() != -1 {
		t.Fatalf("widen_s8(-1) = %v, want [-1]", out)
	}
	var widenS16 pb.WidenS16Fn = pb.WidenS16
	if out := reflect.ValueOf(widenS16).Call([]reflect.Value{reflect.ValueOf(int16(-2))}); len(out) != 1 || out[0].Int() != -2 {
		t.Fatalf("widen_s16(-2) = %v, want [-2]", out)
	}
	var widenU8 pb.WidenU8Fn = pb.WidenU8
	if out := reflect.ValueOf(widenU8).Call([]reflect.Value{reflect.ValueOf(uint8(255))}); len(out) != 1 || out[0].Uint() != 255 {
		t.Fatalf("widen_u8(255) = %v, want [255]", out)
	}
	var addF32 pb.AddF32Fn = pb.AddF32
	if out := reflect.ValueOf(addF32).Call([]reflect.Value{reflect.ValueOf(float32(1.25)), reflect.ValueOf(float32(2.5))}); len(out) != 1 || out[0].Float() != 3.75 {
		t.Fatalf("add_f32(1.25, 2.5) = %v, want [3.75]", out)
	}
	var addF64 pb.AddF64Fn = pb.AddF64
	if out := reflect.ValueOf(addF64).Call([]reflect.Value{reflect.ValueOf(float64(1.25)), reflect.ValueOf(float64(2.5))}); len(out) != 1 || out[0].Float() != 3.75 {
		t.Fatalf("add_f64(1.25, 2.5) = %v, want [3.75]", out)
	}

	// 5. Cross-platform supported shapes (fit in all 64-bit C ABIs including Win64):
	//    - 3 args + 16B (bool, int) return (Win64: sret + 3 args = 4 reg slots)
	//    - 4 args + single scalar return (Win64: 4 args = 4 reg slots)
	k := 7
	var s3Fn cdeclThreeArgSRetFn = cdeclThreeArgSRetImpl
	if out := reflect.ValueOf(s3Fn).Call([]reflect.Value{
		reflect.ValueOf(10),
		reflect.ValueOf(&k),
		reflect.ValueOf("abc"),
	}); len(out) != 2 || !out[0].Bool() || out[1].Int() != 20 {
		t.Fatalf("cdeclThreeArgSRetFn reflect.Call = %v, want [true 20]", out)
	}
	var s4Scalar cdeclFourArgScalarFn = cdeclFourArgScalarImpl
	if out := reflect.ValueOf(s4Scalar).Call([]reflect.Value{
		reflect.ValueOf(10),
		reflect.ValueOf(&k),
		reflect.ValueOf(2.0),
		reflect.ValueOf(int8(-3)),
	}); len(out) != 1 || out[0].Int() != 16 {
		t.Fatalf("cdeclFourArgScalarFn reflect.Call = %v, want [16]", out)
	}

	// 6. 4 args + 16B (bool, int) return:
	//    - Win64 requires sret + 4 args = 5 slots (> 4 reg budget) -> fails closed.
	//    - SysV64 / ARM64 pass in regs -> succeeds.
	var s4SRet cdeclFourArgSRetFn = cdeclFourArgSRetImpl
	if runtime.GOOS == "windows" && runtime.GOARCH == "amd64" {
		assertReflectCallPanics(t, "Win64 4-arg + sret native //llgo:cdecl reflect.Call", func() {
			_ = reflect.ValueOf(s4SRet).Call([]reflect.Value{
				reflect.ValueOf(10),
				reflect.ValueOf(&k),
				reflect.ValueOf(2.5),
				reflect.ValueOf("abc"),
			})
		})
	} else {
		if out := reflect.ValueOf(s4SRet).Call([]reflect.Value{
			reflect.ValueOf(10),
			reflect.ValueOf(&k),
			reflect.ValueOf(2.5),
			reflect.ValueOf("abc"),
		}); len(out) != 2 || !out[0].Bool() || out[1].Int() != 20 {
			t.Fatalf("cdeclFourArgSRetFn reflect.Call = %v, want [true 20]", out)
		}
	}

	// 7. Aggregate struct C ABI shape (struct{A, B int32}) whose C ABI packs
	//    differently from register words MUST fail closed with a panic.
	var pFn cdeclPairFn = cdeclPairImpl
	assertReflectCallPanics(t, "unsupported //llgo:cdecl aggregate struct shape", func() {
		_ = reflect.ValueOf(pFn).Call([]reflect.Value{reflect.ValueOf(cdeclPair32{A: 3, B: 4})})
	})
}
