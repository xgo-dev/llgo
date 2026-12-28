package irgate_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const cgoNoCallbackShowcaseSrc = `package main

/*
extern int abs(int x);
static int c_add(int a, int b) { return a + b; }
*/
import "C"

import (
	"reflect"
	"unsafe"

	"github.com/goplus/lib/c"
)

//go:linkname cStrlen C.strlen
//llgo:nonblocking
func cStrlen(s *byte) uintptr

//go:linkname cSnprintf C.snprintf
func cSnprintf(dst *byte, cap uintptr, format *byte, __llgo_va_list ...any) int32

type Box struct{ X int32 }

//llgo:link (*Box).AddNonBlock C.c_obj_add
//llgo:nonblocking
func (b *Box) AddNonBlock(y int32) int32 { return 0 }

//llgo:link (*Box).AddBlock C.c_obj_add_blk
func (b *Box) AddBlock(y int32) int32 { return 0 }

//llgo:link Box.ValNonBlock C.c_val_add
//llgo:nonblocking
func (b Box) ValNonBlock(y int32) int32 { return 0 }

type altBox struct{ X int32 }

func (a *altBox) AddNonBlock(y int32) int32 { return a.X + y }
func (a *altBox) AddBlock(y int32) int32    { return a.X - y }

type altBox2 struct{ X int32 }

func (a *altBox2) AddNonBlock(y int32) int32 { return a.X + y*2 }
func (a *altBox2) AddBlock(y int32) int32    { return a.X - y*2 }

type singleAdder interface {
	AddNonBlock(int32) int32
}

type polyAdder interface {
	AddNonBlock(int32) int32
	AddBlock(int32) int32
}

//go:noinline
func invokeCStrlen(fn func(*byte) uintptr, p *byte) uintptr {
	return fn(p)
}

//go:noinline
func ShowcaseCGoAllowlistedAbs(x int32) int32 {
	return int32(C.abs(C.int(x)))
}

//go:noinline
func ShowcaseCGoBlockingNoCallback(a, b int32) int32 {
	return int32(C.c_add(C.int(a), C.int(b)))
}

//go:noinline
func ShowcaseLinkMethodDirect(b *Box, y int32) int32 {
	return b.AddNonBlock(y) + b.ValNonBlock(y)
}

//go:noinline
func ShowcaseLinkMethodValAndExpr(b *Box, y int32) int32 {
	mv := b.AddNonBlock
	me := (*Box).AddNonBlock
	return mv(y) + me(b, y)
}

//go:noinline
func ShowcaseLinkMethodDevirtIface(b *Box, y int32) int32 {
	var a singleAdder = b
	return a.AddNonBlock(y)
}

//go:noinline
func ShowcaseLinkMethodDynamicIface(a polyAdder, y int32) int32 {
	return a.AddNonBlock(y) + a.AddBlock(y)
}

//go:noinline
func ShowcaseLinkMethodReflect(b *Box, y int32) int32 {
	r1 := reflect.ValueOf(b).MethodByName("AddNonBlock").Call([]reflect.Value{reflect.ValueOf(y)})
	r2 := reflect.ValueOf((*Box).AddNonBlock).Call([]reflect.Value{reflect.ValueOf(b), reflect.ValueOf(y)})
	return int32(r1[0].Int() + r2[0].Int())
}

//go:noinline
func ShowcaseLinknameDirectVariadicFuncValReflect(dst, format *byte, x int32) (int, unsafe.Pointer) {
	n := int(cSnprintf(dst, 64, format, x))
	rawPtr := c.Func(cStrlen)
	rv := reflect.ValueOf(cStrlen).Call([]reflect.Value{reflect.ValueOf(format)})
	return n + int(cStrlen(format)) + int(invokeCStrlen(cStrlen, format)) + int(rv[0].Uint()), rawPtr
}

func main() {
	var b Box
	var alt altBox
	var alt2 altBox2
	var buf [64]byte
	fmtStr := [4]byte{'%', 'd', '\n', 0}
	_ = ShowcaseCGoAllowlistedAbs(-9)
	_ = ShowcaseCGoBlockingNoCallback(2, 3)
	_ = ShowcaseLinkMethodDirect(&b, 4)
	_ = ShowcaseLinkMethodValAndExpr(&b, 5)
	_ = ShowcaseLinkMethodDevirtIface(&b, 6)
	_ = ShowcaseLinkMethodDynamicIface(&b, 7)
	_ = ShowcaseLinkMethodDynamicIface(&alt, 8)
	_ = ShowcaseLinkMethodDynamicIface(&alt2, 9)
	_ = ShowcaseLinkMethodReflect(&b, 9)
	_, _ = ShowcaseLinknameDirectVariadicFuncValReflect(&buf[0], &fmtStr[0], 10)
}
`

