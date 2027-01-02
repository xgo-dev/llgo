//go:build llgo && !freestanding && !wasm

package reflectabi

import (
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"unsafe"
)

//go:linkname rtReadReflectSigStats runtime.rtReadReflectSigStats
func rtReadReflectSigStats(stringFallbacks, slowLayoutHits, fastCacheEntries *uint64)

//llgo:cdecl
type layoutCDeclFastFn func(int, string) (bool, int)

//llgo:cdecl
type layoutCDeclOverflowFn func(int, float64, string) (bool, int)

func layoutCDeclFastImpl(n int, s string) (bool, int) {
	return len(s) == n, n*10 + len(s)
}

func layoutCDeclOverflowImpl(n int, f float64, s string) (bool, int) {
	return f > 1.0 && len(s) > 0, n + int(f*4) + len(s)
}

type layoutSmallStruct struct {
	Tag int16
	Bit uint8
	Val int32
}

type layoutEntryRecv struct {
	Base  int
	Scale float64
}

func (r *layoutEntryRecv) MixPtr(a int, f float64, b int32, s string) (int, float64, string) {
	r.Base += a + int(b)
	return r.Base, f * r.Scale, fmt.Sprintf("ptr:%s:%d", s, b)
}

func (r *layoutEntryRecv) BenchMethod(a int, f float64, tag layoutSmallStruct) (int, float64) {
	return r.Base + a + int(tag.Tag) + int(tag.Bit) + int(tag.Val), f * r.Scale
}

func (r layoutEntryRecv) MixVal(a int, f float64, b int32, s string) (int, float64, string) {
	return r.Base + a + int(b), f + r.Scale, fmt.Sprintf("val:%s:%d", s, a)
}

type layoutEntryIface interface {
	MixPtr(a int, f float64, b int32, s string) (int, float64, string)
}

type layoutOverflowTag struct {
	Code int32
	Flag uint8
}

type layoutOverflowPtrRecv struct {
	Accum int64
	Label string
}

func (r *layoutOverflowPtrRecv) MixPtrOverflow(
	a int,
	f1 float64,
	b int32,
	f2 float32,
	tag layoutOverflowTag,
	note string,
) (int64, float64, string) {
	r.Accum += int64(a) + int64(b) + int64(tag.Code)
	flag := tag.Flag ^ 1
	return r.Accum, f1 + float64(f2), fmt.Sprintf("%s/%s/%d/%d", r.Label, note, tag.Code+b, flag)
}

func (r *layoutOverflowPtrRecv) DirectPtrOverflow(a, b int, f float64) (int, float64) {
	r.Accum += int64(a + b)
	return int(r.Accum), f * 2.5
}

type layoutOverflowValRecv struct {
	Seed  int64
	Delta float64
}

func (r layoutOverflowValRecv) MixValOverflow(
	a int,
	f1 float64,
	b int32,
	f2 float32,
	tag layoutOverflowTag,
	note string,
) (int64, float64, string) {
	sum := r.Seed + int64(a) + int64(b) + int64(tag.Code)
	return sum, r.Delta + f1 + float64(f2), fmt.Sprintf("v:%s:%d:%d:%d", note, sum, tag.Code*2, tag.Flag+2)
}

type layoutOverflowIface interface {
	MixIfaceOverflow(a int, f float64, tag layoutOverflowTag) (int64, float64, layoutOverflowTag)
}

func (r *layoutOverflowPtrRecv) MixIfaceOverflow(
	a int,
	f float64,
	tag layoutOverflowTag,
) (int64, float64, layoutOverflowTag) {
	r.Accum += int64(a) * 3
	return r.Accum + int64(tag.Code), f + 1.25, layoutOverflowTag{Code: tag.Code + 7, Flag: tag.Flag}
}

func assertZeroLayoutMisses(t *testing.T, context string) (slowHits, cacheEntries uint64) {
	t.Helper()
	var misses uint64
	rtReadReflectSigStats(&misses, &slowHits, &cacheEntries)
	if misses != 0 {
		t.Fatalf("%s: layout misses (rtReflectSigStringFallbacks) = %d, want 0 (slowHits=%d cacheEntries=%d)",
			context, misses, slowHits, cacheEntries)
	}
	return slowHits, cacheEntries
}

