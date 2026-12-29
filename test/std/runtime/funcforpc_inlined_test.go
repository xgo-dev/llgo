package runtime_test

import (
	"reflect"
	"runtime"
	"strings"
	"testing"
)

type funcForPCLeafStruct struct {
	a, b int
}

func funcForPCLeafInner(t *funcForPCLeafStruct) int {
	if t != nil {
		return t.b
	}
	return 0
}

func funcForPCLeafOuter(t *funcForPCLeafStruct) int {
	return funcForPCLeafInner(t) + 5
}

func funcForPCInlineCallee(pcs []uintptr) int {
	return runtime.Callers(1, pcs)
}

//go:noinline
func funcForPCInlineCaller(pcs []uintptr) int {
	return funcForPCInlineCallee(pcs)
}

func TestFuncForPCPhysicalOuterWithInlinedCallee(t *testing.T) {
	innerPC := reflect.ValueOf(funcForPCLeafInner).Pointer()
	outerPC := reflect.ValueOf(funcForPCLeafOuter).Pointer()
	innerFn := runtime.FuncForPC(innerPC)
	outerFn := runtime.FuncForPC(outerPC)
	if innerFn == nil || !strings.HasSuffix(innerFn.Name(), ".funcForPCLeafInner") {
		t.Fatalf("FuncForPC(inner) = %v, want suffix .funcForPCLeafInner", innerFn)
	}
	if outerFn == nil || !strings.HasSuffix(outerFn.Name(), ".funcForPCLeafOuter") {
		t.Fatalf("FuncForPC(outer) = %v, want suffix .funcForPCLeafOuter", outerFn)
	}
	if outerFn.Entry() != outerPC {
		t.Fatalf("FuncForPC(outer).Entry() = %#x, want %#x", outerFn.Entry(), outerPC)
	}

	// Verify CallersFrames still expands inlined calls even after FuncForPC
	// queries the physical outer function.
	var pcs [16]uintptr
	n := funcForPCInlineCaller(pcs[:])
	if n == 0 {
		t.Fatal("Callers returned 0 frames")
	}
	outerCallPC := reflect.ValueOf(funcForPCInlineCaller).Pointer()
	if got := runtime.FuncForPC(outerCallPC); got == nil || !strings.HasSuffix(got.Name(), ".funcForPCInlineCaller") {
		t.Fatalf("FuncForPC(funcForPCInlineCaller) = %v, want suffix .funcForPCInlineCaller", got)
	}
	frames := runtime.CallersFrames(pcs[:n])
	var sawInner, sawOuter bool
	for {
		fr, more := frames.Next()
		if strings.HasSuffix(fr.Function, ".funcForPCInlineCallee") {
			sawInner = true
		}
		if strings.HasSuffix(fr.Function, ".funcForPCInlineCaller") {
			sawOuter = true
		}
		if !more {
			break
		}
	}
	if !sawInner || !sawOuter {
		t.Fatalf("CallersFrames missing expected frames: sawInner=%v sawOuter=%v", sawInner, sawOuter)
	}
}
