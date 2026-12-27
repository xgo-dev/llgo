//go:build llgo && !wasm

package syntax_test

import (
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

//go:linkname cStrlen C.strlen
//llgo:nonblocking
func cStrlen(s *byte) uintptr

//llgo:link cPullAbs C.abs
//llgo:nonblocking
func cPullAbs(x int32) int32 { return 0 }

//go:linkname cSnprintf C.snprintf
func cSnprintf(buf *byte, n uintptr, format *byte, __llgo_va_list ...any) int32

//go:linkname syntaxSrcFile llgo.file
var syntaxSrcFile *byte

//go:linkname syntaxSrcLine llgo.line
var syntaxSrcLine int32

//llgo:cdecl
type cdeclUnary func(int32) int32

//llgo:cdecl
//export llgo_syntax_cdecl_add10
func LlgoSyntaxCdeclAdd10(x int32) int32 { return x + 10 }

//go:noinline
func extractRawCFuncPtr(fn any) unsafe.Pointer {
	if fn == nil {
		return nil
	}
	data := (*[2]unsafe.Pointer)(unsafe.Pointer(&fn))[1]
	if data == nil {
		return nil
	}
	return *(*unsafe.Pointer)(data)
}

type cStrlenCaller interface {
	Len(*byte) uintptr
}

type cStrlenWrap struct {
	fn func(*byte) uintptr
}

func (w cStrlenWrap) Len(p *byte) uintptr { return w.fn(p) }

func cBytes(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

// TestLLGoCInteropAndExtensions5Forms tests //go:linkname C.* (fixed + variadic),
// //llgo:link, //llgo:nonblocking, //llgo:cdecl, llgo.file/llgo.line, and
// raw C pointer extraction (c.Func pattern) across all invocation forms.
func TestLLGoCInteropAndExtensions5Forms(t *testing.T) {
	msg := cBytes("llgo-c-interop")
	const wantLen = uintptr(len("llgo-c-interop"))

	// 1. Fixed C.strlen across direct, funcval ($gowrap), interface, closure, reflect.Call.
	var fv func(*byte) uintptr = cStrlen
	var ifc cStrlenCaller = cStrlenWrap{fn: cStrlen}
	clDirect := func(p *byte) uintptr { return cStrlen(p) }
	clCap := func(p *byte) uintptr { return fv(p) }
	if cStrlen(msg) != wantLen || fv(msg) != wantLen || ifc.Len(msg) != wantLen ||
		clDirect(msg) != wantLen || clCap(msg) != wantLen {
		t.Fatalf("C.strlen forms 1-4 mismatch")
	}
	rv := reflect.ValueOf(fv).Call([]reflect.Value{reflect.ValueOf(msg)})
	if uintptr(rv[0].Uint()) != wantLen {
		t.Fatalf("reflect C.strlen = %d, want %d", rv[0].Uint(), wantLen)
	}

	// 2. Raw C function pointer extraction via any(cFn) (c.Func pattern) must be non-nil.
	if extractRawCFuncPtr(cStrlen) == nil || extractRawCFuncPtr(cSnprintf) == nil {
		t.Fatalf("extractRawCFuncPtr returned nil for C.strlen or C.snprintf")
	}

	// 3. Variadic C.snprintf (direct and closure).
	var buf [64]byte
	n := cSnprintf(&buf[0], uintptr(len(buf)), cBytes("n=%d s=%s"), int32(42), cBytes("ok"))
	if n <= 0 || string(buf[:n]) != "n=42 s=ok" {
		t.Fatalf("C.snprintf direct = (%d, %q)", n, string(buf[:max(n, 0)]))
	}
	clVar := func(k int32) string {
		var tmp [32]byte
		m := cSnprintf(&tmp[0], uintptr(len(tmp)), cBytes("k=%d"), k)
		return string(tmp[:m])
	}
	if got := clVar(99); got != "k=99" {
		t.Fatalf("C.snprintf closure = %q, want k=99", got)
	}

	// 4. //llgo:link + //llgo:nonblocking + //llgo:cdecl callback.
	if cPullAbs(-17) != 17 {
		t.Fatalf("cPullAbs(-17) = %d, want 17", cPullAbs(-17))
	}
	cb := cdeclUnary(LlgoSyntaxCdeclAdd10)
	if got := cb(32); got != 42 {
		t.Fatalf("cdeclUnary(32) = %d, want 42", got)
	}

	// 5. llgo.file and llgo.line compile-time builtins.
	if syntaxSrcFile == nil || syntaxSrcLine <= 0 {
		t.Fatalf("llgo.file/line invalid: file=%p line=%d", syntaxSrcFile, syntaxSrcLine)
	}
	fileLen := cStrlen(syntaxSrcFile)
	fileName := unsafe.String(syntaxSrcFile, fileLen)
	if !strings.HasSuffix(fileName, "specialfuncs_llgo_test.go") {
		t.Fatalf("llgo.file = %q, want suffix specialfuncs_llgo_test.go", fileName)
	}
}
