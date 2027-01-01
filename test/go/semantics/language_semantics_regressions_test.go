package semantics

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"testing"
	"unsafe"
)

//go:noinline
func nonFMA64Add(a, b, c float64) float64 { return float64(a*b) + c }

//go:noinline
func nonFMA64Sub(a, b, c float64) float64 { return float64(a*b) - c }

//go:noinline
func nonFMA64RSub(a, b, c float64) float64 { return c - float64(a*b) }

//go:noinline
func nonFMA32Add(a, b, c float32) float32 { return float32(a*b) + c }

//go:noinline
func nonFMA32Sub(a, b, c float32) float32 { return float32(a*b) - c }

//go:noinline
func nonFMA32RSub(a, b, c float32) float32 { return c - float32(a*b) }

func TestExplicitFloatConversionPreventsFMA(t *testing.T) {
	a64, b64 := 1.0+math.Ldexp(1, -27), 1.0-math.Ldexp(1, -27)
	if math.Float64bits(nonFMA64Add(a64, b64, -1.0)) != 0 ||
		math.Float64bits(nonFMA64Sub(a64, b64, 1.0)) != 0 ||
		math.Float64bits(nonFMA64RSub(a64, b64, 1.0)) != 0 ||
		math.Float64bits(math.FMA(a64, b64, -1.0)) == 0 {
		t.Fatal("float64 explicit conversion did not suppress FMA contraction")
	}
	a32, b32 := float32(1.0)+float32(math.Ldexp(1, -13)), float32(1.0)-float32(math.Ldexp(1, -13))
	if math.Float32bits(nonFMA32Add(a32, b32, -1.0)) != 0 ||
		math.Float32bits(nonFMA32Sub(a32, b32, 1.0)) != 0 ||
		math.Float32bits(nonFMA32RSub(a32, b32, 1.0)) != 0 {
		t.Fatal("float32 explicit conversion did not suppress FMA contraction")
	}
}

func TestSwissMapIndirectElemAndMultiAssignOrder(t *testing.T) {
	type hugeEntry struct {
		name string
		pad  [24]uint64
		tag  int
	}
	ms := make(map[string]hugeEntry)
	for i := range 32 {
		k := fmt.Sprintf("key-%02d", i)
		e := hugeEntry{name: k, tag: i * 10}
		e.pad[0], e.pad[23] = uint64(i), uint64(i+100)
		ms[k] = e
	}
	for i := range 32 {
		k := fmt.Sprintf("key-%02d", i)
		if got, ok := ms[k]; !ok || got.name != k || got.tag != i*10 || got.pad[0] != uint64(i) || got.pad[23] != uint64(i+100) {
			t.Fatalf("indirect string map mismatch at %s: %+v", k, got)
		}
	}
	delete(ms, "key-05")
	if _, ok := ms["key-05"]; ok || len(ms) != 31 {
		t.Fatalf("indirect string map delete failed: len=%d", len(ms))
	}

	mi := make(map[int]hugeEntry)
	for i := range 20 {
		mi[i] = hugeEntry{name: "int", tag: i + 1}
	}
	delete(mi, 7)
	if _, ok := mi[7]; ok || len(mi) != 19 || mi[19].tag != 20 {
		t.Fatalf("indirect int map failed: len=%d", len(mi))
	}

	// Embedded pointer LHS indirection happens before store, nil check deferred to write.
	type inner struct{ Y int }
	type outer struct{ *inner }
	old := &inner{Y: 1}
	o := outer{inner: old}
	o.inner, o.Y = &inner{}, 2
	if old.Y != 2 || o.inner.Y != 0 {
		t.Fatalf("embedded ptr LHS assign: old.Y=%d o.inner.Y=%d, want (2, 0)", old.Y, o.inner.Y)
	}
	var oNil outer
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		oNil.inner, oNil.Y = &inner{}, 2
	}()
	if !panicked || oNil.inner == nil || oNil.inner.Y != 0 {
		t.Fatalf("nil embedded ptr LHS assign: panicked=%v inner=%v", panicked, oNil.inner)
	}
}