const cgoWithCallbackShowcaseSrc = `package main

/*
extern int abs(int x);
static int c_add_cb(int a, int b) { return a + b; }
*/
import "C"

//llgo:cdecl
type cdeclUnary func(int32) int32

//export ShowcaseCGoExportAdd
func ShowcaseCGoExportAdd(a, b C.int) C.int {
	return a + b
}

//llgo:cdecl
//export showcase_cdecl_inc
func ShowcaseCdeclInc(x int32) int32 { return x + 1 }

//go:noinline
func ShowcaseCGoAllowlistedWithCallback(x int32) int32 {
	return int32(C.abs(C.int(x)))
}

//go:noinline
func ShowcaseCGoBlockingWithCallback(a, b int32) int32 {
	cb := cdeclUnary(ShowcaseCdeclInc)
	return int32(C.c_add_cb(C.int(a), C.int(b))) + cb(a)
}

func main() {
	_ = ShowcaseCGoAllowlistedWithCallback(-5)
	_ = ShowcaseCGoBlockingWithCallback(1, 2)
}
`

const cLibShimSrc = `package c

import "unsafe"

type Pointer = unsafe.Pointer

//go:noinline
func Func(fn any) Pointer {
	if fn == nil {
		return nil
	}
	data := (*[2]Pointer)(Pointer(&fn))[1]
	if data == nil {
		return nil
	}
	return *(*Pointer)(data)
}
`

