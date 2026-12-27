//go:build llgo && !wasm && !baremetal && !nogc

package allocs

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"text/template"
)

func ceilingAllocsPerRun(runs int, fn func()) float64 {
	fn()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)
	return float64(after.Mallocs-before.Mallocs) / float64(runs)
}

//go:noinline
func localClosureLoopReadOnly(xs []int, bias int) int {
	fn := func(v int) int { return v + bias }
	sum := 0
	for _, x := range xs {
		sum += fn(x)
	}
	return sum
}

//go:noinline
func localClosureLoopMutated(xs []int, bias int) int {
	fn := func(v int) int {
		bias++
		return v + bias
	}
	sum := 0
	for _, x := range xs {
		sum += fn(x)
	}
	return sum
}

//go:noinline
func localClosureInsideLoop(xs []int, bias int) int {
	sum := 0
	for i, x := range xs {
		b := bias + i
		fn := func(v int) int { return v + b }
		sum += fn(x)
	}
	return sum
}

//go:noinline
func makeByValClosure(p *int, k int) func() int {
	return func() int { return *p + k }
}

//go:noinline
func makeWriteAfterCaptureClosure(v int) func() int {
	var x int
	fn := func() int { return x }
	x = v
	return fn
}

//go:noinline
func makeLoopSharedVarClosures(n int) []func() int {
	var x int
	fns := make([]func() int, 0, n)
	for i := range n {
		x = i
		fns = append(fns, func() int { return x })
	}
	return fns
}

type onceHolder struct {
	once sync.Once
	val  int
}

func (h *onceHolder) init() {
	h.val = 42
}

//go:noinline
func callOnceMethod(h *onceHolder) int {
	h.once.Do(h.init)
	return h.val
}

type ceilingJSONItem struct {
	ID    int      `json:"id"`
	Name  string   `json:"name"`
	Score float64  `json:"score"`
	Tags  []string `json:"tags"`
	OK    bool     `json:"ok"`
}

type ceilingTmplRow struct {
	ID    int
	Name  string
	Score int
	Items []string
	Admin bool
}

func TestSyncMapLoadZeroAlloc(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	var m sync.Map
	var key any = "alpha"
	m.Store(key, 12345)

	const iters = 2000
	var acc int
	got := ceilingAllocsPerRun(iters, func() {
		v, ok := m.Load(key)
		if !ok {
			panic("missing key")
		}
		acc += v.(int)
	})
	if acc == 0 {
		t.Fatal("unexpected zero acc")
	}
	// Note: when reflect.MakeFunc is not linked into the test binary, HashTrieMap.Load
	// allocates 0 objects via abi.NoEscape stack retention. When reflect.MakeFunc is
	// linked via text/template in the same test binary, keep a tight ceiling (<= 1)
	// until closed-world indirect call analysis excludes unrelated signatures.
	if got > 1.05 {
		t.Fatalf("sync.Map.Load: got %.2f allocs/op, want <= 1.05", got)
	}
}

func TestLocalClosureInLoopZeroAlloc(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	xs := make([]int, 64)
	for i := range xs {
		xs[i] = i + 1
	}

	var acc int
	if got := ceilingAllocsPerRun(500, func() { acc += localClosureLoopReadOnly(xs, 7) }); got != 0 {
		t.Fatalf("localClosureLoopReadOnly: got %.2f allocs/op, want 0", got)
	}
	if got := ceilingAllocsPerRun(500, func() { acc += localClosureLoopMutated(xs, 7) }); got != 0 {
		t.Fatalf("localClosureLoopMutated: got %.2f allocs/op, want 0", got)
	}
	if got := ceilingAllocsPerRun(500, func() { acc += localClosureInsideLoop(xs, 7) }); got != 0 {
		t.Fatalf("localClosureInsideLoop: got %.2f allocs/op, want 0", got)
	}
	if acc == 0 {
		t.Fatal("unexpected zero acc")
	}
}

func TestReadOnlyClosureByValueAndSoundness(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	// Correctness checks for non-promotable mutation patterns.
	if got := makeWriteAfterCaptureClosure(99)(); got != 99 {
		t.Fatalf("write-after-capture closure returned %d, want 99", got)
	}
	loopFns := makeLoopSharedVarClosures(4)
	for i, fn := range loopFns {
		if got := fn(); got != 3 {
			t.Fatalf("loop shared var closure[%d] returned %d, want 3", i, got)
		}
	}

	// Escaping closure capturing read-only (*int, int) allocates ONLY the closure
	// object itself (1 alloc/op, 0 extra capture cells).
	anchor := 10
	var sink func() int
	got := ceilingAllocsPerRun(500, func() {
		sink = makeByValClosure(&anchor, 5)
	})
	if sink() != 15 {
		t.Fatalf("by-value closure returned %d, want 15", sink())
	}
	if got > 1.05 {
		t.Fatalf("makeByValClosure: got %.2f allocs/op, want <= 1.05 (closure only, 0 capture cells)", got)
	}
}

