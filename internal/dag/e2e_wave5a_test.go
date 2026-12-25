package dag_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_Wave5A_P0CorrectnessAndRuntimeHooks verifies all Wave-5A Group A
// compiler/runtime P0 fixes and Group B runtime hooks end-to-end in a real
// compiled-and-executed native binary:
//   - A1: SwissMap indirect-elem (>128B) insert/lookup/delete/iterate for string, int, uint32 keys
//   - A2: reflect.TypeOf((*T)(nil)).Method(i).Func.Call for promoted value-receiver methods
//   - A3: Multi-value return eval order, range parallel assign, multi-assign Phase-2 LHS panics
//   - A5: Recoverable channel panics (send closed, blocked send closed, select send closed, close nil/closed)
//   - B1-B5: SetDefaultGOMAXPROCS, os.Executable (darwin), per-G debug.SetPanicOnFault,
//     runtime/coverage writers, and runtime/metrics.Read
func TestE2E_Wave5A_P0CorrectnessAndRuntimeHooks(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/wave5a\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"bytes"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"runtime/coverage"
	"runtime/debug"
	"runtime/metrics"
	"time"
)

type HugeEntry struct {
	Name string
	Pad  [24]uint64
	Tag  int
}

func testSwissMapIndirectElem() {
	ms := make(map[string]HugeEntry)
	for i := 0; i < 32; i++ {
		k := fmt.Sprintf("key-%02d", i)
		e := HugeEntry{Name: k, Tag: i * 10}
		e.Pad[0] = uint64(i)
		e.Pad[23] = uint64(i + 100)
		ms[k] = e
	}
	if len(ms) != 32 {
		panic("ms len mismatch")
	}
	for i := 0; i < 32; i++ {
		k := fmt.Sprintf("key-%02d", i)
		got, ok := ms[k]
		if !ok || got.Name != k || got.Tag != i*10 || got.Pad[0] != uint64(i) || got.Pad[23] != uint64(i+100) {
			panic("ms lookup mismatch")
		}
	}
	iterSum := 0
	for k, v := range ms {
		if v.Name != k {
			panic("ms iter mismatch")
		}
		iterSum += v.Tag
	}
	if iterSum != 31*32/2*10 {
		panic("ms iter sum mismatch")
	}
	delete(ms, "key-05")
	if _, ok := ms["key-05"]; ok || len(ms) != 31 {
		panic("ms delete failed")
	}

	mi := make(map[int]HugeEntry)
	for i := 0; i < 20; i++ {
		mi[i] = HugeEntry{Name: "int", Tag: i + 1}
	}
	for i := 0; i < 20; i++ {
		if mi[i].Tag != i+1 {
			panic("mi lookup mismatch")
		}
	}
	delete(mi, 7)
	if _, ok := mi[7]; ok || len(mi) != 19 {
		panic("mi delete failed")
	}

	mu := make(map[uint32]HugeEntry)
	mu[9] = HugeEntry{Name: "u32", Tag: 99}
	if mu[9].Tag != 99 {
		panic("mu lookup mismatch")
	}
	delete(mu, 9)
	if len(mu) != 0 {
		panic("mu delete failed")
	}
}

type Args struct{ A, B int }
type Arith struct{}

func (Arith) Mul(args *Args, reply *int) error {
	*reply = args.A * args.B
	return nil
}

type Box struct{ Scale int }

func (b Box) Compute(x int, out *int) int {
	*out = b.Scale * x
	return *out
}

func testReflectPtrMethodTfn() {
	m, ok := reflect.TypeOf((*Arith)(nil)).MethodByName("Mul")
	if !ok {
		panic("missing (*Arith).Mul")
	}
	var reply int
	outs := m.Func.Call([]reflect.Value{
		reflect.ValueOf(new(Arith)),
		reflect.ValueOf(&Args{A: 6, B: 7}),
		reflect.ValueOf(&reply),
	})
	if !outs[0].IsNil() || reply != 42 {
		panic(fmt.Sprintf("(*Arith).Mul reply=%d want 42", reply))
	}

	m2, ok := reflect.TypeOf((*Box)(nil)).MethodByName("Compute")
	if !ok {
		panic("missing (*Box).Compute")
	}
	var out int
	outs2 := m2.Func.Call([]reflect.Value{
		reflect.ValueOf(&Box{Scale: 5}),
		reflect.ValueOf(9),
		reflect.ValueOf(&out),
	})
	if outs2[0].Int() != 45 || out != 45 {
		panic(fmt.Sprintf("(*Box).Compute got (%d, %d) want (45, 45)", outs2[0].Int(), out))
	}
}

type OID struct{ der []byte }

func (o *OID) unmarshal(s string) error {
	o.der = []byte(s)
	return nil
}

func parseOID(s string) (OID, error) {
	var o OID
	return o, o.unmarshal(s)
}

