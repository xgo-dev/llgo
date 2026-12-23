package bitvec

import "testing"

func TestBitVecOpsAndGCBytes(t *testing.T) {
	a := New(70)
	b := New(70)
	if !a.IsEmpty() || a.Count() != 0 || a.Next(0) != -1 {
		t.Fatal("fresh BitVec must be empty")
	}

	a.Set(0)
	a.Set(9)
	a.Set(65)
	b.Set(9)
	b.Set(33)

	if !a.Get(0) || !a.Get(9) || !a.Get(65) || a.Get(1) || a.Count() != 3 {
		t.Fatalf("unexpected Get/Count on a: count=%d", a.Count())
	}

	var got []int32
	for i := a.Next(0); i >= 0; i = a.Next(i + 1) {
		got = append(got, i)
	}
	if len(got) != 3 || got[0] != 0 || got[1] != 9 || got[2] != 65 {
		t.Fatalf("Next iteration = %v, want [0 9 65]", got)
	}

	out := New(70)
	out.Or(a, b)
	if out.Count() != 4 || !out.Get(33) {
		t.Fatalf("Or failed: count=%d", out.Count())
	}
	out.AndNot(a, b)
	if out.Count() != 2 || out.Get(9) || !out.Get(0) || !out.Get(65) {
		t.Fatalf("AndNot failed: count=%d", out.Count())
	}

	raw := a.Bytes()
	if len(raw) != 9 || raw[0] != 0x01 || raw[1] != 0x02 || raw[8] != 0x02 {
		t.Fatalf("Bytes() = %x, want len=9 [01 02 ... 02]", raw)
	}

	a.Unset(9)
	if a.Get(9) || a.Count() != 2 {
		t.Fatal("Unset(9) failed")
	}
	a.Clear()
	if !a.IsEmpty() {
		t.Fatal("Clear() failed")
	}
}
