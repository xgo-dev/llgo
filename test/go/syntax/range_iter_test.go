package syntax_test

import (
	"iter"
	"slices"
	"testing"
)

func seqWithDefer(limit int, trace *[]string) iter.Seq[int] {
	return func(yield func(int) bool) {
		defer func() { *trace = append(*trace, "seq-defer-1") }()
		defer func() { *trace = append(*trace, "seq-defer-2") }()
		for i := 1; i <= limit; i++ {
			if !yield(i * 10) {
				*trace = append(*trace, "seq-stopped")
				return
			}
		}
		*trace = append(*trace, "seq-complete")
	}
}

func seq2Pairs(trace *[]string) iter.Seq2[string, int] {
	return func(yield func(string, int) bool) {
		defer func() { *trace = append(*trace, "seq2-defer") }()
		keys := []string{"k1", "k2", "k3", "k4"}
		for i, k := range keys {
			if !yield(k, i+1) {
				return
			}
		}
	}
}

func TestForRangeAll7Targets(t *testing.T) {
	t.Run("range_int", func(t *testing.T) {
		var got []int
		for i := range 5 {
			got = append(got, i)
		}
		if !slices.Equal(got, []int{0, 1, 2, 3, 4}) {
			t.Fatalf("range 5 = %v", got)
		}
		zeroCnt := 0
		for range -3 {
			zeroCnt++
		}
		if zeroCnt != 0 {
			t.Fatalf("range -3 ran %d times", zeroCnt)
		}
	})

	t.Run("range_array_slice_map_chan", func(t *testing.T) {
		arr := [3]int{3, 6, 9}
		sum := 0
		for i, v := range arr {
			sum += (i + 1) * v
		}
		if sum != 3+12+27 {
			t.Fatalf("range array sum = %d", sum)
		}

		sl := []int{2, 4, 6}
		slSum := 0
		for _, v := range sl {
			slSum += v
		}
		if slSum != 12 {
			t.Fatalf("range slice sum = %d", slSum)
		}

		m := map[string]int{"x": 10, "y": 20, "z": 30}
		mSum := 0
		for k, v := range m {
			mSum += v
			if k == "y" {
				delete(m, "z")
			}
		}
		if mSum != 30 && mSum != 60 {
			t.Fatalf("unexpected range map sum = %d", mSum)
		}

		ch := make(chan int, 3)
		ch <- 5
		ch <- 10
		ch <- 15
		close(ch)
		chSum := 0
		for v := range ch {
			chSum += v
		}
		if chSum != 30 {
			t.Fatalf("range chan sum = %d, want 30", chSum)
		}
	})

	t.Run("range_utf8_string_runes", func(t *testing.T) {
		// Pure ASCII literal with \x / \u escapes for multi-byte UTF-8 and invalid byte.
		s := "A\u00e9\u4e2d\xffZ"
		var offsets []int
		var runes []rune
		for idx, r := range s {
			offsets = append(offsets, idx)
			runes = append(runes, r)
		}
		wantOffsets := []int{0, 1, 3, 6, 7}
		wantRunes := []rune{'A', 0x00e9, 0x4e2d, 0xfffd, 'Z'}
		if !slices.Equal(offsets, wantOffsets) || !slices.Equal(runes, wantRunes) {
			t.Fatalf("utf8 range = (%v, %x), want (%v, %x)", offsets, runes, wantOffsets, wantRunes)
		}
	})

	t.Run("range_iter_seq_and_seq2_early_break_defer_and_pull", func(t *testing.T) {
		var trace []string
		var got []int
		for v := range seqWithDefer(5, &trace) {
			got = append(got, v)
			if v == 20 {
				break
			}
		}
		if !slices.Equal(got, []int{10, 20}) {
			t.Fatalf("iter.Seq early break values = %v", got)
		}
		wantTrace := []string{"seq-stopped", "seq-defer-2", "seq-defer-1"}
		if !slices.Equal(trace, wantTrace) {
			t.Fatalf("iter.Seq defer trace = %v, want %v", trace, wantTrace)
		}

		var trace2 []string
		var keys []string
		for k, v := range seq2Pairs(&trace2) {
			keys = append(keys, k)
			if v == 2 {
				break
			}
		}
		if !slices.Equal(keys, []string{"k1", "k2"}) || !slices.Equal(trace2, []string{"seq2-defer"}) {
			t.Fatalf("iter.Seq2 = (%v, %v)", keys, trace2)
		}

		var pullTrace []string
		next, stop := iter.Pull(seqWithDefer(4, &pullTrace))
		v1, ok1 := next()
		v2, ok2 := next()
		stop()
		if !ok1 || v1 != 10 || !ok2 || v2 != 20 {
			t.Fatalf("iter.Pull = (%d,%v) (%d,%v)", v1, ok1, v2, ok2)
		}
		if !slices.Equal(pullTrace, []string{"seq-stopped", "seq-defer-2", "seq-defer-1"}) {
			t.Fatalf("iter.Pull stop trace = %v", pullTrace)
		}
	})
}
