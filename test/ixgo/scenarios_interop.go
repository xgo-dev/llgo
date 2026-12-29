//go:build llgo

package ixgo

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"unsafe"
)

// Compiled generic helper with interface constraint.
func readGeneric[T io.Reader](r T) ([]byte, error) {
	return io.ReadAll(r)
}

// Compiled helper invoked inside re-entrant nested dynamic method calls.
type ReentrantNode interface {
	Step(depth int, peer ReentrantNode) int
}

func compiledHop(depth int, next, back ReentrantNode) int {
	if depth <= 0 {
		return 1
	}
	return depth + next.Step(depth-1, back)
}

// RunInteropScenarios exercises the full real ixgo/reflectx interface,
// stdlib, reflection, generic, ABI, re-entrancy, multi-type/instance, GC,
// and >5,000 scale call matrix (compatible with both Native and Wasmtime).
func RunInteropScenarios(t Reporter) {
	runStdlibInterfaceInterop(t)
	t.Logf("interop: stdlib interfaces ok")
	runJSONMarshalerUnmarshaler(t)
	t.Logf("interop: json marshaler/unmarshaler ok")
	runIfaceConversionsMethodValsAndReflect(t)
	t.Logf("interop: iface conv/methodval/reflect ok")
	runRichABISignatures(t)
	t.Logf("interop: rich ABI signatures ok")
	runReentrancyAndMultiTypeIsolation(t)
	t.Logf("interop: reentrancy & multi-type isolation ok")
	runGCSurvivalAndScale(t)
	t.Logf("interop: GC survival & >5000 scale ok")
	runRuntimeCompatNativeAndWasm(t)
	t.Logf("interop: runtime compat (SetCgoTraceback/Stack/non-void defer) ok")
}

