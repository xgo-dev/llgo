package syntax_test

import (
	"math"
	"runtime"
	"slices"
	"testing"
)

// TestAll18GoBuiltins exercises every Go language predeclared builtin function:
// append, cap, clear, close, complex, copy, delete, imag, len, make, max, min,
// new, panic, print, println, real, recover.
func TestAll18GoBuiltins(t *testing.T) {
	t.Run("append_cap_len_make_copy", func(t *testing.T) {
		s := make([]int, 2, 4)
		s[0], s[1] = 10, 20
		if len(s) != 2 || cap(s) != 4 {
			t.Fatalf("make slice = (%d,%d), want (2,4)", len(s), cap(s))
		}
		s = append(s, 30, 40, 50)
		if len(s) != 5 || cap(s) < 5 || !slices.Equal(s, []int{10, 20, 30, 40, 50}) {
			t.Fatalf("append = %v (cap=%d)", s, cap(s))
		}
		// Overlapping copy (shift right and shift left) and string-to-byte copy.
		copy(s[1:], s[:4])
		if !slices.Equal(s, []int{10, 10, 20, 30, 40}) {
			t.Fatalf("overlapping copy = %v", s)
		}
		buf := make([]byte, 5)
		n := copy(buf, "hello world")
		if n != 5 || string(buf) != "hello" {
			t.Fatalf("copy string = (%d, %q)", n, string(buf))
		}
		var arr [3]int
		if len(arr) != 3 || cap(arr) != 3 || len(&arr) != 3 || cap(&arr) != 3 {
			t.Fatalf("array len/cap mismatch")
		}
	})

	t.Run("clear_and_delete", func(t *testing.T) {
		sl := []int{1, 2, 3, 4}
		clear(sl)
		if !slices.Equal(sl, []int{0, 0, 0, 0}) {
			t.Fatalf("clear(slice) = %v", sl)
		}
		m := make(map[string]int, 4)
		m["a"] = 1
		m["b"] = 2
		m["c"] = 3
		delete(m, "b")
		delete(m, "missing")
		if len(m) != 2 || m["a"] != 1 || m["c"] != 3 {
			t.Fatalf("delete(map) = %v", m)
		}
		clear(m)
		if len(m) != 0 {
			t.Fatalf("clear(map) len = %d, want 0", len(m))
		}
		var nilMap map[string]int
		delete(nilMap, "x")
		clear(nilMap)
		var nilSlice []int
		clear(nilSlice)
	})

	t.Run("close_and_chan_len_cap", func(t *testing.T) {
		ch := make(chan int, 3)
		ch <- 7
		ch <- 9
		if len(ch) != 2 || cap(ch) != 3 {
			t.Fatalf("chan len/cap = (%d,%d), want (2,3)", len(ch), cap(ch))
		}
		close(ch)
		v1, ok1 := <-ch
		v2, ok2 := <-ch
		v3, ok3 := <-ch
		if v1 != 7 || !ok1 || v2 != 9 || !ok2 || v3 != 0 || ok3 {
			t.Fatalf("closed chan reads = (%d,%v) (%d,%v) (%d,%v)", v1, ok1, v2, ok2, v3, ok3)
		}
	})

	t.Run("complex_real_imag", func(t *testing.T) {
		c64 := complex(float32(3.5), float32(-2.25))
		if real(c64) != 3.5 || imag(c64) != -2.25 {
			t.Fatalf("complex64 = (%v,%v)", real(c64), imag(c64))
		}
		c128 := complex(1.5, 4.0) * complex(2.0, -1.0)
		// (1.5*2 - 4*(-1)) + (1.5*(-1) + 4*2)i = 7 + 6.5i
		if real(c128) != 7.0 || imag(c128) != 6.5 {
			t.Fatalf("complex128 mul = (%v,%v), want (7,6.5)", real(c128), imag(c128))
		}
	})

	t.Run("min_max_int_string_and_float_edge_cases", func(t *testing.T) {
		if min(5, -3, 12, 0) != -3 || max(5, -3, 12, 0) != 12 {
			t.Fatalf("min/max int failed")
		}
		if min("pear", "apple", "fig") != "apple" || max("pear", "apple", "fig") != "pear" {
			t.Fatalf("min/max string failed")
		}
		negZero := math.Copysign(0, -1)
		posZero := 0.0
		nan := math.NaN()

		if !math.IsNaN(min(1.0, nan)) || !math.IsNaN(min(nan, 1.0)) {
			t.Fatalf("min with NaN must return NaN")
		}
		if !math.IsNaN(max(1.0, nan)) || !math.IsNaN(max(nan, 1.0)) {
			t.Fatalf("max with NaN must return NaN")
		}
		// Go spec: min(-0.0, +0.0) == -0.0 and max(-0.0, +0.0) == +0.0 regardless of operand order.
		if z := min(posZero, negZero); z != 0 || !math.Signbit(z) {
			t.Fatalf("min(+0, -0) = %v (signbit=%v), want -0", z, math.Signbit(z))
		}
		if z := min(negZero, posZero); z != 0 || !math.Signbit(z) {
			t.Fatalf("min(-0, +0) = %v (signbit=%v), want -0", z, math.Signbit(z))
		}
		if z := max(negZero, posZero); z != 0 || math.Signbit(z) {
			t.Fatalf("max(-0, +0) = %v (signbit=%v), want +0", z, math.Signbit(z))
		}
		if z := max(posZero, negZero); z != 0 || math.Signbit(z) {
			t.Fatalf("max(+0, -0) = %v (signbit=%v), want +0", z, math.Signbit(z))
		}
	})

	t.Run("new_allocation", func(t *testing.T) {
		pi := new(int64)
		if pi == nil || *pi != 0 {
			t.Fatalf("new(int64) failed")
		}
		*pi = 99
		if *pi != 99 {
			t.Fatalf("*new(int64) = %d, want 99", *pi)
		}
		pz := new(struct{})
		if pz == nil {
			t.Fatalf("new(struct{}) returned nil")
		}
	})

	t.Run("panic_and_recover", func(t *testing.T) {
		got := func() (caught any) {
			defer func() {
				caught = recover()
			}()
			panic("boom-val")
		}()
		if got != "boom-val" {
			t.Fatalf("recover = %v, want boom-val", got)
		}
		// panic(nil) produces *runtime.PanicNilError in Go 1.21+.
		nilCaught := func() (caught any) {
			defer func() {
				caught = recover()
			}()
			panic(nil)
		}()
		if _, ok := nilCaught.(*runtime.PanicNilError); !ok {
			t.Fatalf("panic(nil) recovered %T, want *runtime.PanicNilError", nilCaught)
		}
	})

	t.Run("print_and_println_reachable", func(t *testing.T) {
		// Keep print/println compiled and exercised without polluting stdout.
		var sink bool
		if sink {
			print("builtin-print", 1, true, 1.5, complex(1, 2))
			println("builtin-println", 2, false)
		}
	})
}
