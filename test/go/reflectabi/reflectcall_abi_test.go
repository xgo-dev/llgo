package reflectabi

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
)

type rcPoint struct {
	X float64
	Y float64
}

type rcPair struct {
	Name string
	Val  int
}

type rcAdder struct {
	Base int
}

func (a *rcAdder) AddPtr(x int) int { return a.Base + x }
func (a rcAdder) AddVal(x int) int  { return a.Base + x }
func (a *rcAdder) Label() string    { return fmt.Sprintf("base=%d", a.Base) }

type rcLabeler interface {
	Label() string
}

type rcBig10 [10]int

func rcMakeBig10(seed int) rcBig10 {
	var b rcBig10
	for i := range b {
		b[i] = seed + i
	}
	return b
}

func rcSumBig10(b rcBig10, extra int) int {
	s := extra
	for _, v := range b {
		s += v
	}
	return s
}

func TestReflectCallABISpillsReturnsAndRuntime(t *testing.T) {
	// 1. 0-arg void
	called0 := false
	reflect.ValueOf(func() { called0 = true }).Call(nil)
	if !called0 {
		t.Fatal("zero-arg reflect call did not execute")
	}

	// 2. 10 integer args (spilling beyond hardware arg registers)
	sum10 := func(a0, a1, a2, a3, a4, a5, a6, a7, a8, a9 int) int {
		return a0 + a1 + a2 + a3 + a4 + a5 + a6 + a7 + a8 + a9
	}
	args10 := make([]reflect.Value, 10)
	for i := range 10 {
		args10[i] = reflect.ValueOf(i + 1)
	}
	if got := reflect.ValueOf(sum10).Call(args10)[0].Int(); got != 55 {
		t.Fatalf("sum10 = %d, want 55", got)
	}

	// 3. Out-of-order Go-ABI register/stack spill: string + slice + named struct + any + *int
	fnMix := func(s string, bs []byte, p rcPair, a any, ip *int) (string, int) {
		*ip += p.Val
		return fmt.Sprintf("%s:%s:%s:%v", s, string(bs), p.Name, a), *ip
	}
	n := 10
	outMix := reflect.ValueOf(fnMix).Call([]reflect.Value{
		reflect.ValueOf("hi"),
		reflect.ValueOf([]byte("go")),
		reflect.ValueOf(rcPair{Name: "p", Val: 5}),
		reflect.ValueOf(99),
		reflect.ValueOf(&n),
	})
	if outMix[0].String() != "hi:go:p:99" || outMix[1].Int() != 15 || n != 15 {
		t.Fatalf("mix = (%q, %d, n=%d), want (hi:go:p:99, 15, 15)", outMix[0].String(), outMix[1].Int(), n)
	}

	// 4. Closure capturing mutable state
	bias := 100
	clo := func(x int) int {
		bias += x
		return bias
	}
	if got := reflect.ValueOf(clo).Call([]reflect.Value{reflect.ValueOf(23)})[0].Int(); got != 123 || bias != 123 {
		t.Fatalf("clo = (%d, bias=%d), want (123, 123)", got, bias)
	}

	// 5. Method values: pointer receiver, value receiver, interface method
	ad := &rcAdder{Base: 40}
	outMP := reflect.ValueOf(ad).MethodByName("AddPtr").Call([]reflect.Value{reflect.ValueOf(2)})
	outMV := reflect.ValueOf(*ad).MethodByName("AddVal").Call([]reflect.Value{reflect.ValueOf(7)})
	var lbl rcLabeler = ad
	outMI := reflect.ValueOf(&lbl).Elem().MethodByName("Label").Call(nil)
	if outMP[0].Int() != 42 || outMV[0].Int() != 47 || outMI[0].String() != "base=40" {
		t.Fatalf("methods = (%d, %d, %q), want (42, 47, base=40)", outMP[0].Int(), outMV[0].Int(), outMI[0].String())
	}

	// 6. Variadic Call and CallSlice
	joinSum := func(prefix string, nums ...int) string {
		tot := 0
		for _, v := range nums {
			tot += v
		}
		return fmt.Sprintf("%s=%d", prefix, tot)
	}
	outVar := reflect.ValueOf(joinSum).Call([]reflect.Value{
		reflect.ValueOf("v"), reflect.ValueOf(3), reflect.ValueOf(4), reflect.ValueOf(5),
	})
	outVarSl := reflect.ValueOf(joinSum).CallSlice([]reflect.Value{
		reflect.ValueOf("vs"), reflect.ValueOf([]int{10, 20}),
	})
	if outVar[0].String() != "v=12" || outVarSl[0].String() != "vs=30" {
		t.Fatalf("variadic = (%q, %q), want (v=12, vs=30)", outVar[0].String(), outVarSl[0].String())
	}

	// 7. Wide 5-int, ([]byte, string), and anonymous 5-field struct returns
	fn5i := func(x int) (int, int, int, int, int) { return x, x + 1, x + 2, x + 3, x + 4 }
	out5i := reflect.ValueOf(fn5i).Call([]reflect.Value{reflect.ValueOf(10)})
	for i := range 5 {
		if got := out5i[i].Int(); got != int64(10+i) {
			t.Fatalf("ret5i[%d] = %d, want %d", i, got, 10+i)
		}
	}
	fnBS := func(s string) ([]byte, string) { return []byte(s + "!"), s + "?" }
	outBS := reflect.ValueOf(fnBS).Call([]reflect.Value{reflect.ValueOf("ok")})
	if string(outBS[0].Bytes()) != "ok!" || outBS[1].String() != "ok?" {
		t.Fatalf("retBS = (%q, %q), want (ok!, ok?)", string(outBS[0].Bytes()), outBS[1].String())
	}
	fnAnon := func(v int) struct{ A, B, C, D, E int } {
		return struct{ A, B, C, D, E int }{v, v + 1, v + 2, v + 3, v + 4}
	}
	outAnon := reflect.ValueOf(fnAnon).Call([]reflect.Value{reflect.ValueOf(20)})
	if outAnon[0].Field(0).Int() != 20 || outAnon[0].Field(4).Int() != 24 {
		t.Fatalf("anon5 = (%d, %d), want (20, 24)", outAnon[0].Field(0).Int(), outAnon[0].Field(4).Int())
	}

	// 8. Floats, complex, and float-struct
	fnF := func(a float32, b float64) (float64, int) { return float64(a) + b, 7 }
	outF := reflect.ValueOf(fnF).Call([]reflect.Value{reflect.ValueOf(float32(1.5)), reflect.ValueOf(2.25)})
	fnPt := func(p rcPoint, dx float64) rcPoint { return rcPoint{X: p.X + dx, Y: p.Y * 2} }
	gotPt := reflect.ValueOf(fnPt).Call([]reflect.Value{reflect.ValueOf(rcPoint{1, 3}), reflect.ValueOf(4.0)})[0].Interface().(rcPoint)
	fnC := func(c complex128) complex128 { return complex(real(c)+1, imag(c)+2) }
	gotC := reflect.ValueOf(fnC).Call([]reflect.Value{reflect.ValueOf(complex(3, 4))})[0].Complex()
	if outF[0].Float() != 3.75 || outF[1].Int() != 7 || gotPt.X != 5.0 || gotPt.Y != 6.0 || gotC != complex(4, 6) {
		t.Fatalf("floats mismatch: %v %v %+v %v", outF[0].Float(), outF[1].Int(), gotPt, gotC)
	}

	// 9. >64B sret return and byval parameter
	gotBig := reflect.ValueOf(rcMakeBig10).Call([]reflect.Value{reflect.ValueOf(10)})[0].Interface().(rcBig10)
	gotSumBig := reflect.ValueOf(rcSumBig10).Call([]reflect.Value{reflect.ValueOf(gotBig), reflect.ValueOf(5)})[0].Int()
	if gotBig[0] != 10 || gotBig[9] != 19 || gotSumBig != 150 {
		t.Fatalf("big10 = (%d, %d, %d), want (10, 19, 150)", gotBig[0], gotBig[9], gotSumBig)
	}

	// 10. Panic unwind + outer closure context preservation + coroutine suspension
	outerTag := "kept"
	var gotPanic any
	func() {
		defer func() { gotPanic = recover() }()
		reflect.ValueOf(func() { panic("reflect-boom") }).Call(nil)
	}()
	if gotPanic != "reflect-boom" || outerTag != "kept" {
		t.Fatalf("panic = (%v, %q), want (reflect-boom, kept)", gotPanic, outerTag)
	}
	fnChan := func(v int) int {
		ch := make(chan int)
		go func() { ch <- v * 3 }()
		return <-ch
	}
	if got := reflect.ValueOf(fnChan).Call([]reflect.Value{reflect.ValueOf(14)})[0].Int(); got != 42 {
		t.Fatalf("coro = %d, want 42", got)
	}

	// 11. Real compress/gzip round-trip + >8 float args
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write([]byte("hello gzip reflect"))
	_ = gw.Close()
	fuzzGzip := func(data []byte) string {
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return "gzip-err"
		}
		plain, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			return "read-err"
		}
		return strings.ToUpper(string(plain))
	}
	if got := reflect.ValueOf(fuzzGzip).Call([]reflect.Value{reflect.ValueOf(gzBuf.Bytes())})[0].String(); got != "HELLO GZIP REFLECT" {
		t.Fatalf("gzip = %q", got)
	}
	sum10f := func(f0, f1, f2, f3, f4, f5, f6, f7, f8, f9 float64) float64 {
		return f0 + f1 + f2 + f3 + f4 + f5 + f6 + f7 + f8 + f9
	}
	fArgs := make([]reflect.Value, 10)
	for i := range 10 {
		fArgs[i] = reflect.ValueOf(float64(i+1) * 0.5)
	}
	if got := reflect.ValueOf(sum10f).Call(fArgs)[0].Float(); got != 27.5 {
		t.Fatalf("sum10f = %v, want 27.5", got)
	}

	// 12. [2]int before int, byval + sret mixed (Big10, int), simultaneous >6 int + >8 float spill, and 3-float return
	arrBeforeInt := func(a [2]int, x int) int { return a[0]*100 + a[1]*10 + x }
	if got := reflect.ValueOf(arrBeforeInt).Call([]reflect.Value{reflect.ValueOf([2]int{3, 4}), reflect.ValueOf(5)})[0].Int(); got != 345 {
		t.Fatalf("arrBeforeInt = %d, want 345", got)
	}
	byvalSRet := func(b rcBig10, extra int) (rcBig10, int) {
		b[0] += extra
		b[9] += extra * 2
		return b, b[0] + b[9]
	}
	outBSR := reflect.ValueOf(byvalSRet).Call([]reflect.Value{reflect.ValueOf(gotBig), reflect.ValueOf(7)})
	gotBSR := outBSR[0].Interface().(rcBig10)
	if gotBSR[0] != 17 || gotBSR[9] != 33 || outBSR[1].Int() != 50 {
		t.Fatalf("byvalSRet = (%d, %d, %d), want (17, 33, 50)", gotBSR[0], gotBSR[9], outBSR[1].Int())
	}
	bothSpill := func(i0, i1, i2, i3, i4, i5, i6 int, f0, f1, f2, f3, f4, f5, f6, f7, f8, f9 float64) float64 {
		return float64(i0+i1+i2+i3+i4+i5+i6) + f0 + f1 + f2 + f3 + f4 + f5 + f6 + f7 + f8 + f9
	}
	bothArgs := make([]reflect.Value, 0, 17)
	for i := range 7 {
		bothArgs = append(bothArgs, reflect.ValueOf(i+1))
	}
	for i := range 10 {
		bothArgs = append(bothArgs, reflect.ValueOf(float64(i+1)*0.5))
	}
	if got := reflect.ValueOf(bothSpill).Call(bothArgs)[0].Float(); got != 55.5 {
		t.Fatalf("bothSpill = %v, want 55.5", got)
	}
	ret3f := func(x float64) (float64, float64, float64) { return x, x + 1, x + 2 }
	out3f := reflect.ValueOf(ret3f).Call([]reflect.Value{reflect.ValueOf(1.5)})
	if out3f[0].Float() != 1.5 || out3f[1].Float() != 2.5 || out3f[2].Float() != 3.5 {
		t.Fatalf("ret3f = (%v, %v, %v), want (1.5, 2.5, 3.5)", out3f[0].Float(), out3f[1].Float(), out3f[2].Float())
	}
}
