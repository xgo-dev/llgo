package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

const stubReflectMethodValueSrc = `package reflect

type Type interface {
	Method(i int) Method
	MethodByName(name string) (Method, bool)
}

type Method struct {
	Name  string
	Index int
	Type  Type
	Func  Value
}

type rtype struct {
	name string
}

//go:noinline
func (t *rtype) Method(i int) Method {
	return Method{Index: i, Type: t, Func: Value{t: t}}
}

//go:noinline
func (t *rtype) MethodByName(name string) (Method, bool) {
	return t.Method(0), true
}

type Value struct {
	t    *rtype
	ptr  any
	flag uintptr
}

//go:noinline
func ValueOf(i any) Value {
	return Value{t: &rtype{}, ptr: i}
}

//go:noinline
func TypeOf(i any) Type {
	if i == nil {
		return nil
	}
	return &rtype{}
}

//go:noinline
func (v Value) Method(i int) Value {
	return Value{t: v.t, ptr: v.ptr, flag: 1}
}

//go:noinline
func (v Value) MethodByName(name string) Value {
	m, ok := v.t.MethodByName(name)
	if !ok {
		return Value{}
	}
	return v.Method(m.Index)
}

//go:noinline
func makeMethodValue(op string, v Value) Value {
	_ = methodValueCall
	return v
}

//go:noinline
func methodValueCall() {
	callMethod()
}

var methodCallCh chan int

//go:noinline
func callMethod() {
	if methodCallCh != nil {
		<-methodCallCh
	}
}

//go:noinline
func (v Value) Interface() any {
	if v.flag != 0 {
		v = makeMethodValue("Interface", v)
	}
	return v.ptr
}
`

// TestReflectMethodValueIndirectCallSoundnessAndPrecision verifies that
// bound method values created via reflect.Value.Method / MethodByName +
// makeMethodValue mark matching exported method signatures (NoRecvSigKey) as
// unknown (MaySuspend=true, MayPanic=true) even when the target method itself
// is pure NoSuspend, because methodValueCall dispatches through suspending
// reflect.callMethod. Unrelated signatures and static ParamCallMask call sites
// must remain MaySuspend=false.
func TestReflectMethodValueIndirectCallSoundnessAndPrecision(t *testing.T) {
	const appSrc = `package app

import "reflect"

type Stt struct {
	Data string
}

type My struct{}

// Pure NoSuspend exported method matching GOROOT fixedbugs/issue27695.go.
//go:noinline
func (*My) Run(b []byte) (Stt, error) {
	return Stt{Data: "hello"}, nil
}

type Secret struct {
	Code int
}

var secretHook func(Secret) int

//go:noinline
func CallSecret(s Secret) int {
	if secretHook != nil {
		return secretHook(s)
	}
	return s.Code
}

//go:noinline
func ApplyStatic(fn func([]byte) (Stt, error)) (Stt, error) {
	return fn(nil)
}

//go:noinline
func pureRun(b []byte) (Stt, error) {
	return Stt{Data: "static"}, nil
}

//go:noinline
func InvokeMethodValue() (Stt, error) {
	fn := reflect.ValueOf(&My{}).MethodByName("Run").Interface().(func([]byte) (Stt, error))
	return fn(nil)
}

//go:noinline
func RunControls() (Stt, error) {
	secretHook = func(s Secret) int { return s.Code + 1 }
	_ = CallSecret(Secret{Code: 3})
	return ApplyStatic(pureRun)
}
`
	const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	_, _ = app.InvokeMethodValue()
	_, _ = app.RunControls()
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMethodValueSrc},
		{path: "example.com/app", scope: directive.ScopeStdPatch, src: appSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	loweredApp := suite.lowerPkg(t, "example.com/app")

	// Soundness: InvokeMethodValue's indirect call to the bound *methodValue
	// MUST be MaySuspend=true + MayPanic=true even though (*My).Run is pure.
	suite.assertMaySuspend(t, loweredApp, "example.com/app.InvokeMethodValue", true)
	if !suite.pf.Func("example.com/app.InvokeMethodValue").MayPanic() {
		t.Fatal("InvokeMethodValue must have MayPanic == true")
	}

	// Precision: target method itself, unrelated unboxed hook, and static
	// ParamCallMask call with the exact same signature stay MaySuspend=false.
	suite.assertMaySuspend(t, loweredApp, "(*example.com/app.My).Run", false)
	suite.assertMaySuspend(t, loweredApp, "example.com/app.CallSecret", false)
	suite.assertMaySuspend(t, loweredApp, "example.com/app.ApplyStatic", false)
	suite.assertMaySuspend(t, loweredApp, "example.com/app.RunControls", false)
}

