//go:build llgo

package ixgo

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"reflect"
)

// BigPayload is >64 bytes to exercise by-address (byval / sret) ABI paths on
// both native targets and WebAssembly.
type BigPayload struct {
	Tag   string
	Nums  [8]int64
	Scale float64
}

// Compiled interfaces used across core scenarios.
type Greeter interface {
	Greet(prefix string) string
}

type Counter interface {
	Add(delta int) int
	Value() int
}

type Evaluator interface {
	Eval(x int) int
}

type Tagged interface {
	Tag() string
	Origin() string
}

type RichABI interface {
	Printf(format string, args ...any) (int, error)
	Mix(a int, b float32, c float64, s string, xs []int) (float64, string, int)
	Transform(in BigPayload) (BigPayload, int)
}

type BlockProcessor interface {
	Process(in [4096]byte, delta byte) ([4096]byte, int)
}

var (
	tInt      = reflect.TypeOf(0)
	tStr      = reflect.TypeOf("")
	tBool     = reflect.TypeOf(false)
	tByte     = reflect.TypeOf(byte(0))
	tErr      = reflect.TypeOf((*error)(nil)).Elem()
	tAny      = reflect.TypeOf((*any)(nil)).Elem()
	tBytes    = reflect.TypeOf(([]byte)(nil))
	tF32      = reflect.TypeOf(float32(0))
	tF64      = reflect.TypeOf(float64(0))
	tInts     = reflect.TypeOf(([]int)(nil))
	tBig      = reflect.TypeOf(BigPayload{})
	tBlock4K  = reflect.TypeOf([4096]byte{})
	tAnySlice = reflect.TypeOf(([]any)(nil))
)

func zeroErrVal() reflect.Value { return reflect.Zero(tErr) }

func errVal(err error) reflect.Value {
	if err == nil {
		return zeroErrVal()
	}
	return reflect.ValueOf(&err).Elem()
}

// RunCoreScenarios exercises direct reflect.MakeFunc, named struct value &
// pointer dynamic methods, named non-struct types (indirect & direct-iface),
// hybrid static+dynamic struct embedding (single ITab), and dynamic-on-dynamic
// value/pointer embedding with override/shadowing.
func RunCoreScenarios(t Reporter) {
	runDirectMakeFuncScenarios(t)
	t.Logf("core: direct MakeFunc ok")
	runNamedStructValAndPtrScenarios(t)
	t.Logf("core: named struct val/ptr ok")
	runNamedNonStructScenarios(t)
	t.Logf("core: named non-struct ok")
	runHybridStaticDynamicEmbedScenarios(t)
	t.Logf("core: hybrid static+dynamic embed ok")
	runDynamicEmbedAndOverrideScenarios(t)
	t.Logf("core: dynamic embed+override ok")
}

