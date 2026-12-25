package dag_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_StackSwissMapAndZeroIfaceBox verifies end-to-end native execution
// under GOGC=0 + forced runtime.GC() and checks zero-allocation guarantees for:
//  1. Zero-sized interface boxing elision (struct{}, [0]int, emptyImpl, uncomparable
//     [0][]int, type assertions, method dispatch, nil-receiver trap, reflect, fmt).
//  2. Stack-allocated non-escaping small SwissMaps (0 allocs for <=8 entries,
//     lookup/overwrite/delete/clear/range, pointer keys & values under GOGC=0,
//     growth past 8 entries to 50 entries, growth during iteration, loop reuse,
//     and cross-suspend coroutine promotion).
func TestE2E_StackSwissMapAndZeroIfaceBox(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/stackmapzbox\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"reflect"
	"runtime"
	"strconv"
)

type emptyImpl struct{}

func (emptyImpl) Val() int           { return 42 }
func (emptyImpl) Tag(s string) string { return "empty:" + s }

type valuer interface {
	Val() int
	Tag(string) string
}

type keyBox struct {
	id   int
	name string
}

type valBox struct {
	id   int
	data []byte
}

type pairKey struct {
	a int
	b int
}

var (
	anySink    any
	valuerSink valuer
	intSink    int
)

//go:noinline
func boxEmptyStructEsc() any { return struct{}{} }

//go:noinline
func boxZeroArrEsc() any { return [0]int{} }

//go:noinline
func boxEmptyImplEsc() valuer { return emptyImpl{} }

//go:noinline
func stackMapIntNoAlloc(seed int) int {
	m := make(map[int]int)
	for i := 0; i < 7; i++ {
		m[i] = seed + i
	}
	m[3] = seed + 300
	delete(m, 1)
	m[10] = seed + 10
	sum := 0
	for k, v := range m {
		sum += k + v
	}
	clear(m)
	if len(m) != 0 {
		panic("clear failed")
	}
	m[99] = seed
	return sum + m[99]
}

//go:noinline
func stackMapStrNoAlloc(seed int) int {
	m := make(map[string]int, 4)
	m["a"] = seed + 1
	m["b"] = seed + 2
	m["c"] = seed + 3
	m["d"] = seed + 4
	m["e"] = seed + 5
	m["f"] = seed + 6
	delete(m, "b")
	m["g"] = seed + 7
	sum := m["a"] + m["c"] + m["d"] + m["e"] + m["f"] + m["g"]
	if _, ok := m["b"]; ok {
		panic("deleted key still present")
	}
	return sum
}

//go:noinline
func stackMapI32NoAlloc(seed int32) int32 {
	m := make(map[int32]int32, 8)
	for i := int32(0); i < 8; i++ {
		m[i] = seed + i
	}
	var sum int32
	for i := int32(0); i < 8; i++ {
		sum += m[i]
	}
	return sum
}

//go:noinline
func stackMapGenericKeyNoAlloc(seed int) int {
	m := make(map[pairKey]int, 4)
	m[pairKey{1, 2}] = seed + 1
	m[pairKey{3, 4}] = seed + 2
	m[pairKey{5, 6}] = seed + 3
	m[pairKey{7, 8}] = seed + 4
	delete(m, pairKey{3, 4})
	return m[pairKey{1, 2}] + m[pairKey{5, 6}] + m[pairKey{7, 8}]
}

//go:noinline
func stackMapPtrValNoAlloc(a, b, c, d *valBox) int {
	m := make(map[int]*valBox, 4)
	m[1] = a
	m[2] = b
	m[3] = c
	m[4] = d
	return m[1].id + m[2].id + m[3].id + m[4].id
}

func makeValBox(id int) *valBox {
	buf := make([]byte, 32)
	for i := range buf {
		buf[i] = byte((id + i) & 0xff)
	}
	return &valBox{id: id, data: buf}
}

func verifyValBox(vb *valBox, wantID int) {
	if vb == nil || vb.id != wantID || len(vb.data) != 32 || vb.data[0] != byte(wantID&0xff) || vb.data[31] != byte((wantID+31)&0xff) {
		panic(fmt.Sprintf("corrupted valBox: want id=%d, got %+v", wantID, vb))
	}
}

