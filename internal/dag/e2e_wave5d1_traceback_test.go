package dag_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
)

// TestE2E_Wave5D1_TracebackAndInlineFrames validates runtime.Caller,
// runtime.Callers, runtime.CallersFrames, runtime.FuncForPC, Func.FileLine,
// runtime.Stack, //line directives, inline frame expansion, Go symbol naming,
// init() tracebacks, and panic-in-defer stack splicing across -O0, -O2, -g,
// and stripped (-s -w) native builds.
func TestE2E_Wave5D1_TracebackAndInlineFrames(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	if spec.GOOS != "darwin" && spec.GOOS != "linux" {
		t.Skip("Wave-5D1 native traceback E2E requires DWARF unwinder on darwin or linux")
	}

	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/wave5d1\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	subDir := filepath.Join(modDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	subSrc := `package sub

import (
	"fmt"
	"runtime"
	"strings"
)

type Box struct {
	Callers []uintptr
}

func (b *Box) Record(delta int) {
	b.Callers = make([]uintptr, 16)
	n := runtime.Callers(1, b.Callers)
	b.Callers = b.Callers[:n]
}

func (b *Box) Trigger() {
	b.Record(-1)
}

var InitTrace string

var initAnchor = captureInit() // line 25

func captureInit() int {
	var pcs [8]uintptr
	n := runtime.Callers(1, pcs[:]) // line 29
	it := runtime.CallersFrames(pcs[:n])
	f0, more := it.Next()
	if !more || f0.Function != "example.com/wave5d1/sub.captureInit" || !strings.HasSuffix(f0.File, "sub.go") || f0.Line != 29 {
		panic(fmt.Sprintf("bad init f0: %+v", f0))
	}
	f1, more := it.Next()
	if !more || f1.Function != "example.com/wave5d1/sub.init" || !strings.HasSuffix(f1.File, "sub.go") || f1.Line != 25 {
		panic(fmt.Sprintf("bad init f1: %+v", f1))
	}
	f2, _ := it.Next()
	if !strings.HasPrefix(f2.Function, "runtime.") {
		panic(fmt.Sprintf("bad init f2: %+v", f2))
	}
	InitTrace = fmt.Sprintf("%s:%d->%s:%d->%s", f0.Function, f0.Line, f1.Function, f1.Line, f2.Function)
	return 1
}
`
	if err := os.WriteFile(filepath.Join(subDir, "sub.go"), []byte(subSrc), 0o600); err != nil {
		t.Fatalf("write sub.go: %v", err)
	}

	mainSrc := `package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"

	"example.com/wave5d1/sub"
)

type Iface interface{ Ping() }
type Impl struct{}

func (*Impl) Ping() {}

func inlF(skip int) (uintptr, string, int, bool) {
	return inlG(skip) // line 18
}

func inlG(skip int) (uintptr, string, int, bool) {
	return inlH(skip) // line 22
}

func inlH(skip int) (uintptr, string, int, bool) {
	return runtime.Caller(skip) // line 26
}

//go:noinline
func checkInlineCaller() {
	want := []struct {
		fn   string
		line int
	}{
		{"main.inlH", 26},
		{"main.inlG", 22},
		{"main.inlF", 18},
		{"main.checkInlineCaller", 44},
		{"main.main", 183},
		{"runtime.main", -1},
		{"runtime.goexit", -1},
	}
	for i, w := range want {
		pc, file, line, ok := inlF(i) // line 44
		if !ok {
			panic(fmt.Sprintf("skip=%d Caller failed", i))
		}
		fn := runtime.FuncForPC(pc)
		if fn == nil || fn.Name() != w.fn {
			panic(fmt.Sprintf("skip=%d got func %v, want %s", i, fn, w.fn))
		}
		if w.line >= 0 {
			if line != w.line || !strings.HasSuffix(file, "main.go") {
				panic(fmt.Sprintf("skip=%d got %s:%d, want main.go:%d", i, file, line, w.line))
			}
			flFile, flLine := fn.FileLine(pc)
			if flLine != w.line || !strings.HasSuffix(flFile, "main.go") {
				panic(fmt.Sprintf("skip=%d FileLine got %s:%d, want main.go:%d", i, flFile, flLine, w.line))
			}
		}
	}
}

func checkLineDir(wantFile string, wantLine int) {
	_, f, l, ok := runtime.Caller(1)
	if !ok {
		panic("Caller(1) failed")
	}
	wantSuffix := "/" + strings.TrimPrefix(wantFile, "/")
	if (f != wantFile && !strings.HasSuffix(f, wantSuffix)) || l != wantLine {
		panic(fmt.Sprintf("line directive got %s:%d, want %s:%d", f, l, wantFile, wantLine))
	}
}

func testLineDirectives() {
//line :1
	checkLineDir("??", 1)
//line /virtual/path.go:123
	checkLineDir("/virtual/path.go", 123)
//line c:/win/file.go:456
	checkLineDir("c:/win/file.go", 456)
/*line :77:5*/ checkLineDir("c:/win/file.go", 77)
}

//line main.go:90
func testDeferClosingBrace() {
	var line int
	func() {
		defer func() {
			_, _, line, _ = runtime.Caller(1)
		}()
	}() // line 96
	if line != 96 {
		panic(fmt.Sprintf("defer closing brace got line %d, want 96", line))
	}
}

func testMethodNames() {
	var b sub.Box
	b.Trigger()
	it := runtime.CallersFrames(b.Callers)
	f0, more := it.Next()
	if !more || f0.Function != "example.com/wave5d1/sub.(*Box).Record" {
		panic(fmt.Sprintf("method f0 = %+v", f0))
	}
	f1, _ := it.Next()
	if f1.Function != "example.com/wave5d1/sub.(*Box).Trigger" {
		panic(fmt.Sprintf("method f1 = %+v", f1))
	}
}

func nilPanicker() {
	var p *int
	_ = *p // line 118
}

func testPanicTraces() {
	// 1. Nil deref in non-defer callee caught by caller's defer.
	func() {
		defer func() {
			if recover() == nil {
				panic("expected nil panic")
			}
			stk := string(debug.Stack())
			if !strings.Contains(stk, "main.nilPanicker") || !strings.Contains(stk, "main.go:118") {
				panic("missing nilPanicker:118 in stack:\n" + stk)
			}
		}()
		nilPanicker()
	}()

	// 2. Direct panic with Caller(2) through runtime.gopanic.
	func() {
		defer func() {
			_, f, l, ok := runtime.Caller(2)
			_ = recover()
			if !ok || !strings.HasSuffix(f, "main.go") || l != 145 {
				panic(fmt.Sprintf("direct panic Caller(2) got %s:%d, want main.go:145", f, l))
			}
		}()
		panic("boom") // line 145
	}()

	// 3. Devirtualized multiline nil interface call.
	func() {
		defer func() {
			if recover() == nil {
				panic("expected iface nil panic")
			}
			stk := string(debug.Stack())
			if !strings.Contains(stk, "main.go:161") {
				panic("missing multiline iface line 161 in stack:\n" + stk)
			}
		}()
		var v Iface
		v.
			Ping() // line 161
		v = &Impl{}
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
			if !strings.Contains(stk, "main.nilPanicker") || !strings.Contains(stk, "main.go:118") {
				panic("outer panic stack lost after nested defer panic:\n" + stk)
			}
		}()
		nilPanicker()
	}()
}

func main() {
	checkInlineCaller() // line 183
	testLineDirectives()
	testDeferClosingBrace()
	testMethodNames()
	testPanicTraces()
	testDeepStack()
	testPCLNGCSurvival()
	testRethrowPanicTrace()
	testConcurrentCallers()
	fmt.Println("OK", sub.InitTrace)
}

//go:noinline
func recurseCallers(depth int) int {
	if depth > 0 {
		return recurseCallers(depth - 1)
	}
	pcs := make([]uintptr, 128)
	n := runtime.Callers(1, pcs)
	if n <= 64 {
		panic(fmt.Sprintf("deep stack Callers truncated: got %d frames, want > 64", n))
	}
	it := runtime.CallersFrames(pcs[:n])
	recCount := 0
	for {
		fr, more := it.Next()
		if fr.Function == "main.recurseCallers" {
			recCount++
		}
		if !more {
			break
		}
	}
	if recCount < 75 {
		panic(fmt.Sprintf("deep stack CallersFrames saw %d recurseCallers frames, want >= 75", recCount))
	}
	return n
}

func testDeepStack() {
	_ = recurseCallers(80)
}

func testPCLNGCSurvival() {
	pc1, file1, line1, ok1 := runtime.Caller(0)
	if !ok1 || !strings.HasSuffix(file1, "main.go") || line1 <= 0 {
		panic(fmt.Sprintf("pre-GC Caller failed: %v %s:%d", ok1, file1, line1))
	}
	fn1 := runtime.FuncForPC(pc1)
	if fn1 == nil || fn1.Name() != "main.testPCLNGCSurvival" {
		panic(fmt.Sprintf("pre-GC FuncForPC failed: %v", fn1))
	}
	for i := 0; i < 6; i++ {
		junk := make([][]byte, 64)
		for j := range junk {
			junk[j] = make([]byte, 4096)
		}
		_ = junk
		runtime.GC()
	}
	pc2, file2, line2, ok2 := runtime.Caller(0)
	if !ok2 || !strings.HasSuffix(file2, "main.go") || line2 <= line1 {
		panic(fmt.Sprintf("post-GC Caller failed: %v %s:%d", ok2, file2, line2))
	}
	fn2 := runtime.FuncForPC(pc1)
	if fn2 == nil || fn2.Name() != "main.testPCLNGCSurvival" {
		panic(fmt.Sprintf("post-GC FuncForPC(pc1) failed: %v", fn2))
	}
	flFile, flLine := fn2.FileLine(pc1)
	if flFile != file1 || flLine != line1 {
		panic(fmt.Sprintf("post-GC FileLine mismatch: got %s:%d, want %s:%d", flFile, flLine, file1, line1))
	}
	_ = pc2
}

//go:noinline
func rethrowLeaf(ch chan struct{}) {
	<-ch
	panic("rethrow-origin")
}

//go:noinline
func rethrowMid(ch chan struct{}) {
	rethrowLeaf(ch)
}

func testRethrowPanicTrace() {
	// Exercise coroutine suspension + unwind rethrow across ancestor $resume frames
	// and verify the original panic site (rethrowLeaf) is preserved, not overwritten.
	for round := 0; round < 3; round++ {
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
			rethrowMid(ch)
		}()
		close(ch)
		stk := <-done
		if !strings.Contains(stk, "main.rethrowLeaf") {
			panic(fmt.Sprintf("round %d: rethrow stack lost main.rethrowLeaf:\n%s", round, stk))
		}
		if strings.Contains(stk, "runtime.ehRethrow") {
			panic(fmt.Sprintf("round %d: rethrow stack polluted by runtime.ehRethrow:\n%s", round, stk))
		}
	}
}

func testConcurrentCallers() {
	const workers = 4
	done := make(chan struct{}, workers)
	for w := 0; w < workers; w++ {
		go func() {
			var pcs [16]uintptr
			for i := 0; i < 16; i++ {
				pc, file, line, ok := inlF(0)
				if !ok || !strings.HasSuffix(file, "main.go") || line != 26 || pc == 0 {
					panic(fmt.Sprintf("concurrent Caller failed: %v %s:%d", ok, file, line))
				}
				n := runtime.Callers(1, pcs[:])
				it := runtime.CallersFrames(pcs[:n])
				f0, _ := it.Next()
				if f0.Function == "" || f0.Line <= 0 {
					panic(fmt.Sprintf("concurrent CallersFrames failed: %+v", f0))
				}
			}
			done <- struct{}{}
		}()
	}
	for w := 0; w < workers; w++ {
		<-done
	}
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(mainSrc), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:  be,
		CacheDir: sharedE2ECache(t),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	modes := []struct {
		name      string
		opt       build.OptLevel
		debugInfo bool
		ldflags   []string
	}{
		{"O0_no_g", build.OptO0, false, nil},
		{"O2_no_g", build.OptO2, false, nil},
		{"O2_with_g", build.OptO2, true, nil},
		{"O2_stripped", build.OptO2, false, []string{"-s", "-w"}},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "wave5d1_"+tc.name)
			_, err := drv.Build(context.Background(), build.Config{
				Dir:        modDir,
				Target:     spec,
				Mode:       build.ModeExe,
				OptLevel:   tc.opt,
				DebugInfo:  tc.debugInfo,
				LDFlags:    tc.ldflags,
				OutputPath: binPath,
			}, ".")
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}
			got := string(runNativeBinaryRaw(t, binPath))
			if !strings.HasPrefix(got, "OK example.com/wave5d1/sub.captureInit:29->example.com/wave5d1/sub.init:25->runtime.") {
				t.Fatalf("unexpected output for %s: %q", tc.name, got)
			}
		})
	}
}
