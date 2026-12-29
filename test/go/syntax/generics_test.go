package syntax_test

import (
	"slices"
	"testing"
	"unsafe"
)

type signedNum interface {
	~int | ~int64 | ~float64
}

type myInt int

type keyedItem interface {
	Key() int
}

type kvItem struct {
	k int
	v string
}

func (x kvItem) Key() int { return x.k }

type genericBox[T any] struct {
	val T
}

func (b *genericBox[T]) Set(v T) { b.val = v }
func (b genericBox[T]) Get() T   { return b.val }

type genericGetter[T any] interface {
	Get() T
}

func sumUnion[T signedNum](xs []T) T {
	var acc T
	for _, x := range xs {
		acc += x
	}
	return acc
}

func makeAdderClosure[T signedNum](base T) func(T) T {
	type localHold struct {
		offset T
	}
	h := localHold{offset: base}
	return func(x T) T {
		h.offset += x
		return h.offset
	}
}

func indexByKey[K comparable, V keyedItem](items []V, keyFn func(V) K) map[K]int {
	out := make(map[K]int, len(items))
	for _, it := range items {
		out[keyFn(it)] = it.Key()
	}
	return out
}

func mapSlice[A, B any](in []A, fn func(A) B) []B {
	out := make([]B, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}

func TestGenericsConstraintsClosuresAndInterfaces(t *testing.T) {
	if got := sumUnion([]myInt{1, 2, 3, 4}); got != 10 {
		t.Fatalf("sumUnion(~int) = %d, want 10", got)
	}
	if got := sumUnion([]float64{1.5, 2.25, 0.25}); got != 4.0 {
		t.Fatalf("sumUnion(float64) = %v, want 4", got)
	}

	addInt := makeAdderClosure[int64](10)
	if a, b := addInt(5), addInt(7); a != 15 || b != 22 {
		t.Fatalf("generic closure = (%d,%d), want (15,22)", a, b)
	}

	b := &genericBox[string]{val: "init"}
	b.Set("updated")
	var getter genericGetter[string] = b
	if getter.Get() != "updated" {
		t.Fatalf("generic interface Get() = %q, want updated", getter.Get())
	}

	items := []kvItem{{k: 10, v: "a"}, {k: 20, v: "b"}}
	idx := indexByKey(items, func(it kvItem) string { return it.v })
	if idx["a"] != 10 || idx["b"] != 20 {
		t.Fatalf("indexByKey = %v", idx)
	}

	doubled := mapSlice([]int{2, 4, 6}, func(x int) int64 { return int64(x * 2) })
	if !slices.Equal(doubled, []int64{4, 8, 12}) {
		t.Fatalf("mapSlice = %v", doubled)
	}
}

type genericInteger interface {
	~int | ~int32 | ~int64
}

func genericRecur1[T genericInteger](n T) T {
	if n == 0 || n == 1 {
		return T(1)
	}
	return n * genericRecur2(n-1)
}

func genericRecur2[T genericInteger](n T) T {
	list := make([]T, n)
	for i := range list {
		list[i] = T(i + 1)
	}
	var sum T
	for _, elt := range list {
		sum += elt
	}
	return sum + genericRecur1(n-1)
}

func TestGenericMutualRecursionLocalType(t *testing.T) {
	type localInt int
	if got, want := genericRecur1[localInt](5), localInt(110); got != want {
		t.Fatalf("genericRecur1[localInt](5) = %d, want %d", got, want)
	}
}

type genericUnsafeInner[T any] struct {
	n1 T
	n2 T
}

type genericUnsafeOuter[T any] struct {
	m0 T
	m1 int32
	m2 genericUnsafeInner[T]
}

func (m *genericUnsafeOuter[T]) checkLayout(t *testing.T, wantAlign, wantOff1, wantOff2 uintptr) {
	t.Helper()
	if got := unsafe.Alignof(m.m2); got != wantAlign {
		t.Fatalf("unsafe.Alignof(m.m2) = %d, want %d", got, wantAlign)
	}
	if got := unsafe.Offsetof(m.m2); got != wantOff1 {
		t.Fatalf("unsafe.Offsetof(m.m2) = %d, want %d", got, wantOff1)
	}
	if got := unsafe.Offsetof(m.m2.n2); got != wantOff2 {
		t.Fatalf("unsafe.Offsetof(m.m2.n2) = %d, want %d", got, wantOff2)
	}
}

func TestGenericUnsafeNestedAlignOffset(t *testing.T) {
	m1 := genericUnsafeOuter[bool]{}
	m1.checkLayout(t, 1, 8, 1)
	m2 := genericUnsafeOuter[int64]{}
	align64 := unsafe.Alignof(int64(0))
	off1 := uintptr(12)
	if align64 >= 8 {
		off1 = 16
	}
	m2.checkLayout(t, align64, off1, 8)
}
