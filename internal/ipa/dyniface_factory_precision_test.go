package ipa_test

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// TestDynamicIfaceMethodFactoryAndParamPrecision verifies that when a program
// activates UsesDynamicIfaceMethod (without UsesDirectTypeLinks or
// PluginHostOpenWorld), IPA keeps open dynamic interface slots conservative
// while preserving precision for:
//  1. 1-hop factory return chains (call: and icall: encoded receivers),
//  2. sealed interface slots whose concrete types are all unconstructible via
//     dynamic method synthesis,
//  3. ParamCallMask higher-order callback scoping,
//  4. ParamIfaceCalls concrete receiver narrowing,
//  5. signature-qualified liveMethodNames (not resurrecting unrelated methods
//     that merely share a name with a different signature), and
//  6. deferred reflect.makeMethodValue pruning (not poisoning MaySuspend).
func TestDynamicIfaceMethodFactoryAndParamPrecision(t *testing.T) {
	const reflectStub = `package reflect

type Type interface {
	Elem() Type
	Kind() int
}

type rtype struct {
	kind int
}

//go:noinline
func toType(t *rtype) Type {
	if t == nil {
		return nil
	}
	return t
}

//go:noinline
func (t *rtype) Elem() Type { return toType(t) }

//go:noinline
func (t *rtype) Kind() int { return t.kind }

type Value struct {
	t *rtype
}

//go:noinline
func (v Value) Type() Type { return toType(v.t) }

//go:noinline
func (v Value) Method(i int) Value {
	return makeMethodValue("m", v)
}

//go:noinline
func makeMethodValue(op string, v Value) Value {
	return Value{t: v.t}
}

//go:noinline
func TypeOf(x any) Type {
	if x == nil {
		return nil
	}
	return toType(&rtype{kind: 1})
}

//go:noinline
func ValueOf(x any) Value {
	return Value{t: &rtype{kind: 2}}
}
`

	const appSrc = `package app

import "reflect"

type SealedTok struct{ v int }

// SealedIface has a method whose parameter type is never exposed to reflect;
// it stays sealed even under UsesDynamicIfaceMethod when !UsesDirectTypeLinks.
type SealedIface interface {
	Compute(tok SealedTok) int
}

type sealedImpl struct{ base int }

//go:noinline
func (s *sealedImpl) Compute(tok SealedTok) int { return s.base + tok.v }

// OpenIface uses only universal types so dynamic methods could implement it.
type OpenIface interface {
	Run(n int) int
}

type pureOpenImpl struct{ base int }

//go:noinline
func (p *pureOpenImpl) Run(n int) int { return p.base + n }

type suspOpenImpl struct{ ch chan int }

//go:noinline
func (s *suspOpenImpl) Run(n int) int {
	return <-s.ch + n
}

// UnrelatedMethodHolder has a Method(string) int with the same name as
// reflect.Value.Method(int) Value, but a different signature.
type UnrelatedMethodHolder struct{ ch chan int }

//go:noinline
func (u *UnrelatedMethodHolder) Method(s string) int {
	return <-u.ch + len(s)
}

//go:noinline
func CallReflectFactoryChain(x any) int {
	// TypeOf -> call:toType -> *reflect.rtype; Elem -> icall -> *reflect.rtype.
	t := reflect.TypeOf(x).Elem()
	return t.Kind()
}

//go:noinline
func CallValueTypeKind(v reflect.Value) int {
	return v.Type().Kind()
}

//go:noinline
func CallSealed(s SealedIface) int {
	return s.Compute(SealedTok{v: 7})
}

//go:noinline
func CallParamIfaceConcrete(o OpenIface, n int) int {
	return o.Run(n)
}

//go:noinline
func CallOpenDynamic(o OpenIface, n int) int {
	return o.Run(n)
}

//go:noinline
func ApplyCallback(fn func(int) int, x int) int {
	return fn(x)
}

//go:noinline
func pureDouble(x int) int { return x * 2 }

//go:noinline
func RunPureAll(x any, ch chan int) int {
	_ = reflect.ValueOf(x)
	a := CallReflectFactoryChain(x)
	b := CallValueTypeKind(reflect.ValueOf(x))
	c := CallSealed(&sealedImpl{base: 3})
	d := CallParamIfaceConcrete(&pureOpenImpl{base: 4}, 5)
	e := ApplyCallback(pureDouble, 6)
	var u UnrelatedMethodHolder
	_ = u
	var o OpenIface = &suspOpenImpl{ch: ch}
	_ = o
	return a + b + c + d + e
}

//go:noinline
func RunDynamicOpen(o OpenIface) int {
	return CallOpenDynamic(o, 1)
}
`

	const mainSrc = `package main

import (
	"example.com/app"
	"reflect"
)

var dynOpen app.OpenIface

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	_ = reflect.TypeOf(1)
	_ = app.RunPureAll(42, ch)
	if ch == nil {
		_ = app.RunDynamicOpen(dynOpen)
	}
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "reflect", scope: directive.ScopeStdPatch, src: reflectStub},
		{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})

	// Activate UsesDynamicIfaceMethod on reflect.TypeOf (mirroring dynamic
	// method registration without direct typelinks).
	var sums []*goir.RawSummary
	for _, p := range suite.pkgs {
		s := p.Summary().Clone()
		if s.PkgPath == "reflect" {
			for i := range s.Funcs {
				if s.Funcs[i].Sym == "reflect.TypeOf" {
					s.Funcs[i].UsesDynamicIfaceMethod = true
				}
			}
		}
		sums = append(sums, s)
	}

	salt := sha256.Sum256([]byte("dyniface-factory-precision-v1"))
	facts := ipa.Analyze(sums, ipa.PlanOptions{
		EntryID:         "main",
		BuildConfigSalt: salt,
	})

	if !facts.UsesDynamicIfaceMethod() {
		t.Fatal("expected facts.UsesDynamicIfaceMethod() == true")
	}

	// Precision: factory chain, sealed iface, concrete ParamIfaceCalls, and
	// pure ParamCallMask callbacks must stay MaySuspend=false.
	for _, sym := range []string{
		"example.com/app.CallReflectFactoryChain",
		"example.com/app.CallValueTypeKind",
		"example.com/app.CallSealed",
		"example.com/app.CallParamIfaceConcrete",
		"example.com/app.ApplyCallback",
		"example.com/app.RunPureAll",
	} {
		ff := facts.Func(sym)
		if !ff.Reachable() {
			t.Fatalf("%s unexpectedly unreachable", sym)
		}
		if ff.MaySuspend() {
			t.Errorf("%s unexpectedly MaySuspend=true under UsesDynamicIfaceMethod", sym)
		}
	}

	// Soundness: open dynamic interface call with suspending impl MUST suspend.
	if ff := facts.Func("example.com/app.CallOpenDynamic"); !ff.MaySuspend() {
		t.Error("example.com/app.CallOpenDynamic should be MaySuspend=true (open dynamic iface)")
	}

	// PluginHostOpenWorld must conservatively force open-world suspension.
	pluginFacts := ipa.Analyze(sums, ipa.PlanOptions{
		EntryID:             "main",
		BuildConfigSalt:     salt,
		PluginHostOpenWorld: true,
	})
	if !pluginFacts.Func("example.com/app.CallSealed").MaySuspend() {
		t.Error("PluginHostOpenWorld: CallSealed should conservatively be MaySuspend=true")
	}
}

// TestLiveMethodNameSignatureQualification verifies that calling an interface
// method named Method(string) int does not resurrect an unrelated concrete
// method with the same name but a different signature (reflect.Value.Method(int)).
func TestLiveMethodNameSignatureQualification(t *testing.T) {
	const reflectStub = `package reflect

type Value struct{ x int }

//go:noinline
func ValueOf(i any) Value { return Value{x: 1} }

//go:noinline
func (v Value) Method(i int) Value { return makeMethodValue("m", v) }

//go:noinline
func makeMethodValue(op string, v Value) Value { return v }
`
	const mainSrc = `package main

import "reflect"

type Named interface {
	Method(s string) int
}

type impl struct{}

//go:noinline
func (impl) Method(s string) int { return len(s) }

func bg() {}

func main() {
	go bg()
	v := reflect.ValueOf(impl{})
	_ = v
	var n Named = impl{}
	_ = n.Method("hi")
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "reflect", scope: directive.ScopeStdPatch, src: reflectStub},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	if suite.pf.Func("(reflect.Value).Method").Reachable() {
		t.Error("(reflect.Value).Method(int) must NOT be resurrected by Named.Method(string)")
	}
	if suite.pf.Func("reflect.makeMethodValue").Reachable() {
		t.Error("reflect.makeMethodValue must stay unreachable when (reflect.Value).Method is dead")
	}
}

