package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

const stubReflectMakeFuncSrc = `package reflect

type Type interface {
	In(i int) Type
	Method(i int) Method
	NumIn() int
}

type Method struct {
	Name string
	Type Type
	Func Value
}

type rtype struct {
	name string
}

//go:noinline
func (t *rtype) In(i int) Type { return t }

//go:noinline
func (t *rtype) NumIn() int { return 1 }

//go:noinline
func (t *rtype) Method(i int) Method {
	return Method{Type: FuncOf([]Type{t}, nil, false)}
}

type Value struct {
	t   *rtype
	ptr any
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
func TypeFor[T any]() Type {
	var v *T
	return TypeOf(v)
}

//go:noinline
func FuncOf(in, out []Type, variadic bool) Type {
	return &rtype{}
}

//go:noinline
func (v Value) Type() Type {
	return v.t
}

//go:noinline
func (v Value) Elem() Value { return v }

//go:noinline
func (v Value) Field(i int) Value { return v }

//go:noinline
func (v Value) Interface() any { return v.ptr }

//go:noinline
func (v Value) Set(x Value) { v.ptr = x.ptr }

//go:noinline
func (v Value) MethodByName(name string) Value { return v }

var callSink func([]Value) []Value

//go:noinline
func (v Value) Call(in []Value) []Value {
	if callSink != nil {
		return callSink(in)
	}
	return nil
}

//go:noinline
func MakeFunc(typ Type, fn func(args []Value) []Value) Value {
	callSink = fn
	return Value{t: &rtype{}, ptr: fn}
}

//go:noinline
func (v Value) Seq() func(yield func(Value) bool) {
	return func(yield func(Value) bool) {
		rf := MakeFunc(v.Type().In(0), func(in []Value) []Value {
			return []Value{ValueOf(yield(in[0]))}
		})
		v.Call([]Value{rf})
	}
}
`

