package ipa_test

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func TestMayBareRecoverDeferPartitionAndCodec(t *testing.T) {
	const libSrc = `package lib

//go:noinline
func DirectBareRecover() any {
	return recover()
}

//go:noinline
func CallerOfBareRecover() any {
	return DirectBareRecover()
}

//go:noinline
func SelfContainedDefer(x int) (r int) {
	defer func() {
		if recover() != nil {
			r = -1
		}
	}()
	if x < 0 {
		panic("boom")
	}
	return x + 1
}

//go:noinline
func noopCleanup() {}

//go:noinline
func DeferCleanCallingSelfContained(x int) int {
	defer noopCleanup()
	return SelfContainedDefer(x)
}

//go:noinline
func CallerOfSelfContained(x int) int {
	return SelfContainedDefer(x)
}

//go:noinline
func DirectDeferBuiltinRecover(x int) int {
	defer recover()
	if x < 0 {
		panic("boom")
	}
	return x + 2
}

//go:noinline
func CallerOfDeferBuiltinRecover(x int) int {
	return DirectDeferBuiltinRecover(x)
}

type Runner interface {
	Run(int) int
}

type safeRunner struct{}

//go:noinline
func (safeRunner) Run(x int) int {
	return SelfContainedDefer(x)
}

//go:noinline
func CallSafeIface(r Runner, x int) int {
	if r != nil {
		return r.Run(x)
	}
	return x
}

func MakeSafeRunner() Runner { return safeRunner{} }
`
	const mainSrc = `package main

import "example.com/lib"

func main() {
	go func() {}()
	_ = lib.CallerOfBareRecover()
	_ = lib.CallerOfSelfContained(1)
	_ = lib.DeferCleanCallingSelfContained(1)
	_ = lib.CallerOfDeferBuiltinRecover(1)
	_ = lib.CallSafeIface(lib.MakeSafeRunner(), 1)
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "example.com/lib", scope: directive.ScopeUser, src: libSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	pf := suite.pf

	cases := []struct {
		sym           string
		wantRec       bool
		wantBareRec   bool
		wantDeferBare bool
		wantDepth     bool
	}{
		{"example.com/lib.DirectBareRecover", true, true, false, true},
		{"example.com/lib.CallerOfBareRecover", true, true, false, true},
		{"example.com/lib.SelfContainedDefer", true, false, true, true},
		{"example.com/lib.DeferCleanCallingSelfContained", true, false, false, false},
		{"example.com/lib.CallerOfSelfContained", true, false, false, false},
		{"example.com/lib.DirectDeferBuiltinRecover", true, true, false, true},
		{"example.com/lib.CallerOfDeferBuiltinRecover", true, true, false, true},
		{"example.com/lib.CallSafeIface", true, false, false, false},
	}
	for _, tc := range cases {
		ff := pf.Func(tc.sym)
		if !ff.Reachable() {
			t.Fatalf("%s: expected reachable", tc.sym)
		}
		if ff.MayRecover() != tc.wantRec ||
			ff.MayBareRecover() != tc.wantBareRec ||
			ff.DeferBareRecover() != tc.wantDeferBare ||
			ff.NeedsEHCallDepth() != tc.wantDepth {
			t.Errorf("%s: got (MayRecover=%v, MayBareRecover=%v, DeferBareRecover=%v, NeedsEHCallDepth=%v), want (%v, %v, %v, %v)",
				tc.sym, ff.MayRecover(), ff.MayBareRecover(), ff.DeferBareRecover(), ff.NeedsEHCallDepth(),
				tc.wantRec, tc.wantBareRec, tc.wantDeferBare, tc.wantDepth)
		}
	}

	const runSlot = "Run(int)(int)"
	sf := pf.IfaceSlot(runSlot)
	if !sf.MayRecover() || sf.MayBareRecover() {
		t.Fatalf("IfaceSlot(%s) = (MayRecover=%v, MayBareRecover=%v), want (true, false)",
			runSlot, sf.MayRecover(), sf.MayBareRecover())
	}

	raw, err := pf.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	dec, err := ipa.UnmarshalProgramFacts(raw)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}
	for _, tc := range cases {
		ff := dec.Func(tc.sym)
		if ff.MayRecover() != tc.wantRec ||
			ff.MayBareRecover() != tc.wantBareRec ||
			ff.DeferBareRecover() != tc.wantDeferBare ||
			ff.NeedsEHCallDepth() != tc.wantDepth {
			t.Errorf("decoded %s: got (%v, %v, %v, %v), want (%v, %v, %v, %v)",
				tc.sym, ff.MayRecover(), ff.MayBareRecover(), ff.DeferBareRecover(), ff.NeedsEHCallDepth(),
				tc.wantRec, tc.wantBareRec, tc.wantDeferBare, tc.wantDepth)
		}
	}
	decSF := dec.IfaceSlot(runSlot)
	if !decSF.MayRecover() || decSF.MayBareRecover() {
		t.Fatalf("decoded IfaceSlot(%s) = (MayRecover=%v, MayBareRecover=%v), want (true, false)",
			runSlot, decSF.MayRecover(), decSF.MayBareRecover())
	}

	// Verify ComputeSliceHash changes when a callee flips MayBareRecover.
	libSum := suite.pkgs["example.com/lib"].Summary()
	mainSum := suite.pkgs["main"].Summary()
	salt := sha256.Sum256([]byte("bare-rec-slice-hash"))
	hBefore := pf.ComputeSliceHash(mainSum, salt)
	mutLib := libSum.Clone()
	for i := range mutLib.Funcs {
		if mutLib.Funcs[i].Sym == "example.com/lib.SelfContainedDefer" {
			mutLib.Funcs[i].LocalBareRecover = true
		}
	}
	pfMut := ipa.Analyze([]*goir.RawSummary{mutLib, mainSum}, ipa.PlanOptions{
		EntryID:         "main",
		BuildConfigSalt: salt,
	})
	if !pfMut.Func("example.com/lib.CallerOfSelfContained").MayBareRecover() {
		t.Fatal("mutated CallerOfSelfContained expected MayBareRecover=true")
	}
	hAfter := pfMut.ComputeSliceHash(mainSum, salt)
	if hBefore == hAfter {
		t.Fatal("ComputeSliceHash failed to invalidate when callee MayBareRecover changed")
	}

	// Verify shared stdlib SliceHash remains entry-independent while non-shared
	// callers still observe exact closed-world MayBareRecover across shared std.
	stdIO := &goir.RawSummary{
		PkgPath: "std/io",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "std/io.Copy", IfaceCallSlots: []string{"io.Reader.Read"}}},
	}
	entryNoBare := &goir.RawSummary{
		PkgPath: "entryNoBare",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "entryNoBare.Main", IsRoot: true, DirectCalls: []string{"std/io.Copy"}}},
	}
	entryWithBare := &goir.RawSummary{
		PkgPath: "entryWithBare",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "entryWithBare.Main", IsRoot: true, DirectCalls: []string{"std/io.Copy", "entryWithBare.R.Read"}},
			{Sym: "entryWithBare.R.Read", LocalRecover: true, LocalBareRecover: true},
		},
		BoxedImpls: []goir.IfaceImpl{{SlotKey: "io.Reader.Read", ConcreteMethod: "entryWithBare.R.Read"}},
	}
	pfNoBare := ipa.Analyze([]*goir.RawSummary{entryNoBare, stdIO}, ipa.PlanOptions{
		EntryID:         "entryNoBare",
		KeepAllSafeStd:  []string{"std/io"},
		BuildConfigSalt: salt,
	})
	pfWithBare := ipa.Analyze([]*goir.RawSummary{entryWithBare, stdIO}, ipa.PlanOptions{
		EntryID:         "entryWithBare",
		KeepAllSafeStd:  []string{"std/io"},
		BuildConfigSalt: salt,
	})
	if pfNoBare.SliceHash("std/io") != pfWithBare.SliceHash("std/io") {
		t.Fatal("shared std/io SliceHash must remain invariant across entry bare-recover impls")
	}
	if pfNoBare.Func("entryNoBare.Main").MayBareRecover() {
		t.Fatal("entryNoBare.Main must not be tainted with MayBareRecover by shared std/io")
	}
	if !pfWithBare.Func("entryWithBare.Main").MayBareRecover() {
		t.Fatal("entryWithBare.Main must observe MayBareRecover through shared std/io iface call")
	}
}

func TestMayPanicLocalAddrBoundsAndNonNilDirectCall(t *testing.T) {
	const libSrc = `package lib

import "unsafe"

type eface struct {
	typ  unsafe.Pointer
	word unsafe.Pointer
}

type TypeDesc struct {
	Kind uint8
}

//go:noinline
func (t *TypeDesc) GetKind() uint8 {
	return t.Kind
}

//go:noinline
func TypePtrOf(a any) unsafe.Pointer {
	e := (*eface)(unsafe.Pointer(&a))
	return e.typ
}

//go:noinline
func HasPrefixLike(s, prefix string) bool {
	return len(s) >= len(prefix) && s[0:len(prefix)] == prefix
}

//go:noinline
func CheckedGetKind(t *TypeDesc) uint8 {
	if t == nil {
		return 0
	}
	return t.GetKind()
}

//go:noinline
func UncheckedGetKind(t *TypeDesc) uint8 {
	return t.GetKind()
}

//go:noinline
func UnsafeDerefWord(a any) int8 {
	return *(*int8)((*eface)(unsafe.Pointer(&a)).word)
}
`
	const mainSrc = `package main

import "example.com/lib"

func main() {
	go func() {}()
	var d lib.TypeDesc
	_ = lib.TypePtrOf(1)
	_ = lib.HasPrefixLike("hello", "he")
	_ = lib.CheckedGetKind(&d)
	_ = lib.UncheckedGetKind(&d)
	_ = lib.UnsafeDerefWord(int8(3))
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "example.com/lib", scope: directive.ScopeUser, src: libSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	pf := suite.pf

	cases := []struct {
		sym       string
		wantPanic bool
	}{
		{"example.com/lib.TypePtrOf", false},
		{"example.com/lib.HasPrefixLike", false},
		{"(*example.com/lib.TypeDesc).GetKind", true},
		{"example.com/lib.CheckedGetKind", false},
		{"example.com/lib.UncheckedGetKind", true},
		{"example.com/lib.UnsafeDerefWord", true},
	}
	for _, tc := range cases {
		ff := pf.Func(tc.sym)
		if !ff.Reachable() {
			t.Fatalf("%s: expected reachable", tc.sym)
		}
		if ff.MayPanic() != tc.wantPanic {
			t.Errorf("%s: MayPanic()=%v, want %v", tc.sym, ff.MayPanic(), tc.wantPanic)
		}
	}
}

func TestBareRecoverAuditSoundnessAndDiagnostics(t *testing.T) {
	salt := sha256.Sum256([]byte("bare-recover-audit-soundness"))

	// (a) NewFuncFacts and FuncFactsFromDerived stay conservatively sound.
	ffNew := ipa.NewFuncFacts(true, false, false, false, ipa.EscapeSummary{})
	if !ffNew.MayBareRecover() || !ffNew.NeedsEHCallDepth() || !ffNew.MayNilFault() {
		t.Fatalf("NewFuncFacts must set MayBareRecover/NeedsEHCallDepth/MayNilFault, got (%v, %v, %v)",
			ffNew.MayBareRecover(), ffNew.NeedsEHCallDepth(), ffNew.MayNilFault())
	}
	ffDer := ipa.FuncFactsFromDerived(goir.DerivedFuncFacts{MaySuspend: false, MaySafepoint: true})
	if !ffDer.MayBareRecover() || !ffDer.NeedsEHCallDepth() || !ffDer.MayNilFault() {
		t.Fatalf("FuncFactsFromDerived must set MayBareRecover/NeedsEHCallDepth/MayNilFault, got (%v, %v, %v)",
			ffDer.MayBareRecover(), ffDer.NeedsEHCallDepth(), ffDer.MayNilFault())
	}

	// (b) NewFactsFromSummariesWithOptions propagates DeferBareRecover across defer-only direct calls.
	sumOnly := &goir.RawSummary{
		PkgPath: "example.com/sumonly",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/sumonly.Helper", LocalRecover: true, LocalBareRecover: true},
			{
				Sym:                  "example.com/sumonly.WithDeferHelper",
				IsRoot:               true,
				HasDefer:             true,
				DirectCalls:          []string{"example.com/sumonly.Helper"},
				DeferOnlyDirectCalls: []string{"example.com/sumonly.Helper"},
			},
		},
	}
	pfSum := ipa.NewFactsFromSummariesWithOptions([]*goir.RawSummary{sumOnly}, ipa.PlanOptions{
		EntryID:         "example.com/sumonly",
		BuildConfigSalt: salt,
	})
	ffW := pfSum.Func("example.com/sumonly.WithDeferHelper")
	if ffW.MayBareRecover() || !ffW.DeferBareRecover() || !ffW.NeedsEHCallDepth() {
		t.Fatalf("WithDeferHelper under summary fallback: got (MayBare=%v, DeferBare=%v, NeedsDepth=%v), want (false, true, true)",
			ffW.MayBareRecover(), ffW.DeferBareRecover(), ffW.NeedsEHCallDepth())
	}

	// (c) Defer-only param calls and mixed defer/non-defer param calls under paramFailReason != "".
	const sigVoid = "func()->()"
	sharedParamPkg := &goir.RawSummary{
		PkgPath: "std/param",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{
				Sym:                "std/param.DeferOnlyCB",
				HasDefer:           true,
				ParamCount:         1,
				ParamCallMask:      1 << 0,
				DeferOnlyParamMask: 1 << 0,
				ParamCallSigs:      []goir.ParamSig{{ParamIdx: 0, SigKey: sigVoid}},
			},
			{
				Sym:                "std/param.MixedCB",
				HasDefer:           true,
				ParamCount:         2,
				ParamCallMask:      (1 << 0) | (1 << 1),
				DeferOnlyParamMask: 1 << 0,
				ParamCallSigs: []goir.ParamSig{
					{ParamIdx: 0, SigKey: sigVoid},
					{ParamIdx: 1, SigKey: sigVoid},
				},
			},
		},
	}
	entryParam := &goir.RawSummary{
		PkgPath: "entry/param",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "entry/param.Main",
				IsRoot:      true,
				DirectCalls: []string{"std/param.DeferOnlyCB", "std/param.MixedCB", "entry/param.BareCB"},
				FuncValSigs: []goir.FuncSigTarget{{SigKey: sigVoid, TargetSym: "entry/param.BareCB"}},
			},
			{Sym: "entry/param.BareCB", LocalRecover: true, LocalBareRecover: true},
		},
	}
	pfParam := ipa.Analyze([]*goir.RawSummary{entryParam, sharedParamPkg}, ipa.PlanOptions{
		EntryID:         "entry/param",
		KeepAllSafeStd:  []string{"std/param"},
		BuildConfigSalt: salt,
	})
	ffDeferCB := pfParam.Func("std/param.DeferOnlyCB")
	if !ffDeferCB.NeedsEHCallDepth() || !ffDeferCB.DeferBareRecover() {
		t.Fatalf("std/param.DeferOnlyCB under paramFailReason: got (MayBare=%v, DeferBare=%v, NeedsDepth=%v), want DeferBare=true NeedsDepth=true",
			ffDeferCB.MayBareRecover(), ffDeferCB.DeferBareRecover(), ffDeferCB.NeedsEHCallDepth())
	}
	ffMixedCB := pfParam.Func("std/param.MixedCB")
	if !ffMixedCB.MayBareRecover() || !ffMixedCB.NeedsEHCallDepth() {
		t.Fatalf("std/param.MixedCB under paramFailReason: got (MayBare=%v, NeedsDepth=%v), want (true, true)",
			ffMixedCB.MayBareRecover(), ffMixedCB.NeedsEHCallDepth())
	}

	// (d) Closed-world runtime/sharedStd function calling an open GlobalFuncCalls when a bare-recover callback exists.
	rtGlobalPkg := &goir.RawSummary{
		PkgPath: "runtime",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{
				Sym: "runtime.CallGlobalHook",
				GlobalFuncCalls: []goir.GlobalFuncCall{{
					GlobalSym: "runtime.globalHook",
					SigKey:    sigVoid,
				}},
			},
		},
	}
	entryGlobal := &goir.RawSummary{
		PkgPath: "entry/global",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{
				Sym:         "entry/global.Main",
				IsRoot:      true,
				DirectCalls: []string{"runtime.CallGlobalHook", "entry/global.BareHook"},
				FuncValSigs: []goir.FuncSigTarget{{SigKey: sigVoid, TargetSym: "entry/global.BareHook"}},
			},
			{Sym: "entry/global.BareHook", LocalRecover: true, LocalBareRecover: true},
		},
	}
	pfGlob := ipa.Analyze([]*goir.RawSummary{entryGlobal, rtGlobalPkg}, ipa.PlanOptions{
		EntryID:         "entry/global",
		BuildConfigSalt: salt,
	})
	if !pfGlob.Func("runtime.CallGlobalHook").MayBareRecover() || !pfGlob.Func("entry/global.Main").MayBareRecover() {
		t.Fatalf("runtime.CallGlobalHook and caller must observe MayBareRecover=true, got (%v, %v)",
			pfGlob.Func("runtime.CallGlobalHook").MayBareRecover(), pfGlob.Func("entry/global.Main").MayBareRecover())
	}

	// (e) ExplainProgram exposes MayBareRecover, DeferBareRecover, BareRecoverChain, and NormalizeDiagAttr.
	diagPkg := &goir.RawSummary{
		PkgPath: "entry/diag",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "entry/diag.Main", IsRoot: true, DirectCalls: []string{"entry/diag.Caller", "entry/diag.SelfContained"}},
			{Sym: "entry/diag.Caller", DirectCalls: []string{"entry/diag.BareLeaf"}},
			{Sym: "entry/diag.BareLeaf", LocalRecover: true, LocalBareRecover: true},
			{
				Sym:                  "entry/diag.SelfContained",
				HasDefer:             true,
				DirectCalls:          []string{"entry/diag.BareLeaf"},
				DeferOnlyDirectCalls: []string{"entry/diag.BareLeaf"},
			},
		},
	}
	pd := ipa.ExplainProgram([]*goir.RawSummary{diagPkg}, ipa.PlanOptions{EntryID: "entry/diag", BuildConfigSalt: salt})
	fdCaller := pd.Funcs["entry/diag.Caller"]
	if fdCaller == nil || !fdCaller.MayBareRecover || len(fdCaller.BareRecoverChain) < 2 {
		t.Fatalf("ExplainProgram Caller: got MayBare=%v chain=%v, want MayBare=true and >=2 chain steps",
			fdCaller != nil && fdCaller.MayBareRecover, fdCaller.BareRecoverChain)
	}
	fdSelf := pd.Funcs["entry/diag.SelfContained"]
	if fdSelf == nil || fdSelf.MayBareRecover || !fdSelf.DeferBareRecover {
		t.Fatalf("ExplainProgram SelfContained: got (MayBare=%v, DeferBare=%v), want (false, true)",
			fdSelf != nil && fdSelf.MayBareRecover, fdSelf != nil && fdSelf.DeferBareRecover)
	}
	canon, wantFalse, err := ipa.NormalizeDiagAttr("MayBareRecover")
	if err != nil || canon != "MayBareRecover" || wantFalse {
		t.Fatalf("NormalizeDiagAttr(MayBareRecover) = (%q, %v, %v)", canon, wantFalse, err)
	}
	canon, wantFalse, err = ipa.NormalizeDiagAttr("NoBareRecover")
	if err != nil || canon != "MayBareRecover" || !wantFalse {
		t.Fatalf("NormalizeDiagAttr(NoBareRecover) = (%q, %v, %v)", canon, wantFalse, err)
	}
	if ok, err := fdCaller.MatchAttr("MayBareRecover"); err != nil || !ok {
		t.Fatalf("Caller MatchAttr(MayBareRecover) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := fdSelf.MatchAttr("NoBareRecover"); err != nil || !ok {
		t.Fatalf("SelfContained MatchAttr(NoBareRecover) = (%v, %v), want (true, nil)", ok, err)
	}
	if len(fdCaller.ChainForAttr("MayBareRecover")) < 2 {
		t.Fatalf("ChainForAttr(MayBareRecover) = %v, want >=2 entries", fdCaller.ChainForAttr("MayBareRecover"))
	}
}
