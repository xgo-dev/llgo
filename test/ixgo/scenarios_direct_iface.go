//go:build llgo

package ixgo

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
)

// Regression scenarios for GitHub issue #3663: dynamic interface method calls
// on direct-interface aggregate value receivers (struct{ P *P }, [1]*P,
// nested single-pointer structs/arrays, embedded *P, compiled Go functions,
// and unmutated reflect.MakeFunc closures).

type DirectIfacePayload struct {
	X int
}

func (p *DirectIfacePayload) Read() int {
	if p == nil {
		return -1
	}
	return p.X
}

func (p *DirectIfacePayload) String() string {
	if p == nil {
		return "DirectIfacePayload(nil)"
	}
	return fmt.Sprintf("DirectIfacePayload(%d)", p.X)
}

type DirectIfaceBox struct {
	P *DirectIfacePayload
}

type DirectIfaceNested struct {
	Inner DirectIfaceBox
}

type DirectIfaceZeroLead struct {
	_     [0]int
	Inner DirectIfaceBox
}

type DirectIfaceEmbeddedPtr struct {
	*DirectIfacePayload
}

type DirectReader interface {
	Read() int
}

type DirectAdder interface {
	Add(delta int, tag string) (int, error)
}

type DirectTransformer interface {
	Transform(in BigPayload) (BigPayload, int)
}

func compiledReadDirectBox(b DirectIfaceBox) int {
	if b.P == nil {
		return -7
	}
	return b.P.X
}

// RunDirectIfaceScenarios exercises every direct-interface aggregate dynamic
// method shape across value interfaces, pointer interfaces, reflect.Call,
// method values, fmt.Sprint, compiled Go functions, and GC cycles.
func RunDirectIfaceScenarios(t Reporter) {
	runDirectIfaceBoxAndStringer(t)
	t.Logf("direct-iface: Box Read + Stringer + nil payload ok")
	runDirectIfaceArrayAndNested(t)
	t.Logf("direct-iface: [1]*P + nested + zero-lead ok")
	runDirectIfaceMultiArgAndBigSRet(t)
	t.Logf("direct-iface: multi-arg/return + explicit sret ok")
	runDirectIfaceCompiledFuncAndUnmutatedMakeFunc(t)
	t.Logf("direct-iface: compiled func + unmutated MakeFunc ok")
	runDirectIfaceEmbeddedPtrPromotion(t)
	t.Logf("direct-iface: embedded *P promoted value interface ok")
}