//go:noinline
func testStackMapPtrKeysAndValsGC() int {
	m := make(map[*keyBox]*valBox, 8)
	keys := make([]*keyBox, 8)
	for i := 0; i < 7; i++ {
		keys[i] = &keyBox{id: i, name: "k-" + strconv.Itoa(i)}
		m[keys[i]] = makeValBox(i + 10)
	}
	runtime.GC()
	for i := 0; i < 7; i++ {
		verifyValBox(m[keys[i]], i+10)
	}
	// Overwrite 3 entries with fresh heap allocations.
	for i := 0; i < 3; i++ {
		m[keys[i]] = makeValBox(i + 100)
	}
	runtime.GC()
	for i := 0; i < 3; i++ {
		verifyValBox(m[keys[i]], i+100)
	}
	// Delete 3 entries, force GC, verify remaining 4 intact.
	for i := 3; i < 6; i++ {
		delete(m, keys[i])
	}
	runtime.GC()
	for i := 3; i < 6; i++ {
		if _, ok := m[keys[i]]; ok {
			panic("deleted ptr key still present")
		}
	}
	verifyValBox(m[keys[6]], 16)
	// Re-insert up to 8 live slots (still single stack group).
	for i := 3; i < 6; i++ {
		m[keys[i]] = makeValBox(i + 200)
	}
	keys[7] = &keyBox{id: 7, name: "k-7"}
	m[keys[7]] = makeValBox(207)
	runtime.GC()
	if len(m) != 8 {
		panic("expected 8 entries")
	}
	sum := 0
	for k, v := range m {
		runtime.GC()
		sum += k.id + v.id
	}
	// Clear, GC, re-populate.
	clear(m)
	runtime.GC()
	if len(m) != 0 {
		panic("clear non-empty")
	}
	for i := 0; i < 5; i++ {
		m[keys[i]] = makeValBox(i + 300)
	}
	runtime.GC()
	for i := 0; i < 5; i++ {
		verifyValBox(m[keys[i]], i+300)
		sum += m[keys[i]].id
	}
	return sum
}

//go:noinline
func testStackMapGrowPast8GC() int {
	mi := make(map[int]*valBox, 4)
	ms := make(map[string]*valBox)
	for i := 0; i < 50; i++ {
		mi[i] = makeValBox(i + 1)
		ms["key-"+strconv.Itoa(i)] = makeValBox(i + 1001)
		if i == 4 || i == 7 || i == 8 || i == 9 || i == 17 || i == 33 || i == 49 {
			runtime.GC()
		}
	}
	runtime.GC()
	if len(mi) != 50 || len(ms) != 50 {
		panic("expected 50 entries after grow")
	}
	for i := 0; i < 50; i++ {
		verifyValBox(mi[i], i+1)
		verifyValBox(ms["key-"+strconv.Itoa(i)], i+1001)
	}
	for i := 0; i < 50; i += 2 {
		delete(mi, i)
		delete(ms, "key-"+strconv.Itoa(i))
	}
	runtime.GC()
	sum := 0
	for i := 1; i < 50; i += 2 {
		verifyValBox(mi[i], i+1)
		verifyValBox(ms["key-"+strconv.Itoa(i)], i+1001)
		sum += mi[i].id + ms["key-"+strconv.Itoa(i)].id
	}
	return sum
}

//go:noinline
func testStackMapGrowDuringRangeGC() int {
	m := make(map[int]*valBox, 4)
	for i := 1; i <= 6; i++ {
		m[i] = makeValBox(i)
	}
	seenOrig := 0
	for k, v := range m {
		if k <= 6 {
			seenOrig += k
			verifyValBox(v, k)
			m[k+100] = makeValBox(k + 100)
			m[k+200] = makeValBox(k + 200)
		}
		runtime.GC()
	}
	runtime.GC()
	for i := 1; i <= 6; i++ {
		verifyValBox(m[i+100], i+100)
		verifyValBox(m[i+200], i+200)
	}
	return seenOrig + len(m)
}

//go:noinline
func testStackMapLoopReuseGC() int {
	total := 0
	for round := 0; round < 30; round++ {
		m := make(map[int]*valBox, 4)
		limit := 6
		if round%3 == 0 {
			limit = 20 // Force growth to heap on every 3rd iteration, then reset on next iteration.
		}
		for i := 0; i < limit; i++ {
			m[i] = makeValBox(round*100 + i)
		}
		runtime.GC()
		for i := 0; i < limit; i++ {
			verifyValBox(m[i], round*100+i)
			total += m[i].id
		}
	}
	return total
}

func testCrossSuspendMapCoro() int {
	ch := make(chan int, 1)
	done := make(chan int, 1)
	go func() {
		m := make(map[int]*valBox, 4)
		for i := 1; i <= 5; i++ {
			m[i] = makeValBox(i * 10)
		}
		sum := 0
		for k, v := range m {
			ch <- k
			junk := make([]byte, 128)
			junk[0] = byte(k)
			verifyValBox(v, k*10)
			sum += v.id + int(junk[0]&0)
		}
		close(ch)
		done <- sum
	}()
	kSum := 0
	for k := range ch {
		runtime.GC()
		kSum += k
	}
	return kSum + <-done
}