func runDirectMakeFuncScenarios(t Reporter) {
	// 1. Scalar MakeFunc
	addT := reflect.TypeOf((func(int, int) int)(nil))
	addV := reflect.MakeFunc(addT, func(args []reflect.Value) []reflect.Value {
		return []reflect.Value{reflect.ValueOf(int(args[0].Int() + args[1].Int()))}
	})
	if got := addV.Interface().(func(int, int) int)(19, 23); got != 42 {
		t.Fatalf("MakeFunc add = %d, want 42", got)
	}

	// 2. Multi-return (string, error)
	fmtT := reflect.TypeOf((func(string, int) (string, error))(nil))
	fmtV := reflect.MakeFunc(fmtT, func(args []reflect.Value) []reflect.Value {
		s := fmt.Sprintf("%s=%d", args[0].String(), args[1].Int())
		return []reflect.Value{reflect.ValueOf(s), zeroErrVal()}
	})
	s, err := fmtV.Interface().(func(string, int) (string, error))("ans", 42)
	if err != nil || s != "ans=42" {
		t.Fatalf("MakeFunc (string, error) = (%q, %v), want (ans=42, nil)", s, err)
	}

	// 3. Variadic + floats
	varT := reflect.TypeOf((func(float32, float64, ...int) float64)(nil))
	varV := reflect.MakeFunc(varT, func(args []reflect.Value) []reflect.Value {
		sum := float64(args[0].Float()) + args[1].Float()
		rest := args[2]
		for i := 0; i < rest.Len(); i++ {
			sum += float64(rest.Index(i).Int())
		}
		return []reflect.Value{reflect.ValueOf(sum)}
	})
	gotF := varV.Interface().(func(float32, float64, ...int) float64)(1.5, 2.25, 10, 20, 30)
	if math.Abs(gotF-63.75) > 1e-6 {
		t.Fatalf("MakeFunc variadic float = %v, want 63.75", gotF)
	}

	// 4. Large >64B struct by-value parameter & return (byval + sret)
	bigT := reflect.TypeOf((func(BigPayload) (BigPayload, int))(nil))
	bigV := reflect.MakeFunc(bigT, func(args []reflect.Value) []reflect.Value {
		in := args[0].Interface().(BigPayload)
		out := in
		out.Tag = "out:" + in.Tag
		var total int64
		for i := range out.Nums {
			out.Nums[i] *= 2
			total += out.Nums[i]
		}
		out.Scale = in.Scale + 0.5
		return []reflect.Value{reflect.ValueOf(out), reflect.ValueOf(int(total))}
	})
	in := BigPayload{Tag: "w", Nums: [8]int64{1, 2, 3, 4, 5, 6, 7, 8}, Scale: 3.0}
	out, tot := bigV.Interface().(func(BigPayload) (BigPayload, int))(in)
	if out.Tag != "out:w" || tot != 72 || out.Nums[7] != 16 || math.Abs(out.Scale-3.5) > 1e-6 {
		t.Fatalf("MakeFunc BigPayload = (%+v, %d)", out, tot)
	}

	// 5. Large [4096]byte by-value parameter & return via MakeFunc, reflect.Call,
	//    and dynamic interface method dispatch (native + Wasm).
	blkT := reflect.TypeOf((func([4096]byte, byte) ([4096]byte, int))(nil))
	blkV := reflect.MakeFunc(blkT, func(args []reflect.Value) []reflect.Value {
		b := args[0].Interface().([4096]byte)
		delta := byte(args[1].Uint())
		b[0] += delta
		b[2048] += delta
		b[4095] += delta
		sum := int(b[0]) + int(b[2048]) + int(b[4095])
		return []reflect.Value{reflect.ValueOf(b), reflect.ValueOf(sum)}
	})
	var blkIn [4096]byte
	blkIn[0] = 10
	blkIn[2048] = 20
	blkIn[4095] = 30
	blkOut, blkSum := blkV.Interface().(func([4096]byte, byte) ([4096]byte, int))(blkIn, 5)
	if blkOut[0] != 15 || blkOut[2048] != 25 || blkOut[4095] != 35 || blkSum != 75 {
		t.Fatalf("MakeFunc [4096]byte direct = (%d,%d,%d,%d), want (15,25,35,75)", blkOut[0], blkOut[2048], blkOut[4095], blkSum)
	}
	blkRes := blkV.Call([]reflect.Value{reflect.ValueOf(blkIn), reflect.ValueOf(byte(5))})
	blkOut = blkRes[0].Interface().([4096]byte)
	if blkOut[0] != 15 || blkOut[2048] != 25 || blkOut[4095] != 35 || blkRes[1].Int() != 75 {
		t.Fatalf("MakeFunc [4096]byte Call = (%d,%d,%d,%d), want (15,25,35,75)", blkOut[0], blkOut[2048], blkOut[4095], blkRes[1].Int())
	}

	procStruct := reflect.StructOf([]reflect.StructField{
		{Name: "Bias", Type: tInt},
	})
	procT := NamedOf("example.com/ixgo", "DynBlockProc", procStruct, []MethodSpec{
		{
			Name:    "Process",
			Type:    reflect.FuncOf([]reflect.Type{tBlock4K, tByte}, []reflect.Type{tBlock4K, tInt}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				bias := int(args[0].Elem().FieldByName("Bias").Int())
				b := args[1].Interface().([4096]byte)
				delta := byte(args[2].Uint())
				b[0] += delta
				b[2048] += delta
				b[4095] += delta
				sum := bias + int(b[0]) + int(b[2048]) + int(b[4095])
				return []reflect.Value{reflect.ValueOf(b), reflect.ValueOf(sum)}
			},
		},
	})
	pv := reflect.New(procT)
	pv.Elem().FieldByName("Bias").SetInt(100)
	bp, ok := pv.Interface().(BlockProcessor)
	if !ok {
		t.Fatalf("*DynBlockProc did not satisfy BlockProcessor")
	}
	bpOut, bpSum := bp.Process(blkIn, 3)
	if bpOut[0] != 13 || bpOut[2048] != 23 || bpOut[4095] != 33 || bpSum != 169 {
		t.Fatalf("dyncall BlockProcessor.Process = (%d,%d,%d,%d), want (13,23,33,169)", bpOut[0], bpOut[2048], bpOut[4095], bpSum)
	}
	var bpBox BlockProcessor = bp
	bpRefRes := reflect.ValueOf(&bpBox).Elem().MethodByName("Process").Call([]reflect.Value{
		reflect.ValueOf(blkIn), reflect.ValueOf(byte(3)),
	})
	bpOut = bpRefRes[0].Interface().([4096]byte)
	if bpOut[0] != 13 || bpOut[2048] != 23 || bpOut[4095] != 33 || bpRefRes[1].Int() != 169 {
		t.Fatalf("reflect BlockProcessor.Process Call = (%d,%d,%d,%d), want (13,23,33,169)", bpOut[0], bpOut[2048], bpOut[4095], bpRefRes[1].Int())
	}
}