func runDirectIfaceBoxAndStringer(t Reporter) {
	typ := NamedOf("example.com/ixgo", "DynamicBox", reflect.TypeOf(DirectIfaceBox{}), []MethodSpec{
		{
			Name: "Read",
			Type: reflect.TypeOf((func() int)(nil)),
			Func: func(a []reflect.Value) []reflect.Value {
				p := a[0].Field(0)
				if p.IsNil() {
					return []reflect.Value{reflect.ValueOf(-1)}
				}
				return []reflect.Value{reflect.ValueOf(int(p.Elem().Field(0).Int()))}
			},
		},
		{
			Name: "String",
			Type: reflect.TypeOf((func() string)(nil)),
			Func: func(a []reflect.Value) []reflect.Value {
				runtime.GC()
				p := a[0].Field(0)
				if p.IsNil() {
					return []reflect.Value{reflect.ValueOf("DynamicBox(nil)")}
				}
				return []reflect.Value{reflect.ValueOf(fmt.Sprintf("DynamicBox(%d)", p.Elem().Field(0).Int()))}
			},
		},
	})

	x := reflect.New(typ).Elem()
	x.Field(0).Set(reflect.ValueOf(&DirectIfacePayload{X: 37}))

	runtime.GC()
	if got := x.MethodByName("Read").Call(nil)[0].Int(); got != 37 {
		t.Fatalf("DynamicBox bound Read = %d, want 37", got)
	}
	if got := x.MethodByName("Read").Interface().(func() int)(); got != 37 {
		t.Fatalf("DynamicBox methodValue Read = %d, want 37", got)
	}
	if got := x.Addr().Interface().(DirectReader).Read(); got != 37 {
		t.Fatalf("DynamicBox pointer interface Read = %d, want 37", got)
	}
	valReader := x.Interface().(DirectReader)
	if got := valReader.Read(); got != 37 {
		t.Fatalf("DynamicBox value interface Read = %d, want 37", got)
	}
	var ifaceBox DirectReader = valReader
	if got := reflect.ValueOf(&ifaceBox).Elem().MethodByName("Read").Call(nil)[0].Int(); got != 37 {
		t.Fatalf("DynamicBox value interface reflect Read = %d, want 37", got)
	}
	if got := fmt.Sprint(x.Interface()); got != "DynamicBox(37)" {
		t.Fatalf("DynamicBox value fmt.Sprint = %q, want DynamicBox(37)", got)
	}
	if got := fmt.Sprint(x.Addr().Interface()); got != "DynamicBox(37)" {
		t.Fatalf("DynamicBox ptr fmt.Sprint = %q, want DynamicBox(37)", got)
	}

	// Zero value Box{P: nil} passed as a valid direct-iface value receiver.
	nilBox := reflect.New(typ).Elem()
	if got := nilBox.Interface().(DirectReader).Read(); got != -1 {
		t.Fatalf("DynamicBox(nil) value interface Read = %d, want -1", got)
	}
	if got := fmt.Sprint(nilBox.Interface()); got != "DynamicBox(nil)" {
		t.Fatalf("DynamicBox(nil) fmt.Sprint = %q, want DynamicBox(nil)", got)
	}
}

func runDirectIfaceArrayAndNested(t Reporter) {
	// 1. [1]*P direct-iface array value receiver.
	arrT := NamedOf("example.com/ixgo", "DynamicPtrArr", reflect.TypeOf([1]*DirectIfacePayload{}), []MethodSpec{
		{
			Name: "Read",
			Type: reflect.TypeOf((func() int)(nil)),
			Func: func(a []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(int(a[0].Index(0).Elem().Field(0).Int()))}
			},
		},
		{
			Name: "String",
			Type: reflect.TypeOf((func() string)(nil)),
			Func: func(a []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(fmt.Sprintf("Arr(%d)", a[0].Index(0).Elem().Field(0).Int()))}
			},
		},
	})
	av := reflect.New(arrT).Elem()
	av.Index(0).Set(reflect.ValueOf(&DirectIfacePayload{X: 51}))
	if got := av.MethodByName("Read").Call(nil)[0].Int(); got != 51 {
		t.Fatalf("DynamicPtrArr bound Read = %d, want 51", got)
	}
	if got := av.Addr().Interface().(DirectReader).Read(); got != 51 {
		t.Fatalf("DynamicPtrArr ptr interface Read = %d, want 51", got)
	}
	if got := av.Interface().(DirectReader).Read(); got != 51 {
		t.Fatalf("DynamicPtrArr value interface Read = %d, want 51", got)
	}
	if got := fmt.Sprint(av.Interface()); got != "Arr(51)" {
		t.Fatalf("DynamicPtrArr fmt.Sprint = %q, want Arr(51)", got)
	}

	// 2. Nested single-pointer struct: struct { Inner Box } (direct-iface).
	nestedT := NamedOf("example.com/ixgo", "DynamicNestedBox", reflect.TypeOf(DirectIfaceNested{}), []MethodSpec{
		{
			Name: "Read",
			Type: reflect.TypeOf((func() int)(nil)),
			Func: func(a []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(int(a[0].Field(0).Field(0).Elem().Field(0).Int()))}
			},
		},
	})
	nv := reflect.New(nestedT).Elem()
	nv.Field(0).Field(0).Set(reflect.ValueOf(&DirectIfacePayload{X: 63}))
	if got := nv.Interface().(DirectReader).Read(); got != 63 {
		t.Fatalf("DynamicNestedBox value interface Read = %d, want 63", got)
	}
	if got := nv.Addr().Interface().(DirectReader).Read(); got != 63 {
		t.Fatalf("DynamicNestedBox ptr interface Read = %d, want 63", got)
	}

	// 3. Leading zero-sized field struct: struct { _ [0]int; Inner Box }.
	zlT := NamedOf("example.com/ixgo", "DynamicZeroLeadBox", reflect.TypeOf(DirectIfaceZeroLead{}), []MethodSpec{
		{
			Name: "Read",
			Type: reflect.TypeOf((func() int)(nil)),
			Func: func(a []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(int(a[0].Field(1).Field(0).Elem().Field(0).Int()))}
			},
		},
	})
	zv := reflect.New(zlT).Elem()
	zv.Field(1).Field(0).Set(reflect.ValueOf(&DirectIfacePayload{X: 74}))
	if got := zv.Interface().(DirectReader).Read(); got != 74 {
		t.Fatalf("DynamicZeroLeadBox value interface Read = %d, want 74", got)
	}
	if got := zv.Addr().Interface().(DirectReader).Read(); got != 74 {
		t.Fatalf("DynamicZeroLeadBox ptr interface Read = %d, want 74", got)
	}
}