func TestRuntimeMetricsForcedGCAndGoroutinesCreated(t *testing.T) {
	var ms0, ms1 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	gcSamples := []metrics.Sample{
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/gc/cycles/forced:gc-cycles"},
		{Name: "/gc/cycles/automatic:gc-cycles"},
	}
	metrics.Read(gcSamples)
	forced0 := gcSamples[1].Value.Uint64()
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&ms1)
	metrics.Read(gcSamples)
	if ms1.NumForcedGC-ms0.NumForcedGC < 2 || gcSamples[1].Value.Uint64()-forced0 < 2 {
		t.Fatalf("forced GC metrics did not advance: memstats=%d metric=%d",
			ms1.NumForcedGC-ms0.NumForcedGC, gcSamples[1].Value.Uint64()-forced0)
	}

	gSample := []metrics.Sample{{Name: "/sched/goroutines-created:goroutines"}}
	metrics.Read(gSample)
	g0 := gSample[0].Value.Uint64()
	var wg sync.WaitGroup
	wg.Add(8)
	for range 4 {
		go func() {
			defer wg.Done()
			go func() { defer wg.Done() }()
		}()
	}
	wg.Wait()
	metrics.Read(gSample)
	if delta := gSample[0].Value.Uint64() - g0; delta < 8 {
		t.Fatalf("/sched/goroutines-created delta = %d, want >= 8", delta)
	}
}

//go:noinline
func rethrowPanicLeaf(ch chan struct{}) {
	<-ch
	panic("rethrow-origin")
}

//go:noinline
func rethrowPanicMid(ch chan struct{}) { rethrowPanicLeaf(ch) }

var deepCallersSink int

//go:noinline
func deepCallersRecurse(depth int) int {
	if depth > 0 {
		n := deepCallersRecurse(depth - 1)
		deepCallersSink ^= depth
		return n
	}
	pcs := make([]uintptr, 128)
	return runtime.Callers(1, pcs)
}

func TestRethrowPanicTraceAndStackBounds(t *testing.T) {
	// 1. Rethrow panic across resumed coroutine frames preserves origin frame.
	ch := make(chan struct{})
	done := make(chan string, 1)
	go func() {
		defer func() {
			if r := recover(); r != "rethrow-origin" {
				done <- fmt.Sprintf("bad:%v", r)
				return
			}
			done <- string(debug.Stack())
		}()
		rethrowPanicMid(ch)
	}()
	close(ch)
	if stk := <-done; !strings.Contains(stk, "rethrowPanicLeaf") {
		t.Fatalf("rethrow panic stack lost origin frame:\n%s", stk)
	}

	// 2. runtime.Stack bounds writes strictly to len(buf) even when cap(buf) >> len(buf).
	raw := make([]byte, 4096)
	for i := range raw {
		raw[i] = 0xAA
	}
	if n := runtime.Stack(raw[:4], false); n <= 0 || n > 4 {
		t.Fatalf("Stack(raw[:4]) = %d, want 1..4", n)
	}
	for i := 4; i < len(raw); i++ {
		if raw[i] != 0xAA {
			t.Fatalf("Stack overwrote past len(buf) at %d", i)
		}
	}
	if n := deepCallersRecurse(75); n <= 64 {
		t.Fatalf("deep Callers truncated: got %d frames, want > 64", n)
	}
}

type trailingZeroStruct struct {
	A uint64
	Z struct{}
}

//go:noinline
func checkTrailingZeroABI(a0 trailingZeroStruct, a1 uint64, a2 trailingZeroStruct, a3 uint64) uint64 {
	return a0.A*1000 + a1*100 + a2.A*10 + a3
}