// TestDeferredMakeMethodValueNotSuspendPoison verifies that a deferred
// reflect.makeMethodValue call from a pruned reflect helper (e.g. a generic
// wrapper) does not poison callers with MaySuspend or MayRecover when
// reflect.makeMethodValue is dead.
func TestDeferredMakeMethodValueNotSuspendPoison(t *testing.T) {
	salt := sha256.Sum256([]byte("deferred-mmv-v1"))
	sums := []*goir.RawSummary{
		{
			PkgPath: "reflect",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "reflect.valueInterface",
					DirectCalls: []string{"reflect.makeMethodValue"},
				},
				{
					Sym:          "reflect.makeMethodValue",
					LocalSuspend: true,
					LocalRecover: true,
				},
			},
		},
		{
			PkgPath: "main",
			Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"reflect"}},
			Funcs: []goir.FuncSummary{
				{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"reflect.valueInterface"},
				},
			},
		},
	}

	facts := ipa.Analyze(sums, ipa.PlanOptions{
		EntryID:         "main",
		BuildConfigSalt: salt,
	})
	vi := facts.Func("reflect.valueInterface")
	if !vi.Reachable() {
		t.Fatal("reflect.valueInterface should be reachable")
	}
	if vi.MaySuspend() {
		t.Error("reflect.valueInterface must not inherit MaySuspend from pruned reflect.makeMethodValue")
	}
	if vi.MayRecover() {
		t.Error("reflect.valueInterface must not inherit MayRecover from pruned reflect.makeMethodValue")
	}
}