const asyncColoringShowcaseSrc = `package main

var globalAsyncCh chan int

//go:noinline
func asyncRecv(ch <-chan int, base int) int {
	v := <-ch
	return v + base
}

//go:noinline
func asyncRecvAlt(ch <-chan int, base int) int {
	v := <-ch
	return v + base*2
}

//go:noinline
func pureAdd(x, base int) int {
	return x + base
}

//go:noinline
func pureSub(x, base int) int {
	return x - base
}

type asyncWorkerA struct{ bias int }

//go:noinline
func (w *asyncWorkerA) DoAsync(ch <-chan int, x int) int { return asyncRecv(ch, w.bias+x) }

//go:noinline
func (w *asyncWorkerA) DoPure(x int) int { return pureAdd(x, w.bias) }

type asyncWorkerB struct{ bias int }

//go:noinline
func (w *asyncWorkerB) DoAsync(ch <-chan int, x int) int { return asyncRecv(ch, w.bias*2+x) }

//go:noinline
func (w *asyncWorkerB) DoPure(x int) int { return pureAdd(x, w.bias*2) }

type asyncWorkerC struct{ bias int }

//go:noinline
func (w *asyncWorkerC) DoAsync(ch <-chan int, x int) int { return asyncRecv(ch, w.bias*3+x) }

//go:noinline
func (w *asyncWorkerC) DoPure(x int) int { return pureAdd(x, w.bias*3) }

type asyncIface interface {
	DoAsync(<-chan int, int) int
}

type pureIface interface {
	DoPure(int) int
}

// 1. Direct call
//go:noinline
func AsyncDirect(ch <-chan int, x int) int { return asyncRecv(ch, x) + 1 }

//go:noinline
func PureDirect(x int) int { return pureAdd(x, 1) + 1 }

// 2. Funcval
//go:noinline
func AsyncFuncVal(fn func(<-chan int, int) int, ch <-chan int, x int) int { return fn(ch, x) + 1 }

//go:noinline
func PureFuncVal(fn func(int, int) int, x int) int { return fn(x, 2) + 1 }

// 3. Closure
//go:noinline
func AsyncClosure(ch <-chan int, delta int) int {
	cl := func(k int) int { return asyncRecv(ch, delta+k) }
	return cl(3) + 1
}

//go:noinline
func PureClosure(x, delta int) int {
	cl := func(k int) int { return pureAdd(x, delta+k) }
	return cl(3) + 1
}

// 4. Method value
//go:noinline
func AsyncMethodVal(w *asyncWorkerA, ch <-chan int, x int) int {
	mv := w.DoAsync
	return mv(ch, x) + 1
}

//go:noinline
func PureMethodVal(w *asyncWorkerA, x int) int {
	mv := w.DoPure
	return mv(x) + 1
}

// 5. Method expression
//go:noinline
func AsyncMethodExpr(w *asyncWorkerA, ch <-chan int, x int) int {
	me := (*asyncWorkerA).DoAsync
	return me(w, ch, x) + 1
}

//go:noinline
func PureMethodExpr(w *asyncWorkerA, x int) int {
	me := (*asyncWorkerA).DoPure
	return me(w, x) + 1
}

// 6. Non-devirtualized dynamic interface dispatch (3 concrete impls)
//go:noinline
func AsyncIfaceDynamic(a asyncIface, ch <-chan int, x int) int { return a.DoAsync(ch, x) + 1 }

//go:noinline
func PureIfaceDynamic(p pureIface, x int) int { return p.DoPure(x) + 1 }

// 10. C callback (//export / //llgo:cdecl) reentering Go
//llgo:cdecl
//export async_callback_reentry
func AsyncCallbackReentry(x int32) int32 {
	return int32(asyncRecv(globalAsyncCh, int(x)) + 1)
}

//llgo:cdecl
//export pure_callback_reentry
func PureCallbackReentry(x int32) int32 {
	return int32(pureAdd(int(x), 7) + 1)
}

func main() {
	globalAsyncCh = make(chan int, 1)
	globalAsyncCh <- 1
	wa := &asyncWorkerA{bias: 1}
	wb := &asyncWorkerB{bias: 2}
	wc := &asyncWorkerC{bias: 3}
	_ = AsyncDirect(globalAsyncCh, 1) + PureDirect(1)
	_ = AsyncFuncVal(asyncRecv, globalAsyncCh, 1) + AsyncFuncVal(asyncRecvAlt, globalAsyncCh, 1)
	_ = PureFuncVal(pureAdd, 1) + PureFuncVal(pureSub, 1)
	_ = AsyncClosure(globalAsyncCh, 2) + PureClosure(1, 2)
	_ = AsyncMethodVal(wa, globalAsyncCh, 3) + PureMethodVal(wa, 3)
	_ = AsyncMethodExpr(wa, globalAsyncCh, 4) + PureMethodExpr(wa, 4)
	_ = AsyncIfaceDynamic(wa, globalAsyncCh, 5) + AsyncIfaceDynamic(wb, globalAsyncCh, 5) + AsyncIfaceDynamic(wc, globalAsyncCh, 5)
	_ = PureIfaceDynamic(wa, 5) + PureIfaceDynamic(wb, 5) + PureIfaceDynamic(wc, 5)
	_ = AsyncCallbackReentry(9) + PureCallbackReentry(9)
}
`

