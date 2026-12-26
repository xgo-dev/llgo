/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package defersemantics_test

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

func catchSemanticsPanic(f func()) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(interface{ Error() string }); ok {
				msg = e.Error()
			} else {
				msg = fmt.Sprint(r)
			}
		}
	}()
	f()
	return ""
}

func TestCompilerPrintFloatAndComplexShortest(t *testing.T) {
	const helperEnv = "LLGO_TEST_PRINT_FLOAT_SHORTEST"
	if os.Getenv(helperEnv) == "1" {
		posZero := 0.0
		negZero := -posZero
		posInf := 1.0 / posZero
		negInf := -1.0 / posZero
		nanVal := posZero / posZero
		println("F64:", 1.5, negZero, 8.0, 9.0, 0.1, 1e-5, 1e20, nanVal, posInf, negInf)
		println("F32:", float32(1.5), float32(0.1), float32(negZero), float32(nanVal), float32(posInf), float32(negInf))
		println("C128:", complex(1.5, 2.5), complex(1.0, -2.0))
		println("C64:", complex(float32(0.5), float32(-0.25)))
		return
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestCompilerPrintFloatAndComplexShortest$")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("print helper failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	got := stderr.String()
	for _, want := range []string{
		"F64: 1.5 -0 8 9 0.1 1e-05 1e+20 NaN +Inf -Inf",
		"F32: 1.5 0.1 -0 NaN +Inf -Inf",
		"C128: (1.5+2.5i) (1-2i)",
		"C64: (0.5-0.25i)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing expected print output %q in:\n%s", want, got)
		}
	}
}

