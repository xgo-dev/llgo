package gotest

import (
	"sync"
	"testing"
)

type genericValue[T any] interface {
	Get() (T, string, error)
}

type genericResult[T any] struct {
	Value T
	Tag   string
	Err   error
}

type genericStatic[T any] struct {
	val T
	tag string
}

func (s genericStatic[T]) Get() (T, string, error) {
	return s.val, s.tag, nil
}

type genericMerger[T, V any] struct {
	mu        sync.Mutex
	fn        func([]genericResult[T]) (V, string, error)
	delegates []genericValue[T]
}

func (m *genericMerger[T, V]) prepareLocked() []genericResult[T] {
	out := make([]genericResult[T], len(m.delegates))
	ch := make(chan struct {
		int
		genericResult[T]
	}, len(m.delegates))
	for i := range m.delegates {
		go func(idx int) {
			v, tag, err := m.delegates[idx].Get()
			ch <- struct {
				int
				genericResult[T]
			}{idx, genericResult[T]{Value: v, Tag: tag, Err: err}}
		}(i)
	}
	for range m.delegates {
		r := <-ch
		out[r.int] = r.genericResult
	}
	return out
}

func (m *genericMerger[T, V]) Get() (V, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res := m.prepareLocked()
	return m.fn(res)
}

func newGenericTransform[T, V any](fn func(T, string, error) (V, string, error), src genericValue[T]) genericValue[V] {
	return &genericMerger[T, V]{
		fn: func(rs []genericResult[T]) (V, string, error) {
			return fn(rs[0].Value, rs[0].Tag, rs[0].Err)
		},
		delegates: []genericValue[T]{src},
	}
}

func TestGenericIfaceCallSuspendInGoroutine(t *testing.T) {
	for iter := range 10 {
		tr1 := newGenericTransform(func(s, tag string, err error) ([]byte, string, error) {
			return []byte("bytes-" + s), tag, err
		}, genericStatic[string]{val: "alpha", tag: "e1"})
		tr2 := newGenericTransform(func(s, tag string, err error) ([]byte, string, error) {
			return []byte("bytes-" + s), tag, err
		}, genericStatic[string]{val: "beta", tag: "e2"})

		top := &genericMerger[[]byte, string]{
			fn: func(rs []genericResult[[]byte]) (string, string, error) {
				if len(rs) != 2 {
					t.Fatalf("iter %d: len=%d, want 2", iter, len(rs))
				}
				if string(rs[0].Value) != "bytes-alpha" || rs[0].Tag != "e1" {
					t.Fatalf("iter %d: rs[0]=(%q, %q), want (bytes-alpha, e1)", string(rs[0].Value), rs[0].Tag)
				}
				if string(rs[1].Value) != "bytes-beta" || rs[1].Tag != "e2" {
					t.Fatalf("iter %d: rs[1]=(%q, %q), want (bytes-beta, e2)", string(rs[1].Value), rs[1].Tag)
				}
				return string(rs[0].Value) + "+" + string(rs[1].Value), "merged", nil
			},
			delegates: []genericValue[[]byte]{tr1, tr2},
		}
		got, tag, err := top.Get()
		if err != nil || tag != "merged" || got != "bytes-alpha+bytes-beta" {
			t.Fatalf("iter %d: top.Get() = (%q, %q, %v)", iter, got, tag, err)
		}
	}
}
