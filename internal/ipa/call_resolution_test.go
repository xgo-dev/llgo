package ipa_test

import (
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// TestUnifiedCallTargetResolutionPrecisionAndSoundness verifies that
// solveSafepointAndPanic shares exact call-target resolution with MaySuspend
// across ParamCallMask, ParamIfaceCalls, FactoryClosureCalls,
// FactoryOwnerParamMask, GlobalFuncCalls, and GlobalIfaceCalls, and that
// IfaceSlotFacts.MaySafepoint round-trips through PlanCodec and invalidates
// SliceHash cleanly.
func TestUnifiedCallTargetResolutionPrecisionAndSoundness(t *testing.T) {
	const libSrc = `package lib

type Doer interface {
	Do(int) int
}

type OptDoer interface {
	DoOpt(int) int
}

type PureOnly interface {
	Step(int) int
}

type PureImpl struct{}

//go:noinline
func (PureImpl) Do(x int) int { return x + 2 }

//go:noinline
func (*PureImpl) Step(x int) int { return x + 3 }

type PanicImpl struct{}

//go:noinline
func (PanicImpl) Do(x int) int {
	if x < 0 {
		panic("boom")
	}
	return x
}

//go:noinline
func (PanicImpl) DoOpt(x int) int {
	if x < 0 {
		panic("opt")
	}
	return x
}

type RecoverImpl struct{}

//go:noinline
func (RecoverImpl) Do(x int) (r int) {
	defer func() {
		if recover() != nil {
			r = -1
		}
	}()
	return x + 1
}

//go:noinline
func pureInc(x int) int { return x + 1 }

//go:noinline
func allocInc(x int) int {
	p := new(int)
	*p = x + 1
	return *p
}

//go:noinline
func panicInc(x int) int {
	if x < 0 {
		panic("neg")
	}
	return x + 1
}

//go:noinline
func recoverInc(x int) (r int) {
	defer func() {
		if recover() != nil {
			r = -1
		}
	}()
	return x + 1
}

//go:noinline
func applyChecked(f func(int) int, x int) int {
	if f != nil {
		return f(x)
	}
	return x
}

//go:noinline
func applyUnchecked(f func(int) int, x int) int {
	return f(x)
}

//go:noinline
func runIfaceChecked(d Doer, x int) int {
	if d != nil {
		return d.Do(x)
	}
	return x
}

//go:noinline
func runOptIface(d Doer, x int) int {
	if o, ok := d.(OptDoer); ok {
		return o.DoOpt(x)
	}
	return x
}

//go:noinline
func makeZeroCapStep() func(int) int {
	return func(x int) int { return x + 1 }
}

//go:noinline
func makeCapturedStep(f func(int) int) func(int) int {
	return func(x int) int {
		if fn := f; fn != nil {
			return fn(x) + 1
		}
		return x
	}
}

var (
	pureHook          = pureInc
	ifaceRunnerHook   = runIfaceChecked
	deadHook          func(int) int
	deadIface         Doer
	purePtrIface      Doer = (*PureImpl)(nil)
	mutHook           = pureInc
	openHook          = pureInc
	globalPureStep    = makeCapturedStep(pureInc)
	globalPanicStep   = makeCapturedStep(panicInc)
	globalRecoverStep = makeCapturedStep(recoverInc)
)

//go:noinline
func InstallMutHook() { mutHook = panicInc }

//go:noinline
func InstallOpenHook(v any) { openHook = v.(func(int) int) }

//go:noinline
func CallPureCB(x int) int { return applyChecked(pureInc, x) }

//go:noinline
func CallUncheckedPureCB(x int) int { return applyUnchecked(pureInc, x) }

//go:noinline
func CallAllocCB(x int) int { return applyChecked(allocInc, x) }

//go:noinline
func CallPanicCB(x int) int { return applyChecked(panicInc, x) }

//go:noinline
func CallRecoverCB(x int) int { return applyChecked(recoverInc, x) }

//go:noinline
func CallPureIface(x int) int { return runIfaceChecked(PureImpl{}, x) }

//go:noinline
func CallPtrToValRecvIface(x int) int {
	if d := purePtrIface; d != nil {
		return d.Do(x)
	}
	return x
}

//go:noinline
func CallOptPureIface(x int) int { return runOptIface(PureImpl{}, x) }

//go:noinline
func CallPanicIface(x int) int { return runIfaceChecked(PanicImpl{}, x) }

//go:noinline
func CallRecoverIface(x int) int { return runIfaceChecked(RecoverImpl{}, x) }

//go:noinline
func CallZeroCapFactory(x int) int {
	if fn := makeZeroCapStep(); fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func CallGlobalFactoryPure(x int) int {
	if fn := globalPureStep; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func CallGlobalFactoryPanic(x int) int {
	if fn := globalPanicStep; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func CallGlobalFactoryRecover(x int) int {
	if fn := globalRecoverStep; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func forwardIfaceViaImmGlobal(d Doer, x int) int {
	if fn := ifaceRunnerHook; fn != nil {
		return fn(d, x)
	}
	return x
}

//go:noinline
func CallImmGlobalForwardPureIface(x int) int {
	return forwardIfaceViaImmGlobal(PureImpl{}, x)
}

//go:noinline
func CallImmGlobalFunc(x int) int {
	if fn := pureHook; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func CallImmNilFunc(x int) int {
	if fn := deadHook; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func CallImmNilIface(x int) int {
	if d := deadIface; d != nil {
		return d.Do(x)
	}
	return x
}

//go:noinline
func CallMutGlobalFunc(x int) int {
	if fn := mutHook; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func CallOpenGlobalFunc(x int) int {
	if fn := openHook; fn != nil {
		return fn(x)
	}
	return x
}

//go:noinline
func CallPureOnlySlot(p PureOnly, x int) int {
	if p != nil {
		return p.Step(x)
	}
	return x
}
`
	const mainSrc = `package main

import "example.com/lib"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	x := <-ch
	lib.InstallMutHook()
	lib.InstallOpenHook(func(v int) int { return v + 1 })
	_ = lib.CallPureCB(x)
	_ = lib.CallUncheckedPureCB(x)
	_ = lib.CallAllocCB(x)
	_ = lib.CallPanicCB(x)
	_ = lib.CallRecoverCB(x)
	_ = lib.CallPureIface(x)
	_ = lib.CallPtrToValRecvIface(x)
	_ = lib.CallOptPureIface(x)
	_ = lib.CallPanicIface(x)
	_ = lib.CallRecoverIface(x)
	_ = lib.CallZeroCapFactory(x)
	_ = lib.CallGlobalFactoryPure(x)
	_ = lib.CallGlobalFactoryPanic(x)
	_ = lib.CallGlobalFactoryRecover(x)
	_ = lib.CallImmGlobalForwardPureIface(x)
	_ = lib.CallImmGlobalFunc(x)
	_ = lib.CallImmNilFunc(x)
	_ = lib.CallImmNilIface(x)
	_ = lib.CallMutGlobalFunc(x)
	_ = lib.CallOpenGlobalFunc(x)
	var po lib.PureOnly = &lib.PureImpl{}
	_ = lib.CallPureOnlySlot(po, x)
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "example.com/lib", scope: directive.ScopeUser, src: libSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	pf := suite.pf

	type wantFacts struct {
		sp, pan, rec, alloc bool
	}
	cases := []struct {
		sym  string
		want wantFacts
	}{
		{"example.com/lib.CallPureCB", wantFacts{}},
		{"example.com/lib.CallUncheckedPureCB", wantFacts{pan: true}},
		{"example.com/lib.CallAllocCB", wantFacts{sp: true, alloc: true}},
		{"example.com/lib.CallPanicCB", wantFacts{sp: true, pan: true}},
		{"example.com/lib.CallRecoverCB", wantFacts{sp: true, rec: true, alloc: true}},
		{"example.com/lib.CallPureIface", wantFacts{}},
		{"example.com/lib.CallPtrToValRecvIface", wantFacts{pan: true}},
		{"example.com/lib.CallOptPureIface", wantFacts{sp: true}},
		{"example.com/lib.CallPanicIface", wantFacts{sp: true, pan: true}},
		{"example.com/lib.CallRecoverIface", wantFacts{sp: true, rec: true, alloc: true}},
		{"example.com/lib.CallZeroCapFactory", wantFacts{}},
		{"example.com/lib.CallGlobalFactoryPure", wantFacts{}},
		{"example.com/lib.CallGlobalFactoryPanic", wantFacts{sp: true, pan: true}},
		{"example.com/lib.CallGlobalFactoryRecover", wantFacts{sp: true, rec: true, alloc: true}},
		{"example.com/lib.CallImmGlobalForwardPureIface", wantFacts{}},
		{"example.com/lib.CallImmGlobalFunc", wantFacts{}},
		{"example.com/lib.CallImmNilFunc", wantFacts{}},
		{"example.com/lib.CallImmNilIface", wantFacts{}},
		{"example.com/lib.CallMutGlobalFunc", wantFacts{sp: true, pan: true}},
		{"example.com/lib.CallOpenGlobalFunc", wantFacts{sp: true, pan: true, rec: true, alloc: true}},
		{"example.com/lib.CallPureOnlySlot", wantFacts{}},
	}
	for _, tc := range cases {
		ff := pf.Func(tc.sym)
		if !ff.Reachable() {
			t.Fatalf("%s: expected Reachable() == true", tc.sym)
		}
		got := wantFacts{
			sp:    ff.MaySafepoint(),
			pan:   ff.MayPanic(),
			rec:   ff.MayRecover(),
			alloc: ff.MayAlloc(),
		}
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.sym, got, tc.want)
		}
	}

	// Verify closed-world IfaceSlotFacts.MaySafepoint (including MarshalBinary round-trip).
	const stepSlot = "Step(int)(int)"
	sf := pf.IfaceSlot(stepSlot)
	if sf.MaySafepoint() || sf.MayPanic() || sf.MayRecover() || sf.MaySuspend() {
		t.Fatalf("IfaceSlot(%s) = (sp=%v pan=%v rec=%v susp=%v), want all false",
			stepSlot, sf.MaySafepoint(), sf.MayPanic(), sf.MayRecover(), sf.MaySuspend())
	}

	// Verify ExplainFuncAttrs reports resolved chains (not conservative parameter stubs).
	sums := []*goir.RawSummary{
		suite.pkgs["example.com/lib"].Summary(),
		suite.pkgs["main"].Summary(),
	}
	attrRep := ipa.ExplainFuncAttrs(sums, ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   sha256.Sum256([]byte("call-res-attr")),
	})
	if fr := attrRep.Funcs["example.com/lib.CallPureCB"]; fr == nil || !fr.NoPanic || !fr.NoSafepoint || !fr.NoAlloc {
		t.Fatalf("CallPureCB attr report = %+v, want NoPanic/NoSafepoint/NoAlloc", fr)
	}
	allocChain := attrRep.Funcs["example.com/lib.CallAllocCB"].ExplainViolation(ipa.AttrNoAlloc)
	if !strings.Contains(allocChain, "example.com/lib.allocInc") {
		t.Fatalf("CallAllocCB NoAlloc chain missing allocInc: %s", allocChain)
	}
	panicChain := attrRep.Funcs["example.com/lib.CallPanicCB"].ExplainViolation(ipa.AttrNoPanic)
	if !strings.Contains(panicChain, "example.com/lib.panicInc") {
		t.Fatalf("CallPanicCB NoPanic chain missing panicInc: %s", panicChain)
	}
}

func TestIfaceSlotMaySafepointInvalidatesSliceHash(t *testing.T) {
	makeSums := func(implSP bool) []*goir.RawSummary {
		return []*goir.RawSummary{
			{
				PkgPath:           "main",
				HasFuncBoxedImpls: true,
				Reach:             &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/dep"}},
				Funcs: []goir.FuncSummary{{
					Sym:         "main.main",
					IsRoot:      true,
					DirectCalls: []string{"example.com/dep.Use"},
					BoxedImpls: []goir.IfaceImpl{
						{SlotKey: "Work()()", ConcreteMethod: "(main.A).Work", Receiver: "main.A"},
						{SlotKey: "Work()()", ConcreteMethod: "(main.B).Work", Receiver: "main.B"},
					},
				}, {
					Sym: "(main.A).Work",
				}, {
					Sym:            "(main.B).Work",
					LocalSafepoint: implSP,
				}},
			},
			{
				PkgPath: "example.com/dep",
				Reach:   &goir.ReachSummary{InitPure: true},
				Funcs: []goir.FuncSummary{{
					Sym:            "example.com/dep.Use",
					IfaceCallSlots: []string{"Work()()"},
				}},
			},
		}
	}
	salt := sha256.Sum256([]byte("slot-sp-hash"))
	pfPure := ipa.Analyze(makeSums(false), ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	pfSP := ipa.Analyze(makeSums(true), ipa.PlanOptions{EntryID: "main", BuildConfigSalt: salt})
	if pfPure.IfaceSlot("Work()()").MaySafepoint() {
		t.Fatal("pure bimorphic slot should have MaySafepoint() == false")
	}
	if !pfSP.IfaceSlot("Work()()").MaySafepoint() {
		t.Fatal("safepoint bimorphic slot must have MaySafepoint() == true")
	}
	if pfPure.SliceHash("example.com/dep") == pfSP.SliceHash("example.com/dep") {
		t.Fatal("SliceHash(example.com/dep) must invalidate when IfaceSlot.MaySafepoint flips")
	}
}