//go:noinline
func allocReflectSlice(tag int) reflect.Value {
	s := make([]int, 2)
	s[0], s[1] = tag, tag+1
	return reflect.ValueOf(s)
}

func TestTypeAssertionErrorScopesTrailingZeroAndReflectPointerRoot(t *testing.T) {
	makeA := func() any {
		type scopedT struct{}
		return scopedT{}
	}
	var scopeMsg string
	func() {
		defer func() {
			if r := recover(); r != nil {
				if e, ok := r.(error); ok {
					scopeMsg = e.Error()
				}
			}
		}()
		type scopedT struct{}
		_ = makeA().(scopedT)
	}()
	if !strings.Contains(scopeMsg, "interface conversion:") || !strings.Contains(scopeMsg, "scopedT") {
		t.Fatalf("unexpected scoped TypeAssertionError: %q", scopeMsg)
	}

	if got := checkTrailingZeroABI(trailingZeroStruct{A: 3}, 4, trailingZeroStruct{A: 5}, 6); got != 3456 {
		t.Fatalf("checkTrailingZeroABI = %d, want 3456", got)
	}

	p := unsafe.Pointer(allocReflectSlice(17).Pointer())
	runtime.GC()
	if got0, got1 := *(*int)(p), *(*int)(unsafe.Add(p, unsafe.Sizeof(int(0)))); got0 != 17 || got1 != 18 {
		t.Fatalf("reflect.Value.Pointer() GC root lost: (%d, %d)", got0, got1)
	}
}

func TestDynamicGODEBUGLiveEnvUpdates(t *testing.T) {
	origVal, hadOrig := os.LookupEnv("GODEBUG")
	t.Cleanup(func() {
		if hadOrig {
			_ = os.Setenv("GODEBUG", origVal)
		} else {
			_ = os.Unsetenv("GODEBUG")
		}
	})

	makeQuery := func(n int) string {
		var b strings.Builder
		for i := range n {
			if i > 0 {
				b.WriteByte('&')
			}
			fmt.Fprintf(&b, "p%d", i)
		}
		return b.String()
	}
	exceeds := func(n int) bool {
		_, err := url.ParseQuery(makeQuery(n))
		return err != nil
	}

	if err := os.Setenv("GODEBUG", "urlmaxqueryparams=5"); err != nil {
		t.Fatal(err)
	}
	if exceeds(4) || !exceeds(5) {
		t.Fatalf("GODEBUG=urlmaxqueryparams=5 failed: exceeds(4)=%v exceeds(5)=%v", exceeds(4), exceeds(5))
	}
	if err := os.Setenv("GODEBUG", "urlmaxqueryparams=9"); err != nil {
		t.Fatal(err)
	}
	if exceeds(8) || !exceeds(10) {
		t.Fatalf("GODEBUG=urlmaxqueryparams=9 failed: exceeds(8)=%v exceeds(10)=%v", exceeds(8), exceeds(10))
	}
	if err := os.Setenv("GODEBUG", "urlmaxqueryparams=0"); err != nil {
		t.Fatal(err)
	}
	if exceeds(10001) {
		t.Fatal("GODEBUG=urlmaxqueryparams=0 did not disable urlmaxqueryparams limit")
	}
	if err := os.Unsetenv("GODEBUG"); err != nil {
		t.Fatal(err)
	}
	if exceeds(10000) || !exceeds(10001) {
		t.Fatalf("Unsetenv(GODEBUG) did not restore default 10000 limit: exceeds(10000)=%v exceeds(10001)=%v", exceeds(10000), exceeds(10001))
	}

	// Verify os.Clearenv restores the default GODEBUG limit, then restore original env.
	savedEnv := os.Environ()
	t.Cleanup(func() {
		os.Clearenv()
		for _, kv := range savedEnv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				_ = os.Setenv(k, v)
			}
		}
	})
	if err := os.Setenv("GODEBUG", "urlmaxqueryparams=3"); err != nil {
		t.Fatal(err)
	}
	if !exceeds(3) {
		t.Fatal("GODEBUG=urlmaxqueryparams=3 did not reject 3 params")
	}
	os.Clearenv()
	if exceeds(10) || !exceeds(10001) {
		t.Fatalf("Clearenv did not restore default urlmaxqueryparams limit: exceeds(10)=%v exceeds(10001)=%v", exceeds(10), exceeds(10001))
	}
	for _, kv := range savedEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			_ = os.Setenv(k, v)
		}
	}
}

