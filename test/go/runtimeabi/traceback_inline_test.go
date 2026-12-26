package runtimeabi

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/test/go/runtimeabi/inittrace"
)

type traceIface interface{ Ping() }
type traceImpl struct{}

func (*traceImpl) Ping() {}

const runtimeABIPkg = "github.com/xgo-dev/llgo/test/go/runtimeabi"

func inlF(skip int) (uintptr, string, int, bool) {
	return inlG(skip) // line 21
}

func inlG(skip int) (uintptr, string, int, bool) {
	return inlH(skip) // line 25
}

func inlH(skip int) (uintptr, string, int, bool) {
	return runtime.Caller(skip) // line 29
}

//go:noinline
func checkInlineCaller(t *testing.T) {
	t.Helper()
	want := []struct {
		fn   string
		line int
	}{
		{runtimeABIPkg + ".inlH", 29},
		{runtimeABIPkg + ".inlG", 25},
		{runtimeABIPkg + ".inlF", 21},
		{runtimeABIPkg + ".checkInlineCaller", 46},
		{runtimeABIPkg + ".TestTracebackAndInlineFrames", 229},
	}
	for i, w := range want {
		pc, file, line, ok := inlF(i) // line 46
		if !ok {
			t.Fatalf("skip=%d Caller failed", i)
		}
		fn := runtime.FuncForPC(pc)
		if fn == nil || fn.Name() != w.fn {
			gotName := "<nil>"
			if fn != nil {
				gotName = fn.Name()
			}
			t.Fatalf("skip=%d got func %s, want %s", i, gotName, w.fn)
		}
		if line != w.line || !strings.HasSuffix(file, "traceback_inline_test.go") {
			t.Fatalf("skip=%d got %s:%d, want traceback_inline_test.go:%d", i, file, line, w.line)
		}
		flFile, flLine := fn.FileLine(pc)
		if flLine != w.line || !strings.HasSuffix(flFile, "traceback_inline_test.go") {
			t.Fatalf("skip=%d FileLine got %s:%d, want traceback_inline_test.go:%d", i, flFile, flLine, w.line)
		}
	}
}

func checkDeferClosingBrace(t *testing.T) {
	t.Helper()
	var line int
	func() {
		defer func() {
			_, _, line, _ = runtime.Caller(1)
		}()
	}() // line 75
	if line != 75 {
		t.Fatalf("defer closing brace got line %d, want 75", line)
	}
}

func checkMethodNames(t *testing.T) {
	t.Helper()
	var b inittrace.Box
	b.Trigger()
	it := runtime.CallersFrames(b.Callers)
	const subPkg = "github.com/xgo-dev/llgo/test/go/runtimeabi/inittrace"
	f0, more := it.Next()
	if !more || f0.Function != subPkg+".(*Box).Record" {
		t.Fatalf("method f0 = %+v", f0)
	}
	f1, _ := it.Next()
	if f1.Function != subPkg+".(*Box).Trigger" {
		t.Fatalf("method f1 = %+v", f1)
	}
}

func nilPanicker() {
	var p *int
	_ = *p // line 99
}

func checkPanicTraces(t *testing.T) {
	t.Helper()
	// 1. Nil deref in non-defer callee caught by caller's defer.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected nil panic")
			}
			stk := string(debug.Stack())
			if !strings.Contains(stk, runtimeABIPkg+".nilPanicker") || !strings.Contains(stk, "traceback_inline_test.go:99") {
				t.Fatalf("missing nilPanicker:99 in stack:\n%s", stk)
			}
		}()
		nilPanicker()
	}()

	// 2. Direct panic with Caller(2) through runtime.gopanic.
	func() {
		defer func() {
			_, f, l, ok := runtime.Caller(2)
			_ = recover()
			if !ok || !strings.HasSuffix(f, "traceback_inline_test.go") || l != 127 {
				t.Fatalf("direct panic Caller(2) got %s:%d, want traceback_inline_test.go:127", f, l)
			}
		}()
		panic("boom") // line 127
	}()

	// 3. Devirtualized multiline nil interface call.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected iface nil panic")
			}
			stk := string(debug.Stack())
			if !strings.Contains(stk, "traceback_inline_test.go:143") {
				t.Fatalf("missing multiline iface line 143 in stack:\n%s", stk)
			}
		}()
		var v traceIface
		v.
			Ping() // line 143
		v = &traceImpl{}
	}()

	// 4. Nested panic inside defer recovers independently without clobbering outer trace.
	func() {
		defer func() {
			_ = recover()
			func() {
				defer func() { _ = recover() }()
				panic("inner")
			}()
			stk := string(debug.Stack())
			if !strings.Contains(stk, runtimeABIPkg+".nilPanicker") || !strings.Contains(stk, "traceback_inline_test.go:99") {
				t.Fatalf("outer panic stack lost after nested defer panic:\n%s", stk)
			}
		}()
		nilPanicker()
	}()
}

var recurseCallersSink int