func newDynRWType(name string) reflect.Type {
	st := reflect.StructOf([]reflect.StructField{
		{Name: "Data", Type: tBytes},
		{Name: "Pos", Type: tInt},
		{Name: "Out", Type: tBytes},
	})
	return NamedOf("example.com/ixgo", name, st, []MethodSpec{
		{
			Name:    "Read",
			Type:    reflect.FuncOf([]reflect.Type{tBytes}, []reflect.Type{tInt, tErr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				elem := args[0].Elem()
				data := elem.FieldByName("Data").Bytes()
				pos := int(elem.FieldByName("Pos").Int())
				p := args[1].Bytes()
				if pos >= len(data) {
					return []reflect.Value{reflect.ValueOf(0), errVal(io.EOF)}
				}
				n := copy(p, data[pos:])
				elem.FieldByName("Pos").SetInt(int64(pos + n))
				return []reflect.Value{reflect.ValueOf(n), zeroErrVal()}
			},
		},
		{
			Name:    "Write",
			Type:    reflect.FuncOf([]reflect.Type{tBytes}, []reflect.Type{tInt, tErr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				elem := args[0].Elem()
				p := args[1].Bytes()
				out := elem.FieldByName("Out").Bytes()
				out = append(out, p...)
				elem.FieldByName("Out").SetBytes(out)
				return []reflect.Value{reflect.ValueOf(len(p)), zeroErrVal()}
			},
		},
		{
			Name:    "String",
			Type:    reflect.FuncOf(nil, []reflect.Type{tStr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				elem := args[0].Elem()
				return []reflect.Value{reflect.ValueOf("DynRW:" + string(elem.FieldByName("Out").Bytes()))}
			},
		},
	})
}

func runStdlibInterfaceInterop(t Reporter) {
	rwT := newDynRWType("DynRW")

	// 1. io.ReadAll + io.Copy + io.WriteString + fmt.Fprintln + generics
	src := reflect.New(rwT)
	src.Elem().FieldByName("Data").SetBytes([]byte("hello from ixgo reader"))
	got, err := io.ReadAll(src.Interface().(io.Reader))
	if err != nil || string(got) != "hello from ixgo reader" {
		t.Fatalf("io.ReadAll = (%q, %v)", string(got), err)
	}

	// Reset and test io.Copy(dynWriter, dynReader) + generic readGeneric
	src.Elem().FieldByName("Pos").SetInt(0)
	dst := reflect.New(rwT)
	copied, err := io.Copy(dst.Interface().(io.Writer), src.Interface().(io.Reader))
	if err != nil || copied != int64(len("hello from ixgo reader")) {
		t.Fatalf("io.Copy = (%d, %v)", copied, err)
	}
	if _, err := io.WriteString(dst.Interface().(io.Writer), "!"); err != nil {
		t.Fatalf("io.WriteString: %v", err)
	}
	if _, err := fmt.Fprintln(dst.Interface().(io.Writer), "ok"); err != nil {
		t.Fatalf("fmt.Fprintln: %v", err)
	}
	wantStr := "DynRW:hello from ixgo reader!ok\n"
	if gotS := fmt.Sprint(dst.Interface()); gotS != wantStr {
		t.Fatalf("fmt.Sprint = %q, want %q", gotS, wantStr)
	}
	if gotSf := fmt.Sprintf("[%s]", dst.Interface()); gotSf != "["+wantStr+"]" {
		t.Fatalf("fmt.Sprintf = %q", gotSf)
	}

	src.Elem().FieldByName("Pos").SetInt(0)
	gBytes, err := readGeneric(src.Interface().(io.Reader))
	if err != nil || string(gBytes) != "hello from ixgo reader" {
		t.Fatalf("readGeneric = (%q, %v)", string(gBytes), err)
	}

	// 2. error + errors.Is / errors.As / fmt.Errorf("%w")
	sentinel := errors.New("ixgo-sentinel")
	errStruct := reflect.StructOf([]reflect.StructField{
		{Name: "Code", Type: tInt},
		{Name: "Msg", Type: tStr},
		{Name: "Cause", Type: tErr},
	})
	dynErrT := NamedOf("example.com/ixgo", "DynError", errStruct, []MethodSpec{
		{
			Name:    "Error",
			Type:    reflect.FuncOf(nil, []reflect.Type{tStr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				el := args[0].Elem()
				return []reflect.Value{reflect.ValueOf(fmt.Sprintf("E%d:%s", el.FieldByName("Code").Int(), el.FieldByName("Msg").String()))}
			},
		},
		{
			Name:    "Unwrap",
			Type:    reflect.FuncOf(nil, []reflect.Type{tErr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{args[0].Elem().FieldByName("Cause")}
			},
		},
		{
			Name:    "StatusCode",
			Type:    reflect.FuncOf(nil, []reflect.Type{tInt}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(int(args[0].Elem().FieldByName("Code").Int()))}
			},
		},
	})
	ev := reflect.New(dynErrT)
	ev.Elem().FieldByName("Code").SetInt(404)
	ev.Elem().FieldByName("Msg").SetString("missing")
	ev.Elem().FieldByName("Cause").Set(errVal(sentinel))
	dynErr := ev.Interface().(error)
	wrapped := fmt.Errorf("outer: %w", dynErr)
	if wrapped.Error() != "outer: E404:missing" {
		t.Fatalf("wrapped.Error() = %q", wrapped.Error())
	}
	if !errors.Is(wrapped, sentinel) {
		t.Fatalf("errors.Is(wrapped, sentinel) = false")
	}
	type codedError interface {
		Error() string
		StatusCode() int
	}
	var cTarget codedError
	if !errors.As(wrapped, &cTarget) || cTarget.StatusCode() != 404 {
		t.Fatalf("errors.As(wrapped, &codedError) failed")
	}

	// 3. sort.Interface (Len, Less, Swap) -> sort.Sort
	sortT := NamedOf("example.com/ixgo", "DynSorter", tInts, []MethodSpec{
		{
			Name:    "Len",
			Type:    reflect.FuncOf(nil, []reflect.Type{tInt}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				return []reflect.Value{reflect.ValueOf(args[0].Len())}
			},
		},
		{
			Name:    "Less",
			Type:    reflect.FuncOf([]reflect.Type{tInt, tInt}, []reflect.Type{tBool}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				sl := args[0]
				i, j := int(args[1].Int()), int(args[2].Int())
				return []reflect.Value{reflect.ValueOf(sl.Index(i).Int() < sl.Index(j).Int())}
			},
		},
		{
			Name:    "Swap",
			Type:    reflect.FuncOf([]reflect.Type{tInt, tInt}, nil, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				sl := args[0]
				i, j := int(args[1].Int()), int(args[2].Int())
				a, b := sl.Index(i).Int(), sl.Index(j).Int()
				sl.Index(i).SetInt(b)
				sl.Index(j).SetInt(a)
				return nil
			},
		},
	})
	slV := reflect.MakeSlice(sortT, 6, 6)
	initVals := []int64{42, 7, 19, 3, 99, 12}
	for i, v := range initVals {
		slV.Index(i).SetInt(v)
	}
	sort.Sort(slV.Interface().(sort.Interface))
	wantSorted := []int64{3, 7, 12, 19, 42, 99}
	for i, w := range wantSorted {
		if got := slV.Index(i).Int(); got != w {
			t.Fatalf("sort.Sort[%d] = %d, want %d", i, got, w)
		}
	}
}

func runJSONMarshalerUnmarshaler(t Reporter) {
	jStruct := reflect.StructOf([]reflect.StructField{
		{Name: "Key", Type: tStr},
		{Name: "Val", Type: tInt},
	})
	dynJSONT := NamedOf("example.com/ixgo", "DynJSON", jStruct, []MethodSpec{
		{
			Name:    "MarshalJSON",
			Type:    reflect.FuncOf(nil, []reflect.Type{tBytes, tErr}, false),
			Pointer: false,
			Func: func(args []reflect.Value) []reflect.Value {
				el := args[0]
				raw := fmt.Sprintf(`{"k":%q,"v":%d}`, el.FieldByName("Key").String(), el.FieldByName("Val").Int())
				return []reflect.Value{reflect.ValueOf([]byte(raw)), zeroErrVal()}
			},
		},
		{
			Name:    "UnmarshalJSON",
			Type:    reflect.FuncOf([]reflect.Type{tBytes}, []reflect.Type{tErr}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				var tmp struct {
					K string `json:"k"`
					V int    `json:"v"`
				}
				if err := json.Unmarshal(args[1].Bytes(), &tmp); err != nil {
					return []reflect.Value{errVal(err)}
				}
				el := args[0].Elem()
				el.FieldByName("Key").SetString(tmp.K)
				el.FieldByName("Val").SetInt(int64(tmp.V))
				return []reflect.Value{zeroErrVal()}
			},
		},
	})

	jv := reflect.New(dynJSONT)
	jv.Elem().FieldByName("Key").SetString("pi")
	jv.Elem().FieldByName("Val").SetInt(314)
	enc, err := json.Marshal(jv.Interface())
	if err != nil || string(enc) != `{"k":"pi","v":314}` {
		t.Fatalf("json.Marshal(dyn) = (%q, %v)", string(enc), err)
	}

	jv2 := reflect.New(dynJSONT)
	if err := json.Unmarshal([]byte(`{"k":"tau","v":628}`), jv2.Interface()); err != nil {
		t.Fatalf("json.Unmarshal(dyn): %v", err)
	}
	if jv2.Elem().FieldByName("Key").String() != "tau" || jv2.Elem().FieldByName("Val").Int() != 628 {
		t.Fatalf("json.Unmarshal decoded (%q, %d)", jv2.Elem().FieldByName("Key").String(), jv2.Elem().FieldByName("Val").Int())
	}
}

func runIfaceConversionsMethodValsAndReflect(t Reporter) {
	rwT := newDynRWType("DynRWConv")
	inst := reflect.New(rwT)
	inst.Elem().FieldByName("Data").SetBytes([]byte("abcdef"))

	// 1. Interface-to-interface conversions & negative assertion & type switch
	var x any = inst.Interface()
	rw, ok := x.(io.ReadWriter)
	if !ok {
		t.Fatalf("any -> io.ReadWriter failed")
	}
	r := io.Reader(rw)
	w := io.Writer(rw)
	if _, ok := x.(io.Seeker); ok {
		t.Fatalf("negative type assertion x.(io.Seeker) unexpectedly succeeded")
	}
	if _, ok := rw.(io.Seeker); ok {
		t.Fatalf("negative iface assertion rw.(io.Seeker) unexpectedly succeeded")
	}
	matched := ""
	switch v := x.(type) {
	case io.Seeker:
		matched = "seeker"
	case io.ReadWriter:
		_ = v
		matched = "readwriter"
	default:
		matched = "other"
	}
	if matched != "readwriter" {
		t.Fatalf("type switch matched %q, want readwriter", matched)
	}

	// 2. Method values & method expressions over dynamic itab
	readMV := r.Read
	buf := make([]byte, 2)
	n, err := readMV(buf)
	if err != nil || n != 2 || string(buf) != "ab" {
		t.Fatalf("method value r.Read = (%d, %v, %q)", n, err, string(buf))
	}
	readExpr := io.Reader.Read
	n, err = readExpr(r, buf)
	if err != nil || n != 2 || string(buf) != "cd" {
		t.Fatalf("method expr io.Reader.Read = (%d, %v, %q)", n, err, string(buf))
	}
	writeExpr := io.Writer.Write
	wn, err := writeExpr(w, []byte("xy"))
	if err != nil || wn != 2 {
		t.Fatalf("method expr io.Writer.Write = (%d, %v)", wn, err)
	}

	// 3. Reflection invocation on BOTH interface value AND concrete pointer value
	var rBox io.Reader = r
	rIfaceV := reflect.ValueOf(&rBox).Elem()
	b1 := make([]byte, 1)
	res1 := rIfaceV.Method(0).Call([]reflect.Value{reflect.ValueOf(b1)})
	if int(res1[0].Int()) != 1 || !res1[1].IsNil() || string(b1) != "e" {
		t.Fatalf("iface.Method(0).Call = (%v, %v, %q)", res1[0], res1[1], string(b1))
	}
	b2 := make([]byte, 1)
	res2 := rIfaceV.MethodByName("Read").Call([]reflect.Value{reflect.ValueOf(b2)})
	if int(res2[0].Int()) != 1 || !res2[1].IsNil() || string(b2) != "f" {
		t.Fatalf("iface.MethodByName(Read).Call = (%v, %v, %q)", res2[0], res2[1], string(b2))
	}

	// Concrete pointer reflection MethodByName("Read").Call & Method.Interface()
	inst.Elem().FieldByName("Pos").SetInt(0)
	b3 := make([]byte, 3)
	res3 := inst.MethodByName("Read").Call([]reflect.Value{reflect.ValueOf(b3)})
	if int(res3[0].Int()) != 3 || !res3[1].IsNil() || string(b3) != "abc" {
		t.Fatalf("concretePtr.MethodByName(Read).Call = (%v, %v, %q)", res3[0], res3[1], string(b3))
	}
	fnIface := inst.MethodByName("Read").Interface().(func([]byte) (int, error))
	b4 := make([]byte, 3)
	n4, err4 := fnIface(b4)
	if err4 != nil || n4 != 3 || string(b4) != "def" {
		t.Fatalf("concretePtr.MethodByName(Read).Interface() = (%d, %v, %q)", n4, err4, string(b4))
	}
}

func runRichABISignatures(t Reporter) {
	st := reflect.StructOf([]reflect.StructField{
		{Name: "Buf", Type: reflect.TypeOf(bytes.Buffer{})},
	})
	richT := NamedOf("example.com/ixgo", "DynRichABI", st, []MethodSpec{
		{
			Name:    "Printf",
			Type:    reflect.FuncOf([]reflect.Type{tStr, tAnySlice}, []reflect.Type{tInt, tErr}, true),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				b := args[0].Elem().Field(0).Addr().Interface().(*bytes.Buffer)
				format := args[1].String()
				varArgs := args[2].Interface().([]any)
				n, err := fmt.Fprintf(b, format, varArgs...)
				return []reflect.Value{reflect.ValueOf(n), errVal(err)}
			},
		},
		{
			Name:    "Mix",
			Type:    reflect.FuncOf([]reflect.Type{tInt, tF32, tF64, tStr, tInts}, []reflect.Type{tF64, tStr, tInt}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				a := int(args[1].Int())
				bf := float32(args[2].Float())
				cf := args[3].Float()
				s := args[4].String()
				xs := args[5].Interface().([]int)
				sum := float64(a) + float64(bf) + cf
				tot := 0
				for _, x := range xs {
					tot += x
				}
				return []reflect.Value{
					reflect.ValueOf(sum),
					reflect.ValueOf(strings.ToUpper(s)),
					reflect.ValueOf(tot),
				}
			},
		},
		{
			Name:    "Transform",
			Type:    reflect.FuncOf([]reflect.Type{tBig}, []reflect.Type{tBig, tInt}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				in := args[1].Interface().(BigPayload)
				out := in
				out.Tag = "dyn:" + in.Tag
				var s int64
				for i := range out.Nums {
					out.Nums[i] += int64(i)
					s += out.Nums[i]
				}
				return []reflect.Value{reflect.ValueOf(out), reflect.ValueOf(int(s))}
			},
		},
	})

	rv := reflect.New(richT)
	rich := rv.Interface().(RichABI)

	// Variadic direct interface call + reflection CallSlice
	n, err := rich.Printf("%s=%d,", "a", 1)
	if err != nil || n != 4 {
		t.Fatalf("rich.Printf = (%d, %v)", n, err)
	}
	var richBox RichABI = rich
	rRes := reflect.ValueOf(&richBox).Elem().MethodByName("Printf").CallSlice([]reflect.Value{
		reflect.ValueOf("%s=%d"),
		reflect.ValueOf([]any{"b", 2}),
	})
	if int(rRes[0].Int()) != 3 || !rRes[1].IsNil() {
		t.Fatalf("rich.Printf CallSlice = (%v, %v)", rRes[0], rRes[1])
	}
	gotBuf := rv.Elem().Field(0).Addr().Interface().(*bytes.Buffer).String()
	if gotBuf != "a=1,b=2" {
		t.Fatalf("rich Printf buffer = %q, want a=1,b=2", gotBuf)
	}

	// Float32 + Float64 + string + slice + multi-return
	f, up, tot := rich.Mix(3, 1.5, 2.25, "llgo", []int{4, 5, 6})
	if math.Abs(f-6.75) > 1e-6 || up != "LLGO" || tot != 15 {
		t.Fatalf("rich.Mix = (%v, %q, %d)", f, up, tot)
	}

	// Large >64B struct param + multi-return sret
	out, sum := rich.Transform(BigPayload{Tag: "big", Nums: [8]int64{10, 10, 10, 10, 10, 10, 10, 10}, Scale: 2.0})
	if out.Tag != "dyn:big" || sum != 108 || out.Nums[7] != 17 {
		t.Fatalf("rich.Transform = (%+v, %d)", out, sum)
	}
}

func runReentrancyAndMultiTypeIsolation(t Reporter) {
	tNode := reflect.TypeOf((*ReentrantNode)(nil)).Elem()
	makeNodeType := func(name string, bonus int) reflect.Type {
		st := reflect.StructOf([]reflect.StructField{{Name: "ID", Type: tInt}})
		return NamedOf("example.com/ixgo", name, st, []MethodSpec{
			{
				Name:    "Step",
				Type:    reflect.FuncOf([]reflect.Type{tInt, tNode}, []reflect.Type{tInt}, false),
				Pointer: true,
				Func: func(args []reflect.Value) []reflect.Value {
					id := int(args[0].Elem().Field(0).Int())
					depth := int(args[1].Int())
					peer := args[2].Interface().(ReentrantNode)
					self := args[0].Interface().(ReentrantNode)
					// Re-enter compiledHop -> peer.Step -> compiledHop -> self.Step.
					return []reflect.Value{reflect.ValueOf(id + bonus + compiledHop(depth, peer, self))}
				},
			},
		})
	}

	tA := makeNodeType("DynNodeA", 10)
	tB := makeNodeType("DynNodeB", 100)
	a1 := reflect.New(tA)
	a1.Elem().Field(0).SetInt(1)
	a2 := reflect.New(tA)
	a2.Elem().Field(0).SetInt(2)
	b1 := reflect.New(tB)
	b1.Elem().Field(0).SetInt(5)

	nA1 := a1.Interface().(ReentrantNode)
	nA2 := a2.Interface().(ReentrantNode)
	nB1 := b1.Interface().(ReentrantNode)

	// Trace depth=3: nA1(1+10) + 3 + nB1(5+100) + 2 + nA1(1+10) + 1 + nB1(5+100) + 1 = 239
	if got := nA1.Step(3, nB1); got != 239 {
		t.Fatalf("re-entrant Step(3) = %d, want 239", got)
	}
	// Separate instance of same dynamic type A: depth=1 -> nA2(2+10) + 1 + nB1(5+100) + 1 = 119
	if got := nA2.Step(1, nB1); got != 119 {
		t.Fatalf("distinct instance Step(1) = %d, want 119", got)
	}
}

func runGCSurvivalAndScale(t Reporter) {
	// 1. Register >5,000 dynamic offsets & dynamic methods to prove removal of
	//    the old 4096 reflectOff ceiling.
	const scaleN = 5200
	var lastOff int32
	for i := 0; i < scaleN; i++ {
		val := i
		off := AddReflectOff(unsafe.Pointer(&val))
		if off == 0 {
			t.Fatalf("AddReflectOff returned 0 at index %d", i)
		}
		if i%100 == 0 {
			k := i
			fn := func(x int) int { return x + k }
			if moff := AddDynamicMethodOff(fn); moff == 0 {
				t.Fatalf("AddDynamicMethodOff returned 0 at index %d", i)
			} else {
				lastOff = moff
			}
		}
	}
	if lastOff == 0 {
		t.Fatalf("scale registration produced zero lastOff")
	}

	// 2. Build a brand-new dynamic type AFTER >5,000 offsets, run GC aggressively
	//    both before AND inside its dynamic method, and verify zero corruption.
	st := reflect.StructOf([]reflect.StructField{{Name: "Seed", Type: tInt}})
	gcType := NamedOf("example.com/ixgo", "DynAfter5000", st, []MethodSpec{
		{
			Name:    "Eval",
			Type:    reflect.FuncOf([]reflect.Type{tInt}, []reflect.Type{tInt}, false),
			Pointer: true,
			Func: func(args []reflect.Value) []reflect.Value {
				runtime.GC()
				seed := int(args[0].Elem().Field(0).Int())
				return []reflect.Value{reflect.ValueOf(seed + int(args[1].Int()))}
			},
		},
	})

	runtime.GC()
	runtime.GC()
	inst := reflect.New(gcType)
	inst.Elem().Field(0).SetInt(5200)
	ev := inst.Interface().(Evaluator)
	for round := 0; round < 5; round++ {
		runtime.GC()
		if got := ev.Eval(round); got != 5200+round {
			t.Fatalf("GC survival round %d: got %d, want %d", round, got, 5200+round)
		}
	}
}

func parseGoroutineIDFromStack(t Reporter) uint64 {
	var buf [128]byte
	n := runtime.Stack(buf[:], false)
	s := string(buf[:n])
	if !strings.HasPrefix(s, "goroutine ") {
		t.Fatalf("runtime.Stack missing goroutine header: %q", s)
	}
	rest := s[len("goroutine "):]
	sp := strings.IndexByte(rest, ' ')
	if sp <= 0 {
		t.Fatalf("runtime.Stack malformed goroutine header: %q", s)
	}
	id, err := strconv.ParseUint(rest[:sp], 10, 64)
	if err != nil || id == 0 {
		t.Fatalf("runtime.Stack invalid goroutine id in %q: err=%v id=%d", s, err, id)
	}
	return id
}

func runRuntimeCompatNativeAndWasm(t Reporter) {
	// 1. runtime.SetCgoTraceback works on both native and Wasm.
	runtime.SetCgoTraceback(0, nil, nil, nil)

	// 2. runtime.Stack produces distinct goroutine ID headers across goroutines
	//    on both native and freestanding/Wasm targets.
	mainID := parseGoroutineIDFromStack(t)
	idCh := make(chan uint64, 1)
	var cnt atomic.Int32
	cnt.Store(10)
	go func() {
		// 3. Non-void defer inside a suspending goroutine (signature_mismatch regression on Wasm).
		defer cnt.Add(-4)
		idCh <- parseGoroutineIDFromStack(t)
	}()
	childID := <-idCh
	if childID == mainID {
		t.Fatalf("expected distinct goroutine IDs, got main=%d child=%d", mainID, childID)
	}
	for i := 0; i < 100000 && cnt.Load() != 6; i++ {
		runtime.Gosched()
	}
	if got := cnt.Load(); got != 6 {
		t.Fatalf("non-void defer atomic.Int32.Add: got %d, want 6", got)
	}
}
