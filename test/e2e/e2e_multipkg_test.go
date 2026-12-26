package e2e

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestE2E_NativeCompileLinkRun_MultiPkg compiles a real 2-package Go module
// (main + calc) using the pure-Go runtime and synthesized entry main, links
// natively via the llgo CLI, executes, and verifies output.
func TestE2E_NativeCompileLinkRun_MultiPkg(t *testing.T) {
	t.Parallel()
	requireClang(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/e2e\n\ngo 1.24\n")
	writeTestFile(t, modDir, "calc/calc.go", `package calc

var InitTrace string

func init() {
	InitTrace = "calc-init"
}

type Op interface {
	Apply(x int) int
}

type Adder struct{ Delta int }

func (a *Adder) Apply(x int) int { return x + a.Delta }

type Scaler struct{ Factor int }

func (s *Scaler) Apply(x int) int { return x * s.Factor }

type Solo interface{ Bonus() int }
type FixedBonus struct{ N int }

func (f *FixedBonus) Bonus() int { return f.N * 2 }

func Fib(n int) int {
	if n <= 1 {
		return n
	}
	return Fib(n-1) + Fib(n-2)
}

func SumSlice(xs []int) int {
	total := 0
	for i := 0; i < len(xs); i++ {
		total += xs[i]
	}
	return total
}

func MakeCounter(start int) func(int) int {
	acc := start
	return func(step int) int {
		acc += step
		return acc
	}
}

func ApplyAll(ops []Op, start int) int {
	v := start
	for i := 0; i < len(ops); i++ {
		v = ops[i].Apply(v)
	}
	return v
}

func ApplySolo(s Solo) int { return s.Bonus() }
`)

	writeTestFile(t, modDir, "main.go", `package main

import "example.com/e2e/calc"

var bootOrder string

func init() {
	bootOrder = calc.InitTrace + "->main-init"
}

func square(x int) int { return x * x }

func main() {
	println("init:", bootOrder)
	println("fib10:", calc.Fib(10))

	s := make([]int, 0, 2)
	for i := 1; i <= 5; i++ {
		s = append(s, i*10)
	}
	cp := make([]int, 3)
	nCopied := copy(cp, s[1:4])
	println("slice:", len(s), cap(s), calc.SumSlice(s), nCopied, calc.SumSlice(cp))

	greeting := "llgo" + "-" + "native"
	bs := []byte(greeting)
	bs[4] = '_'
	mutated := string(bs)
	println("str:", greeting, len(greeting), greeting[0:4] == "llgo", mutated)

	ctr := calc.MakeCounter(10)
	c1 := ctr(5)
	c2 := ctr(7)
	var fn func(int) int = square
	println("closure:", c1, c2, fn(6))

	var solo calc.Solo = &calc.FixedBonus{N: 11}
	ops := make([]calc.Op, 0, 2)
	ops = append(ops, &calc.Adder{Delta: 3})
	ops = append(ops, &calc.Scaler{Factor: 4})
	println("iface:", calc.ApplySolo(solo), calc.ApplyAll(ops, 5))
}
`)

	binPath, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: filepath.Join(t.TempDir(), "e2e-multipkg"),
		Opt:    "-O2",
		GC:     "precise",
		Coro:   "stackless",
	})

	got := runNativeBinary(t, binPath)
	want := strings.Join([]string{
		"init: calc-init->main-init",
		"fib10: 55",
		"slice: 5 8 150 3 90",
		"str: llgo-native 11 true llgo_native",
		"closure: 15 22 36",
		"iface: 22 32",
	}, "\n")
	if got != want {
		t.Fatalf("native output mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// TestRegression_O2DebugReflectShardedBuild reproduces the -O2 -g ShardCGU
// regression ("defined debug subprogram runtime.gcPop has no owning shard") on
// a real program importing reflect whose CGUs are sharded with replicated
// inline runtime helpers attached.
func TestRegression_O2DebugReflectShardedBuild(t *testing.T) {
	t.Parallel()
	requireClang(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/o2dbgreflect\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"reflect"
)

type Sample struct {
	A int
	B string
}

func main() {
	tv := reflect.TypeOf(Sample{A: 7, B: "ok"})
	fmt.Println(tv.Name(), tv.NumField())
}
`)

	binPath, _ := llgoBuild(t, buildOpts{
		Dir:       modDir,
		Output:    filepath.Join(t.TempDir(), "o2dbgreflect"),
		CacheDir:  filepath.Join(t.TempDir(), "cache"),
		Opt:       "-O2",
		DebugInfo: true,
		GC:        "precise",
		Coro:      "stackless",
	})
	if got := strings.TrimSpace(string(runNativeBinaryWithEnv(t, binPath, nil, 15*time.Second))); got != "Sample 2" {
		t.Fatalf("output = %q, want %q", got, "Sample 2")
	}
}