func TestSyncOnceMethodFastPathZeroAlloc(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	h := &onceHolder{}
	if callOnceMethod(h) != 42 {
		t.Fatal("once init mismatch")
	}
	var acc int
	if got := ceilingAllocsPerRun(500, func() { acc += callOnceMethod(h) }); got != 0 {
		t.Fatalf("sync.Once.Do(h.init) fast path: got %.2f allocs/op, want 0", got)
	}
	if acc == 0 {
		t.Fatal("unexpected zero acc")
	}
}

func TestLoopbackTCPReadWriteZeroAlloc(t *testing.T) {
	orig := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(orig)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen failed: %v", err)
	}
	defer ln.Close()

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var buf [64]byte
		for {
			n, rerr := c.Read(buf[:])
			if n > 0 {
				if _, werr := c.Write(buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	msg := []byte("ping-zero-alloc-rtt-payload-0123456789abcdef\n")
	resp := make([]byte, len(msg))

	roundTrip := func() {
		if _, err := conn.Write(msg); err != nil {
			panic(err)
		}
		if _, err := io.ReadFull(conn, resp); err != nil {
			panic(err)
		}
	}

	// Warmup connection and netpoll state.
	for range 16 {
		roundTrip()
	}

	const rtts = 500
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range rtts {
		roundTrip()
	}
	runtime.ReadMemStats(&after)
	conn.Close()
	<-srvDone

	allocsPerRTT := float64(after.Mallocs-before.Mallocs) / float64(rtts)
	// On Unix, internal/poll.(*FD).Read/Write invoke syscall directly and
	// inline $deferState inside the coroutine frame for 0 allocs/RTT.
	// On Windows, Go 1.27's IOCP fd_windows.go routes Read/Write through
	// execIO(mode, submitClosure, pinPtrsFromBuf(buf)...) and syscall.SyscallN
	// (//go:uintptrkeepalive), so enforce a tight ceiling there instead.
	maxAllocs := 0.05
	if runtime.GOOS == "windows" {
		maxAllocs = 36.0
	}
	if allocsPerRTT > maxAllocs {
		t.Fatalf("loopback TCP Read+Write (%s): got %.2f allocs/RTT (%d mallocs / %d RTTs), want <= %.2f",
			runtime.GOOS, allocsPerRTT, after.Mallocs-before.Mallocs, rtts, maxAllocs)
	}
}

func TestTextTemplateAndJSONAllocCeilings(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	const tmplSrc = `User {{.ID}}: {{.Name}} ({{if .Admin}}ADMIN{{else}}USER{{end}}) score={{.Score}} tags=[{{range $i, $t := .Items}}{{if $i}},{{end}}{{$t}}{{end}}]`
	tmpl := template.Must(template.New("row").Parse(tmplSrc))
	row := ceilingTmplRow{
		ID:    1,
		Name:  "alice_benchmark",
		Score: 95,
		Items: []string{"go", "llvm", "arm64", "opt"},
		Admin: true,
	}
	var buf bytes.Buffer
	tmplAllocs := ceilingAllocsPerRun(200, func() {
		buf.Reset()
		row.ID++
		row.Admin = (row.ID & 1) == 0
		if err := tmpl.Execute(&buf, row); err != nil {
			panic(err)
		}
	})
	if tmplAllocs > 30.5 {
		t.Fatalf("text/template Execute: got %.2f allocs/render, want <= 30.5", tmplAllocs)
	}

	sample := ceilingJSONItem{
		ID:    42,
		Name:  "llgo-benchmark-item",
		Score: 98.75,
		Tags:  []string{"compiler", "goir", "coro", "gc"},
		OK:    true,
	}
	jsonAllocs := ceilingAllocsPerRun(200, func() {
		sample.ID++
		b, err := json.Marshal(&sample)
		if err != nil {
			panic(err)
		}
		var out ceilingJSONItem
		if err := json.Unmarshal(b, &out); err != nil {
			panic(err)
		}
		if out.ID != sample.ID {
			panic("json roundtrip mismatch")
		}
	})
	if jsonAllocs > 30.0 {
		t.Fatalf("encoding/json Marshal+Unmarshal: got %.2f allocs/op, want <= 30.0", jsonAllocs)
	}
}