// TestReflectCallFullEntryCoverageZeroStringFallback exercises dynamic
// reflect.FuncOf + MakeFunc, bound method values, interface method values,
// mixed int+float args, 32-bit/small-struct returns, multi-returns, and the
// directRegOnly fast path, asserting exact results and zero layout misses.
func TestReflectCallFullEntryCoverageZeroStringFallback(t *testing.T) {
	// 1. Dynamic reflect.FuncOf + MakeFunc with mixed int/float/struct/multi-return.
	dynType := reflect.FuncOf(
		[]reflect.Type{
			reflect.TypeOf(int(0)),
			reflect.TypeOf(float64(0)),
			reflect.TypeOf(int32(0)),
			reflect.TypeOf(float32(0)),
			reflect.TypeOf(layoutSmallStruct{}),
		},
		[]reflect.Type{
			reflect.TypeOf(int64(0)),
			reflect.TypeOf(float64(0)),
			reflect.TypeOf(layoutSmallStruct{}),
		},
		false,
	)
	dynVal := reflect.MakeFunc(dynType, func(args []reflect.Value) []reflect.Value {
		a := args[0].Int()
		f1 := args[1].Float()
		b := args[2].Int()
		f2 := args[3].Float()
		st := args[4].Interface().(layoutSmallStruct)
		outSt := layoutSmallStruct{
			Tag: st.Tag + 1,
			Bit: st.Bit ^ 1,
			Val: st.Val + int32(b),
		}
		return []reflect.Value{
			reflect.ValueOf(a + b + int64(st.Val)),
			reflect.ValueOf(f1 + f2),
			reflect.ValueOf(outSt),
		}
	})
	dynOut := dynVal.Call([]reflect.Value{
		reflect.ValueOf(11),
		reflect.ValueOf(2.5),
		reflect.ValueOf(int32(7)),
		reflect.ValueOf(float32(1.25)),
		reflect.ValueOf(layoutSmallStruct{Tag: 4, Bit: 1, Val: 30}),
	})
	gotSt := dynOut[2].Interface().(layoutSmallStruct)
	if dynOut[0].Int() != 48 || dynOut[1].Float() != 3.75 || gotSt != (layoutSmallStruct{Tag: 5, Bit: 0, Val: 37}) {
		t.Fatalf("dynamic FuncOf/MakeFunc = (%d, %v, %+v)", dynOut[0].Int(), dynOut[1].Float(), gotSt)
	}

	// 1b. Dynamic reflect.FuncOf + MakeFunc with variadic, array, anonymous
	// struct, map, chan, and func parameters (previously handled by string
	// token fallback) to verify exact *rtABIFuncType packing covers all kinds.
	anonStructType := reflect.StructOf([]reflect.StructField{
		{Name: "X", Type: reflect.TypeOf(int(0))},
		{Name: "Y", Type: reflect.TypeOf(float64(0))},
	})
	dynComplexType := reflect.FuncOf(
		[]reflect.Type{
			reflect.TypeOf([2]int{}),
			anonStructType,
			reflect.TypeOf(map[string]int(nil)),
			reflect.TypeOf((chan int)(nil)),
			reflect.TypeOf((func(int) int)(nil)),
			reflect.TypeOf([]string(nil)),
		},
		[]reflect.Type{
			reflect.TypeOf(int(0)),
			reflect.TypeOf(float64(0)),
		},
		true,
	)
	dynComplexVal := reflect.MakeFunc(dynComplexType, func(args []reflect.Value) []reflect.Value {
		arr := args[0].Interface().([2]int)
		ax := int(args[1].Field(0).Int())
		ay := args[1].Field(1).Float()
		m := args[2].Interface().(map[string]int)
		ch := args[3].Interface().(chan int)
		cb := args[4].Interface().(func(int) int)
		strs := args[5].Interface().([]string)
		total := arr[0] + arr[1] + ax + m["k"] + <-ch + cb(len(strs))
		for _, s := range strs {
			total += len(s)
		}
		return []reflect.Value{
			reflect.ValueOf(total),
			reflect.ValueOf(ay * 2.0),
		}
	})
	anonVal := reflect.New(anonStructType).Elem()
	anonVal.Field(0).SetInt(5)
	anonVal.Field(1).SetFloat(3.5)
	ch := make(chan int, 1)
	ch <- 8
	dynComplexOut := dynComplexVal.Call([]reflect.Value{
		reflect.ValueOf([2]int{2, 3}),
		anonVal,
		reflect.ValueOf(map[string]int{"k": 7}),
		reflect.ValueOf(ch),
		reflect.ValueOf(func(n int) int { return n * 10 }),
		reflect.ValueOf("ab"),
		reflect.ValueOf("cde"),
	})
	if dynComplexOut[0].Int() != 50 || dynComplexOut[1].Float() != 7.0 {
		t.Fatalf("dynamic complex FuncOf = (%d, %v), want (50, 7.0)",
			dynComplexOut[0].Int(), dynComplexOut[1].Float())
	}

	// 2. Direct-register fast path (directRegOnly): pure scalar register args and returns.
	direct2 := func(a, b int, x, y float64) (int, float64) {
		return a*10 + b, x + y*2
	}
	outD2 := reflect.ValueOf(direct2).Call([]reflect.Value{
		reflect.ValueOf(4), reflect.ValueOf(7), reflect.ValueOf(1.5), reflect.ValueOf(2.25),
	})
	if outD2[0].Int() != 47 || outD2[1].Float() != 6.0 {
		t.Fatalf("directRegOnly 2-out = (%d, %v), want (47, 6.0)", outD2[0].Int(), outD2[1].Float())
	}
	direct6 := func(a0, a1, a2, a3, a4, a5 int) (int, int, int) {
		return a0 + a1, a2 + a3, a4 + a5
	}
	outD6 := reflect.ValueOf(direct6).Call([]reflect.Value{
		reflect.ValueOf(1), reflect.ValueOf(2), reflect.ValueOf(3),
		reflect.ValueOf(4), reflect.ValueOf(5), reflect.ValueOf(6),
	})
	if outD6[0].Int() != 3 || outD6[1].Int() != 7 || outD6[2].Int() != 11 {
		t.Fatalf("directRegOnly 6-in/3-out = (%d, %d, %d), want (3, 7, 11)",
			outD6[0].Int(), outD6[1].Int(), outD6[2].Int())
	}

	// 3. Mixed int + float args (Win64 slot-alignment sensitive) and 32-bit/small-struct returns.
	mixWin := func(a int, f1 float64, b int32, f2 float32, c int64, f3 float64) (int32, float32, layoutSmallStruct) {
		return int32(a) + b + int32(c), float32(f1) + f2 + float32(f3), layoutSmallStruct{
			Tag: int16(a),
			Bit: uint8(b),
			Val: int32(c * 2),
		}
	}
	outWin := reflect.ValueOf(mixWin).Call([]reflect.Value{
		reflect.ValueOf(5),
		reflect.ValueOf(1.5),
		reflect.ValueOf(int32(9)),
		reflect.ValueOf(float32(2.25)),
		reflect.ValueOf(int64(20)),
		reflect.ValueOf(0.5),
	})
	winSt := outWin[2].Interface().(layoutSmallStruct)
	if outWin[0].Int() != 34 || float32(outWin[1].Float()) != float32(4.25) || winSt != (layoutSmallStruct{Tag: 5, Bit: 9, Val: 40}) {
		t.Fatalf("mixWin = (%d, %v, %+v)", outWin[0].Int(), outWin[1].Float(), winSt)
	}

	retInt32 := func(x int32) int32 { return x*3 - 1 }
	if got := reflect.ValueOf(retInt32).Call([]reflect.Value{reflect.ValueOf(int32(14))})[0].Int(); got != 41 {
		t.Fatalf("retInt32 = %d, want 41", got)
	}
	retSmall := func(tag int16, val int32) layoutSmallStruct {
		return layoutSmallStruct{Tag: tag, Bit: 7, Val: val}
	}
	if got := reflect.ValueOf(retSmall).Call([]reflect.Value{
		reflect.ValueOf(int16(12)), reflect.ValueOf(int32(99)),
	})[0].Interface().(layoutSmallStruct); got != (layoutSmallStruct{Tag: 12, Bit: 7, Val: 99}) {
		t.Fatalf("retSmall = %+v", got)
	}

	// 4. Bound method values (v.Method(i).Call and .Interface) for pointer, value, and interface receivers.
	recv := &layoutEntryRecv{Base: 10, Scale: 2.0}
	ptrMethod := reflect.ValueOf(recv).MethodByName("MixPtr")
	outMP := ptrMethod.Call([]reflect.Value{
		reflect.ValueOf(3), reflect.ValueOf(4.5), reflect.ValueOf(int32(2)), reflect.ValueOf("ok"),
	})
	if outMP[0].Int() != 15 || outMP[1].Float() != 9.0 || outMP[2].String() != "ptr:ok:2" || recv.Base != 15 {
		t.Fatalf("ptr method Call = (%d, %v, %q, base=%d)", outMP[0].Int(), outMP[1].Float(), outMP[2].String(), recv.Base)
	}
	boundPtr := ptrMethod.Interface().(func(int, float64, int32, string) (int, float64, string))
	bi, bf, bs := boundPtr(5, 1.5, 1, "bd")
	if bi != 21 || bf != 3.0 || bs != "ptr:bd:1" || recv.Base != 21 {
		t.Fatalf("bound ptr method = (%d, %v, %q, base=%d)", bi, bf, bs, recv.Base)
	}

	valMethod := reflect.ValueOf(*recv).MethodByName("MixVal")
	outMV := valMethod.Call([]reflect.Value{
		reflect.ValueOf(4), reflect.ValueOf(1.25), reflect.ValueOf(int32(6)), reflect.ValueOf("vv"),
	})
	if outMV[0].Int() != 31 || outMV[1].Float() != 3.25 || outMV[2].String() != "val:vv:4" {
		t.Fatalf("val method Call = (%d, %v, %q)", outMV[0].Int(), outMV[1].Float(), outMV[2].String())
	}
	boundVal := valMethod.Interface().(func(int, float64, int32, string) (int, float64, string))
	vi, vf, vs := boundVal(2, 0.5, 3, "bv")
	if vi != 26 || vf != 2.5 || vs != "val:bv:2" {
		t.Fatalf("bound val method = (%d, %v, %q)", vi, vf, vs)
	}

	var iface layoutEntryIface = recv
	ifaceMethod := reflect.ValueOf(&iface).Elem().MethodByName("MixPtr")
	outMI := ifaceMethod.Call([]reflect.Value{
		reflect.ValueOf(9), reflect.ValueOf(3.0), reflect.ValueOf(int32(4)), reflect.ValueOf("if"),
	})
	if outMI[0].Int() != 34 || outMI[1].Float() != 6.0 || outMI[2].String() != "ptr:if:4" || recv.Base != 34 {
		t.Fatalf("iface method Call = (%d, %v, %q, base=%d)", outMI[0].Int(), outMI[1].Float(), outMI[2].String(), recv.Base)
	}
	boundIface := ifaceMethod.Interface().(func(int, float64, int32, string) (int, float64, string))
	ii, ifl, is := boundIface(1, 2.5, 5, "bi")
	if ii != 40 || ifl != 5.0 || is != "ptr:bi:5" || recv.Base != 40 {
		t.Fatalf("bound iface method = (%d, %v, %q, base=%d)", ii, ifl, is, recv.Base)
	}

	// 5. Native C ABI (//llgo:cdecl) reflect.Value.Call on 64-bit targets.
	if unsafe.Sizeof(uintptr(0)) == 8 {
		var cFn layoutCDeclFastFn = layoutCDeclFastImpl
		cOut := reflect.ValueOf(cFn).Call([]reflect.Value{
			reflect.ValueOf(4),
			reflect.ValueOf("llgo"),
		})
		if len(cOut) != 2 || !cOut[0].Bool() || cOut[1].Int() != 44 {
			t.Fatalf("cdecl fast Call = (%v, %v), want (true, 44)", cOut[0].Interface(), cOut[1].Interface())
		}
	}

	assertZeroLayoutMisses(t, "TestReflectCallFullEntryCoverageZeroStringFallback")
}