// TestReflectTypeMethodFuncSoundnessAndInterfacePrecision verifies:
//  1. (*reflect.rtype).Method / MethodByName wires exact concrete exported
//     methods (direct and transitively promoted through embedded fields) into
//     the indirect-call signature partition instead of blindly poisoning all
//     visible types: suspending direct/promoted/embedded-interface methods stay
//     MaySuspend=true, while pure direct/promoted methods, unmethoded visible
//     structs sharing the same tail signature, and basic receivers stay false.
//  2. Programs that call only reflect.Value.Interface() (pulling in
//     makeMethodValue without ever calling Value.Method / MethodByName /
//     Methods or rtype.Method*) keep visible method signatures closed.
func TestReflectTypeMethodFuncSoundnessAndInterfacePrecision(t *testing.T) {
	t.Run("rtype_method_direct_and_promoted", func(t *testing.T) {
		const appSrc = `package app

import "reflect"

var gate chan int

type PureInner struct{ V int }

//go:noinline
func (i PureInner) Get() int { return i.V }

type PureOuter struct {
	PureInner
}

type SuspInner struct{ V int }

//go:noinline
func (i SuspInner) Get() int {
	if gate != nil {
		return <-gate
	}
	return i.V
}

type SuspOuter struct {
	SuspInner
}

type Getter interface {
	Get() int
}

type IfaceOuter struct {
	Getter
}

type Plain struct{ V int }

var pureInnerHook func(PureInner) int
var pureOuterHook func(PureOuter) int
var suspInnerHook func(SuspInner) int
var suspOuterHook func(SuspOuter) int
var ifaceOuterHook func(IfaceOuter) int
var plainHook func(Plain) int
var strHook func(string) int

//go:noinline
func CallPureInnerExpr(x PureInner) int {
	if pureInnerHook != nil {
		return pureInnerHook(x)
	}
	return x.V
}

//go:noinline
func CallPureOuterExpr(x PureOuter) int {
	if pureOuterHook != nil {
		return pureOuterHook(x)
	}
	return x.V
}

//go:noinline
func CallSuspInnerExpr(x SuspInner) int {
	if suspInnerHook != nil {
		return suspInnerHook(x)
	}
	return x.V
}

//go:noinline
func CallSuspOuterExpr(x SuspOuter) int {
	if suspOuterHook != nil {
		return suspOuterHook(x)
	}
	return x.V
}

//go:noinline
func CallIfaceOuterExpr(x IfaceOuter) int {
	if ifaceOuterHook != nil {
		return ifaceOuterHook(x)
	}
	return 0
}

//go:noinline
func CallPlainExpr(x Plain) int {
	if plainHook != nil {
		return plainHook(x)
	}
	return x.V
}

//go:noinline
func CallStrHook(s string) int {
	if strHook != nil {
		return strHook(s)
	}
	return len(s)
}

//go:noinline
func RunTypeMethod() {
	_ = reflect.ValueOf("hello")
	_ = reflect.ValueOf(Plain{V: 1})
	_ = reflect.TypeOf(PureOuter{}).Method(0).Func.Interface()
	_ = reflect.TypeOf(SuspOuter{}).Method(0).Func.Interface()
	_ = reflect.TypeOf(IfaceOuter{}).Method(0).Func.Interface()
	var box any
	box = func(x PureInner) int { return x.V + 1 }
	pureInnerHook = box.(func(PureInner) int)
	box = func(x PureOuter) int { return x.V + 2 }
	pureOuterHook = box.(func(PureOuter) int)
	box = func(x SuspInner) int { return x.V + 3 }
	suspInnerHook = box.(func(SuspInner) int)
	box = func(x SuspOuter) int { return x.V + 4 }
	suspOuterHook = box.(func(SuspOuter) int)
	box = func(x IfaceOuter) int { return 5 }
	ifaceOuterHook = box.(func(IfaceOuter) int)
	box = func(x Plain) int { return x.V + 6 }
	plainHook = box.(func(Plain) int)
	box = func(s string) int { return len(s) + 1 }
	strHook = box.(func(string) int)
	_ = CallPureInnerExpr(PureInner{V: 1})
	_ = CallPureOuterExpr(PureOuter{PureInner: PureInner{V: 2}})
	_ = CallSuspInnerExpr(SuspInner{V: 3})
	_ = CallSuspOuterExpr(SuspOuter{SuspInner: SuspInner{V: 4}})
	_ = CallIfaceOuterExpr(IfaceOuter{Getter: SuspInner{V: 5}})
	_ = CallPlainExpr(Plain{V: 6})
	_ = CallStrHook("abc")
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	app.RunTypeMethod()
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMethodValueSrc},
			{path: "example.com/app", scope: directive.ScopeStdPatch, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		loweredApp := suite.lowerPkg(t, "example.com/app")
		// Soundness: direct suspending, promoted suspending, and embedded interface.
		suite.assertMaySuspend(t, loweredApp, "example.com/app.CallSuspInnerExpr", true)
		suite.assertMaySuspend(t, loweredApp, "example.com/app.CallSuspOuterExpr", true)
		suite.assertMaySuspend(t, loweredApp, "example.com/app.CallIfaceOuterExpr", true)
		// Precision: concrete pure direct/promoted methods, unmethoded visible
		// struct sharing tailSig, and basic receiver stay MaySuspend=false.
		suite.assertMaySuspend(t, loweredApp, "example.com/app.CallPureInnerExpr", false)
		suite.assertMaySuspend(t, loweredApp, "example.com/app.CallPureOuterExpr", false)
		suite.assertMaySuspend(t, loweredApp, "example.com/app.CallPlainExpr", false)
		suite.assertMaySuspend(t, loweredApp, "example.com/app.CallStrHook", false)
	})

	t.Run("interface_only_without_value_method_stays_closed", func(t *testing.T) {
		const appSrc = `package app

import "reflect"

type PoolLike struct {
	New func() any
}

//go:noinline
func (p *PoolLike) Get() any {
	if p.New != nil {
		return p.New()
	}
	return nil
}

//go:noinline
func RunInterfaceOnly(p *PoolLike) any {
	_ = reflect.ValueOf(p).Interface()
	return p.Get()
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	p := &app.PoolLike{New: func() any { return 1 }}
	_ = app.RunInterfaceOnly(p)
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMethodValueSrc},
			{path: "example.com/app", scope: directive.ScopeStdPatch, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		loweredApp := suite.lowerPkg(t, "example.com/app")
		suite.assertMaySuspend(t, loweredApp, "(*example.com/app.PoolLike).Get", false)
	})
}