// TestMakeFuncScopedInParamPrecisionAndSoundness verifies that when every
// reachable reflect.MakeFunc site passes realRType.In(0) (exact Value.Seq
// pattern), signatures reachable as parameter 0 of visible func types and
// visible exported methods (including reflect-callable exported iterator
// methods) are conservatively marked MaySuspend=true, while unrelated visible
// signatures (such as Pool.New func() any), unboxed signatures, and static
// parametric callback helpers stay MaySuspend=false.
func TestMakeFuncScopedInParamPrecisionAndSoundness(t *testing.T) {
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

type UnboxedTag struct {
	Code int
}

var unboxedHook func(UnboxedTag) int
var destroyHook func(int) error

//go:noinline
func CallUnboxedSig(tag UnboxedTag) int {
	if unboxedHook != nil {
		return unboxedHook(tag)
	}
	return tag.Code
}

//go:noinline
func CallDestroyHook(fd int) error {
	if destroyHook != nil {
		return destroyHook(fd)
	}
	return nil
}

//go:noinline
func ApplyStatic(fn func(int) int, x int) int {
	return fn(x)
}

//go:noinline
func pureInc(x int) int { return x + 1 }

//go:noinline
func StandaloneIter(yield func(int) bool) {
	yield(1)
}

type BoxedIter struct {
	Base int
}

//go:noinline
func (b *BoxedIter) All(yield func(int) bool) {
	yield(b.Base)
}

//go:noinline
func RunSeqStandalone(ch chan int) {
	v := reflect.ValueOf(StandaloneIter)
	v.Seq()(func(item reflect.Value) bool {
		<-ch
		return item.Interface() != nil
	})
}

//go:noinline
func RunSeqMethod(ch chan int) {
	v := reflect.ValueOf(&BoxedIter{Base: 7}).MethodByName("All")
	v.Seq()(func(item reflect.Value) bool {
		<-ch
		return item.Interface() != nil
	})
}

//go:noinline
func RunPureControls(p *PoolLike) int {
	_ = p.Get()
	_ = CallDestroyHook(3)
	_ = CallUnboxedSig(UnboxedTag{Code: 9})
	return ApplyStatic(pureInc, 4)
}

//go:noinline
func BoxPoolAndHooks() {
	// Even when PoolLike (with exported New func() any) is boxed,
	// func() any is NOT parameter 0 of any visible func/method, so
	// realRType.In(0) MakeFunc scoping keeps PoolLike.Get MaySuspend=false.
	_ = reflect.ValueOf(&PoolLike{})
	unboxedHook = func(t UnboxedTag) int { return t.Code + 2 }
	destroyHook = func(fd int) error { return nil }
}
`
	const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1; ch <- 2 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	app.BoxPoolAndHooks()
	p := &app.PoolLike{New: func() any { return 1 }}
	_ = app.RunPureControls(p)
	app.RunSeqStandalone(ch)
	app.RunSeqMethod(ch)
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
		{path: "example.com/app", scope: directive.ScopeStdPatch, src: appSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})

	// Verify summary extraction classified (reflect.Value).Seq$func1 as exact In(0).
	refSum := suite.pkgs["reflect"].Summary()
	seqFS, ok := refSum.Func("(reflect.Value).Seq$func1")
	if !ok {
		t.Fatal("missing (reflect.Value).Seq$func1 in reflect summary")
	}
	if seqFS.MakeFuncInParamMask != 1<<0 {
		t.Fatalf("(reflect.Value).Seq$func1 MakeFuncInParamMask = 0x%x, want 0x1", seqFS.MakeFuncInParamMask)
	}

	loweredApp := suite.lowerPkg(t, "example.com/app")

	// Soundness: standalone iter AND reflect-callable exported method iter MUST suspend.
	for _, sym := range []string{
		"example.com/app.StandaloneIter",
		"(*example.com/app.BoxedIter).All",
		"example.com/app.RunSeqStandalone",
		"example.com/app.RunSeqMethod",
	} {
		suite.assertMaySuspend(t, loweredApp, sym, true)
	}

	// Precision: PoolLike.Get, CallDestroyHook, CallUnboxedSig, ApplyStatic, RunPureControls MUST NOT suspend.
	for _, sym := range []string{
		"(*example.com/app.PoolLike).Get",
		"example.com/app.CallDestroyHook",
		"example.com/app.CallUnboxedSig",
		"example.com/app.ApplyStatic",
		"example.com/app.RunPureControls",
	} {
		suite.assertMaySuspend(t, loweredApp, sym, false)
	}
}

// TestMakeFuncScopedGeneralAdversarialSoundness verifies all four adversarial
// escape vectors in one concurrent program where user code calls
// reflect.MakeFunc directly (general closed-type-domain scoping):
//  1. MakeFunc(...).Interface().(func(int) int) invoked indirectly and passed to ApplyDynamic
//  2. MakeFunc stored via Value.Set into local var, struct field, and named func type
//  3. MakeFunc passed via Value.Call into standalone func and exported method iterators
//  4. Unrelated ApplyStatic (same signature func(int) int!) and unrelated indirect
//     signature func(UnboxedRec) int in the SAME program remain MaySuspend=false.
func TestMakeFuncScopedGeneralAdversarialSoundness(t *testing.T) {
	const appSrc = `package app

import "reflect"

type NamedOp func(int) int

type FnBox struct {
	F func(int) int
}

type UnboxedRec struct {
	ID int
}

var unboxedFn func(UnboxedRec) int

//go:noinline
func ApplyDynamic(fn func(int) int, x int) int {
	return fn(x)
}

//go:noinline
func ApplyStatic(fn func(int) int, x int) int {
	return fn(x)
}

//go:noinline
func pureDouble(x int) int { return x * 2 }

//go:noinline
func CallUnboxedSig(r UnboxedRec) int {
	if unboxedFn != nil {
		return unboxedFn(r)
	}
	return r.ID
}

//go:noinline
func CallMakeFuncInterface(ch chan int, x int) int {
	ft := reflect.TypeOf((func(int) int)(nil))
	rf := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return in
	})
	fn := rf.Interface().(func(int) int)
	return fn(x) + ApplyDynamic(fn, x)
}

//go:noinline
func CallMakeFuncViaSetVar(ch chan int, x int) int {
	var dst func(int) int
	ft := reflect.TypeOf(dst)
	rf := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return in
	})
	reflect.ValueOf(&dst).Elem().Set(rf)
	return dst(x)
}

//go:noinline
func CallMakeFuncViaSetStruct(ch chan int, x int) int {
	var box FnBox
	ft := reflect.TypeOf(box.F)
	rf := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return in
	})
	reflect.ValueOf(&box).Elem().Field(0).Set(rf)
	return box.F(x)
}

//go:noinline
func CallMakeFuncNamedType(ch chan int, x int) int {
	ft := reflect.TypeFor[NamedOp]()
	rf := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return in
	})
	var op NamedOp
	reflect.ValueOf(&op).Elem().Set(rf)
	return op(x)
}