func runDirectIfaceMultiArgAndBigSRet(t Reporter) {
	sentinelErr := errors.New("bad-tag")
	typ := NamedOf("example.com/ixgo", "DynamicRichBox", reflect.TypeOf(DirectIfaceBox{}), []MethodSpec{
		{
			Name: "Add",
			Type: reflect.FuncOf([]reflect.Type{tInt, tStr}, []reflect.Type{tInt, tErr}, false),
			Func: func(a []reflect.Value) []reflect.Value {
				base := int(a[0].Field(0).Elem().Field(0).Int())
				delta := int(a[1].Int())
				tag := a[2].String()
				if tag == "err" {
					return []reflect.Value{reflect.ValueOf(0), errVal(sentinelErr)}
				}
				return []reflect.Value{reflect.ValueOf(base + delta + len(tag)), zeroErrVal()}
			},
		},
		{
			Name: "Transform",
			Type: reflect.FuncOf([]reflect.Type{tBig}, []reflect.Type{tBig, tInt}, false),
			Func: func(a []reflect.Value) []reflect.Value {
				base := int(a[0].Field(0).Elem().Field(0).Int())
				in := a[1].Interface().(BigPayload)
				out := in
				out.Tag = fmt.Sprintf("box%d:%s", base, in.Tag)
				var sum int64
				for i := range out.Nums {
					out.Nums[i] += int64(base)
					sum += out.Nums[i]
				}
				return []reflect.Value{reflect.ValueOf(out), reflect.ValueOf(int(sum))}
			},
		},
	})

	x := reflect.New(typ).Elem()
	x.Field(0).Set(reflect.ValueOf(&DirectIfacePayload{X: 10}))

	adder := x.Interface().(DirectAdder)
	got, err := adder.Add(5, "hello")
	if err != nil || got != 20 {
		t.Fatalf("DynamicRichBox value Add(5, hello) = (%d, %v), want (20, nil)", got, err)
	}
	got2, err2 := adder.Add(1, "err")
	if !errors.Is(err2, sentinelErr) || got2 != 0 {
		t.Fatalf("DynamicRichBox value Add(1, err) = (%d, %v), want (0, sentinelErr)", got2, err2)
	}

	tr := x.Interface().(DirectTransformer)
	out, sum := tr.Transform(BigPayload{Tag: "sret", Nums: [8]int64{1, 2, 3, 4, 5, 6, 7, 8}, Scale: 1.5})
	if out.Tag != "box10:sret" || sum != 116 || out.Nums[0] != 11 || out.Nums[7] != 18 {
		t.Fatalf("DynamicRichBox value Transform = (%+v, %d)", out, sum)
	}
}

