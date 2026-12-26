package semantics

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"runtime/coverage"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"testing"
	"time"
)

type rttiBox struct {
	label string
	n     int
}

func runCompilerRTTIChecks(t *testing.T) {
	t.Helper()

	// 1. [][N]T slice-of-arrays GEP stride & fmt.Sscanf / fmt.Sscan.
	rows := [][2]uint16{{10, 20}, {30, 40}, {50, 60}}
	sum := 0
	for i := range rows {
		sum += int(rows[i][0]) + int(rows[i][1])
	}
	var a int
	var b string
	n, err := fmt.Sscanf("99 hello", "%d %s", &a, &b)
	var c int
	n2, err2 := fmt.Sscan("42", &c)
	if sum != 210 || n != 2 || err != nil || a != 99 || b != "hello" || n2 != 1 || err2 != nil || c != 42 {
		t.Fatalf("slice-of-arrays/sscanf mismatch: sum=%d (%d,%v,%d,%q) (%d,%v,%d)", sum, n, err, a, b, n2, err2, c)
	}

	// 2. clear(slice) on scalar/pointer slices & regexp.FindAllString.
	nums := []uint32{1, 2, 3, 4}
	clear(nums)
	strs := []string{"alpha", "beta", "gamma"}
	clear(strs)
	boxes := []rttiBox{{"x", 7}, {"y", 9}}
	clear(boxes)
	for i, v := range nums {
		if v != 0 {
			t.Fatalf("clear(nums)[%d] = %d, want 0", i, v)
		}
	}
	for i, s := range strs {
		if s != "" {
			t.Fatalf("clear(strs)[%d] = %q, want empty", i, s)
		}
	}
	for i, bx := range boxes {
		if bx.label != "" || bx.n != 0 {
			t.Fatalf("clear(boxes)[%d] = %+v, want zero", i, bx)
		}
	}
	matches := regexp.MustCompile("a+").FindAllString("a aa aaa", -1)
	if got := strings.Join(matches, ","); got != "a,aa,aaa" {
		t.Fatalf("regexp FindAllString = %q, want a,aa,aaa", got)
	}

	// 3. SwissMap growth & memhash32/memhash64 parity on 4-byte/8-byte/pointer keys.
	mi := make(map[int]int)
	ms := make(map[int]string)
	mu := make(map[uint32]int)
	mp := make(map[*int]int)
	ptrs := make([]*int, 32)
	for i := range 100 {
		mi[i] = i * 3
		ms[i] = fmt.Sprintf("v%d", i)
		mu[uint32(i)] = i * 5
		if i < len(ptrs) {
			v := i
			ptrs[i] = &v
			mp[ptrs[i]] = i + 1
		}
	}
	clone := maps.Clone(mi)
	maps.DeleteFunc(clone, func(k, _ int) bool { return k%2 == 1 })
	sumI, sumU, sumP := 0, 0, 0
	for i := range 100 {
		if mi[i] != i*3 || ms[i] != fmt.Sprintf("v%d", i) {
			t.Fatalf("int/string map mismatch at %d", i)
		}
		sumI += clone[i]
		sumU += mu[uint32(i)]
	}
	for i, p := range ptrs {
		if mp[p] != i+1 {
			t.Fatalf("ptr map mismatch at %d", i)
		}
		sumP += mp[p]
	}
	if len(clone) != 50 || sumI != 7350 || sumU != 24750 || sumP != 528 {
		t.Fatalf("maps totals = (%d,%d,%d,%d), want (50,7350,24750,528)", len(clone), sumI, sumU, sumP)
	}

	// 4. ptrToThis invariance (context.Cause, reflect.Type.MethodByName) & anon-struct io.MultiWriter.
	cause := errors.New("boom-cause")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	if gotCause := context.Cause(ctx); gotCause != cause {
		t.Fatalf("context.Cause = %v, want %v", gotCause, cause)
	}
	var buf bytes.Buffer
	type namedBuf struct{ *bytes.Buffer }
	anon := struct {
		io.Writer
		fmt.Stringer
	}{Writer: &buf, Stringer: namedBuf{&buf}}
	mw := io.MultiWriter(anon)
	if _, err := io.WriteString(mw, "anon-mw"); err != nil {
		t.Fatalf("io.WriteString(MultiWriter): %v", err)
	}
	rt := reflect.TypeOf(&buf)
	m, ok := rt.MethodByName("WriteString")
	if buf.String() != "anon-mw" || !ok || m.Name != "WriteString" {
		t.Fatalf("rtti/anon mismatch: buf=%q ok=%v m=%q", buf.String(), ok, m.Name)
	}

	// 5. for range map across coroutine suspension.
	mIter := make(map[int]*rttiBox)
	for i := 1; i <= 10; i++ {
		mIter[i] = &rttiBox{label: fmt.Sprintf("b%d", i), n: i}
	}
	ch := make(chan int, 1)
	done := make(chan int, 1)
	go func() {
		total := 0
		for k, v := range mIter {
			delta := <-ch
			if v == nil || v.n != k {
				panic("corrupted map iter value")
			}
			total += k + delta
		}
		done <- total
	}()
	for range 10 {
		ch <- 10
	}
	if got := <-done; got != 155 {
		t.Fatalf("map range across suspend = %d, want 155", got)
	}

	// 6. Recoverable panic unwinding on uncomparable interface equality.
	recovered := false
	eq := false
	func() {
		defer func() { recovered = recover() != nil }()
		var x any = []int{1, 2}
		var y any = []int{1, 2}
		if x == y {
			eq = true
		}
	}()
	if !recovered || eq {
		t.Fatalf("uncomparable interface equality did not panic: recovered=%v eq=%v", recovered, eq)
	}
}