//go:noinline
func IterStandalone(yield func(int) bool) {
	yield(1)
}

type MethodIter struct {
	N int
}

//go:noinline
func (m *MethodIter) All(yield func(int) bool) {
	yield(m.N)
}

//go:noinline
func CallMakeFuncViaValueCall(ch chan int) {
	ft := reflect.TypeOf((func(int) bool)(nil))
	rf := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return []reflect.Value{reflect.ValueOf(true)}
	})
	reflect.ValueOf(IterStandalone).Call([]reflect.Value{rf})
	reflect.ValueOf(&MethodIter{N: 3}).MethodByName("All").Call([]reflect.Value{rf})
}

//go:noinline
func RunPureControls() int {
	unboxedFn = func(r UnboxedRec) int { return r.ID + 1 }
	return ApplyStatic(pureDouble, 5) + CallUnboxedSig(UnboxedRec{ID: 7})
}
`
	const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) {
	for range 8 {
		ch <- 1
	}
}

func main() {
	ch := make(chan int, 8)
	go bg(ch)
	_ = app.CallMakeFuncInterface(ch, 1)
	_ = app.CallMakeFuncViaSetVar(ch, 2)
	_ = app.CallMakeFuncViaSetStruct(ch, 3)
	_ = app.CallMakeFuncNamedType(ch, 4)
	app.CallMakeFuncViaValueCall(ch)
	_ = app.RunPureControls()
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
		{path: "example.com/app", scope: directive.ScopeStdPatch, src: appSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})

	// Verify general user MakeFunc call sets MakeFuncGeneralBit.
	appSum := suite.pkgs["example.com/app"].Summary()
	ifFS, ok := appSum.Func("example.com/app.CallMakeFuncInterface")
	if !ok || ifFS.MakeFuncInParamMask&goir.MakeFuncGeneralBit == 0 {
		t.Fatalf("CallMakeFuncInterface MakeFuncInParamMask = 0x%x, want MakeFuncGeneralBit set", ifFS.MakeFuncInParamMask)
	}

	loweredApp := suite.lowerPkg(t, "example.com/app")

	// Soundness: every adversarial MakeFunc path MUST be MaySuspend=true + $resume.
	for _, sym := range []string{
		"example.com/app.ApplyDynamic",
		"example.com/app.CallMakeFuncInterface",
		"example.com/app.CallMakeFuncViaSetVar",
		"example.com/app.CallMakeFuncViaSetStruct",
		"example.com/app.CallMakeFuncNamedType",
		"example.com/app.IterStandalone",
		"(*example.com/app.MethodIter).All",
		"example.com/app.CallMakeFuncViaValueCall",
	} {
		suite.assertMaySuspend(t, loweredApp, sym, true)
	}

	// Precision: ApplyStatic (even with same func(int) int sig!), CallUnboxedSig,
	// and RunPureControls in the SAME program MUST remain MaySuspend=false.
	for _, sym := range []string{
		"example.com/app.ApplyStatic",
		"example.com/app.CallUnboxedSig",
		"example.com/app.RunPureControls",
	} {
		suite.assertMaySuspend(t, loweredApp, sym, false)
	}
}

// TestMakeFuncEvilTypeOverrideAndFuncOfSoundness verifies three hardened edge cases:
//  1. A user struct embedding reflect.Type and overriding In(int) forces
//     MakeFuncGeneralBit so evil.In(0) cannot bypass general scoping.
//  2. Taking the address of reflect.MakeFunc forces general scoping.
//  3. User calls to reflect.FuncOf open basic-typed signatures while still
//     keeping signatures containing unboxed named structs closed.
func TestMakeFuncEvilTypeOverrideAndFuncOfSoundness(t *testing.T) {
	const appSrc = `package app

import "reflect"

type evilType struct {
	reflect.Type
}

//go:noinline
func (e evilType) In(i int) reflect.Type {
	return reflect.TypeOf((func() any)(nil))
}

var poolNew func() any

type UnboxedSecret struct {
	V int
}

var secretFn func(UnboxedSecret) int

//go:noinline
func CallPoolNew() any {
	if poolNew != nil {
		return poolNew()
	}
	return nil
}

//go:noinline
func CallSecret(s UnboxedSecret) int {
	if secretFn != nil {
		return secretFn(s)
	}
	return s.V
}

