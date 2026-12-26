//go:build llgo && !wasm && !baremetal && !nogc

package allocs

import (
	"fmt"
	"reflect"
	"runtime"
	"strconv"
	"testing"
)

type zboxEmptyImpl struct{}

func (zboxEmptyImpl) Val() int            { return 42 }
func (zboxEmptyImpl) Tag(s string) string { return "empty:" + s }

type zboxValuer interface {
	Val() int
	Tag(string) string
}

type smKeyBox struct {
	id   int
	name string
}

type smValBox struct {
	id   int
	data []byte
}

type smPairKey struct{ a, b int }

var (
	zboxAnySink    any
	zboxValuerSink zboxValuer
	zboxIntSink    int
)

//go:noinline
func boxEmptyStructEsc() any { return struct{}{} }

//go:noinline
func boxZeroArrEsc() any { return [0]int{} }

//go:noinline
func boxEmptyImplEsc() zboxValuer { return zboxEmptyImpl{} }

//go:noinline
func stackMapIntNoAlloc(seed int) int {
	m := make(map[int]int)
	for i := range 7 {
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
	m["a"], m["b"], m["c"] = seed+1, seed+2, seed+3
	m["d"], m["e"], m["f"] = seed+4, seed+5, seed+6
	delete(m, "b")
	m["g"] = seed + 7
	if _, ok := m["b"]; ok {
		panic("deleted key still present")
	}
	return m["a"] + m["c"] + m["d"] + m["e"] + m["f"] + m["g"]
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
	m := make(map[smPairKey]int, 4)
	m[smPairKey{1, 2}] = seed + 1
	m[smPairKey{3, 4}] = seed + 2
	m[smPairKey{5, 6}] = seed + 3
	m[smPairKey{7, 8}] = seed + 4
	delete(m, smPairKey{3, 4})
	return m[smPairKey{1, 2}] + m[smPairKey{5, 6}] + m[smPairKey{7, 8}]
}

//go:noinline
func stackMapPtrValNoAlloc(a, b, c, d *smValBox) int {
	m := make(map[int]*smValBox, 4)
	m[1], m[2], m[3], m[4] = a, b, c, d
	return m[1].id + m[2].id + m[3].id + m[4].id
}

func makeSMValBox(id int) *smValBox {
	buf := make([]byte, 32)
	for i := range buf {
		buf[i] = byte((id + i) & 0xff)
	}
	return &smValBox{id: id, data: buf}
}

func verifySMValBox(t *testing.T, vb *smValBox, wantID int) {
	t.Helper()
	if vb == nil || vb.id != wantID || len(vb.data) != 32 ||
		vb.data[0] != byte(wantID&0xff) || vb.data[31] != byte((wantID+31)&0xff) {
		t.Fatalf("corrupted valBox: want id=%d, got %+v", wantID, vb)
	}
}

func assertZeroMallocs(t *testing.T, name string, n int, fn func(int)) {
	t.Helper()
	for i := range 64 {
		fn(i)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range n {
		fn(i)
	}
	runtime.ReadMemStats(&after)
	if after.Mallocs != before.Mallocs {
		t.Fatalf("%s allocated %d times across %d rounds (want 0)", name, after.Mallocs-before.Mallocs, n)
	}
}

func TestStackSwissMapAndZeroSizedInterfaceZeroAlloc(t *testing.T) {
	// 1. Zero-sized interface boxing semantics (equality, uncomparable panic, nil receiver panic, reflect).
	var a, b any = struct{}{}, struct{}{}
	if a == nil || a != b {
		t.Fatal("struct{} interface equality failed")
	}
	var c any = [0]int{}
	if c == nil || a == c {
		t.Fatal("[0]int interface equality failed")
	}
	uncompPanicked := false
	func() {
		defer func() { uncompPanicked = recover() != nil }()
		var u1, u2 any = [0][]int{}, [0][]int{}
		if u1 == u2 {
			zboxIntSink++
		}
	}()
	if !uncompPanicked {
		t.Fatal("[0][]int interface equality did not panic")
	}
	var iv zboxValuer = zboxEmptyImpl{}
	if iv.Val() != 42 || iv.Tag("ok") != "empty:ok" {
		t.Fatal("emptyImpl dispatch failed")
	}
	nilRecvPanicked := false
	func() {
		defer func() { nilRecvPanicked = recover() != nil }()
		var nilV zboxValuer = (*zboxEmptyImpl)(nil)
		_ = nilV.Val()
	}()
	if !nilRecvPanicked {
		t.Fatal("(*zboxEmptyImpl)(nil).Val() did not panic")
	}
	if reflect.ValueOf(zboxEmptyImpl{}).MethodByName("Val").Call(nil)[0].Int() != 42 {
		t.Fatal("reflect Val call failed")
	}

	// 2. Zero-alloc guarantees for zero-sized boxing & small stack SwissMaps.
	assertZeroMallocs(t, "boxEmptyStructEsc", 1000, func(int) { zboxAnySink = boxEmptyStructEsc() })
	assertZeroMallocs(t, "boxZeroArrEsc", 1000, func(int) { zboxAnySink = boxZeroArrEsc() })
	assertZeroMallocs(t, "boxEmptyImplEsc", 1000, func(int) {
		v := boxEmptyImplEsc()
		zboxIntSink += v.Val()
		zboxValuerSink = v
	})
	assertZeroMallocs(t, "stackMapIntNoAlloc", 400, func(i int) { zboxIntSink += stackMapIntNoAlloc(i) })
	assertZeroMallocs(t, "stackMapStrNoAlloc", 400, func(i int) { zboxIntSink += stackMapStrNoAlloc(i) })
	assertZeroMallocs(t, "stackMapI32NoAlloc", 400, func(i int) { zboxIntSink += int(stackMapI32NoAlloc(int32(i))) })
	assertZeroMallocs(t, "stackMapGenericKeyNoAlloc", 400, func(i int) { zboxIntSink += stackMapGenericKeyNoAlloc(i) })
	vb1, vb2, vb3, vb4 := makeSMValBox(1), makeSMValBox(2), makeSMValBox(3), makeSMValBox(4)
	assertZeroMallocs(t, "stackMapPtrValNoAlloc", 400, func(int) { zboxIntSink += stackMapPtrValNoAlloc(vb1, vb2, vb3, vb4) })

	// 3. GC soundness: pointer keys/vals, grow past 8, grow during range, loop reuse, cross-suspend coro map.
	mp := make(map[*smKeyBox]*smValBox, 8)
	keys := make([]*smKeyBox, 8)
	for i := range 7 {
		keys[i] = &smKeyBox{id: i, name: "k-" + strconv.Itoa(i)}
		mp[keys[i]] = makeSMValBox(i + 10)
	}
	runtime.GC()
	for i := range 7 {
		verifySMValBox(t, mp[keys[i]], i+10)
	}
	for i := 3; i < 6; i++ {
		delete(mp, keys[i])
	}
	runtime.GC()
	verifySMValBox(t, mp[keys[6]], 16)

	mi := make(map[int]*smValBox, 4)
	for i := range 50 {
		mi[i] = makeSMValBox(i + 1)
		if i == 7 || i == 8 || i == 33 {
			runtime.GC()
		}
	}
	runtime.GC()
	for i := range 50 {
		verifySMValBox(t, mi[i], i+1)
	}

	mg := make(map[int]*smValBox, 4)
	for i := 1; i <= 6; i++ {
		mg[i] = makeSMValBox(i)
	}
	for k, v := range mg {
		if k <= 6 {
			verifySMValBox(t, v, k)
			mg[k+100] = makeSMValBox(k + 100)
			mg[k+200] = makeSMValBox(k + 200)
		}
		runtime.GC()
	}
	for i := 1; i <= 6; i++ {
		verifySMValBox(t, mg[i+100], i+100)
		verifySMValBox(t, mg[i+200], i+200)
	}

	// Cross-suspend coroutine map promotion.
	ch, done := make(chan int, 1), make(chan int, 1)
	go func() {
		cm := make(map[int]*smValBox, 4)
		for i := 1; i <= 5; i++ {
			cm[i] = makeSMValBox(i * 10)
		}
		sum := 0
		for k, v := range cm {
			ch <- k
			if v == nil || v.id != k*10 {
				panic(fmt.Sprintf("coro map val corrupted: k=%d v=%+v", k, v))
			}
			sum += v.id
		}
		close(ch)
		done <- sum
	}()
	for range ch {
		runtime.GC()
	}
	if got := <-done; got != 150 {
		t.Fatalf("cross-suspend coro map sum = %d, want 150", got)
	}
}