const asyncReflectShowcaseSrc = `package main

import "reflect"

//go:noinline
func asyncRecvRef(ch <-chan int, base int) int {
	v := <-ch
	return v + base
}

//go:noinline
func pureAddRef(x, base int) int {
	return x + base
}

type refWorker struct{ bias int }

//go:noinline
func (w *refWorker) DoAsync(ch <-chan int, x int) int { return asyncRecvRef(ch, w.bias+x) }

//go:noinline
func (w *refWorker) DoPure(x int) int { return pureAddRef(x, w.bias) }

// 7. reflect.Value.Call
//go:noinline
func AsyncReflectCall(ch <-chan int, x int) int {
	out := reflect.ValueOf(asyncRecvRef).Call([]reflect.Value{reflect.ValueOf(ch), reflect.ValueOf(x)})
	return int(out[0].Int()) + 1
}

//go:noinline
func PureReflectCall(x int) int {
	out := reflect.ValueOf(pureAddRef).Call([]reflect.Value{reflect.ValueOf(x), reflect.ValueOf(2)})
	return int(out[0].Int()) + 1
}

// 8. reflect.Value.MethodByName.Call
//go:noinline
func AsyncReflectMethodByName(w *refWorker, ch <-chan int, x int) int {
	out := reflect.ValueOf(w).MethodByName("DoAsync").Call([]reflect.Value{reflect.ValueOf(ch), reflect.ValueOf(x)})
	return int(out[0].Int()) + 1
}

//go:noinline
func PureReflectMethodByName(w *refWorker, x int) int {
	out := reflect.ValueOf(w).MethodByName("DoPure").Call([]reflect.Value{reflect.ValueOf(x)})
	return int(out[0].Int()) + 1
}

// 9. reflect.MakeFunc
//go:noinline
func AsyncReflectMakeFunc(ch <-chan int, x int) int {
	ft := reflect.TypeOf((func(<-chan int, int) int)(nil))
	mk := reflect.MakeFunc(ft, func(args []reflect.Value) []reflect.Value {
		c := args[0].Interface().(<-chan int)
		v := asyncRecvRef(c, int(args[1].Int()))
		return []reflect.Value{reflect.ValueOf(v)}
	})
	fn := mk.Interface().(func(<-chan int, int) int)
	return fn(ch, x) + 1
}

//go:noinline
func PureReflectMakeFunc(x int32) int32 {
	ft := reflect.TypeOf((func(int32, int32) int32)(nil))
	mk := reflect.MakeFunc(ft, func(args []reflect.Value) []reflect.Value {
		v := pureAddRef(int(args[0].Int()), int(args[1].Int()))
		return []reflect.Value{reflect.ValueOf(int32(v))}
	})
	fn := mk.Interface().(func(int32, int32) int32)
	return fn(x, 2) + 1
}

// Scoped reflect.MakeFunc isolation controls: unrelated pure indirect funcval
// and 3-impl polymorphic interface dispatch in the same binary as live
// suspending reflect.MakeFunc.
//go:noinline
func strLenA(s string) int { return len(s) + 1 }

//go:noinline
func strLenB(s string) int { return len(s)*2 + 3 }

//go:noinline
func PureIndirectUnrelatedSig(fn func(string) int, s string) int {
	return fn(s) + 1
}

type pureStrIface interface {
	Measure(string, int) int
}

type pureStrImplA struct{ bias int }
type pureStrImplB struct{ bias int }
type pureStrImplC struct{ bias int }

//go:noinline
func (a *pureStrImplA) Measure(s string, k int) int { return len(s) + k + a.bias }

//go:noinline
func (b *pureStrImplB) Measure(s string, k int) int { return len(s)*2 + k + b.bias }

//go:noinline
func (c *pureStrImplC) Measure(s string, k int) int { return len(s)*3 + k + c.bias }

//go:noinline
func PureIfaceUnrelatedSig(p pureStrIface, s string) int {
	return p.Measure(s, 1) + 1
}

func main() {
	ch := make(chan int, 1)
	ch <- 1
	w := &refWorker{bias: 4}
	_ = AsyncReflectCall(ch, 6) + PureReflectCall(6)
	_ = AsyncReflectMethodByName(w, ch, 7) + PureReflectMethodByName(w, 7)
	_ = AsyncReflectMakeFunc(ch, 8) + int(PureReflectMakeFunc(8))
	_ = PureIndirectUnrelatedSig(strLenA, "hi") + PureIndirectUnrelatedSig(strLenB, "hello")
	_ = PureIfaceUnrelatedSig(&pureStrImplA{bias: 1}, "a") +
		PureIfaceUnrelatedSig(&pureStrImplB{bias: 2}, "bb") +
		PureIfaceUnrelatedSig(&pureStrImplC{bias: 3}, "ccc")
}
`

