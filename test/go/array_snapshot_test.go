package gotest

import (
	"reflect"
	"testing"
)

func TestRangeArraySnapshot(t *testing.T) {
	a := [2]int{3, 7}
	var last int
	for _, last = range a {
		a[1] = 42
	}
	if last != 7 {
		t.Errorf("range a ended with %d, want 7", last)
	}

	a[1] = 7
	p := &a
	for _, last = range *p {
		a[1] = 42
	}
	if last != 7 {
		t.Errorf("range *p ended with %d, want 7", last)
	}

	a[1] = 7
	for _, last = range &a {
		a[1] = 42
	}
	if last != 42 {
		t.Errorf("range &a ended with %d, want 42", last)
	}

	a[1] = 7
	for _, last = range a[:] {
		a[1] = 42
	}
	if last != 42 {
		t.Errorf("range a[:] ended with %d, want 42", last)
	}
}

func TestRangeHeapArraySnapshot(t *testing.T) {
	var a [1 << 18]byte
	a[1] = 7
	for i, v := range a {
		if i == 0 {
			a[1] = 42
		}
		if i == 1 {
			if v != 7 {
				t.Fatalf("range saw %d after the write, want 7", v)
			}
			break
		}
	}
}

func TestRangeReceivedArray(t *testing.T) {
	ch := make(chan [2]int, 1)
	ch <- [2]int{3, 7}
	var got [2]int
	for i, v := range <-ch {
		got[i] = v
	}
	if got != [2]int{3, 7} {
		t.Fatalf("range over received array yielded %v, want [3 7]", got)
	}
}

type largeSnapshotArray [1<<20 + 1]byte

//go:noinline
func boxSavedArray(p *largeSnapshotArray, dst *byte) any {
	saved := *p
	*dst = 42
	return saved
}

//go:noinline
func boxThroughSavedPointer(pp **largeSnapshotArray) (any, bool) {
	p := *pp
	*pp = nil
	return any(*p), p != nil
}

func TestLargeArrayBoxSnapshot(t *testing.T) {
	p := new(largeSnapshotArray)
	p[0] = 7
	boxed := boxSavedArray(p, &p[0])
	if got := reflect.ValueOf(boxed).Index(0).Uint(); got != 7 {
		t.Errorf("boxed array starts with %d, want 7", got)
	}
	boxed, retained := boxThroughSavedPointer(&p)
	if got := reflect.ValueOf(boxed).Index(0).Uint(); !retained || got != 42 {
		t.Errorf("box through saved pointer returned (%d, %v), want (42, true)", got, retained)
	}
}

func TestLargeArrayBoxNilLoad(t *testing.T) {
	var dst byte
	defer func() {
		if recover() == nil {
			t.Error("loading a nil array pointer did not panic")
		}
		if dst != 0 {
			t.Errorf("store after nil array load ran: dst = %d", dst)
		}
	}()
	_ = boxSavedArray(nil, &dst)
}