func testZeroSizedIfaceSemantics() string {
	var a any = struct{}{}
	var b any = struct{}{}
	if a == nil || b == nil || a != b {
		panic("struct{} interface equality failed")
	}
	if _, ok := a.(struct{}); !ok {
		panic("struct{} type assertion failed")
	}
	if _, ok := a.(int); ok {
		panic("struct{} wrong type assertion succeeded")
	}

	var c any = [0]int{}
	var d any = [0]int{}
	if c == nil || c != d || a == c {
		panic("[0]int interface equality failed")
	}
	if _, ok := c.([0]int); !ok {
		panic("[0]int type assertion failed")
	}

	// Uncomparable zero-sized type MUST panic on interface == interface.
	uncompPanicked := false
	func() {
		defer func() {
			if recover() != nil {
				uncompPanicked = true
			}
		}()
		var u1 any = [0][]int{}
		var u2 any = [0][]int{}
		if u1 == u2 {
			intSink++
		}
	}()
	if !uncompPanicked {
		panic("[0][]int interface equality did not panic")
	}

	var iv1 valuer = emptyImpl{}
	var iv2 valuer = emptyImpl{}
	if iv1 == nil || iv1 != iv2 || iv1.Val() != 42 || iv1.Tag("ok") != "empty:ok" {
		panic("emptyImpl interface dispatch/equality failed")
	}
	if got, ok := iv1.(emptyImpl); !ok || got.Val() != 42 {
		panic("emptyImpl type assertion failed")
	}

	// Nil pointer to zero-sized type calling value-receiver method MUST still panic.
	nilRecvPanicked := false
	func() {
		defer func() {
			if recover() != nil {
				nilRecvPanicked = true
			}
		}()
		var nilV valuer = (*emptyImpl)(nil)
		_ = nilV.Val()
	}()
	if !nilRecvPanicked {
		panic("(*emptyImpl)(nil).Val() did not panic")
	}

	rv := reflect.ValueOf(struct{}{})
	em := reflect.ValueOf(emptyImpl{}).MethodByName("Val").Call(nil)[0].Int()
	return fmt.Sprintf("%s|%d|%s|%s|%s", rv.Type().String(), em, fmt.Sprint(struct{}{}), fmt.Sprint([0]int{}), fmt.Sprint(emptyImpl{}))
}

func assertZeroAllocs(name string, n int, fn func(int)) {
	for i := 0; i < 64; i++ {
		fn(i)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < n; i++ {
		fn(i)
	}
	runtime.ReadMemStats(&after)
	if after.Mallocs != before.Mallocs {
		panic(fmt.Sprintf("%s allocated %d times across %d rounds (want 0)", name, after.Mallocs-before.Mallocs, n))
	}
}

func main() {
	zDesc := testZeroSizedIfaceSemantics()
	ptrGC := testStackMapPtrKeysAndValsGC()
	growGC := testStackMapGrowPast8GC()
	rangeGrowGC := testStackMapGrowDuringRangeGC()
	loopGC := testStackMapLoopReuseGC()
	coroSum := testCrossSuspendMapCoro()

	// Verify 0 heap allocations for zero-sized boxing & small stack SwissMaps.
	assertZeroAllocs("boxEmptyStructEsc", 2000, func(int) { anySink = boxEmptyStructEsc() })
	assertZeroAllocs("boxZeroArrEsc", 2000, func(int) { anySink = boxZeroArrEsc() })
	assertZeroAllocs("boxEmptyImplEsc", 2000, func(int) {
		v := boxEmptyImplEsc()
		intSink += v.Val()
		valuerSink = v
	})
	assertZeroAllocs("stackMapIntNoAlloc", 500, func(i int) { intSink += stackMapIntNoAlloc(i) })
	assertZeroAllocs("stackMapStrNoAlloc", 500, func(i int) { intSink += stackMapStrNoAlloc(i) })
	assertZeroAllocs("stackMapI32NoAlloc", 500, func(i int) { intSink += int(stackMapI32NoAlloc(int32(i))) })
	assertZeroAllocs("stackMapGenericKeyNoAlloc", 500, func(i int) { intSink += stackMapGenericKeyNoAlloc(i) })
	vb1, vb2, vb3, vb4 := makeValBox(1), makeValBox(2), makeValBox(3), makeValBox(4)
	assertZeroAllocs("stackMapPtrValNoAlloc", 500, func(int) { intSink += stackMapPtrValNoAlloc(vb1, vb2, vb3, vb4) })

	fmt.Printf("z=%s ptrGC=%d growGC=%d rangeGrow=%d loopGC=%d coro=%d\n",
		zDesc, ptrGC, growGC, rangeGrowGC, loopGC, coroSum)
}
`)

	want := runStockGoRunRaw(t, modDir)
	binPath := filepath.Join(t.TempDir(), "stackmapzbox")
	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	cmd := exec.Command(res.OutputPath)
	cmd.Env = append(os.Environ(), "GOGC=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("native binary under GOGC=0 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !bytes.Equal(stdout.Bytes(), want) {
		t.Fatalf("output mismatch vs stock Go:\ngot:  %q\nwant: %q", stdout.String(), string(want))
	}
}