// TestReflectCallFastCacheOverflowSlowMethodPath saturates all 256 slots of
// rtReflectSigCache with distinct reflect.FuncOf signatures so every fresh
// method call misses the fast cache and resolves {ftyp, isMethod} from the slow
// rtReflectLayoutMap registry with zero layout registry misses.
func TestReflectCallFastCacheOverflowSlowMethodPath(t *testing.T) {
	primTypes := []reflect.Type{
		reflect.TypeOf(int(0)),
		reflect.TypeOf(int8(0)),
		reflect.TypeOf(int16(0)),
		reflect.TypeOf(int32(0)),
		reflect.TypeOf(int64(0)),
		reflect.TypeOf(uint(0)),
		reflect.TypeOf(uint32(0)),
		reflect.TypeOf(float64(0)),
	}
	noop := func([]reflect.Value) []reflect.Value { return nil }

	var entries uint64
	registered := 0
	const maxSignatures = 4096 // 8^4 distinct 4-arg signatures
	for idx := 0; idx < maxSignatures; idx++ {
		t0 := primTypes[idx&7]
		t1 := primTypes[(idx>>3)&7]
		t2 := primTypes[(idx>>6)&7]
		t3 := primTypes[(idx>>9)&7]
		ft := reflect.FuncOf([]reflect.Type{t0, t1, t2, t3}, nil, false)
		mv := reflect.MakeFunc(ft, noop)
		if idx < 8 {
			mv.Call([]reflect.Value{
				reflect.Zero(t0), reflect.Zero(t1), reflect.Zero(t2), reflect.Zero(t3),
			})
		}
		registered++
		if registered >= 256 && registered%64 == 0 {
			_, entries = assertZeroLayoutMisses(t, "saturating fast cache")
			if entries == 256 {
				break
			}
		}
	}

	slowBefore, entriesBefore := assertZeroLayoutMisses(t, "post-saturation")
	if entriesBefore != 256 {
		t.Fatalf("failed to saturate 256-entry fast cache after %d distinct FuncOf types: entries=%d",
			registered, entriesBefore)
	}

	// Now invoke brand-new pointer-receiver, value-receiver, bound-method, and
	// interface-method signatures. With all 256 fast-cache slots occupied, each
	// call MUST miss the fast cache and resolve {ftyp, isMethod} via slow lookup.
	ptrRecv := &layoutOverflowPtrRecv{Accum: 100, Label: "ovf"}
	inTag := layoutOverflowTag{Code: 12, Flag: 3}
	mixArgs := []reflect.Value{
		reflect.ValueOf(7),
		reflect.ValueOf(1.5),
		reflect.ValueOf(int32(5)),
		reflect.ValueOf(float32(2.25)),
		reflect.ValueOf(inTag),
		reflect.ValueOf("msg"),
	}

	// 1. Pointer-receiver MethodByName.Call on slow path.
	outPtr := reflect.ValueOf(ptrRecv).MethodByName("MixPtrOverflow").Call(mixArgs)
	if outPtr[0].Int() != 124 || outPtr[1].Float() != 3.75 ||
		outPtr[2].String() != "ovf/msg/17/2" || ptrRecv.Accum != 124 {
		t.Fatalf("slow ptr method Call = (%d, %v, %q, accum=%d)",
			outPtr[0].Int(), outPtr[1].Float(), outPtr[2].String(), ptrRecv.Accum)
	}

	// 2. Pointer-receiver bound method value (reflect.callMethod -> reflectcall) on slow path.
	boundPtrFn := reflect.ValueOf(ptrRecv).MethodByName("MixPtrOverflow").Interface().(func(int, float64, int32, float32, layoutOverflowTag, string) (int64, float64, string))
	bpa, bpf, bps := boundPtrFn(3, 0.5, 4, 1.5, layoutOverflowTag{Code: 10, Flag: 4}, "bdp")
	if bpa != 141 || bpf != 2.0 || bps != "ovf/bdp/14/5" || ptrRecv.Accum != 141 {
		t.Fatalf("slow bound ptr method = (%d, %v, %q, accum=%d)", bpa, bpf, bps, ptrRecv.Accum)
	}

	// 3. Pointer-receiver directRegOnly-shaped method on slow path.
	outDir := reflect.ValueOf(ptrRecv).MethodByName("DirectPtrOverflow").Call([]reflect.Value{
		reflect.ValueOf(9), reflect.ValueOf(10), reflect.ValueOf(4.0),
	})
	if outDir[0].Int() != 160 || outDir[1].Float() != 10.0 || ptrRecv.Accum != 160 {
		t.Fatalf("slow directRegOnly ptr method = (%d, %v, accum=%d)", outDir[0].Int(), outDir[1].Float(), ptrRecv.Accum)
	}

	// 4. Value-receiver MethodByName.Call on slow path.
	valRecv := layoutOverflowValRecv{Seed: 50, Delta: 0.25}
	outVal := reflect.ValueOf(valRecv).MethodByName("MixValOverflow").Call(mixArgs)
	if outVal[0].Int() != 74 || outVal[1].Float() != 4.0 ||
		outVal[2].String() != "v:msg:74:24:5" || valRecv.Seed != 50 {
		t.Fatalf("slow val method Call = (%d, %v, %q, seed=%d)",
			outVal[0].Int(), outVal[1].Float(), outVal[2].String(), valRecv.Seed)
	}

	// 5. Value-receiver bound method value on slow path.
	boundValFn := reflect.ValueOf(valRecv).MethodByName("MixValOverflow").Interface().(func(int, float64, int32, float32, layoutOverflowTag, string) (int64, float64, string))
	bva, bvf, bvs := boundValFn(1, 2.0, 2, 0.75, layoutOverflowTag{Code: 6, Flag: 1}, "bdv")
	if bva != 59 || bvf != 3.0 || bvs != "v:bdv:59:12:3" {
		t.Fatalf("slow bound val method = (%d, %v, %q)", bva, bvf, bvs)
	}

	// 6. Interface method Call on slow path.
	var ovfIface layoutOverflowIface = ptrRecv
	outIface := reflect.ValueOf(&ovfIface).Elem().MethodByName("MixIfaceOverflow").Call([]reflect.Value{
		reflect.ValueOf(5), reflect.ValueOf(3.0), reflect.ValueOf(layoutOverflowTag{Code: 8, Flag: 9}),
	})
	gotIfaceTag := outIface[2].Interface().(layoutOverflowTag)
	if outIface[0].Int() != 183 || outIface[1].Float() != 4.25 ||
		gotIfaceTag != (layoutOverflowTag{Code: 15, Flag: 9}) || ptrRecv.Accum != 175 {
		t.Fatalf("slow iface method Call = (%d, %v, %+v, accum=%d)",
			outIface[0].Int(), outIface[1].Float(), gotIfaceTag, ptrRecv.Accum)
	}

	wantSlowMin := uint64(6)
	// 7. Native C ABI (//llgo:cdecl) reflect.Value.Call on saturated slow path (64-bit).
	if unsafe.Sizeof(uintptr(0)) == 8 {
		var cOvf layoutCDeclOverflowFn = layoutCDeclOverflowImpl
		outCOvf := reflect.ValueOf(cOvf).Call([]reflect.Value{
			reflect.ValueOf(10),
			reflect.ValueOf(2.25),
			reflect.ValueOf("cabi"),
		})
		if len(outCOvf) != 2 || !outCOvf[0].Bool() || outCOvf[1].Int() != 23 {
			t.Fatalf("slow cdecl Call = (%v, %v), want (true, 23)", outCOvf[0].Interface(), outCOvf[1].Interface())
		}
		wantSlowMin++
	}

	slowAfter, entriesAfter := assertZeroLayoutMisses(t, "post-overflow methods")
	if slowAfter < slowBefore+wantSlowMin {
		t.Fatalf("expected >= %d slow layout registry hits on saturated cache, got %d -> %d (entries=%d)",
			wantSlowMin, slowBefore, slowAfter, entriesAfter)
	}
	t.Logf("saturated 256-entry fast cache after %d FuncOf types; slow layout hits %d -> %d; layoutMisses = 0",
		registered, slowBefore, slowAfter)
}