func TestCompilerBoundsAndMapUnhashableKeyPanics(t *testing.T) {
	s := []int{10, 20, 30}
	var a [3]int
	str := "abc"
	neg := -1
	hi := 5
	uBig := ^uint(0)
	lo2 := 2
	hi1 := 1

	boundsCases := []struct {
		name string
		fn   func()
		want string
	}{
		{"idx-neg", func() { _ = s[neg] }, "runtime error: index out of range [-1]"},
		{"idx-hi", func() { _ = s[hi] }, "runtime error: index out of range [5] with length 3"},
		{"idx-u", func() { _ = s[uBig] }, "runtime error: index out of range [" + strconv.FormatUint(uint64(uBig), 10) + "] with length 3"},
		{"sl-cap", func() { _ = s[:hi] }, "runtime error: slice bounds out of range [:5] with capacity 3"},
		{"sl-order", func() { _ = s[lo2:hi1] }, "runtime error: slice bounds out of range [2:1]"},
		{"arr-len", func() { _ = a[:hi] }, "runtime error: slice bounds out of range [:5] with length 3"},
		{"str-len", func() { _ = str[:hi] }, "runtime error: slice bounds out of range [:5] with length 3"},
		{"sl3-cap", func() { _ = s[0:1:hi] }, "runtime error: slice bounds out of range [::5] with capacity 3"},
		{"arr3-len", func() { _ = a[0:1:hi] }, "runtime error: slice bounds out of range [::5] with length 3"},
	}
	for _, tc := range boundsCases {
		if got := catchSemanticsPanic(tc.fn); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	type keyStruct struct {
		_ int
		x any
	}
	var nilMap map[any]int
	emptyMap := make(map[any]int)
	nonEmpty := map[any]int{1: 10}
	structMap := make(map[keyStruct]int)
	arrMap := make(map[[1]any]int)
	var badKey any = []int{1}

	mapCases := []struct {
		name string
		fn   func()
	}{
		{"nil-get", func() { _ = nilMap[badKey] }},
		{"nil-del", func() { delete(nilMap, badKey) }},
		{"empty-get", func() { _ = emptyMap[badKey] }},
		{"empty-del", func() { delete(emptyMap, badKey) }},
		{"empty-set", func() { emptyMap[badKey] = 1 }},
		{"nonempty-get", func() { _ = nonEmpty[badKey] }},
		{"struct-get", func() { _ = structMap[keyStruct{x: badKey}] }},
		{"arr-get", func() { _ = arrMap[[1]any{badKey}] }},
	}
	for _, tc := range mapCases {
		if msg := catchSemanticsPanic(tc.fn); msg == "" {
			t.Fatalf("expected unhashable key panic for %s", tc.name)
		}
	}
}

func semanticsYieldRange(n int) func(func(int) bool) {
	return func(yield func(int) bool) {
		for i := 1; i <= n; i++ {
			if !yield(i) {
				return
			}
		}
	}
}

func semanticsYieldPanic(yield func(int) bool) {
	if !yield(1) {
		return
	}
	panic("yield-stop")
}

type semanticsCloser interface{ Close() }

func TestCompilerDynamicLoopAndRangeFuncDefers(t *testing.T) {
	var order []int
	func() {
		for i := 0; i < 6; i++ {
			defer func(v int) { order = append(order, v) }(i)
		}
	}()
	if want := []int{5, 4, 3, 2, 1, 0}; !reflect.DeepEqual(order, want) {
		t.Fatalf("loop defer order = %v, want %v", order, want)
	}

	var many []int
	func() {
		for i := 0; i < 70; i++ {
			defer func(v int) { many = append(many, v) }(i)
		}
	}()
	if len(many) != 70 || many[0] != 69 || many[69] != 0 {
		t.Fatalf("70 loop defers got len=%d first=%v last=%v", len(many), many[0], many[len(many)-1])
	}

	m := map[int]bool{}
	func() {
		for i := 0; i < 4; i++ {
			m[i] = true
			defer delete(m, i)
		}
		defer func() {
			if len(m) != 4 {
				t.Errorf("delete ran too early: len=%d", len(m))
			}
		}()
	}()
	if len(m) != 0 {
		t.Fatalf("deferred deletes did not clear map: len=%d", len(m))
	}

	var got []int
	func() {
		defer func() { got = append(got, -1) }()
		for i := range semanticsYieldRange(2) {
			for j := range semanticsYieldRange(2) {
				defer func(x int) { got = append(got, x) }(i*10 + j)
			}
			defer func(x int) { got = append(got, x) }(i)
		}
		defer func() { got = append(got, -2) }()
	}()
	if want := []int{-2, 2, 22, 21, 1, 12, 11, -1}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rangefunc defer order = %v, want %v", got, want)
	}

	recovered := false
	func() {
		for range semanticsYieldPanic {
			defer func() {
				if r := recover(); r != nil {
					recovered = true
				}
			}()
		}
		panic("unreachable")
	}()
	if !recovered {
		t.Fatal("rangefunc defer recover failed")
	}

	reached := false
	msg := catchSemanticsPanic(func() {
		var c semanticsCloser
		defer c.Close()
		reached = true
	})
	if msg == "" || reached {
		t.Fatalf("nil interface defer must panic eagerly: msg=%q reached=%v", msg, reached)
	}
}

type semanticsLeaf struct{ v int }

//go:noinline
func (*semanticsLeaf) Hit(int) {}

type semanticsOuter struct {
	pad int
	semanticsLeaf
}

func TestCompilerReceiverNilAndMultiValBuiltins(t *testing.T) {
	trace := ""
	arg := func() int { trace += "arg;"; return 1 }
	var u *semanticsOuter
	if msg := catchSemanticsPanic(func() { defer (*semanticsOuter).Hit(u, arg()); trace += "reg;" }); msg == "" || trace != "arg;reg;" {
		t.Fatalf("promoted method expr defer: msg=%q trace=%q", msg, trace)
	}
	trace = ""
	if msg := catchSemanticsPanic(func() { defer u.Hit(arg()); trace += "reg;" }); msg == "" || trace != "arg;" {
		t.Fatalf("promoted method val defer: msg=%q trace=%q", msg, trace)
	}

	pairC := func() ([]byte, []byte) { return make([]byte, 2), []byte("ok") }
	pairX := func() (float64, float64) { return 3, 4 }
	if n := copy(pairC()); n != 2 {
		t.Fatalf("copy multi-val failed: %d", n)
	}
	if c := complex(pairX()); real(c) != 3 || imag(c) != 4 {
		t.Fatalf("complex multi-val failed: %v", c)
	}
	defer copy(pairC())
}