func runNamedStructValAndPtrScenarios(t Reporter) {
	// Dynamic named struct with BOTH value-receiver (Value, String, Greet) and
	// pointer-receiver (Add) methods, capturing stateful interpreter state.
	interpFactor := 10
	baseStruct := reflect.StructOf([]reflect.StructField{
		{Name: "Name", Type: tStr},
		{Name: "N", Type: tInt},
	})
	widgetT := NamedOf("example.com/ixgo", "Widget", baseStruct, []MethodSpec{
		{
			Name:    "Value",
			Type:    reflect.FuncOf(nil, []reflect.Type{tInt}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(int(args[0].FieldByName("N").Int()))}
			},
		},
		{
			Name:    "String",
			Type:    reflect.FuncOf(nil, []reflect.Type{tStr}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				v := args[0]
				return []reflect.Value{reflect.ValueOf(fmt.Sprintf("%s#%d", v.FieldByName("Name").String(), v.FieldByName("N").Int()))}
			},
		},
		{
			Name:    "Greet",
			Type:    reflect.FuncOf([]reflect.Type{tStr}, []reflect.Type{tStr}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				v := args[0]
				return []reflect.Value{reflect.ValueOf(args[1].String() + ":" + v.FieldByName("Name").String())}
			},
		},
		{
			Name:    "Add",
			Type:    reflect.FuncOf([]reflect.Type{tInt}, []reflect.Type{tInt}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				elem := args[0].Elem()
				f := elem.FieldByName("N")
				nv := f.Int() + args[1].Int()*int64(interpFactor)
				f.SetInt(nv)
				return []reflect.Value{reflect.ValueOf(int(nv))}
			},
		},
	})

	// Instantiate via reflect.New(widgetT), populate fields, test BOTH T and *T.
	ptrV := reflect.New(widgetT)
	ptrV.Elem().FieldByName("Name").SetString("alpha")
	ptrV.Elem().FieldByName("N").SetInt(5)

	// Value T implements fmt.Stringer & Greeter, NOT Counter (Add is pointer-recv).
	valIface := ptrV.Elem().Interface()
	if got := fmt.Sprint(valIface); got != "alpha#5" {
		t.Fatalf("val fmt.Sprint = %q, want alpha#5", got)
	}
	if g, ok := valIface.(Greeter); !ok || g.Greet("hi") != "hi:alpha" {
		t.Fatalf("val Greeter failed: ok=%v", ok)
	}
	if _, ok := valIface.(Counter); ok {
		t.Fatalf("value receiver unexpectedly satisfied pointer-method interface Counter")
	}

	// Pointer *T implements Counter (pointer Add + promoted value Value) AND Stringer.
	ptrIface := ptrV.Interface()
	c, ok := ptrIface.(Counter)
	if !ok {
		t.Fatalf("*Widget did not satisfy Counter")
	}
	if got := c.Add(3); got != 35 {
		t.Fatalf("(*Widget).Add(3) = %d, want 35", got)
	}
	if got := c.Value(); got != 35 {
		t.Fatalf("promoted (*Widget).Value() = %d, want 35", got)
	}
	if got := fmt.Sprint(ptrIface); got != "alpha#35" {
		t.Fatalf("(*Widget) fmt.Sprint = %q, want alpha#35", got)
	}
}

