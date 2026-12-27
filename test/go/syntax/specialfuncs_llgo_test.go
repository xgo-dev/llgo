//go:build llgo && !wasm

package syntax_test

import (
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/test/go/syntax"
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

//go:linkname syntaxCallCdeclCB C.syntax_call_cdecl_cb
func syntaxCallCdeclCB(fn cdeclUnary, x int32) int32

//llgo:cdecl
//export llgo_syntax_cdecl_add10
func LlgoSyntaxCdeclAdd10(x int32) int32 { return x + 10 }

//go:noinline
func extractAnyFuncPtr(fn any) unsafe.Pointer {
	if fn == nil {
		return nil
	}
	data := (*[2]unsafe.Pointer)(unsafe.Pointer(&fn))[1]
	if data == nil {
		return nil
	}
	return *(*unsafe.Pointer)(data)
}

// LinkBox exercises //llgo:link C methods (both pointer and value receivers,
// nonblocking and blocking) across direct, method value, method expression,
// devirtualized interface, polymorphic interface, reflect.MethodByName,
// and reflect.ValueOf(MethodExpr).Call.
type LinkBox struct {
	X int32
}

//llgo:link (*LinkBox).AddNonBlock C.syntax_box_add_nonblock
//llgo:nonblocking
func (b *LinkBox) AddNonBlock(y int32) int32 { return 0 }

//llgo:link (*LinkBox).AddBlock C.syntax_box_add_block
func (b *LinkBox) AddBlock(y int32) int32 { return 0 }

//llgo:link LinkBox.ValNonBlock C.syntax_val_add_nonblock
//llgo:nonblocking
func (b LinkBox) ValNonBlock(y int32) int32 { return 0 }

type linkAltBox1 struct{ X int32 }

func (a *linkAltBox1) AddNonBlock(y int32) int32 { return a.X + y + 1 }
func (a *linkAltBox1) AddBlock(y int32) int32    { return a.X + y*10 + 1 }

type linkAltBox2 struct{ X int32 }

func (a *linkAltBox2) AddNonBlock(y int32) int32 { return a.X + y + 2 }
func (a *linkAltBox2) AddBlock(y int32) int32    { return a.X + y*10 + 2 }

type linkSingleAdder interface {
	AddNonBlock(int32) int32
}

type linkPolyAdder interface {
	AddNonBlock(int32) int32
	AddBlock(int32) int32
}

type linkValAdder interface {
	ValNonBlock(int32) int32
}

//go:noinline
func callLinkPoly(a linkPolyAdder, y int32) (int32, int32) {
	return a.AddNonBlock(y), a.AddBlock(y)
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
// //llgo:link functions & methods, //llgo:nonblocking, //llgo:cdecl, llgo.file/llgo.line,
// and direct reflect.ValueOf(cFn).Call across all invocation forms.
func TestLLGoCInteropAndExtensions5Forms(t *testing.T) {
	msg := cBytes("llgo-c-interop")
	const wantLen = uintptr(len("llgo-c-interop"))

	// 1. Fixed C.strlen across direct, funcval ($gowrap), any assertion, interface,
	//    closure, and direct reflect.ValueOf(cStrlen).Call.
	var fv func(*byte) uintptr = cStrlen
	var anyFn any = cStrlen
	var ifc cStrlenCaller = cStrlenWrap{fn: cStrlen}
	clDirect := func(p *byte) uintptr { return cStrlen(p) }
	clCap := func(p *byte) uintptr { return fv(p) }
	if cStrlen(msg) != wantLen || fv(msg) != wantLen ||
		anyFn.(func(*byte) uintptr)(msg) != wantLen ||
		ifc.Len(msg) != wantLen || clDirect(msg) != wantLen || clCap(msg) != wantLen {
		t.Fatalf("C.strlen forms 1-4 mismatch")
	}
	rvDirect := reflect.ValueOf(cStrlen).Call([]reflect.Value{reflect.ValueOf(msg)})
	rvViaFV := reflect.ValueOf(fv).Call([]reflect.Value{reflect.ValueOf(msg)})
	if uintptr(rvDirect[0].Uint()) != wantLen || uintptr(rvViaFV[0].Uint()) != wantLen {
		t.Fatalf("reflect C.strlen = (%d, %d), want %d", rvDirect[0].Uint(), rvViaFV[0].Uint(), wantLen)
	}

	// 2. Boxing both fixed ($gowrap$fval) and variadic (native ptr) C functions into any yields non-nil pointers.
	if extractAnyFuncPtr(cStrlen) == nil || extractAnyFuncPtr(cSnprintf) == nil {
		t.Fatalf("extractAnyFuncPtr returned nil for C.strlen or C.snprintf")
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

	// 4. //llgo:link + //llgo:nonblocking + real import "C" + //llgo:cdecl callback.
	if cPullAbs(-17) != 17 {
		t.Fatalf("cPullAbs(-17) = %d, want 17", cPullAbs(-17))
	}
	if got := syntax.CGoAdd(19, 23); got != 42 {
		t.Fatalf("syntax.CGoAdd(19, 23) = %d, want 42", got)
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

// TestLLGoLinkMethodsAllForms verifies //llgo:link C methods (pointer and value
// receivers, nonblocking and blocking) across direct, method value, method
// expression, devirtualized interface, polymorphic interface, reflect.MethodByName,
// and reflect.ValueOf(MethodExpr).Call.
func TestLLGoLinkMethodsAllForms(t *testing.T) {
	b := &LinkBox{X: 10}
	// Direct calls: AddNonBlock(5)=15, AddBlock(5)=60, ValNonBlock(5)=25.
	if b.AddNonBlock(5) != 15 || b.AddBlock(5) != 60 || b.ValNonBlock(5) != 25 || (*b).ValNonBlock(5) != 25 {
		t.Fatalf("direct //llgo:link methods mismatch: (%d,%d,%d,%d)",
			b.AddNonBlock(5), b.AddBlock(5), b.ValNonBlock(5), (*b).ValNonBlock(5))
	}

	// Method values & method expressions.
	mvNB := b.AddNonBlock
	mvBlk := b.AddBlock
	mvVal := b.ValNonBlock
	meNB := (*LinkBox).AddNonBlock
	meBlk := (*LinkBox).AddBlock
	meVal := LinkBox.ValNonBlock
	mePtrVal := (*LinkBox).ValNonBlock
	if mvNB(5) != 15 || mvBlk(5) != 60 || mvVal(5) != 25 ||
		meNB(b, 5) != 15 || meBlk(b, 5) != 60 || meVal(*b, 5) != 25 || mePtrVal(b, 5) != 25 {
		t.Fatalf("method value/expr //llgo:link mismatch")
	}

	// Devirtualized single-impl interface & polymorphic 3-impl interface & value-receiver interface.
	var single linkSingleAdder = b
	if got := single.AddNonBlock(5); got != 15 {
		t.Fatalf("devirt interface AddNonBlock = %d, want 15", got)
	}
	nb1, blk1 := callLinkPoly(b, 5)
	nb2, blk2 := callLinkPoly(&linkAltBox1{X: 10}, 5)
	nb3, blk3 := callLinkPoly(&linkAltBox2{X: 10}, 5)
	if nb1 != 15 || blk1 != 60 || nb2 != 16 || blk2 != 61 || nb3 != 17 || blk3 != 62 {
		t.Fatalf("polymorphic interface mismatch: (%d,%d) (%d,%d) (%d,%d)", nb1, blk1, nb2, blk2, nb3, blk3)
	}
	var viVal linkValAdder = *b
	var viPtr linkValAdder = b
	if viVal.ValNonBlock(5) != 25 || viPtr.ValNonBlock(5) != 25 {
		t.Fatalf("value-receiver interface mismatch: (%d,%d)", viVal.ValNonBlock(5), viPtr.ValNonBlock(5))
	}

	// any type assertion on method expression.
	var anyME any = (*LinkBox).AddNonBlock
	if got := anyME.(func(*LinkBox, int32) int32)(b, 5); got != 15 {
		t.Fatalf("any((*LinkBox).AddNonBlock) = %d, want 15", got)
	}

	// reflect.Value.MethodByName.Call (pointer and value receivers, blocking and nonblocking).
	rNB := reflect.ValueOf(b).MethodByName("AddNonBlock").Call([]reflect.Value{reflect.ValueOf(int32(5))})
	rBlk := reflect.ValueOf(b).MethodByName("AddBlock").Call([]reflect.Value{reflect.ValueOf(int32(5))})
	rVal := reflect.ValueOf(*b).MethodByName("ValNonBlock").Call([]reflect.Value{reflect.ValueOf(int32(5))})
	rPtrVal := reflect.ValueOf(b).MethodByName("ValNonBlock").Call([]reflect.Value{reflect.ValueOf(int32(5))})
	if rNB[0].Int() != 15 || rBlk[0].Int() != 60 || rVal[0].Int() != 25 || rPtrVal[0].Int() != 25 {
		t.Fatalf("reflect MethodByName mismatch: (%d,%d,%d,%d)",
			rNB[0].Int(), rBlk[0].Int(), rVal[0].Int(), rPtrVal[0].Int())
	}

	// reflect.ValueOf(MethodExpr).Call directly (must receive Go-ABI wrapper, not raw C symbol).
	reNB := reflect.ValueOf((*LinkBox).AddNonBlock).Call([]reflect.Value{reflect.ValueOf(b), reflect.ValueOf(int32(5))})
	reBlk := reflect.ValueOf((*LinkBox).AddBlock).Call([]reflect.Value{reflect.ValueOf(b), reflect.ValueOf(int32(5))})
	reVal := reflect.ValueOf(LinkBox.ValNonBlock).Call([]reflect.Value{reflect.ValueOf(*b), reflect.ValueOf(int32(5))})
	if reNB[0].Int() != 15 || reBlk[0].Int() != 60 || reVal[0].Int() != 25 {
		t.Fatalf("reflect MethodExpr mismatch: (%d,%d,%d)", reNB[0].Int(), reBlk[0].Int(), reVal[0].Int())
	}
}

// Form 10: C callback (//export / //llgo:cdecl) reentering Go and invoking a
// colored/suspending async channel receive vs a pure non-suspending control.
var syntaxAsyncCallbackCh chan int32

//llgo:cdecl
//export llgo_syntax_async_cb
func LlgoSyntaxAsyncCB(x int32) int32 {
	v := <-syntaxAsyncCallbackCh
	return v + x
}

//llgo:cdecl
//export llgo_syntax_pure_cb
func LlgoSyntaxPureCB(x int32) int32 {
	return x*3 + 1
}

// TestAsyncColoringCCallbackReentry verifies that a C function calling back into
// Go via //llgo:cdecl / //export can both run a pure Go function AND suspend/resume
// on an unbuffered channel fed by another goroutine.
func TestAsyncColoringCCallbackReentry(t *testing.T) {
	if got := syntaxCallCdeclCB(LlgoSyntaxPureCB, 7); got != 122 { // (7*3+1)+100
		t.Fatalf("pure C callback reentry = %d, want 122", got)
	}

	syntaxAsyncCallbackCh = make(chan int32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		syntaxAsyncCallbackCh <- 40
	}()
	if got := syntaxCallCdeclCB(LlgoSyntaxAsyncCB, 2); got != 142 { // (40+2)+100
		t.Fatalf("async C callback reentry = %d, want 142", got)
	}
	<-done
}