func runCGoCInteropShowcase(t *testing.T, env *showcaseEnv) {
	t.Helper()

	// Scenario A: real import "C" + //go:linkname + //llgo:link methods with ZERO C callbacks.
	dirA := t.TempDir()
	writeTestFile(t, dirA, "go.mod", "module example.com/cgonoexport\n\ngo 1.24\n\nrequire github.com/goplus/lib v0.0.0\n\nreplace github.com/goplus/lib => ./lib\n")
	writeTestFile(t, dirA, "lib/go.mod", "module github.com/goplus/lib\n\ngo 1.24\n")
	writeTestFile(t, dirA, "lib/c/c.go", cLibShimSrc)
	writeTestFile(t, dirA, "main.go", cgoNoCallbackShowcaseSrc)
	artsA := env.inspectO2(t, dirA)
	verifyAErr := verifyArtifactsParallel(env.clangPath, artsA)
	modA := parseIRModule(artsA["main"].IR)

	// Scenario B: real import "C" WITH //export + //llgo:cdecl callback.
	dirB := t.TempDir()
	writeTestFile(t, dirB, "go.mod", "module example.com/cgowithcb\n\ngo 1.24\n")
	writeTestFile(t, dirB, "main.go", cgoWithCallbackShowcaseSrc)
	artsB := env.inspectO2(t, dirB)
	verifyBErr := verifyArtifactsParallel(env.clangPath, artsB)
	modB := parseIRModule(artsB["main"].IR)

	poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"cgoA": modA, "cgoB": modB})

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}
	add("cgo_cinterop:opt_verify_O2_nocallback", verifyAErr == nil, fmt.Sprintf("%v", verifyAErr))
	add("cgo_cinterop:opt_verify_O2_withcallback", verifyBErr == nil, fmt.Sprintf("%v", verifyBErr))
	add("cgo_cinterop:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))

	// 1. Allowlisted C.abs emits bare call @abs nounwind with 0 exitsyscall / 0 $cfence / 0 $resume.
	absNoCB := modA.funcs["main.ShowcaseCGoAllowlistedAbs"]
	add("cgo_cinterop:cgo_allowlisted_abs_zero_overhead",
		absNoCB != nil && slices.Contains(absNoCB.calls, "abs") &&
			!absNoCB.hasExitSys && !strings.Contains(absNoCB.raw, "$cfence") &&
			modA.funcs["main.ShowcaseCGoAllowlistedAbs$resume"] == nil,
		"C.abs must lower to a bare call @abs nounwind")

	// 2. Ordinary blocking C.c_add in a 0-callback program emits ZERO $cfence / ZERO __llgo_cfence_safe_token.
	blkNoCB := modA.funcs["main.ShowcaseCGoBlockingNoCallback"]
	add("cgo_cinterop:cgo_blocking_zero_cfence_when_no_callbacks",
		blkNoCB != nil && slices.Contains(blkNoCB.calls, "_llgo_cgo_static_c_add") &&
			!strings.Contains(artsA["main"].IR, "$cfence") &&
			!strings.Contains(artsA["main"].IR, "__llgo_cfence_safe_token"),
		"0-callback CGo program must emit zero $cfence and zero __llgo_cfence_safe_token")

	// 3. Blocking C.c_add_cb WITH //export callback DOES emit $cfence + __llgo_cfence_safe_token,
	//    while allowlisted C.abs STILL emits zero $cfence and zero exitsyscall.
	blkWithCB := modB.funcs["main.ShowcaseCGoBlockingWithCallback"]
	absWithCB := modB.funcs["main.ShowcaseCGoAllowlistedWithCallback"]
	add("cgo_cinterop:cgo_blocking_emits_cfence_when_callback_present",
		blkWithCB != nil && strings.Contains(blkWithCB.raw, "$cfence") &&
			strings.Contains(blkWithCB.raw, "__llgo_cfence_safe_token"),
		"blocking CGo call with //export callback must emit $cfence")
	add("cgo_cinterop:cgo_allowlisted_zero_cfence_even_with_callback",
		absWithCB != nil && slices.Contains(absWithCB.calls, "abs") &&
			!absWithCB.hasExitSys && !strings.Contains(absWithCB.raw, "$cfence"),
		"allowlisted C.abs must remain zero-overhead even with //export callback")
	add("cgo_cinterop:cgo_export_wrapper_emitted",
		modB.funcs["ShowcaseCGoExportAdd"] != nil && modB.funcs["showcase_cdecl_inc"] != nil,
		"expected exported C wrappers ShowcaseCGoExportAdd and showcase_cdecl_inc")

	// 4. //llgo:link nonblocking C methods preserve FlagNonBlock across direct, method value,
	//    method expr, and devirtualized interface call (zero exitsyscall / zero $cfence / zero $resume).
	for _, fnName := range []string{
		"main.ShowcaseLinkMethodDirect",
		"main.ShowcaseLinkMethodValAndExpr",
		"main.ShowcaseLinkMethodDevirtIface",
		"(*main.Box).AddNonBlock",
	} {
		fn := modA.funcs[fnName]
		add("cgo_cinterop:linkmethod_nonblock_"+strings.ReplaceAll(fnName, "*", "ptr_"),
			fn != nil && slices.Contains(fn.calls, "c_obj_add") &&
				!fn.hasExitSys && !strings.Contains(fn.raw, "$cfence") &&
				modA.funcs[fnName+"$resume"] == nil,
			fmt.Sprintf("%s must lower to bare @c_obj_add with 0 exitsyscall / 0 $cfence", fnName))
	}

	// 5. Dynamic interface + reflect.MethodByName + reflect.ValueOf((*Box).AddNonBlock) + reflect.ValueOf(cStrlen).
	refMethodFn := modA.funcs["main.ShowcaseLinkMethodReflect"]
	linknameFn := modA.funcs["main.ShowcaseLinknameDirectVariadicFuncValReflect"]
	add("cgo_cinterop:linkmethod_gowrap_defined_for_itab_and_reflect",
		modA.funcs["(*main.Box).AddNonBlock"] != nil && modA.funcs["(*main.Box).AddBlock"] != nil &&
			refMethodFn != nil && strings.Contains(refMethodFn.raw, `"(*main.Box).AddNonBlock$fval"`),
		"(*main.Box).AddNonBlock/AddBlock Go wrappers and $fval must be emitted for itab & reflect")
	add("cgo_cinterop:linkname_variadic_gowrap_and_reflect_boxes_fval",
		strings.Contains(artsA["main"].IR, "declare i32 @snprintf(ptr, i64, ptr, ...)") &&
			modA.funcs["strlen$gowrap"] != nil &&
			linknameFn != nil && strings.Contains(linknameFn.raw, `"strlen$gowrap$fval"`) &&
			strings.Contains(linknameFn.raw, "@strlen"),
		"variadic snprintf, strlen$gowrap, c.Func(@strlen), and reflect(strlen$gowrap$fval) must all hold")

	snap := buildFullIRSnapshot(modA, []string{
		"main.ShowcaseCGoAllowlistedAbs",
		"main.ShowcaseCGoBlockingNoCallback",
		"main.ShowcaseLinkMethodDirect",
		"main.ShowcaseLinkMethodValAndExpr",
		"main.ShowcaseLinkMethodDevirtIface",
		"main.ShowcaseLinkMethodDynamicIface",
		"main.ShowcaseLinkMethodReflect",
		"(*main.Box).AddNonBlock",
		"(*main.Box).AddBlock",
		"main.ShowcaseLinknameDirectVariadicFuncValReflect",
		"strlen$gowrap",
	}) +
		"; --- Real import \"C\" WITH //export & //llgo:cdecl Callback ($cfence active) ---\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.ShowcaseCGoAllowlistedWithCallback"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.ShowcaseCGoBlockingWithCallback"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["ShowcaseCGoExportAdd"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["showcase_cdecl_inc"].raw) + "\n"

	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "cgo_cinterop.ir.snap"), snap)
	enforceIRRatchet(t, "IR Showcase: cgo_cinterop", checks, nil)
}