func runNamedNonStructScenarios(t Reporter) {
	// 1. type MyInt int (indirect-iface)
	myIntT := NamedOf("example.com/ixgo", "MyInt", tInt, []MethodSpec{
		{
			Name:    "Eval",
			Type:    reflect.FuncOf([]reflect.Type{tInt}, []reflect.Type{tInt}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(int(args[0].Int()*100 + args[1].Int()))}
			},
		},
		{
			Name:    "String",
			Type:    reflect.FuncOf(nil, []reflect.Type{tStr}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(fmt.Sprintf("MyInt(%d)", args[0].Int()))}
			},
		},
	})
	iv := reflect.New(myIntT).Elem()
	iv.SetInt(7)
	if ev, ok := iv.Interface().(Evaluator); !ok || ev.Eval(9) != 709 {
		t.Fatalf("MyInt Evaluator failed: ok=%v", ok)
	}
	if got := fmt.Sprint(iv.Interface()); got != "MyInt(7)" {
		t.Fatalf("MyInt Stringer = %q, want MyInt(7)", got)
	}

	// 2. type MySlice []int (indirect-iface)
	mySliceT := NamedOf("example.com/ixgo", "MySlice", tInts, []MethodSpec{
		{
			Name:    "Eval",
			Type:    reflect.FuncOf([]reflect.Type{tInt}, []reflect.Type{tInt}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				sl := args[0]
				sum := int(args[1].Int())
				for i := 0; i < sl.Len(); i++ {
					sum += int(sl.Index(i).Int())
				}
				return []reflect.Value{reflect.ValueOf(sum)}
			},
		},
	})
	sv := reflect.MakeSlice(mySliceT, 3, 3)
	sv.Index(0).SetInt(10)
	sv.Index(1).SetInt(20)
	sv.Index(2).SetInt(30)
	if ev, ok := sv.Interface().(Evaluator); !ok || ev.Eval(5) != 65 {
		t.Fatalf("MySlice Evaluator failed: ok=%v", ok)
	}

	// 3. type MyMap map[string]int (direct-iface!)
	myMapT := NamedOf("example.com/ixgo", "MyMap", reflect.TypeOf((map[string]int)(nil)), []MethodSpec{
		{
			Name:    "Eval",
			Type:    reflect.FuncOf([]reflect.Type{tInt}, []reflect.Type{tInt}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				mv := args[0]
				k := reflect.ValueOf("k")
				base := 0
				if e := mv.MapIndex(k); e.IsValid() {
					base = int(e.Int())
				}
				return []reflect.Value{reflect.ValueOf(base + int(args[1].Int()))}
			},
		},
		{
			Name:    "String",
			Type:    reflect.FuncOf(nil, []reflect.Type{tStr}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(fmt.Sprintf("MyMap(len=%d)", args[0].Len()))}
			},
		},
	})
	mv := reflect.MakeMap(myMapT)
	mv.SetMapIndex(reflect.ValueOf("k"), reflect.ValueOf(100))
	mv.SetMapIndex(reflect.ValueOf("m"), reflect.ValueOf(200))
	if ev, ok := mv.Interface().(Evaluator); !ok || ev.Eval(23) != 123 {
		t.Fatalf("MyMap direct-iface Evaluator failed: ok=%v", ok)
	}
	if got := fmt.Sprint(mv.Interface()); got != "MyMap(len=2)" {
		t.Fatalf("MyMap Stringer = %q, want MyMap(len=2)", got)
	}

	// 4. type MyFunc func(int) int (direct-iface!)
	myFuncT := NamedOf("example.com/ixgo", "MyFunc", reflect.TypeOf((func(int) int)(nil)), []MethodSpec{
		{
			Name:    "Eval",
			Type:    reflect.FuncOf([]reflect.Type{tInt}, []reflect.Type{tInt}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				fn := args[0]
				res := fn.Call([]reflect.Value{args[1]})
				return []reflect.Value{reflect.ValueOf(int(res[0].Int() + 1))}
			},
		},
	})
	fv := reflect.ValueOf(func(x int) int { return x * 3 }).Convert(myFuncT)
	if ev, ok := fv.Interface().(Evaluator); !ok || ev.Eval(13) != 40 {
		t.Fatalf("MyFunc direct-iface Evaluator failed: ok=%v", ok)
	}
}

