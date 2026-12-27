package syntax_test

import (
	"slices"
	"testing"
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
