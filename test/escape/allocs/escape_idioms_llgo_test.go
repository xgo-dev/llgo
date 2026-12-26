//go:build llgo && !wasm && !baremetal && !nogc

package allocs

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func idiomAllocsPerRun(runs int, f func()) int {
	f()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		f()
	}
	runtime.ReadMemStats(&after)
	return int((after.Mallocs - before.Mallocs) / uint64(runs))
}

func idiomSwitchBytes(b []byte) int {
	switch string(b) {
	case "alpha":
		return 1
	case "beta":
		return 2
	case "gamma":
		return 3
	default:
		return 0
	}
}

func TestEscapeZeroCopyFusedAppendAndStdlibIdioms(t *testing.T) {
	check := func(name string, got, maxWant int) {
		t.Helper()
		if got > maxWant {
			t.Fatalf("%s: got %d allocs/run, want <= %d", name, got, maxWant)
		}
	}

	// 1. Zero-copy string(b) comparisons, switch string(b), and strings.Builder.Grow.
	buf0 := bytes.Repeat([]byte{'a'}, 0)
	check("BuilderGrow(0)", idiomAllocsPerRun(50, func() {
		var b strings.Builder
		b.Grow(0)
		b.Write(buf0)
		if b.String() != "" {
			panic("builder 0 mismatch")
		}
	}), 0)
	p100 := bytes.Repeat([]byte{'a'}, 100)
	check("BuilderGrow(100)", idiomAllocsPerRun(50, func() {
		var b strings.Builder
		b.Grow(100)
		b.Write(p100)
		if len(b.String()) != 100 {
			panic("builder 100 mismatch")
		}
	}), 1)

	cmpBuf := []byte("beta")
	cmpRef := "beta"
	cmpSum := 0
	check("ZeroCopyCmpAndSwitch", idiomAllocsPerRun(50, func() {
		if string(cmpBuf) == cmpRef && cmpRef == string(cmpBuf) && string(cmpBuf) != "other" {
			cmpSum += idiomSwitchBytes(cmpBuf)
		}
	}), 0)
	if cmpSum == 0 {
		t.Fatal("unexpected zero cmpSum")
	}

	// 2. Single-allocation append(s, make([]T, n)...) fusion + pointer tail zeroing + neg panic.
	base := slices.Grow([]int{1, 2, 3}, 100)
	check("slices.Grow(fit)", idiomAllocsPerRun(50, func() {
		_ = slices.Grow(base, cap(base)-len(base))
	}), 0)
	check("slices.Grow(grow)", idiomAllocsPerRun(50, func() {
		_ = slices.Grow(base, cap(base)-len(base)+1)
	}), 1)
	concatIn := [][]int{{1, 2}, {3, 4}}
	check("slices.Concat", idiomAllocsPerRun(20, func() {
		_ = slices.Concat(concatIn...)
	}), 1)
	check("slices.Insert(50)", idiomAllocsPerRun(10, func() {
		s := []int{1, 2, 3}
		for range 50 {
			s = slices.Insert(s, 0, 1)
		}
	}), 15)

	x1, x2, x3 := 11, 22, 33
	ptrs := []*int{&x1, &x2, &x3}
	ptrs = ptrs[:1]
	ptrs = append(ptrs, make([]*int, 2)...)
	if len(ptrs) != 3 || ptrs[0] != &x1 || ptrs[1] != nil || ptrs[2] != nil {
		t.Fatal("pointer fused append did not zero tail")
	}
	negPanicked := false
	func() {
		defer func() {
			if r := recover(); r != nil && strings.Contains(r.(error).Error(), "makeslice") {
				negPanicked = true
			}
		}()
		n := -1
		_ = append([]int{1}, make([]int, n)...)
	}()
	if !negPanicked {
		t.Fatal("fused append with negative make length did not panic with makeslice")
	}

	// 3. Stack backing buffers: utf8.RuneCount, bytes.Replace, bufio.ReadString, crypto/sha256.
	check("utf8.RuneCount", idiomAllocsPerRun(20, func() {
		s := []byte("\xe6\x97\xa5\xe6\x9c\xac\xe8\xaa\x9e\xe6\x97\xa5\xe6\x9c\xac\xe8\xaa\x9e")
		if utf8.RuneCount(s) != 6 {
			panic("bad rune count")
		}
	}), 0)
	repIn, repOld, repNew := []byte("hello world hello"), []byte("hello"), []byte("hi")
	check("bytes.Replace(hit)", idiomAllocsPerRun(10, func() { _ = bytes.Replace(repIn, repOld, repNew, -1) }), 1)
	check("bytes.Replace(miss)", idiomAllocsPerRun(10, func() { _ = bytes.Replace(repIn, []byte("zzz"), repNew, -1) }), 1)

	sr := strings.NewReader(strings.Repeat("hello world\n", 100))
	br := bufio.NewReader(sr)
	check("bufio.ReadString", idiomAllocsPerRun(50, func() {
		s, err := br.ReadString('\n')
		if err == io.EOF {
			sr.Reset(strings.Repeat("hello world\n", 100))
			br.Reset(sr)
			return
		}
		if err != nil || len(s) == 0 {
			panic("bad ReadString")
		}
	}), 1)

	check("sha256.Allocations", idiomAllocsPerRun(10, func() {
		in := []byte("hello, world!")
		out := make([]byte, 0, sha256.Size)
		h := sha256.New()
		h.Reset()
		h.Write(in)
		out = h.Sum(out[:0])
		_ = sha256.Sum256(in)
		_ = sha256.Sum224(in)
		if len(out) != sha256.Size {
			panic("bad sha256 len")
		}
	}), 0)
}
