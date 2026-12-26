package inittrace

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
var InitErr string

var initAnchor = captureInit() // line 26

func captureInit() int {
	var pcs [8]uintptr
	n := runtime.Callers(1, pcs[:]) // line 30
	it := runtime.CallersFrames(pcs[:n])
	f0, more := it.Next()
	const pkg = "github.com/xgo-dev/llgo/test/go/runtimeabi/inittrace"
	if !more || f0.Function != pkg+".captureInit" || !strings.HasSuffix(f0.File, "inittrace.go") || f0.Line != 30 {
		InitErr = fmt.Sprintf("bad init f0: %+v", f0)
		return 0
	}
	f1, more := it.Next()
	if !more || f1.Function != pkg+".init" || !strings.HasSuffix(f1.File, "inittrace.go") || f1.Line != 26 {
		InitErr = fmt.Sprintf("bad init f1: %+v", f1)
		return 0
	}
	f2, _ := it.Next()
	if !strings.HasPrefix(f2.Function, "runtime.") {
		InitErr = fmt.Sprintf("bad init f2: %+v", f2)
		return 0
	}
	InitTrace = fmt.Sprintf("%s:%d->%s:%d->%s", f0.Function, f0.Line, f1.Function, f1.Line, f2.Function)
	return 1
}