func runDirectIfaceCompiledFuncAndUnmutatedMakeFunc(t Reporter) {
	// 1. Compiled Go function func(DirectIfaceBox) int AND capturing compiled
	//    closure func(DirectIfaceBox, int, string) (int, error) passed directly
	//    to dyncall.AddDynamicMethodOff.
	bonus := 100
	compiledAdd := func(b DirectIfaceBox, delta int, tag string) (int, error) {
		if b.P == nil {
			return 0, errors.New("nil-box")
		}
		return b.P.X + delta + len(tag) + bonus, nil
	}
	compiledTyp := NamedOf("example.com/ixgo", "DynamicCompiledBox", reflect.TypeOf(DirectIfaceBox{}), []MethodSpec{
		{
			Name:   "Read",
			Type:   reflect.TypeOf((func() int)(nil)),
			RawIfn: compiledReadDirectBox,
		},
		{
			Name:   "Add",
			Type:   reflect.TypeOf((func(int, string) (int, error))(nil)),
			RawIfn: compiledAdd,
		},
	})
	cx := reflect.New(compiledTyp).Elem()
	cx.Field(0).Set(reflect.ValueOf(&DirectIfacePayload{X: 41}))

	runtime.GC()
	if got := cx.Interface().(DirectReader).Read(); got != 41 {
		t.Fatalf("compiled value interface Read = %d, want 41", got)
	}
	if got := cx.MethodByName("Read").Call(nil)[0].Int(); got != 41 {
		t.Fatalf("compiled bound Read = %d, want 41", got)
	}
	if got := cx.MethodByName("Read").Interface().(func() int)(); got != 41 {
		t.Fatalf("compiled methodValue Read = %d, want 41", got)
	}
	var cReader DirectReader = cx.Interface().(DirectReader)
	if got := reflect.ValueOf(&cReader).Elem().MethodByName("Read").Call(nil)[0].Int(); got != 41 {
		t.Fatalf("compiled iface reflect Read = %d, want 41", got)
	}
	if got := cx.Addr().Interface().(DirectReader).Read(); got != 41 {
		t.Fatalf("compiled ptr interface Read = %d, want 41", got)
	}
	sum, err := cx.Interface().(DirectAdder).Add(9, "abc")
	if err != nil || sum != 153 {
		t.Fatalf("compiled closure value interface Add(9, abc) = (%d, %v), want (153, nil)", sum, err)
	}
	if got := compiledReadDirectBox(DirectIfaceBox{P: &DirectIfacePayload{X: 88}}); got != 88 {
		t.Fatalf("direct compiledReadDirectBox = %d, want 88", got)
	}
	cNil := reflect.New(compiledTyp).Elem()
	if got := cNil.Interface().(DirectReader).Read(); got != -7 {
		t.Fatalf("compiled value interface Read(nil) = %d, want -7", got)
	}

	// 2. Original reflect.MakeFunc closure registered via AddDynamicMethodOff
	//    must remain unmutated so direct Go calls and reflect.Value.Call keep
	//    working after interface dispatch.
	origSig := reflect.TypeOf((func(DirectIfaceBox) int)(nil))
	origMF := reflect.MakeFunc(origSig, func(a []reflect.Value) []reflect.Value {
		return []reflect.Value{reflect.ValueOf(int(a[0].Field(0).Elem().Field(0).Int() * 2))}
	})
	mfTyp := NamedOf("example.com/ixgo", "DynamicUnmutatedMFBox", reflect.TypeOf(DirectIfaceBox{}), []MethodSpec{
		{
			Name:   "Read",
			Type:   reflect.TypeOf((func() int)(nil)),
			RawIfn: origMF.Interface(),
		},
	})
	mx := reflect.New(mfTyp).Elem()
	mx.Field(0).Set(reflect.ValueOf(&DirectIfacePayload{X: 21}))
	if got := mx.Interface().(DirectReader).Read(); got != 42 {
		t.Fatalf("unmutated MakeFunc value interface Read = %d, want 42", got)
	}
	directFn := origMF.Interface().(func(DirectIfaceBox) int)
	if got := directFn(DirectIfaceBox{P: &DirectIfacePayload{X: 25}}); got != 50 {
		t.Fatalf("unmutated MakeFunc direct call = %d, want 50", got)
	}
	if got := origMF.Call([]reflect.Value{reflect.ValueOf(DirectIfaceBox{P: &DirectIfacePayload{X: 30}})})[0].Int(); got != 60 {
		t.Fatalf("unmutated MakeFunc reflect.Call = %d, want 60", got)
	}
}