type layoutSpillPayload struct {
	A, B, C int64
}

// TestReflectCallConcurrentFuncLayoutContention concurrently invokes first-time
// reflect.Value.Call on fresh function types with spilled structs + later
// register args under GOMAXPROCS(4) so concurrent layoutCache.LoadOrStore
// contention/suspension in reflect.funcLayout is exercised end-to-end across
// both dual-body and single-body coroutine lowering.
func TestReflectCallConcurrentFuncLayoutContention(t *testing.T) {
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	const (
		numWorkers    = 8
		numSharedSigs = 16
		numUniquePerW = 12
	)
	// Build fresh shared + per-worker distinct function types carrying spilled
	// aggregates ([3]int64 / multi-field structs) followed by scalar & float
	// register args (where an unregistered layout would either panic or corrupt
	// ABI register assignment).
	makeSpillFunc := func(tag int) (reflect.Value, reflect.Value) {
		st := reflect.StructOf([]reflect.StructField{
			{Name: fmt.Sprintf("F%d", tag), Type: reflect.TypeOf([3]int64{})},
			{Name: "Extra", Type: reflect.TypeOf(int64(0))},
		})
		ft := reflect.FuncOf(
			[]reflect.Type{
				reflect.TypeOf(layoutSpillPayload{}),
				st,
				reflect.TypeOf(int(0)),
				reflect.TypeOf(float64(0)),
				reflect.TypeOf(int32(0)),
			},
			[]reflect.Type{
				reflect.TypeOf(int64(0)),
				reflect.TypeOf(float64(0)),
			},
			false,
		)
		fn := reflect.MakeFunc(ft, func(args []reflect.Value) []reflect.Value {
			p := args[0].Interface().(layoutSpillPayload)
			arr := args[1].Field(0).Interface().([3]int64)
			ex := args[1].Field(1).Int()
			regI := args[2].Int()
			regF := args[3].Float()
			regI32 := args[4].Int()
			sum := p.A + p.B + p.C + arr[0] + arr[1] + arr[2] + ex + regI*10 + regI32*100
			return []reflect.Value{
				reflect.ValueOf(sum),
				reflect.ValueOf(regF * 3.0),
			}
		})
		sv := reflect.New(st).Elem()
		sv.Field(0).Set(reflect.ValueOf([3]int64{1, 2, 3}))
		sv.Field(1).SetInt(int64(tag))
		return fn, sv
	}

	sharedFns := make([]reflect.Value, numSharedSigs)
	sharedSVs := make([]reflect.Value, numSharedSigs)
	for i := range numSharedSigs {
		sharedFns[i], sharedSVs[i] = makeSpillFunc(i + 1)
	}
	uniqueFns := make([][]reflect.Value, numWorkers)
	uniqueSVs := make([][]reflect.Value, numWorkers)
	for w := range numWorkers {
		uniqueFns[w] = make([]reflect.Value, numUniquePerW)
		uniqueSVs[w] = make([]reflect.Value, numUniquePerW)
		for j := range numUniquePerW {
			tag := 1000 + w*100 + j
			uniqueFns[w][j], uniqueSVs[w][j] = makeSpillFunc(tag)
		}
	}

	start := make(chan struct{})
	errCh := make(chan error, numWorkers)
	var wg sync.WaitGroup
	for w := range numWorkers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			payload := layoutSpillPayload{A: 10, B: 20, C: 30}
			for i := range numSharedSigs {
				tag := int64(i + 1)
				out := sharedFns[i].Call([]reflect.Value{
					reflect.ValueOf(payload),
					sharedSVs[i],
					reflect.ValueOf(id + 2),
					reflect.ValueOf(1.5 + float64(id)),
					reflect.ValueOf(int32(3)),
				})
				wantI := 60 + 6 + tag + int64(id+2)*10 + 300
				wantF := (1.5 + float64(id)) * 3.0
				if out[0].Int() != wantI || out[1].Float() != wantF {
					errCh <- fmt.Errorf("worker %d shared %d = (%d, %v), want (%d, %v)",
						id, i, out[0].Int(), out[1].Float(), wantI, wantF)
					return
				}
			}
			for j := range numUniquePerW {
				tag := int64(1000 + id*100 + j)
				out := uniqueFns[id][j].Call([]reflect.Value{
					reflect.ValueOf(payload),
					uniqueSVs[id][j],
					reflect.ValueOf(j + 1),
					reflect.ValueOf(2.25 + float64(j)),
					reflect.ValueOf(int32(5)),
				})
				wantI := 60 + 6 + tag + int64(j+1)*10 + 500
				wantF := (2.25 + float64(j)) * 3.0
				if out[0].Int() != wantI || out[1].Float() != wantF {
					errCh <- fmt.Errorf("worker %d unique %d = (%d, %v), want (%d, %v)",
						id, j, out[0].Int(), out[1].Float(), wantI, wantF)
					return
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	assertZeroLayoutMisses(t, "TestReflectCallConcurrentFuncLayoutContention")
}

var (
	benchReflectSinkInt   int64
	benchReflectSinkFloat float64
)

func BenchmarkReflectCallDirectRegOnly(b *testing.B) {
	fn := reflect.ValueOf(func(a, c int, x, y float64) (int, float64) {
		return a + c, x + y
	})
	args := []reflect.Value{
		reflect.ValueOf(17),
		reflect.ValueOf(25),
		reflect.ValueOf(1.5),
		reflect.ValueOf(2.5),
	}
	// Warm up reflect.funcLayout and rtReflectSigCache.
	_ = fn.Call(args)
	b.ResetTimer()
	var si int64
	var sf float64
	for i := 0; i < b.N; i++ {
		out := fn.Call(args)
		si += out[0].Int()
		sf += out[1].Float()
	}
	benchReflectSinkInt = si
	benchReflectSinkFloat = sf
}

func BenchmarkReflectCallWideArgs(b *testing.B) {
	fn := reflect.ValueOf(func(a0, a1, a2, a3, a4, a5, a6, a7, a8 int, f float64) (int, float64) {
		return a0 + a1 + a2 + a3 + a4 + a5 + a6 + a7 + a8, f + 1.0
	})
	args := []reflect.Value{
		reflect.ValueOf(1), reflect.ValueOf(2), reflect.ValueOf(3),
		reflect.ValueOf(4), reflect.ValueOf(5), reflect.ValueOf(6),
		reflect.ValueOf(7), reflect.ValueOf(8), reflect.ValueOf(9),
		reflect.ValueOf(3.5),
	}
	_ = fn.Call(args)
	b.ResetTimer()
	var si int64
	var sf float64
	for i := 0; i < b.N; i++ {
		out := fn.Call(args)
		si += out[0].Int()
		sf += out[1].Float()
	}
	benchReflectSinkInt = si
	benchReflectSinkFloat = sf
}

func BenchmarkReflectCallMethod(b *testing.B) {
	recv := &layoutEntryRecv{Base: 10, Scale: 2.0}
	m := reflect.ValueOf(recv).MethodByName("BenchMethod")
	args := []reflect.Value{
		reflect.ValueOf(7),
		reflect.ValueOf(3.5),
		reflect.ValueOf(layoutSmallStruct{Tag: 4, Bit: 1, Val: 30}),
	}
	_ = m.Call(args)
	b.ResetTimer()
	var si int64
	var sf float64
	for i := 0; i < b.N; i++ {
		out := m.Call(args)
		si += out[0].Int()
		sf += out[1].Float()
	}
	benchReflectSinkInt = si
	benchReflectSinkFloat = sf
}
