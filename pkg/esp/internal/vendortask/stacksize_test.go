package vendortask

import "testing"

func TestNormalizeStackSize(t *testing.T) {
	cases := []struct {
		in, want uint32
	}{
		{0, minStackSize},
		{3584, minStackSize},
		{4096, 4096},
		{4097, 4112},
		{8192, 8192},
		{maxStackSize + 100, maxStackSize},
	}
	for _, c := range cases {
		if got := normalizeStackSize(c.in); got != c.want {
			t.Errorf("normalizeStackSize(%d)=%d want %d", c.in, got, c.want)
		}
	}
}