func testEvalOrder() {
	oid, err := parseOID("1.2.3")
	if err != nil || string(oid.der) != "1.2.3" {
		panic(fmt.Sprintf("parseOID got %q err=%v", string(oid.der), err))
	}

	x := []int{10, 20}
	y := []int{99}
	i := 1
	for i, x[i] = range y {
		break
	}
	if i != 0 || x[0] != 10 || x[1] != 99 {
		panic(fmt.Sprintf("range parallel assign got %d %v", i, x))
	}

	m := map[int]int{}
	var p *int
	func() {
		defer func() {
			if recover() == nil {
				panic("expected nil deref panic")
			}
		}()
		m[2], *p = 42, 2
	}()
	if len(m) != 1 || m[2] != 42 {
		panic(fmt.Sprintf("multi-assign map not updated before *p panic: %v", m))
	}
}

func expectChanPanic(want string, fn func()) {
	var got any
	func() {
		defer func() {
			got = recover()
		}()
		fn()
	}()
	if got == nil {
		panic("expected panic " + want + ", got nil")
	}
	re, ok := got.(runtime.Error)
	if !ok {
		panic(fmt.Sprintf("panic %T does not implement runtime.Error", got))
	}
	if re.Error() != want {
		panic(fmt.Sprintf("panic = %q, want %q", re.Error(), want))
	}
}

func testRecoverableChanPanics() {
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
		panic("closedCh unusable after panic")
	}

	// Blocked goroutine sender woken by close(ch) must also recover cleanly.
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
		panic("blocked goroutine send-on-closed got " + got)
	}

	// Blocked select sender in goroutine woken by close(ch) must also recover cleanly.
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
		panic("blocked goroutine select-send-on-closed got " + got)
	}
}

func testRuntimeHooks() {
	// B1: SetDefaultGOMAXPROCS
	orig := runtime.GOMAXPROCS(1)
	runtime.SetDefaultGOMAXPROCS()
	if runtime.GOMAXPROCS(0) < 1 {
		panic("SetDefaultGOMAXPROCS < 1")
	}
	runtime.GOMAXPROCS(orig)

	// B2: os.Executable
	exe, err := os.Executable()
	if err != nil || exe == "" {
		panic(fmt.Sprintf("os.Executable failed: %q %v", exe, err))
	}
	if _, statErr := os.Stat(exe); statErr != nil {
		panic(fmt.Sprintf("os.Stat(%q) failed: %v", exe, statErr))
	}

	// B3: Per-G debug.SetPanicOnFault
	prev := debug.SetPanicOnFault(true)
	defer debug.SetPanicOnFault(prev)
	ch := make(chan [2]bool, 1)
	go func() {
		a := debug.SetPanicOnFault(true)
		b := debug.SetPanicOnFault(false)
		ch <- [2]bool{a, b}
	}()
	if got := <-ch; got != [2]bool{false, true} {
		panic(fmt.Sprintf("child SetPanicOnFault = %v, want [false true]", got))
	}
	if !debug.SetPanicOnFault(prev) {
		panic("child mutated parent SetPanicOnFault")
	}

	// B4: runtime/coverage hooks link & return unavailable without -cover
	var buf bytes.Buffer
	if err := coverage.WriteCounters(&buf); err == nil {
		panic("WriteCounters unexpectedly succeeded without -cover")
	}
	if err := coverage.ClearCounters(); err == nil {
		panic("ClearCounters unexpectedly succeeded without -cover")
	}

	// B5: runtime/metrics
	descs := metrics.All()
	samples := make([]metrics.Sample, len(descs)+1)
	for i, d := range descs {
		samples[i].Name = d.Name
	}
	samples[len(descs)].Name = "/llgo/unknown:things"
	metrics.Read(samples)
	for i, d := range descs {
		if samples[i].Value.Kind() != d.Kind {
			panic(fmt.Sprintf("metric %s kind=%d want %d", d.Name, samples[i].Value.Kind(), d.Kind))
		}
		if d.Kind == metrics.KindFloat64Histogram {
			h := samples[i].Value.Float64Histogram()
			if h == nil || len(h.Buckets) != len(h.Counts)+1 {
				panic("bad histogram for " + d.Name)
			}
		}
	}
	if samples[len(descs)].Value.Kind() != metrics.KindBad {
		panic("unknown metric did not return KindBad")
	}
	// Second read reuses histogram pointers cleanly.
	metrics.Read(samples)
}

func main() {
	testSwissMapIndirectElem()
	testReflectPtrMethodTfn()
	testEvalOrder()
	testRecoverableChanPanics()
	testRuntimeHooks()
	fmt.Println("WAVE5A_ALL_OK")
}
`)

	outBin := filepath.Join(t.TempDir(), "wave5a")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		Mode:       build.ModeExe,
		OutputPath: outBin,
	}, "."); err != nil {
		t.Fatalf("drv.Build failed: %v", err)
	}
	stdout, stderr := runNativeBinaryStreams(t, outBin)
	if stderr != "" {
		t.Fatalf("unexpected stderr on %s: %q", runtime.GOOS, stderr)
	}
	if strings.TrimSpace(stdout) != "WAVE5A_ALL_OK" {
		t.Fatalf("stdout = %q, want WAVE5A_ALL_OK", stdout)
	}
}
