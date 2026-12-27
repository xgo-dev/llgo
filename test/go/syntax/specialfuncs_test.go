package syntax_test

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"reflect"
	"sync/atomic"
	"testing"
	"unsafe"
)

type f64UnaryCaller interface {
	Call(float64) float64
}

type f64UnaryWrap struct {
	fn func(float64) float64
}

func (w f64UnaryWrap) Call(x float64) float64 { return w.fn(x) }

type u64ToIntCaller interface {
	Call(uint64) int
}

type u64ToIntWrap struct {
	fn func(uint64) int
}

func (w u64ToIntWrap) Call(x uint64) int { return w.fn(x) }

type jsonPair struct {
	A int    `json:"a"`
	B string `json:"b"`
}

// TestSpecialFuncs5FormMatrix tests compiler-intrinsified and entry-specialized
// stdlib functions across all 5 Go invocation forms:
//  1. direct call
//  2. Go function value / method value / method expression
//  3. interface call (any type assertion + typed interface wrapper)
//  4. closure capture (direct call inside closure + captured funcval)
//  5. reflection (reflect.ValueOf(f).Call and MethodByName)
func TestSpecialFuncs5FormMatrix(t *testing.T) {
	t.Run("math_sqrt_abs_fma", func(t *testing.T) {
		// math.Sqrt
		if got := math.Sqrt(25.0); got != 5.0 {
			t.Fatalf("direct math.Sqrt = %v", got)
		}
		var fv func(float64) float64 = math.Sqrt
		if got := fv(36.0); got != 6.0 {
			t.Fatalf("funcval math.Sqrt = %v", got)
		}
		var a any = math.Sqrt
		var iface f64UnaryCaller = f64UnaryWrap{fn: math.Sqrt}
		if a.(func(float64) float64)(49.0) != 7.0 || iface.Call(64.0) != 8.0 {
			t.Fatalf("interface math.Sqrt failed")
		}
		clDirect := func(x float64) float64 { return math.Sqrt(x) }
		clCap := func(x float64) float64 { return fv(x) }
		if clDirect(81.0) != 9.0 || clCap(100.0) != 10.0 {
			t.Fatalf("closure math.Sqrt failed")
		}
		rv := reflect.ValueOf(math.Sqrt).Call([]reflect.Value{reflect.ValueOf(121.0)})
		if rv[0].Float() != 11.0 {
			t.Fatalf("reflect math.Sqrt = %v", rv[0].Float())
		}

		// math.Abs
		var fvAbs func(float64) float64 = math.Abs
		var anyAbs any = math.Abs
		clAbs := func(x float64) float64 { return math.Abs(x) }
		rvAbs := reflect.ValueOf(math.Abs).Call([]reflect.Value{reflect.ValueOf(-13.5)})
		var ifAbs f64UnaryCaller = f64UnaryWrap{fn: math.Abs}
		if math.Abs(-13.5) != 13.5 || fvAbs(-13.5) != 13.5 ||
			anyAbs.(func(float64) float64)(-13.5) != 13.5 ||
			ifAbs.Call(-13.5) != 13.5 ||
			clAbs(-13.5) != 13.5 || rvAbs[0].Float() != 13.5 {
			t.Fatalf("math.Abs 5-form mismatch")
		}

		// math.FMA
		var fvFMA func(float64, float64, float64) float64 = math.FMA
		var anyFMA any = math.FMA
		clFMA := func(x, y, z float64) float64 { return math.FMA(x, y, z) }
		rvFMA := reflect.ValueOf(math.FMA).Call([]reflect.Value{
			reflect.ValueOf(3.0), reflect.ValueOf(4.0), reflect.ValueOf(5.0),
		})
		if math.FMA(3, 4, 5) != 17 || fvFMA(3, 4, 5) != 17 ||
			anyFMA.(func(float64, float64, float64) float64)(3, 4, 5) != 17 ||
			clFMA(3, 4, 5) != 17 || rvFMA[0].Float() != 17 {
			t.Fatalf("math.FMA 5-form mismatch")
		}

		// All hardware-lowered unary math.* bodies across funcval, interface, closure,
		// and reflect.Call, including IEEE-754 edge cases (-0.0, NaN, +/-Inf, ties).
		negZero := math.Copysign(0, -1)
		unaryCases := []struct {
			name string
			fn   func(float64) float64
			in   float64
			want float64
		}{
			{"Sqrt_negzero", math.Sqrt, negZero, negZero},
			{"Sqrt_nan", math.Sqrt, -1.0, math.NaN()},
			{"Sqrt_posinf", math.Sqrt, math.Inf(1), math.Inf(1)},
			{"Abs_negzero", math.Abs, negZero, 0.0},
			{"Abs_neginf", math.Abs, math.Inf(-1), math.Inf(1)},
			{"Floor_pos", math.Floor, 2.7, 2.0},
			{"Floor_neg", math.Floor, -2.3, -3.0},
			{"Floor_negzero", math.Floor, negZero, negZero},
			{"Ceil_pos", math.Ceil, 2.3, 3.0},
			{"Ceil_neg", math.Ceil, -2.7, -2.0},
			{"Ceil_negfrac", math.Ceil, -0.5, negZero},
			{"Trunc_pos", math.Trunc, 2.9, 2.0},
			{"Trunc_neg", math.Trunc, -2.9, -2.0},
			{"Trunc_negfrac", math.Trunc, -0.5, negZero},
			{"Round_half_pos", math.Round, 2.5, 3.0},
			{"Round_half_neg", math.Round, -2.5, -3.0},
			{"Round_negsmall", math.Round, -0.4, negZero},
			{"RoundToEven_even", math.RoundToEven, 2.5, 2.0},
			{"RoundToEven_odd", math.RoundToEven, 3.5, 4.0},
			{"RoundToEven_neg_even", math.RoundToEven, -2.5, -2.0},
			{"RoundToEven_neg_odd", math.RoundToEven, -3.5, -4.0},
		}
		sameFloat := func(a, b float64) bool {
			if math.IsNaN(a) && math.IsNaN(b) {
				return true
			}
			return math.Float64bits(a) == math.Float64bits(b)
		}
		for _, tc := range unaryCases {
			fv := tc.fn
			var anyFn any = tc.fn
			var ifc f64UnaryCaller = f64UnaryWrap{fn: tc.fn}
			cl := func(v float64) float64 { return fv(v) }
			rv := reflect.ValueOf(tc.fn).Call([]reflect.Value{reflect.ValueOf(tc.in)})
			for form, got := range map[string]float64{
				"funcval":   fv(tc.in),
				"any":       anyFn.(func(float64) float64)(tc.in),
				"interface": ifc.Call(tc.in),
				"closure":   cl(tc.in),
				"reflect":   rv[0].Float(),
			} {
				if !sameFloat(got, tc.want) {
					t.Fatalf("%s (%s): got %v (0x%x), want %v (0x%x)",
						tc.name, form, got, math.Float64bits(got), tc.want, math.Float64bits(tc.want))
				}
			}
		}
	})

	t.Run("math_bits_onescount64_rotateleft64", func(t *testing.T) {
		const x uint64 = 0xf00f000000000001 // 4+4+1 = 9 bits
		var fvPop func(uint64) int = bits.OnesCount64
		var anyPop any = bits.OnesCount64
		var ifPop u64ToIntCaller = u64ToIntWrap{fn: bits.OnesCount64}
		clPop := func(v uint64) int { return bits.OnesCount64(v) }
		rvPop := reflect.ValueOf(bits.OnesCount64).Call([]reflect.Value{reflect.ValueOf(x)})
		if bits.OnesCount64(x) != 9 || fvPop(x) != 9 ||
			anyPop.(func(uint64) int)(x) != 9 || ifPop.Call(x) != 9 ||
			clPop(x) != 9 || int(rvPop[0].Int()) != 9 {
			t.Fatalf("bits.OnesCount64 5-form mismatch")
		}

		const rx uint64 = 0x8000000000000001
		const wantRot uint64 = 0x0000000000000003
		var fvRot func(uint64, int) uint64 = bits.RotateLeft64
		var anyRot any = bits.RotateLeft64
		clRot := func(v uint64, k int) uint64 { return bits.RotateLeft64(v, k) }
		rvRot := reflect.ValueOf(bits.RotateLeft64).Call([]reflect.Value{reflect.ValueOf(rx), reflect.ValueOf(1)})
		if bits.RotateLeft64(rx, 1) != wantRot || fvRot(rx, 1) != wantRot ||
			anyRot.(func(uint64, int) uint64)(rx, 1) != wantRot ||
			clRot(rx, 1) != wantRot || rvRot[0].Uint() != wantRot {
			t.Fatalf("bits.RotateLeft64 5-form mismatch")
		}
	})

	t.Run("sync_atomic_add_cas_and_int64_method", func(t *testing.T) {
		var v int64 = 10
		var fvAdd func(*int64, int64) int64 = atomic.AddInt64
		var anyAdd any = atomic.AddInt64
		clAdd := func(p *int64, d int64) int64 { return atomic.AddInt64(p, d) }
		if atomic.AddInt64(&v, 1) != 11 || fvAdd(&v, 2) != 13 ||
			anyAdd.(func(*int64, int64) int64)(&v, 3) != 16 || clAdd(&v, 4) != 20 {
			t.Fatalf("atomic.AddInt64 forms 1-4 got v=%d", v)
		}
		rvAdd := reflect.ValueOf(atomic.AddInt64).Call([]reflect.Value{reflect.ValueOf(&v), reflect.ValueOf(int64(5))})
		if rvAdd[0].Int() != 25 || v != 25 {
			t.Fatalf("reflect atomic.AddInt64 = %v (v=%d)", rvAdd[0].Int(), v)
		}

		var fvCAS func(*int64, int64, int64) bool = atomic.CompareAndSwapInt64
		var anyCAS any = atomic.CompareAndSwapInt64
		clCAS := func(p *int64, o, n int64) bool { return atomic.CompareAndSwapInt64(p, o, n) }
		if !atomic.CompareAndSwapInt64(&v, 25, 26) ||
			!fvCAS(&v, 26, 27) ||
			!anyCAS.(func(*int64, int64, int64) bool)(&v, 27, 28) ||
			!clCAS(&v, 28, 29) {
			t.Fatalf("atomic.CompareAndSwapInt64 forms 1-4 failed at v=%d", v)
		}
		rvCAS := reflect.ValueOf(atomic.CompareAndSwapInt64).Call([]reflect.Value{
			reflect.ValueOf(&v), reflect.ValueOf(int64(29)), reflect.ValueOf(int64(30)),
		})
		if !rvCAS[0].Bool() || v != 30 {
			t.Fatalf("reflect atomic.CompareAndSwapInt64 failed at v=%d", v)
		}

		var ai atomic.Int64
		ai.Store(100)
		mv := ai.Add
		me := (*atomic.Int64).Add
		var anyM any = mv
		clM := func(d int64) int64 { return ai.Add(d) }
		if ai.Add(1) != 101 || mv(2) != 103 || me(&ai, 3) != 106 ||
			anyM.(func(int64) int64)(4) != 110 || clM(5) != 115 {
			t.Fatalf("(*atomic.Int64).Add forms 1-4 got %d", ai.Load())
		}
		rvM := reflect.ValueOf(&ai).MethodByName("Add").Call([]reflect.Value{reflect.ValueOf(int64(10))})
		if rvM[0].Int() != 125 || ai.Load() != 125 {
			t.Fatalf("reflect (*atomic.Int64).Add = %d (ai=%d)", rvM[0].Int(), ai.Load())
		}
	})

	t.Run("specialized_stdlib_fmt_binary_json", func(t *testing.T) {
		// fmt.Sprintf
		var fvFmt func(string, ...any) string = fmt.Sprintf
		var anyFmt any = fmt.Sprintf
		clFmt := func(n int) string { return fmt.Sprintf("v=%d", n) }
		rvFmt := reflect.ValueOf(fmt.Sprintf).Call([]reflect.Value{reflect.ValueOf("v=%d"), reflect.ValueOf(7)})
		if fmt.Sprintf("v=%d", 7) != "v=7" || fvFmt("v=%d", 7) != "v=7" ||
			anyFmt.(func(string, ...any) string)("v=%d", 7) != "v=7" ||
			clFmt(7) != "v=7" || rvFmt[0].String() != "v=7" {
			t.Fatalf("fmt.Sprintf 5-form mismatch")
		}

		// encoding/binary.LittleEndian.Uint32
		raw4 := []byte{0x78, 0x56, 0x34, 0x12}
		const wantU32 uint32 = 0x12345678
		mvU32 := binary.LittleEndian.Uint32
		var anyU32 any = mvU32
		clU32 := func(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
		rvU32 := reflect.ValueOf(binary.LittleEndian).MethodByName("Uint32").Call([]reflect.Value{reflect.ValueOf(raw4)})
		if binary.LittleEndian.Uint32(raw4) != wantU32 || mvU32(raw4) != wantU32 ||
			anyU32.(func([]byte) uint32)(raw4) != wantU32 || clU32(raw4) != wantU32 ||
			uint32(rvU32[0].Uint()) != wantU32 {
			t.Fatalf("binary.LittleEndian.Uint32 5-form mismatch")
		}

		// encoding/json.Marshal
		item := jsonPair{A: 9, B: "hi"}
		const wantJSON = `{"a":9,"b":"hi"}`
		var fvJSON func(any) ([]byte, error) = json.Marshal
		var anyJSON any = json.Marshal
		clJSON := func(v any) ([]byte, error) { return json.Marshal(v) }
		rvJSON := reflect.ValueOf(json.Marshal).Call([]reflect.Value{reflect.ValueOf(item)})
		b1, e1 := json.Marshal(item)
		b2, e2 := fvJSON(item)
		b3, e3 := anyJSON.(func(any) ([]byte, error))(item)
		b4, e4 := clJSON(item)
		b5 := rvJSON[0].Bytes()
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || !rvJSON[1].IsNil() ||
			string(b1) != wantJSON || string(b2) != wantJSON || string(b3) != wantJSON ||
			string(b4) != wantJSON || string(b5) != wantJSON {
			t.Fatalf("json.Marshal 5-form mismatch")
		}
	})

	t.Run("unsafe_helpers", func(t *testing.T) {
		arr := [4]byte{'w', 'x', 'y', 'z'}
		p := unsafe.Add(unsafe.Pointer(&arr[0]), 1)
		sl := unsafe.Slice((*byte)(p), 3)
		str := unsafe.String((*byte)(p), 3)
		if string(sl) != "xyz" || str != "xyz" {
			t.Fatalf("unsafe.Add/Slice/String = (%q, %q), want xyz", string(sl), str)
		}
	})
}