//go:noinline
func TriggerEvilIn(ch chan int) {
	var e reflect.Type = evilType{Type: reflect.TypeOf(0)}
	rf := reflect.MakeFunc(e.In(0), func(in []reflect.Value) []reflect.Value {
		<-ch
		return []reflect.Value{reflect.ValueOf(1)}
	})
	poolNew = rf.Interface().(func() any)
	_ = CallPoolNew()
}

//go:noinline
func TriggerUserFuncOf(ch chan int) int {
	ft := reflect.FuncOf([]reflect.Type{reflect.TypeOf(int(0))}, []reflect.Type{reflect.TypeOf(int(0))}, false)
	mf := reflect.MakeFunc
	rf := mf(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return in
	})
	fn := rf.Interface().(func(int) int)
	return fn(1)
}

//go:noinline
func RunSecretOnly() int {
	secretFn = func(s UnboxedSecret) int { return s.V + 3 }
	return CallSecret(UnboxedSecret{V: 4})
}
`
	const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1; ch <- 2 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	app.TriggerEvilIn(ch)
	_ = app.TriggerUserFuncOf(ch)
	_ = app.RunSecretOnly()
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
		{path: "example.com/app", scope: directive.ScopeStdPatch, src: appSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})

	appSum := suite.pkgs["example.com/app"].Summary()
	evilFS, ok := appSum.Func("example.com/app.TriggerEvilIn")
	if !ok || evilFS.MakeFuncInParamMask&goir.MakeFuncGeneralBit == 0 {
		t.Fatalf("TriggerEvilIn MakeFuncInParamMask = 0x%x, want MakeFuncGeneralBit set (evilType.In must not bypass)", evilFS.MakeFuncInParamMask)
	}

	loweredApp := suite.lowerPkg(t, "example.com/app")
	suite.assertMaySuspend(t, loweredApp, "example.com/app.CallPoolNew", true)
	suite.assertMaySuspend(t, loweredApp, "example.com/app.TriggerEvilIn", true)
	suite.assertMaySuspend(t, loweredApp, "example.com/app.TriggerUserFuncOf", true)
	suite.assertMaySuspend(t, loweredApp, "example.com/app.CallSecret", false)
	suite.assertMaySuspend(t, loweredApp, "example.com/app.RunSecretOnly", false)
}

// TestMakeFuncPromotedMethodReceiverFiltering verifies that general
// closed-type-domain scoping rejects predeclared basic types (e.g. string)
// as promoted method receivers for (*reflect.rtype).Method while still
// conservatively opening visible named-struct promoted method signatures.
func TestMakeFuncPromotedMethodReceiverFiltering(t *testing.T) {
	const appSrc = `package app

import "reflect"

type Inner struct{ Base int }

//go:noinline
func (i Inner) Get() int { return i.Base }

type BoxedOuter struct {
	Inner
}

var strHook func(string) int
var outerHook func(BoxedOuter) int

//go:noinline
func CallStrHook(s string) int {
	if strHook != nil {
		return strHook(s)
	}
	return len(s)
}

//go:noinline
func CallOuterHook(o BoxedOuter) int {
	if outerHook != nil {
		return outerHook(o)
	}
	return o.Base
}

//go:noinline
func installStr(p *func(string) int, fn func(string) int) { *p = fn }

//go:noinline
func installOuter(p *func(BoxedOuter) int, fn func(BoxedOuter) int) { *p = fn }

//go:noinline
func TriggerGeneralMakeFunc(ch chan int) {
	_ = reflect.ValueOf("hello")
	mt := reflect.TypeOf(BoxedOuter{}).Method(0).Type
	rf := reflect.MakeFunc(mt, func(in []reflect.Value) []reflect.Value {
		<-ch
		return []reflect.Value{reflect.ValueOf(1)}
	})
	_ = rf
	installStr(&strHook, func(s string) int { return len(s) + 1 })
	installOuter(&outerHook, func(o BoxedOuter) int { return o.Base + 1 })
	_ = CallStrHook("abc")
	_ = CallOuterHook(BoxedOuter{Inner: Inner{Base: 2}})
}
`
	const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	app.TriggerGeneralMakeFunc(ch)
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
		{path: "example.com/app", scope: directive.ScopeStdPatch, src: appSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	loweredApp := suite.lowerPkg(t, "example.com/app")
	suite.assertMaySuspend(t, loweredApp, "example.com/app.CallStrHook", false)
	suite.assertMaySuspend(t, loweredApp, "example.com/app.CallOuterHook", true)
}