func runAsyncColoringShowcase(t *testing.T, env *showcaseEnv) {
	t.Helper()

	// Program A: closed-world async coloring across forms 1-6 + 10 without reflect.
	dirA := t.TempDir()
	writeTestFile(t, dirA, "go.mod", "module example.com/asynccoloring\n\ngo 1.24\n")
	writeTestFile(t, dirA, "main.go", asyncColoringShowcaseSrc)
	artsA := env.inspectO2(t, dirA)
	verifyAErr := verifyArtifactsParallel(env.clangPath, artsA)
	modA := parseIRModule(artsA["main"].IR)

	// Program B: forms 7-9 (reflect.Value.Call, reflect.Value.MethodByName.Call,
	// reflect.MakeFunc) plus unrelated pure indirect funcval and dynamic
	// interface dispatches proving scoped MakeFunc signature isolation.
	dirB := t.TempDir()
	writeTestFile(t, dirB, "go.mod", "module example.com/asyncreflect\n\ngo 1.24\n")
	writeTestFile(t, dirB, "main.go", asyncReflectShowcaseSrc)
	artsB := env.inspectO2(t, dirB)
	verifyBErr := verifyArtifactsParallel(env.clangPath, artsB)
	modB := parseIRModule(artsB["main"].IR)

	poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"asyncA": modA, "asyncB": modB})

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}
	add("async_coloring:opt_verify_O2_closed_world", verifyAErr == nil, fmt.Sprintf("%v", verifyAErr))
	add("async_coloring:opt_verify_O2_reflect", verifyBErr == nil, fmt.Sprintf("%v", verifyBErr))
	add("async_coloring:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))

	// Every colored/suspending invocation form must emit a companion $resume split.
	asyncWithResume := []struct {
		mod    *parsedIRModule
		fn     string
		resume string
	}{
		{modA, "main.AsyncDirect", "main.AsyncDirect$resume"},
		{modA, "main.AsyncFuncVal", "main.AsyncFuncVal$resume"},
		{modA, "main.AsyncClosure", "main.AsyncClosure$resume"},
		{modA, "main.AsyncMethodVal", "main.AsyncMethodVal$resume"},
		{modA, "main.AsyncMethodExpr", "main.AsyncMethodExpr$resume"},
		{modA, "main.AsyncIfaceDynamic", "main.AsyncIfaceDynamic$resume"},
		{modB, "main.AsyncReflectCall", "main.AsyncReflectCall$sb$resume"},
		{modB, "main.AsyncReflectMethodByName", "main.AsyncReflectMethodByName$sb$resume"},
		{modB, "main.AsyncReflectMakeFunc", "main.AsyncReflectMakeFunc$resume"},
		{modA, "async_callback_reentry$go", "async_callback_reentry$resume"},
	}
	for _, tc := range asyncWithResume {
		fn := tc.mod.funcs[tc.fn]
		resFn := tc.mod.funcs[tc.resume]
		add("async_coloring:async_has_resume_"+tc.fn,
			fn != nil && resFn != nil,
			fmt.Sprintf("%s must emit companion %s (fn=%v resume=%v)", tc.fn, tc.resume, fn != nil, resFn != nil))
	}

	// Dynamic interface dispatch must stay genuinely polymorphic (indirect call, not collapsed).
	asyncIface := modA.funcs["main.AsyncIfaceDynamic"]
	pureIface := modA.funcs["main.PureIfaceDynamic"]
	add("async_coloring:iface_stays_dynamic_dispatch",
		asyncIface != nil && pureIface != nil &&
			!slices.Contains(asyncIface.calls, "(*main.asyncWorkerA).DoAsync") &&
			!slices.Contains(pureIface.calls, "(*main.asyncWorkerA).DoPure"),
		"3-impl async/pure interfaces must remain dynamic dispatch")

	// Every pure non-suspending control must emit ZERO $resume, ZERO coroAllocFrame, ZERO $cfence.
	pureControls := []struct {
		mod  *parsedIRModule
		name string
	}{
		{modA, "main.pureAdd"},
		{modA, "(*main.asyncWorkerA).DoPure"},
		{modA, "main.PureDirect"},
		{modA, "main.PureFuncVal"},
		{modA, "main.PureClosure"},
		{modA, "main.PureMethodVal"},
		{modA, "main.PureMethodExpr"},
		{modA, "main.PureIfaceDynamic"},
		{modA, "pure_callback_reentry"},
		{modA, "pure_callback_reentry$go"},
		{modB, "main.pureAddRef"},
		{modB, "(*main.refWorker).DoPure"},
		{modB, "main.PureIndirectUnrelatedSig"},
		{modB, "main.PureIfaceUnrelatedSig"},
	}
	for _, tc := range pureControls {
		fn := tc.mod.funcs[tc.name]
		add("async_coloring:pure_zero_coro_and_cfence_"+tc.name,
			fn != nil && tc.mod.funcs[tc.name+"$resume"] == nil && tc.mod.funcs[tc.name+"$sb$resume"] == nil &&
				!strings.Contains(fn.raw, "coroPoolAlloc") &&
				!strings.Contains(fn.raw, "coroAllocFrame") &&
				!strings.Contains(fn.raw, "$cfence"),
			fmt.Sprintf("pure control %s must emit 0 $resume, 0 coroAllocFrame, 0 $cfence", tc.name))
	}

	// Scoped reflect.MakeFunc isolation: unrelated pure indirect funcval and
	// 3-impl dynamic interface dispatch in Program B must remain genuinely
	// indirect/polymorphic with zero suspFrame (+8) check or coroutine split.
	pureIndUnrel := modB.funcs["main.PureIndirectUnrelatedSig"]
	add("async_coloring:makefunc_scoped_pure_indirect_unrelated_sig",
		pureIndUnrel != nil && modB.funcs["main.PureIndirectUnrelatedSig$resume"] == nil &&
			modB.funcs["main.PureIndirectUnrelatedSig$sb$resume"] == nil &&
			!slices.Contains(pureIndUnrel.calls, "main.strLenA") &&
			!slices.Contains(pureIndUnrel.calls, "main.strLenB") &&
			!strings.Contains(pureIndUnrel.raw, "coroPoolAlloc") &&
			!strings.Contains(pureIndUnrel.raw, "coroAllocFrame") &&
			!strings.Contains(pureIndUnrel.raw, "i64 8"),
		"PureIndirectUnrelatedSig must stay genuine indirect call with 0 $resume, 0 coroAllocFrame, 0 suspFrame (+8) check")

	pureIfaceUnrel := modB.funcs["main.PureIfaceUnrelatedSig"]
	add("async_coloring:makefunc_scoped_pure_iface_unrelated_sig",
		pureIfaceUnrel != nil && modB.funcs["main.PureIfaceUnrelatedSig$resume"] == nil &&
			modB.funcs["main.PureIfaceUnrelatedSig$sb$resume"] == nil &&
			!slices.Contains(pureIfaceUnrel.calls, "(*main.pureStrImplA).Measure") &&
			!slices.Contains(pureIfaceUnrel.calls, "(*main.pureStrImplB).Measure") &&
			!slices.Contains(pureIfaceUnrel.calls, "(*main.pureStrImplC).Measure") &&
			!strings.Contains(pureIfaceUnrel.raw, "coroPoolAlloc") &&
			!strings.Contains(pureIfaceUnrel.raw, "coroAllocFrame") &&
			!strings.Contains(pureIfaceUnrel.raw, "i64 8"),
		"PureIfaceUnrelatedSig must stay genuine 3-impl dynamic dispatch with 0 $resume, 0 coroAllocFrame, 0 suspFrame (+8) check")

	snap := buildFullIRSnapshot(modA, []string{
		"main.AsyncDirect",
		"main.AsyncDirect$resume",
		"main.PureDirect",
		"main.AsyncFuncVal",
		"main.AsyncFuncVal$resume",
		"main.PureFuncVal",
		"main.AsyncClosure",
		"main.AsyncClosure$resume",
		"main.PureClosure",
		"main.AsyncMethodVal",
		"main.AsyncMethodVal$resume",
		"main.PureMethodVal",
		"main.AsyncMethodExpr",
		"main.AsyncMethodExpr$resume",
		"main.PureMethodExpr",
		"main.AsyncIfaceDynamic",
		"main.AsyncIfaceDynamic$resume",
		"main.PureIfaceDynamic",
		"async_callback_reentry",
		"async_callback_reentry$go",
		"async_callback_reentry$resume",
		"pure_callback_reentry",
		"pure_callback_reentry$go",
	}) +
		"; --- reflect.Value.Call / reflect.Value.MethodByName.Call / reflect.MakeFunc ---\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.AsyncReflectCall"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.AsyncReflectCall$sb$resume"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.PureReflectCall"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.AsyncReflectMethodByName"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.AsyncReflectMethodByName$sb$resume"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.PureReflectMethodByName"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.AsyncReflectMakeFunc"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.AsyncReflectMakeFunc$resume"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.PureReflectMakeFunc"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.pureAddRef"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["(*main.refWorker).DoPure"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.PureIndirectUnrelatedSig"].raw) + "\n\n" +
		normalizeFuncBodyIR(modB.funcs["main.PureIfaceUnrelatedSig"].raw) + "\n"
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "async_coloring.ir.snap"), snap)
	enforceIRRatchet(t, "IR Showcase: async_coloring", checks, nil)
}