func TestCompilerRTTIMapsAnonStructAndSuspend(t *testing.T) {
	t.Run("default_gc", func(t *testing.T) {
		runCompilerRTTIChecks(t)
	})
	t.Run("aggressive_gc", func(t *testing.T) {
		prev := debug.SetGCPercent(0)
		defer debug.SetGCPercent(prev)
		runCompilerRTTIChecks(t)
	})
}

type hookHugeEntry struct {
	Name string
	Pad  [24]uint64
	Tag  int
}

type hookArgs struct{ A, B int }
type hookArith struct{}

func (hookArith) Mul(args *hookArgs, reply *int) error {
	*reply = args.A * args.B
	return nil
}

type hookBox struct{ Scale int }

func (b hookBox) Compute(x int, out *int) int {
	*out = b.Scale * x
	return *out
}

type hookOID struct{ der []byte }

func (o *hookOID) unmarshal(s string) error {
	o.der = []byte(s)
	return nil
}

func parseHookOID(s string) (hookOID, error) {
	var o hookOID
	return o, o.unmarshal(s)
}

type hookInner struct{ Y int }
type hookOuter struct{ *hookInner }

func TestIndirectMapReflectMethodAndEvalOrder(t *testing.T) {
	// 1. SwissMap indirect-elem (>128B) iteration sum and uint32 key coverage.
	ms := make(map[string]hookHugeEntry)
	for i := range 32 {
		k := fmt.Sprintf("key-%02d", i)
		e := hookHugeEntry{Name: k, Tag: i * 10}
		e.Pad[0], e.Pad[23] = uint64(i), uint64(i+100)
		ms[k] = e
	}
	iterSum := 0
	for k, v := range ms {
		if v.Name != k {
			t.Fatalf("indirect string map iter mismatch at %s", k)
		}
		iterSum += v.Tag
	}
	if iterSum != 31*32/2*10 {
		t.Fatalf("indirect string map iterSum = %d, want %d", iterSum, 31*32/2*10)
	}
	mu := make(map[uint32]hookHugeEntry)
	mu[9] = hookHugeEntry{Name: "u32", Tag: 99}
	if mu[9].Tag != 99 {
		t.Fatalf("indirect uint32 map lookup = %d, want 99", mu[9].Tag)
	}
	delete(mu, 9)
	if len(mu) != 0 {
		t.Fatalf("indirect uint32 map delete failed: len=%d", len(mu))
	}

	// 2. Promoted value-receiver methods on (*T)(nil) via reflect.Type.MethodByName.Func.Call.
	m, ok := reflect.TypeOf((*hookArith)(nil)).MethodByName("Mul")
	if !ok {
		t.Fatal("missing (*hookArith).Mul")
	}
	var reply int
	outs := m.Func.Call([]reflect.Value{
		reflect.ValueOf(new(hookArith)),
		reflect.ValueOf(&hookArgs{A: 6, B: 7}),
		reflect.ValueOf(&reply),
	})
	if !outs[0].IsNil() || reply != 42 {
		t.Fatalf("(*hookArith).Mul reply=%d err=%v, want (42, nil)", reply, outs[0])
	}

	m2, ok := reflect.TypeOf((*hookBox)(nil)).MethodByName("Compute")
	if !ok {
		t.Fatal("missing (*hookBox).Compute")
	}
	var out int
	outs2 := m2.Func.Call([]reflect.Value{
		reflect.ValueOf(&hookBox{Scale: 5}),
		reflect.ValueOf(9),
		reflect.ValueOf(&out),
	})
	if outs2[0].Int() != 45 || out != 45 {
		t.Fatalf("(*hookBox).Compute got (%d, %d), want (45, 45)", outs2[0].Int(), out)
	}

	// 3. Multi-value return eval order, range parallel assign, and multi-assign nil-deref order.
	oid, err := parseHookOID("1.2.3")
	if err != nil || string(oid.der) != "1.2.3" {
		t.Fatalf("parseHookOID got %q err=%v", string(oid.der), err)
	}
	x := []int{10, 20}
	y := []int{99}
	idx := 1
	for idx, x[idx] = range y {
		break
	}
	if idx != 0 || x[0] != 10 || x[1] != 99 {
		t.Fatalf("range parallel assign got %d %v", idx, x)
	}
	mp := map[int]int{}
	var nilPtr *int
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil deref panic")
			}
		}()
		mp[2], *nilPtr = 42, 2
	}()
	if len(mp) != 1 || mp[2] != 42 {
		t.Fatalf("multi-assign map not updated before *nilPtr panic: %v", mp)
	}

	oldP := &hookInner{Y: 1}
	po := &hookOuter{hookInner: oldP}
	po.hookInner, po.Y = &hookInner{}, 2
	if oldP.Y != 2 || po.hookInner.Y != 0 {
		t.Fatalf("ptr-base embedded ptr LHS assign: oldP.Y=%d po.hookInner.Y=%d, want (2, 0)", oldP.Y, po.hookInner.Y)
	}

	m2Map := map[int]int{}
	poNil := &hookOuter{hookInner: nil}
	gotMapNilPanic := false
	func() {
		defer func() { gotMapNilPanic = recover() != nil }()
		m2Map[1], poNil.Y = 42, 2
	}()
	if !gotMapNilPanic || m2Map[1] != 42 {
		t.Fatalf("m2Map[1], poNil.Y: panic=%v m2Map=%v", gotMapNilPanic, m2Map)
	}
}