func runDirectIfaceEmbeddedPtrPromotion(t Reporter) {
	// 1. NamedOf over struct { *DirectIfacePayload } (direct-iface with compiled *P methods).
	embCompiledT := NamedOf("example.com/ixgo", "DynEmbPtrCompiled", reflect.TypeOf(DirectIfaceEmbeddedPtr{}), nil)
	ev := reflect.New(embCompiledT).Elem()
	ev.Field(0).Set(reflect.ValueOf(&DirectIfacePayload{X: 91}))
	if got := ev.Interface().(DirectReader).Read(); got != 91 {
		t.Fatalf("DynEmbPtrCompiled value interface Read = %d, want 91", got)
	}
	if got := ev.Addr().Interface().(DirectReader).Read(); got != 91 {
		t.Fatalf("DynEmbPtrCompiled ptr interface Read = %d, want 91", got)
	}
	if got := fmt.Sprint(ev.Interface()); got != "DirectIfacePayload(91)" {
		t.Fatalf("DynEmbPtrCompiled value fmt.Sprint = %q, want DirectIfacePayload(91)", got)
	}

	// 2. NamedStructOf embedding *DynInnerPtr with dynamic *P methods.
	innerStruct := reflect.StructOf([]reflect.StructField{{Name: "Val", Type: tInt}})
	dynInnerT := NamedOf("example.com/ixgo", "DynEmbTarget", innerStruct, []MethodSpec{
		{
			Name:    "Read",
			Type:    reflect.TypeOf((func() int)(nil)),
			Pointer: true,
			Func: func(a []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(int(a[0].Elem().Field(0).Int()))}
			},
		},
		{
			Name:    "String",
			Type:    reflect.TypeOf((func() string)(nil)),
			Pointer: true,
			Func: func(a []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(fmt.Sprintf("DynEmbTarget(%d)", a[0].Elem().Field(0).Int()))}
			},
		},
	})
	embDynT := NamedStructOf("example.com/ixgo", "DynEmbPtrDynamic", []reflect.StructField{
		{Name: "DynEmbTarget", Type: reflect.PointerTo(dynInnerT), Anonymous: true},
	}, nil)
	inPtr := reflect.New(dynInnerT)
	inPtr.Elem().Field(0).SetInt(123)
	dv := reflect.New(embDynT).Elem()
	dv.Field(0).Set(inPtr)
	if got := dv.Interface().(DirectReader).Read(); got != 123 {
		t.Fatalf("DynEmbPtrDynamic value interface Read = %d, want 123", got)
	}
	if got := dv.Addr().Interface().(DirectReader).Read(); got != 123 {
		t.Fatalf("DynEmbPtrDynamic ptr interface Read = %d, want 123", got)
	}
	if got := fmt.Sprint(dv.Interface()); got != "DynEmbTarget(123)" {
		t.Fatalf("DynEmbPtrDynamic value fmt.Sprint = %q, want DynEmbTarget(123)", got)
	}
}