//go:noinline
func recurseCallers(t *testing.T, depth int) int {
	if depth > 0 {
		n := recurseCallers(t, depth-1)
		recurseCallersSink ^= depth
		return n
	}
	pcs := make([]uintptr, 128)
	n := runtime.Callers(1, pcs)
	if n <= 64 {
		t.Fatalf("deep stack Callers truncated: got %d frames, want > 64", n)
	}
	it := runtime.CallersFrames(pcs[:n])
	recCount := 0
	for {
		fr, more := it.Next()
		if fr.Function == runtimeABIPkg+".recurseCallers" {
			recCount++
		}
		if !more {
			break
		}
	}
	if recCount < 75 {
		t.Fatalf("deep stack CallersFrames saw %d recurseCallers frames, want >= 75", recCount)
	}
	return n
}

func checkPCLNGCSurvival(t *testing.T) {
	t.Helper()
	pc1, file1, line1, ok1 := runtime.Caller(0)
	if !ok1 || !strings.HasSuffix(file1, "traceback_inline_test.go") || line1 <= 0 {
		t.Fatalf("pre-GC Caller failed: %v %s:%d", ok1, file1, line1)
	}
	fn1 := runtime.FuncForPC(pc1)
	if fn1 == nil || fn1.Name() != runtimeABIPkg+".checkPCLNGCSurvival" {
		t.Fatalf("pre-GC FuncForPC failed: %v", fn1)
	}
	for range 6 {
		junk := make([][]byte, 64)
		for j := range junk {
			junk[j] = make([]byte, 4096)
		}
		_ = junk
		runtime.GC()
	}
	pc2, file2, line2, ok2 := runtime.Caller(0)
	if !ok2 || !strings.HasSuffix(file2, "traceback_inline_test.go") || line2 <= line1 {
		t.Fatalf("post-GC Caller failed: %v %s:%d", ok2, file2, line2)
	}
	fn2 := runtime.FuncForPC(pc1)
	if fn2 == nil || fn2.Name() != runtimeABIPkg+".checkPCLNGCSurvival" {
		t.Fatalf("post-GC FuncForPC(pc1) failed: %v", fn2)
	}
	flFile, flLine := fn2.FileLine(pc1)
	if flFile != file1 || flLine != line1 {
		t.Fatalf("post-GC FileLine mismatch: got %s:%d, want %s:%d", flFile, flLine, file1, line1)
	}
	_ = pc2
}

func TestTracebackAndInlineFrames(t *testing.T) {
	checkInlineCaller(t) // line 229
	if inittrace.InitErr != "" {
		t.Fatalf("package init traceback failed: %s", inittrace.InitErr)
	}
	if !strings.HasPrefix(inittrace.InitTrace, "github.com/xgo-dev/llgo/test/go/runtimeabi/inittrace.captureInit:30->github.com/xgo-dev/llgo/test/go/runtimeabi/inittrace.init:26->runtime.") {
		t.Fatalf("unexpected init trace: %q", inittrace.InitTrace)
	}
	checkDeferClosingBrace(t)
	checkMethodNames(t)
	checkPanicTraces(t)
	_ = recurseCallers(t, 80)
	checkPCLNGCSurvival(t)
	checkRethrowPanicTrace(t)
	checkConcurrentCallers(t)
}

//go:noinline
func rethrowTraceLeaf(ch chan struct{}) {
	<-ch
	panic("rethrow-origin")
}

//go:noinline
func rethrowTraceMid(ch chan struct{}) {
	rethrowTraceLeaf(ch)
}

func checkRethrowPanicTrace(t *testing.T) {
	t.Helper()
	for round := range 3 {
		ch := make(chan struct{})
		done := make(chan string, 1)
		go func() {
			defer func() {
				if r := recover(); r != "rethrow-origin" {
					done <- fmt.Sprintf("bad recover: %v", r)
					return
				}
				done <- string(debug.Stack())
			}()
			rethrowTraceMid(ch)
		}()
		close(ch)
		stk := <-done
		if !strings.Contains(stk, runtimeABIPkg+".rethrowTraceLeaf") {
			t.Fatalf("round %d: rethrow stack lost rethrowTraceLeaf:\n%s", round, stk)
		}
		if strings.Contains(stk, "runtime.ehRethrow") {
			t.Fatalf("round %d: rethrow stack polluted by runtime.ehRethrow:\n%s", round, stk)
		}
	}
}

func checkConcurrentCallers(t *testing.T) {
	t.Helper()
	const workers = 4
	done := make(chan error, workers)
	for range workers {
		go func() {
			var pcs [16]uintptr
			for range 16 {
				pc, file, line, ok := inlF(0)
				if !ok || !strings.HasSuffix(file, "traceback_inline_test.go") || line != 29 || pc == 0 {
					done <- fmt.Errorf("concurrent Caller failed: %v %s:%d", ok, file, line)
					return
				}
				n := runtime.Callers(1, pcs[:])
				it := runtime.CallersFrames(pcs[:n])
				f0, _ := it.Next()
				if f0.Function == "" || f0.Line <= 0 {
					done <- fmt.Errorf("concurrent CallersFrames failed: %+v", f0)
					return
				}
			}
			done <- nil
		}()
	}
	for range workers {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