func TestRecoverableChannelPanics(t *testing.T) {
	expectChanPanic := func(want string, fn func()) {
		t.Helper()
		var got any
		func() {
			defer func() { got = recover() }()
			fn()
		}()
		if got == nil {
			t.Fatalf("expected panic %q, got nil", want)
		}
		re, ok := got.(runtime.Error)
		if !ok {
			t.Fatalf("panic %T does not implement runtime.Error", got)
		}
		if re.Error() != want {
			t.Fatalf("panic = %q, want %q", re.Error(), want)
		}
	}

	closedCh := make(chan int)
	close(closedCh)

	expectChanPanic("send on closed channel", func() {
		closedCh <- 1
	})
	expectChanPanic("send on closed channel", func() {
		select {
		case closedCh <- 1:
		}
	})
	expectChanPanic("close of nil channel", func() {
		var nilCh chan int
		close(nilCh)
	})
	expectChanPanic("close of closed channel", func() {
		close(closedCh)
	})
	// Verify channel mutex was unlocked before panicking by receiving cleanly.
	if v, ok := <-closedCh; v != 0 || ok {
		t.Fatalf("closedCh unusable after panic: (%d, %v)", v, ok)
	}

	if !raceEnabled {
		// Blocked goroutine sender woken by close(ch) must recover cleanly.
		// Go's race detector intentionally flags concurrent send-vs-close.
		chBlock := make(chan int)
		done := make(chan string, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					done <- r.(error).Error()
				} else {
					done <- "none"
				}
			}()
			chBlock <- 7
		}()
		time.Sleep(5 * time.Millisecond)
		close(chBlock)
		if got := <-done; got != "send on closed channel" {
			t.Fatalf("blocked goroutine send-on-closed got %q", got)
		}

		// Blocked select sender woken by close(ch) must recover cleanly.
		chSel := make(chan int)
		other := make(chan int)
		doneSel := make(chan string, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					doneSel <- r.(error).Error()
				} else {
					doneSel <- "none"
				}
			}()
			select {
			case chSel <- 9:
			case <-other:
			}
		}()
		time.Sleep(5 * time.Millisecond)
		close(chSel)
		if got := <-doneSel; got != "send on closed channel" {
			t.Fatalf("blocked goroutine select-send-on-closed got %q", got)
		}
	}
}

