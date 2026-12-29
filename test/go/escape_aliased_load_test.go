package gotest

import (
	"sync/atomic"
	"testing"
)

type escapeSliceIface interface {
	subSlice(i, k int) escapeSliceIface
}

type escapeGen struct {
	Rows, Cols int
	Data       []float64
	Stride     int
}

type escapeDense struct {
	mat     escapeGen
	capRows int
	capCols int
}

func newEscapeDense(r, c int, data []float64) *escapeDense {
	return &escapeDense{
		mat: escapeGen{
			Rows:   r,
			Cols:   c,
			Stride: c,
			Data:   data,
		},
		capRows: r,
		capCols: c,
	}
}

func (m *escapeDense) subSlice(i, k int) escapeSliceIface {
	return m.subSliceDense(i, k)
}

func (m *escapeDense) subSliceDense(i, k int) *escapeDense {
	t := *m
	t.mat.Data = t.mat.Data[i:k]
	t.mat.Rows = k - i
	return &t
}

//go:noinline
func escapeClobberStack(n int) uint64 {
	var buf [256]uint64
	for i := range buf {
		buf[i] = 0xdeadbeef00000000 + uint64(i+n)
	}
	return buf[n&255]
}

//go:noinline
func escapeIdentityDense(d *escapeDense) *escapeDense {
	return d
}

//go:noinline
func escapeFillViaIfaceTypeAssert(out *escapeDense) {
	d := make([]float64, 100)
	for i := range d {
		d[i] = float64(i + 1)
	}
	*out = *newEscapeDense(10, 10, d).subSlice(1, 5).(*escapeDense)
}

//go:noinline
func escapeFillViaIndirectLoad(out *[]float64) {
	d := make([]float64, 100)
	for i := range d {
		d[i] = float64(i + 10)
	}
	holder := d
	box := struct{ ptr *[]float64 }{ptr: &holder}
	q := box.ptr
	*out = *q
}

//go:noinline
func escapeFillViaReturnAliasDeref(out *escapeDense) {
	d := make([]float64, 100)
	for i := range d {
		d[i] = float64(i + 20)
	}
	t := newEscapeDense(10, 10, d)
	q := escapeIdentityDense(t)
	*out = *q
}

//go:noinline
func escapeFillViaAppendIndex() *int {
	x := 12345
	s := make([]*int, 0, 4)
	s = append(s, &x)
	return s[0]
}

//go:noinline
func escapeFillViaMapRange() *int {
	x := 67890
	m := make(map[int]*int, 4)
	m[1] = &x
	for _, v := range m {
		return v
	}
	return nil
}

//go:noinline
func escapeFillViaAtomicLoad() *int {
	x := 24680
	var ap atomic.Pointer[int]
	ap.Store(&x)
	return ap.Load()
}

func TestEscapeAliasedLoadSoundness(t *testing.T) {
	t.Run("iface_type_assert_deref", func(t *testing.T) {
		var got escapeDense
		escapeFillViaIfaceTypeAssert(&got)
		_ = escapeClobberStack(7)
		if len(got.mat.Data) != 4 {
			t.Fatalf("len(Data) = %d, want 4", len(got.mat.Data))
		}
		for i, want := range []float64{2, 3, 4, 5} {
			if got.mat.Data[i] != want {
				t.Fatalf("Data[%d] = %v, want %v (full=%v)", i, got.mat.Data[i], want, got.mat.Data)
			}
		}
	})

	t.Run("indirect_pointer_load_deref", func(t *testing.T) {
		var got []float64
		escapeFillViaIndirectLoad(&got)
		_ = escapeClobberStack(13)
		for i := range 4 {
			want := float64(i + 10)
			if got[i] != want {
				t.Fatalf("got[%d] = %v, want %v (full=%v)", i, got[i], want, got[:4])
			}
		}
	})

	t.Run("return_alias_call_deref", func(t *testing.T) {
		var got escapeDense
		escapeFillViaReturnAliasDeref(&got)
		_ = escapeClobberStack(19)
		for i := range 4 {
			want := float64(i + 20)
			if got.mat.Data[i] != want {
				t.Fatalf("Data[%d] = %v, want %v (full=%v)", i, got.mat.Data[i], want, got.mat.Data[:4])
			}
		}
	})

	t.Run("append_index_load", func(t *testing.T) {
		p := escapeFillViaAppendIndex()
		_ = escapeClobberStack(23)
		if *p != 12345 {
			t.Fatalf("*p = %d, want 12345", *p)
		}
	})

	t.Run("map_range_load", func(t *testing.T) {
		p := escapeFillViaMapRange()
		_ = escapeClobberStack(29)
		if p == nil || *p != 67890 {
			t.Fatalf("p = %v, want 67890", p)
		}
	})

	t.Run("atomic_pointer_load", func(t *testing.T) {
		p := escapeFillViaAtomicLoad()
		_ = escapeClobberStack(31)
		if p == nil || *p != 24680 {
			t.Fatalf("p = %v, want 24680", p)
		}
	})
}