type semanticsBlankRec struct {
	A int
	_ int
	B int
}

type semanticsGenOff[T any] struct {
	A int
	B T
}

func (g *semanticsGenOff[T]) Off() uintptr { return unsafe.Offsetof(g.B) }

func semanticsComplexZero[T float32 | float64]() T { return T(0i) }

type semanticsRecSlice []semanticsRecSlice

//go:noinline
func semanticsEscapedZero() *[0]int { return new([0]int) }

func TestCompilerMakeSliceNilArraySliceCapAndFloatConv(t *testing.T) {
	big := math.MaxInt / 2
	if m := catchSemanticsPanic(func() { _ = append([]int{1}, make([]int, big)...) }); !strings.Contains(m, "len out of range") {
		t.Fatalf("makeslice len msg = %q", m)
	}
	if m := catchSemanticsPanic(func() { _ = make([]int, 0, big) }); !strings.Contains(m, "cap out of range") {
		t.Fatalf("makeslice cap msg = %q", m)
	}

	var nilArr *[4]int
	getNil := func() *[4]int { return nil }
	cnt := len(*nilArr) + cap(*nilArr)
	for i, _ := range nilArr {
		cnt += i
	}
	for range *nilArr {
		cnt++
	}
	if cnt != 18 {
		t.Fatalf("nil array len/cap/range count = %d, want 18", cnt)
	}
	if catchSemanticsPanic(func() { _ = len(*getNil()) }) == "" {
		t.Fatal("len(*getNil()) must panic")
	}
	if catchSemanticsPanic(func() {
		for range *getNil() {
		}
	}) == "" {
		t.Fatal("range *getNil() must panic")
	}

	a := [4]int{1, 2, 3, 4}
	sl := a[4:4:4]
	if unsafe.SliceData(sl) != &a[0] {
		t.Fatal("cap==0 slice base pointer was not clamped")
	}
	if []byte("") == nil {
		t.Fatal(`[]byte("") must be non-nil`)
	}
	emptyStr := ""
	if []byte(emptyStr) == nil {
		t.Fatal(`[]byte(emptyStr) must be non-nil`)
	}
	z1, z2 := semanticsEscapedZero(), semanticsEscapedZero()
	if z1 != z2 {
		t.Fatalf("escaped new([0]int) must share zero-size base address: %p != %p", z1, z2)
	}

	br := semanticsBlankRec{1, 99, 2}
	if br.A != 1 || br.B != 2 {
		t.Fatalf("blank struct mismatch: %+v", br)
	}
	if semanticsComplexZero[float64]() != 0 || semanticsComplexZero[float32]() != 0 {
		t.Fatal("complexZero mismatch")
	}
	var rs semanticsRecSlice
	rs = append(rs, rs)
	if len(rs) != 1 {
		t.Fatalf("recursive slice self-append len = %d", len(rs))
	}
	var goff semanticsGenOff[int64]
	if want := unsafe.Alignof(int64(0)); goff.Off() != want {
		t.Fatalf("generic Offsetof = %d, want %d", goff.Off(), want)
	}

	callPair := func(p, q func() struct{}) bool { return p() == q() }
	if catchSemanticsPanic(func() { _ = callPair(nil, nil) }) == "" {
		t.Fatal("indirect nil call must panic")
	}

	if runtime.GOARCH == "arm64" {
		fNeg := float64(-1.0)
		fInf := 1.0 / (fNeg + 1.0)
		fBig := float32(2147487744.0)
		if uint32(fNeg) != 0xffffffff || uint64(fNeg) != 0 || int32(fInf) != 0x7fffffff || uint8(fBig) != 255 {
			t.Fatalf("saturating float->int mismatch: u32=%#x u64=%#x i32=%#x u8=%d",
				uint32(fNeg), uint64(fNeg), int32(fInf), uint8(fBig))
		}
	}
}