func runHybridStaticDynamicEmbedScenarios(t Reporter) {
	// Dynamic struct embedding compiled bytes.Buffer at offset 0 + dynamic Close().
	// Results in a SINGLE io.ReadCloser ITab mixing compiled (*bytes.Buffer).Read
	// (static slot, ctx == nil) with dynamic Close (dynamic slot, ctx != nil).
	closedCount := 0
	embStruct := reflect.StructOf([]reflect.StructField{
		{Name: "Buffer", Type: reflect.TypeOf(bytes.Buffer{}), Anonymous: true},
		{Name: "Tag", Type: tStr},
	})
	dynBufT := NamedOf("example.com/ixgo", "DynBufCloser", embStruct, []MethodSpec{
		{
			Name:    "Close",
			Type:    reflect.FuncOf(nil, []reflect.Type{tErr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				closedCount++
				return []reflect.Value{zeroErrVal()}
			},
		},
	})

	inst := reflect.New(dynBufT)
	inst.Elem().FieldByName("Tag").SetString("hybrid")
	bufPtr := inst.Elem().Field(0).Addr().Interface().(*bytes.Buffer)
	bufPtr.WriteString("hybrid-static-read")

	rc, ok := inst.Interface().(io.ReadCloser)
	if !ok {
		t.Fatalf("*DynBufCloser did not satisfy io.ReadCloser")
	}
	data, err := io.ReadAll(rc)
	if err != nil || string(data) != "hybrid-static-read" {
		t.Fatalf("hybrid io.ReadAll = (%q, %v)", string(data), err)
	}
	if err := rc.Close(); err != nil || closedCount != 1 {
		t.Fatalf("hybrid Close = (%v, count=%d)", err, closedCount)
	}
	// Interface narrowing io.ReadCloser -> io.Closer & io.Writer (static WriteString)
	cl := io.Closer(rc)
	if err := cl.Close(); err != nil || closedCount != 2 {
		t.Fatalf("narrowed io.Closer.Close = (%v, count=%d)", err, closedCount)
	}
	w, ok := inst.Interface().(io.Writer)
	if !ok {
		t.Fatalf("*DynBufCloser did not satisfy io.Writer")
	}
	if _, err := io.WriteString(w, "reused"); err != nil {
		t.Fatalf("hybrid io.WriteString: %v", err)
	}
	data2, err := io.ReadAll(rc)
	if err != nil || string(data2) != "reused" {
		t.Fatalf("hybrid second ReadAll = (%q, %v)", string(data2), err)
	}
}

func runDynamicEmbedAndOverrideScenarios(t Reporter) {
	// Inner dynamic named type implementing Tag() and Origin().
	innerStruct := reflect.StructOf([]reflect.StructField{
		{Name: "Label", Type: tStr},
	})
	innerT := NamedOf("example.com/ixgo", "DynInner", innerStruct, []MethodSpec{
		{
			Name:    "Tag",
			Type:    reflect.FuncOf(nil, []reflect.Type{tStr}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf("inner:" + args[0].FieldByName("Label").String())}
			},
		},
		{
			Name:    "Origin",
			Type:    reflect.FuncOf(nil, []reflect.Type{tStr}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf("origin:" + args[0].FieldByName("Label").String())}
			},
		},
	})

	// 1. Value-embed dynamic inner at non-zero offset + override Tag(), inherit Origin().
	outerValT := NamedStructOf("example.com/ixgo", "DynOuterVal", []reflect.StructField{
		{Name: "Pad", Type: tInt},
		{Name: "DynInner", Type: innerT, Anonymous: true},
	}, []MethodSpec{
		{
			Name:    "Tag",
			Type:    reflect.FuncOf(nil, []reflect.Type{tStr}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf("override-val:" + args[0].Field(1).FieldByName("Label").String())}
			},
		},
	})
	ov := reflect.New(outerValT)
	ov.Elem().Field(0).SetInt(99)
	ov.Elem().Field(1).FieldByName("Label").SetString("v1")
	tg, ok := ov.Interface().(Tagged)
	if !ok {
		t.Fatalf("*DynOuterVal did not satisfy Tagged")
	}
	if tg.Tag() != "override-val:v1" || tg.Origin() != "origin:v1" {
		t.Fatalf("DynOuterVal Tagged = (%q, %q)", tg.Tag(), tg.Origin())
	}

	// 2. Pointer-embed *DynInner + override Tag(), inherit promoted Origin().
	outerPtrT := NamedStructOf("example.com/ixgo", "DynOuterPtr", []reflect.StructField{
		{Name: "DynInner", Type: reflect.PointerTo(innerT), Anonymous: true},
		{Name: "Extra", Type: tStr},
	}, []MethodSpec{
		{
			Name:    "Tag",
			Type:    reflect.FuncOf(nil, []reflect.Type{tStr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf("override-ptr:" + args[0].Elem().Field(1).String())}
			},
		},
	})
	inPtr := reflect.New(innerT)
	inPtr.Elem().FieldByName("Label").SetString("ptrA")
	op := reflect.New(outerPtrT)
	op.Elem().Field(0).Set(inPtr)
	op.Elem().Field(1).SetString("ex")
	tg2, ok := op.Interface().(Tagged)
	if !ok {
		t.Fatalf("*DynOuterPtr did not satisfy Tagged")
	}
	if tg2.Tag() != "override-ptr:ex" || tg2.Origin() != "origin:ptrA" {
		t.Fatalf("DynOuterPtr Tagged = (%q, %q)", tg2.Tag(), tg2.Origin())
	}
}
