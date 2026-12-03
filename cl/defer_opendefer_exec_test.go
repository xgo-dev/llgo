package cl_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/build"
	"github.com/xgo-dev/llgo/internal/optlevel"
)

func TestOpenCodedDeferExecution(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_ROOT", root)
	dir := t.TempDir()
	const source = `package main

import (
	"fmt"
	"sync"
)

var log []string

//go:noinline
func record(s string) { log = append(log, s) }

type Counter struct {
	mu sync.Mutex
	n  int
	m  map[string]int
}

//go:noinline
func (c *Counter) IncAndGet() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	return c.n
}

//go:noinline
func (c *Counter) Lookup(k string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[k]
	return v, ok
}

//go:noinline
func multiReturn(x int) int {
	defer record(fmt.Sprintf("mr:%d", x))
	if x > 0 {
		return x + 10
	}
	return x - 10
}

//go:noinline
func namedClosure(x int) (out int) {
	defer func() { out += 100 }()
	out = x + 5
	return
}

//go:noinline
func panicBetweenTwoDeferAlways(boom bool) {
	defer record("first:1")
	if boom {
		panic("mid-panic")
	}
	defer record("second:2")
}

//go:noinline
func secondDeferPanics() {
	defer record("outer-defer-ran")
	defer func() { panic("defer2-boom") }()
}

//go:noinline
func singleDeferPanics() {
	defer func() { panic("single-defer-boom") }()
}

//go:noinline
func condDeferSurvivesPanic(cond bool, base int) {
	if cond {
		val := base * 7
		defer record(fmt.Sprintf("cond:%d", val))
	}
	panic("after-cond")
}

//go:noinline
func uncheckedDerefStillRunsDefer(p *int) int {
	defer record("deref-defer")
	return *p
}

var rangeSink int

//go:noinline
func rangeIndexNilArrayThenDeref(p *[3]int) [3]int {
	for i := range *p {
		rangeSink += i
	}
	defer record("range-nil-array-mark")
	return *p
}

type bigArr [1024]int

//go:noinline
func largeMakeInterfaceDeferredNilDeref(p *bigArr) any {
	defer record("large-iface-mark")
	return *p
}

type bigZeroStruct struct {
	a [16]int
}

//go:noinline
func structZeroCompareDeferredNilDeref(p *bigZeroStruct) bool {
	defer record("zero-cmp-mark")
	return *p == bigZeroStruct{}
}

//go:noinline
func stringConcatThreePanicRunsDefer(s string) string {
	defer record("string-concat-mark")
	return s + s + s
}

//go:noinline
func loopInterleaveOrdinary() {
	for i := 1; i <= 2; i++ {
		defer record(fmt.Sprintf("%d", i))
	}
	defer record("3")
	for i := 4; i <= 5; i++ {
		defer record(fmt.Sprintf("%d", i))
	}
}

//go:noinline
func recordMidZeroArg() {
	record("mid")
}

//go:noinline
func loopInterleaveZeroArgAndBeforeAfter(midCond, boomInMid bool) {
	defer record("0")
	for i := 1; i <= 2; i++ {
		defer record(fmt.Sprintf("%d", i))
	}
	defer recordMidZeroArg()
	if midCond {
		defer func() {
			record("c3")
			if boomInMid {
				panic("mid-defer-boom")
			}
		}()
	}
	for i := 4; i <= 5; i++ {
		defer record(fmt.Sprintf("%d", i))
	}
	defer record("6")
}

func seqPair(a, b int) func(func(int) bool) {
	return func(yield func(int) bool) {
		if !yield(a) {
			return
		}
		yield(b)
	}
}

//go:noinline
func rangeOverFuncInterleave() {
	defer record("0")
	for x := range seqPair(1, 2) {
		defer record(fmt.Sprintf("%d", x))
	}
	defer record("3")
	for y := range seqPair(4, 5) {
		defer record(fmt.Sprintf("%d", y))
	}
	defer record("6")
}

//go:noinline
func manySequentialThenConditional(cond bool) int {
	n := 0
	rec := func(id int) {
		n++
		record(fmt.Sprintf("%d", id))
	}
	defer rec(1)
	defer rec(2)
	defer rec(3)
	defer rec(4)
	defer rec(5)
	defer rec(6)
	defer rec(7)
	defer rec(8)
	defer rec(9)
	defer rec(10)
	defer rec(11)
	defer rec(12)
	defer rec(13)
	defer rec(14)
	defer rec(15)
	defer rec(16)
	defer rec(17)
	defer rec(18)
	defer rec(19)
	defer rec(20)
	defer rec(21)
	defer rec(22)
	defer rec(23)
	defer rec(24)
	defer rec(25)
	defer rec(26)
	defer rec(27)
	defer rec(28)
	defer rec(29)
	defer rec(30)
	defer rec(31)
	defer rec(32)
	defer rec(33)
	defer rec(34)
	defer rec(35)
	defer rec(36)
	defer rec(37)
	defer rec(38)
	defer rec(39)
	defer rec(40)
	defer rec(41)
	defer rec(42)
	defer rec(43)
	defer rec(44)
	defer rec(45)
	defer rec(46)
	defer rec(47)
	defer rec(48)
	defer rec(49)
	defer rec(50)
	defer rec(51)
	defer rec(52)
	defer rec(53)
	defer rec(54)
	defer rec(55)
	defer rec(56)
	defer rec(57)
	defer rec(58)
	defer rec(59)
	defer rec(60)
	defer rec(61)
	defer rec(62)
	defer rec(63)
	defer rec(64)
	defer rec(65)
	if cond {
		defer rec(66)
	}
	defer rec(67)
	return n
}

func joinLog() string {
	out := ""
	for i, s := range log {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

func stringsContains(s, sub string) bool {
	if len(sub) == 0 {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func catch(fn func()) (caught any) {
	defer func() { caught = recover() }()
	fn()
	return nil
}

func main() {
	c := &Counter{m: map[string]int{"a": 42}}
	if got := c.IncAndGet(); got != 1 {
		panic(fmt.Sprintf("IncAndGet #1 = %d", got))
	}
	if got := c.IncAndGet(); got != 2 {
		panic(fmt.Sprintf("IncAndGet #2 = %d", got))
	}
	if v, ok := c.Lookup("a"); !ok || v != 42 {
		panic(fmt.Sprintf("Lookup(a) = %d, %v", v, ok))
	}
	// Nil receiver must panic before registering defer c.mu.Unlock().
	var nilC *Counter
	if r := catch(func() { _ = nilC.IncAndGet() }); r == nil {
		panic("expected nil receiver panic")
	}

	if got := multiReturn(3); got != 13 {
		panic(fmt.Sprintf("multiReturn(3) = %d", got))
	}
	if got := multiReturn(-3); got != -13 {
		panic(fmt.Sprintf("multiReturn(-3) = %d", got))
	}
	if got := namedClosure(7); got != 112 {
		panic(fmt.Sprintf("namedClosure(7) = %d", got))
	}

	// Panic between two DeferAlways: only first:1 must run!
	log = nil
	if r := catch(func() { panicBetweenTwoDeferAlways(true) }); r != "mid-panic" {
		panic(fmt.Sprintf("mid-panic = %v", r))
	}
	if len(log) != 1 || log[0] != "first:1" {
		panic(fmt.Sprintf("panicBetweenTwoDeferAlways(true) log = %v", log))
	}
	log = nil
	panicBetweenTwoDeferAlways(false)
	if len(log) != 2 || log[0] != "second:2" || log[1] != "first:1" {
		panic(fmt.Sprintf("panicBetweenTwoDeferAlways(false) log = %v", log))
	}

	// Panic inside second defer must still run first defer!
	log = nil
	if r := catch(secondDeferPanics); r != "defer2-boom" {
		panic(fmt.Sprintf("secondDeferPanics = %v", r))
	}
	if len(log) != 1 || log[0] != "outer-defer-ran" {
		panic(fmt.Sprintf("secondDeferPanics log = %v", log))
	}

	// Panic inside single noSetjmp defer must unwind cleanly to caller's recover!
	if r := catch(singleDeferPanics); r != "single-defer-boom" {
		panic(fmt.Sprintf("singleDeferPanics = %v", r))
	}

	// Conditional defer arg computed after sigsetjmp must survive siglongjmp at -O2!
	log = nil
	if r := catch(func() { condDeferSurvivesPanic(true, 6) }); r != "after-cond" {
		panic(fmt.Sprintf("condDeferSurvivesPanic = %v", r))
	}
	if len(log) != 1 || log[0] != "cond:42" {
		panic(fmt.Sprintf("condDeferSurvivesPanic log = %v", log))
	}

	// Unchecked nil deref after defer must retain setjmp and still run defer!
	log = nil
	if r := catch(func() { _ = uncheckedDerefStillRunsDefer(nil) }); r == nil {
		panic("expected nil deref panic")
	}
	if len(log) != 1 || log[0] != "deref-defer" {
		panic(fmt.Sprintf("uncheckedDerefStillRunsDefer log = %v", log))
	}

	// P1: Single-index range over nil *[3]int does not dereference p; defer must
	// still run when the subsequent *p panics at both -O0 and -O2.
	log = nil
	if r := catch(func() { _ = rangeIndexNilArrayThenDeref(nil) }); r == nil {
		panic("expected nil array deref panic after range")
	}
	if len(log) != 1 || log[0] != "range-nil-array-mark" {
		panic(fmt.Sprintf("rangeIndexNilArrayThenDeref log = %v, want [range-nil-array-mark]", log))
	}

	// Sibling deferred-deref cases: large MakeInterface & struct zero-compare
	// elide the *p load before defer and perform the nil deref after defer.
	log = nil
	if r := catch(func() { _ = largeMakeInterfaceDeferredNilDeref(nil) }); r == nil {
		panic("expected nil deref panic in large MakeInterface")
	}
	if len(log) != 1 || log[0] != "large-iface-mark" {
		panic(fmt.Sprintf("largeMakeInterfaceDeferredNilDeref log = %v, want [large-iface-mark]", log))
	}

	log = nil
	if r := catch(func() { _ = structZeroCompareDeferredNilDeref(nil) }); r == nil {
		panic("expected nil deref panic in struct zero compare")
	}
	if len(log) != 1 || log[0] != "zero-cmp-mark" {
		panic(fmt.Sprintf("structZeroCompareDeferredNilDeref log = %v, want [zero-cmp-mark]", log))
	}

	// P1: String concatenation can panic with "string concat length out of range";
	// defer must still execute at both -O0 and -O2. The test build overlays
	// stringConcatMaxAlloc to 1 MiB so ordinary 512 KiB storage triggers it portably.
	chunk := string(make([]byte, 512<<10))
	log = nil
	if r := catch(func() { _ = stringConcatThreePanicRunsDefer(chunk) }); r == nil || !stringsContains(fmt.Sprint(r), "string concat length out of range") {
		panic(fmt.Sprintf("stringConcatThreePanicRunsDefer panic = %v", r))
	}
	if len(log) != 1 || log[0] != "string-concat-mark" {
		panic(fmt.Sprintf("stringConcatThreePanicRunsDefer log = %v, want [string-concat-mark]", log))
	}

	// P1-1: Two loops interleaved with an ordinary defer must preserve exact LIFO (54321).
	log = nil
	loopInterleaveOrdinary()
	if got := joinLog(); got != "5,4,3,2,1" {
		panic(fmt.Sprintf("loopInterleaveOrdinary = %s, want 5,4,3,2,1", got))
	}

	// P1-1 variants: pre-loop defer, zero-arg mid defer, conditional mid defer, post-loop defer, and panic mid-drain.
	log = nil
	loopInterleaveZeroArgAndBeforeAfter(true, false)
	if got := joinLog(); got != "6,5,4,c3,mid,2,1,0" {
		panic(fmt.Sprintf("loopInterleaveZeroArgAndBeforeAfter(true,false) = %s, want 6,5,4,c3,mid,2,1,0", got))
	}
	log = nil
	loopInterleaveZeroArgAndBeforeAfter(false, false)
	if got := joinLog(); got != "6,5,4,mid,2,1,0" {
		panic(fmt.Sprintf("loopInterleaveZeroArgAndBeforeAfter(false,false) = %s, want 6,5,4,mid,2,1,0", got))
	}
	log = nil
	if r := catch(func() { loopInterleaveZeroArgAndBeforeAfter(true, true) }); r != "mid-defer-boom" {
		panic(fmt.Sprintf("loopInterleaveZeroArgAndBeforeAfter panic = %v", r))
	}
	if got := joinLog(); got != "6,5,4,c3,mid,2,1,0" {
		panic(fmt.Sprintf("loopInterleaveZeroArgAndBeforeAfter(true,true) = %s, want 6,5,4,c3,mid,2,1,0", got))
	}

	// Range-over-func interleaved with ordinary defers.
	log = nil
	rangeOverFuncInterleave()
	if got := joinLog(); got != "6,5,4,3,2,1,0" {
		panic(fmt.Sprintf("rangeOverFuncInterleave = %s, want 6,5,4,3,2,1,0", got))
	}

	// P1-2: 65 sequential defers + 1 conditional defer + 1 trailing sequential defer.
	log = nil
	_ = manySequentialThenConditional(true)
	if len(log) != 67 {
		panic(fmt.Sprintf("manySequentialThenConditional(true) len = %d, want 67", len(log)))
	}
	for i := 0; i < 67; i++ {
		want := fmt.Sprintf("%d", 67-i)
		if log[i] != want {
			panic(fmt.Sprintf("manySequentialThenConditional(true)[%d] = %s, want %s", i, log[i], want))
		}
	}
	log = nil
	_ = manySequentialThenConditional(false)
	if len(log) != 66 {
		panic(fmt.Sprintf("manySequentialThenConditional(false) len = %d, want 66", len(log)))
	}
	if log[0] != "67" || log[1] != "65" || log[65] != "1" {
		panic(fmt.Sprintf("manySequentialThenConditional(false) head/tail = %s,%s..%s", log[0], log[1], log[65]))
	}

	println("opendefer-ok")
}
`
	for name, text := range map[string]string{
		"go.mod": "module opendeferexec\n\ngo 1.27.0\n", "main.go": source,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	concatLimitOverlay := map[string][]byte{
		filepath.Join(root, "runtime", "internal", "runtime", "string_concat_limit_default.go"): []byte("//go:build !wasm || llgo.wasm.emscripten.memory64\n\npackage runtime\n\nconst stringConcatMaxAlloc = 1 << 20\n"),
		filepath.Join(root, "runtime", "internal", "runtime", "string_concat_limit_wasm32.go"):  []byte("//go:build wasm && !llgo.wasm.emscripten.memory64\n\npackage runtime\n\nconst stringConcatMaxAlloc = 1 << 20\n"),
	}
	for _, opt := range []optlevel.Level{optlevel.O0, optlevel.O2} {
		t.Run(opt.String(), func(t *testing.T) {
			conf := build.NewDefaultConf(build.ModeBuild)
			conf.OptLevel = opt
			conf.Overlay = concatLimitOverlay
			conf.OutFile = filepath.Join(dir, "opendefer-"+opt.String())
			if runtime.GOOS == "windows" {
				conf.OutFile += ".exe"
			}
			if _, err := build.Build(build.Invocation{Args: []string{"."}, Config: conf, Dir: dir}); err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), conf.OutFile).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "opendefer-ok" {
				t.Fatalf("opendefer execution (%s): %v\n%s", opt, err, out)
			}
		})
	}
}