func TestRuntimeHooksMetricsCoverageAndPerGPanicOnFault(t *testing.T) {
	// 1. SetDefaultGOMAXPROCS
	origProcs := runtime.GOMAXPROCS(1)
	runtime.SetDefaultGOMAXPROCS()
	if runtime.GOMAXPROCS(0) < 1 {
		t.Fatal("SetDefaultGOMAXPROCS < 1")
	}
	runtime.GOMAXPROCS(origProcs)

	// 2. os.Executable
	exe, err := os.Executable()
	if err != nil || exe == "" {
		t.Fatalf("os.Executable failed: %q %v", exe, err)
	}
	if _, statErr := os.Stat(exe); statErr != nil {
		t.Fatalf("os.Stat(%q) failed: %v", exe, statErr)
	}

	// 3. Per-G debug.SetPanicOnFault isolation
	prevFault := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(prevFault)
	ch := make(chan [2]bool, 1)
	go func() {
		a := debug.SetPanicOnFault(true)
		b := debug.SetPanicOnFault(false)
		ch <- [2]bool{a, b}
	}()
	if got := <-ch; got != [2]bool{false, true} {
		t.Fatalf("child SetPanicOnFault = %v, want [false true]", got)
	}
	if !debug.SetPanicOnFault(prevFault) {
		t.Fatal("child mutated parent SetPanicOnFault")
	}

	// 4. runtime/coverage hooks link and return unavailable error without -cover.
	var covBuf bytes.Buffer
	if err := coverage.WriteCounters(&covBuf); err == nil {
		t.Fatal("WriteCounters unexpectedly succeeded without -cover")
	}
	if err := coverage.ClearCounters(); err == nil {
		t.Fatal("ClearCounters unexpectedly succeeded without -cover")
	}

	// 5. runtime/metrics full catalog, histogram reuse, forced GC, and goroutines-created.
	descs := metrics.All()
	samples := make([]metrics.Sample, len(descs)+1)
	for i, d := range descs {
		samples[i].Name = d.Name
	}
	samples[len(descs)].Name = "/llgo/unknown:things"
	metrics.Read(samples)
	for i, d := range descs {
		if samples[i].Value.Kind() != d.Kind {
			t.Fatalf("metric %s kind=%d want %d", d.Name, samples[i].Value.Kind(), d.Kind)
		}
		if d.Kind == metrics.KindFloat64Histogram {
			h := samples[i].Value.Float64Histogram()
			if h == nil || len(h.Buckets) != len(h.Counts)+1 {
				t.Fatalf("bad histogram for %s", d.Name)
			}
		}
	}
	if samples[len(descs)].Value.Kind() != metrics.KindBad {
		t.Fatal("unknown metric did not return KindBad")
	}
	// Second read reuses histogram pointers cleanly.
	metrics.Read(samples)

	var ms0, ms1 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	gcSamples := []metrics.Sample{
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/gc/cycles/forced:gc-cycles"},
		{Name: "/gc/cycles/automatic:gc-cycles"},
	}
	metrics.Read(gcSamples)
	tot0 := gcSamples[0].Value.Uint64()
	forced0 := gcSamples[1].Value.Uint64()
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&ms1)
	metrics.Read(gcSamples)
	tot1 := gcSamples[0].Value.Uint64()
	forced1 := gcSamples[1].Value.Uint64()
	auto1 := gcSamples[2].Value.Uint64()
	if ms1.NumForcedGC-ms0.NumForcedGC < 2 || forced1-forced0 < 2 {
		t.Fatalf("forced GC delta too small: memstats=%d metric=%d", ms1.NumForcedGC-ms0.NumForcedGC, forced1-forced0)
	}
	if tot1 < tot0+2 || tot1 != forced1+auto1 {
		t.Fatalf("gc cycle invariant broken: tot=%d forced=%d auto=%d", tot1, forced1, auto1)
	}

	// Verify /sched/goroutines-created across multi-M spawns (avoiding per-M ID cache over-counting).
	prevProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prevProcs)
	gSample := []metrics.Sample{{Name: "/sched/goroutines-created:goroutines"}}
	metrics.Read(gSample)
	g0 := gSample[0].Value.Uint64()
	var wg sync.WaitGroup
	wg.Add(8)
	for range 4 {
		go func() {
			defer wg.Done()
			go func() {
				defer wg.Done()
			}()
		}()
	}
	wg.Wait()
	metrics.Read(gSample)
	if delta := gSample[0].Value.Uint64() - g0; delta != 8 {
		t.Fatalf("/sched/goroutines-created delta = %d, want 8", delta)
	}

	// 6. Live GODEBUG non-default callback exported to runtime/metrics.
	origVal, hadOrig := os.LookupEnv("GODEBUG")
	t.Cleanup(func() {
		if hadOrig {
			_ = os.Setenv("GODEBUG", origVal)
		} else {
			_ = os.Unsetenv("GODEBUG")
		}
	})
	if err := os.Setenv("GODEBUG", "randseednop=0"); err != nil {
		t.Fatal(err)
	}
	gdSample := []metrics.Sample{{Name: "/godebug/non-default-behavior/randseednop:events"}}
	metrics.Read(gdSample)
	ev0 := gdSample[0].Value.Uint64()
	rand.Seed(1)
	rand.Seed(2)
	metrics.Read(gdSample)
	if gdSample[0].Value.Kind() != metrics.KindUint64 || gdSample[0].Value.Uint64()-ev0 != 2 {
		t.Fatalf("godebug metric kind=%d delta=%d, want (Uint64, 2)", gdSample[0].Value.Kind(), gdSample[0].Value.Uint64()-ev0)
	}
}