type staticErrString string

func (e staticErrString) Error() string { return string(e) }

type staticBoxPayload struct {
	Msg  string
	Nums []int
	Ptr  *int
}

type staticStructOfInner struct {
	B byte
	F float64
	P *byte
}

var (
	staticBoxAnchor = 1234
	staticErrClosed = error(staticErrString("send on closed channel"))
	staticErrEmpty  = error(staticErrString(""))
	staticAnyTable  = []any{
		"hello static",
		"",
		[]int(nil),
		[]int{},
		[]int{7, 8},
		staticBoxPayload{
			Msg:  "payload",
			Nums: []int{9, 10},
			Ptr:  &staticBoxAnchor,
		},
	}
)

func TestStaticBoxedInterfaceStringsSlicesAndStructOf(t *testing.T) {
	if got := staticErrClosed.Error(); got != "send on closed channel" {
		t.Fatalf("staticErrClosed.Error() = %q, want %q", got, "send on closed channel")
	}
	if got := staticErrEmpty.Error(); got != "" {
		t.Fatalf("staticErrEmpty.Error() = %q, want empty string", got)
	}
	if got, ok := staticAnyTable[0].(string); !ok || got != "hello static" {
		t.Fatalf("staticAnyTable[0] = (%q, %v), want %q", got, ok, "hello static")
	}
	if got, ok := staticAnyTable[1].(string); !ok || got != "" {
		t.Fatalf("staticAnyTable[1] = (%q, %v), want empty string", got, ok)
	}
	if got, ok := staticAnyTable[2].([]int); !ok || got != nil || len(got) != 0 {
		t.Fatalf("staticAnyTable[2] = (%#v, %v), want nil []int", got, ok)
	}
	if got, ok := staticAnyTable[3].([]int); !ok || got == nil || len(got) != 0 {
		t.Fatalf("staticAnyTable[3] = (%#v, %v), want non-nil empty []int", got, ok)
	}
	if got, ok := staticAnyTable[4].([]int); !ok || len(got) != 2 || got[0] != 7 || got[1] != 8 {
		t.Fatalf("staticAnyTable[4] = (%#v, %v), want []int{7, 8}", got, ok)
	}
	if got, ok := staticAnyTable[5].(staticBoxPayload); !ok || got.Msg != "payload" ||
		len(got.Nums) != 2 || got.Nums[0] != 9 || got.Nums[1] != 10 || got.Ptr != &staticBoxAnchor || *got.Ptr != 1234 {
		t.Fatalf("staticAnyTable[5] = (%#v, %v), want payload with anchor ptr", got, ok)
	}

	// Verify static []any literal boxing unnamed structs propagates TypeChildren
	// to nested named field-bearing structs so reflect.StructOf retains fields.
	for _, value := range []any{
		struct{ A int }{},
		struct{ B string }{},
		struct{ C *byte }{},
		struct {
			Inner staticStructOfInner
			Tail  byte
		}{},
	} {
		want := reflect.TypeOf(value)
		fields := make([]reflect.StructField, want.NumField())
		for i := range fields {
			fields[i] = want.Field(i)
		}
		got := reflect.StructOf(fields)
		if got.Size() != want.Size() || got.Align() != want.Align() {
			t.Fatalf("%s: StructOf size/align=%d/%d, want %d/%d", want, got.Size(), got.Align(), want.Size(), want.Align())
		}
	}
}
