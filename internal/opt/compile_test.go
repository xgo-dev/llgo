package opt_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt"
)

// TestOptRunSingleDeriveSingleFreezeAndCheckIR verifies:
//  1. opt.Run derives ONE mutable working package at stage entry, passes that
//     exact same working package sequentially through all passes, and freezes
//     it ONCE at stage exit while leaving parent src frozen and untouched.
//  2. Enabling CheckIR (-d=checkir) detects a buggy pass immediately between
//     passes before downstream passes execute.
//  3. SSAFuncDump + DumpWriter emits per-pass Go-SSA textual IR dumps.
func TestOptRunSingleDeriveSingleFreezeAndCheckIR(t *testing.T) {
	src := goir.NewPackage("example.com/stage4", 8, 8)
	i64 := src.AddBasicType(goir.TypeInt64)
	sig := src.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := src.NewFuncBuilder("example.com/stage4.Answer", sig)
	b0 := fb.AddBlock()
	c1 := fb.AddConstInt(b0, i64, 1)
	fb.SetBlock(b0, goir.Ret(c1))
	_ = src.AddFunc(fb)
	src.Freeze()

	var seenWork []*goir.Package
	var dumpBuf bytes.Buffer
	out, err := opt.Run(src, nil, opt.Options{
		CheckIR:     true,
		SSAFuncDump: "example.com/stage4.Answer",
		DumpWriter:  &dumpBuf,
		Passes: []opt.Pass{
			{
				Name: "pass1",
				Fn: func(work *goir.Package, _ *ipa.ProgramFacts, _ opt.Options) error {
					if work.IsFrozen() {
						t.Error("pass1 received frozen package, want mutable stage working package")
					}
					seenWork = append(seenWork, work)
					edit := work.Func("example.com/stage4.Answer").CloneInto(work)
					edit.ResetCFG()
					nb := edit.AddBlock()
					c2 := edit.AddConstInt(nb, i64, 2)
					edit.SetBlock(nb, goir.Ret(c2))
					work.ReplaceFunc(edit)
					return nil
				},
			},
			{
				Name: "pass2",
				Fn: func(work *goir.Package, _ *ipa.ProgramFacts, _ opt.Options) error {
					if work.IsFrozen() {
						t.Error("pass2 received frozen package, want same mutable working package")
					}
					seenWork = append(seenWork, work)
					return nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("opt.Run failed: %v", err)
	}
	if len(seenWork) != 2 || seenWork[0] != seenWork[1] || seenWork[0] != out || out == src {
		t.Fatalf("expected all Stage 4 passes to share ONE derived working package: seen=%p,%p out=%p src=%p",
			seenWork[0], seenWork[1], out, src)
	}
	if !out.IsFrozen() || !src.IsFrozen() {
		t.Fatal("both output and parent packages must be frozen on opt.Run exit")
	}
	if !strings.Contains(src.Func("example.com/stage4.Answer").String(), "ConstInt <int64> [1]") {
		t.Fatal("parent src package was mutated")
	}
	if !strings.Contains(out.Func("example.com/stage4.Answer").String(), "ConstInt <int64> [2]") {
		t.Fatal("output package did not reflect pass1 rewrite")
	}
	if !strings.Contains(dumpBuf.String(), "=== pass pass1 ===") || !strings.Contains(dumpBuf.String(), "=== pass pass2 ===") {
		t.Fatalf("SSAFuncDump missing pass headers:\n%s", dumpBuf.String())
	}

	// Verify -d=checkir catches an invalid pass immediately before pass2 runs.
	pass2Ran := false
	_, err = opt.Run(src, nil, opt.Options{
		CheckIR: true,
		Passes: []opt.Pass{
			{
				Name: "broken_pass",
				Fn: func(work *goir.Package, _ *ipa.ProgramFacts, _ opt.Options) error {
					// Register a defined function with a missing terminator (BlockInvalid).
					bad := work.NewFuncBuilder("example.com/stage4.Broken", sig)
					_ = bad.AddBlock()
					work.AddFunc(bad)
					return nil
				},
			},
			{
				Name: "never_runs",
				Fn: func(_ *goir.Package, _ *ipa.ProgramFacts, _ opt.Options) error {
					pass2Ran = true
					return nil
				},
			},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "checkir after broken_pass") {
		t.Fatalf("expected checkir error after broken_pass, got: %v", err)
	}
	if pass2Ran {
		t.Fatal("subsequent pass ran despite -d=checkir failure")
	}
}

// TestCrossPackageInlineViaDefaultOptEntryAndIPASliceHash verifies the full
// L2 RawSummary -> IPA ProgramFacts (SliceHash + InlineCandidate) -> default opt.Run
// contract (WITHOUT overriding Passes):
//  1. Default opt.Run(src, facts, opt.Options{ReadBody: ..., CheckIR: true}) executes
//     inline directly without hitting unimplemented placeholder passes.
//  2. Unrecorded cross-package q.Wrap is NOT inlined: editing q.Wrap (42 -> 99)
//     keeps BOTH p's SliceHash AND p.Run IR identical.
//  3. Recorded q.Wrap (with matching InlineBodyHash) IS expanded: p.Run -> q.Wrap -> r.Step
//     calls r.Step directly, and editing q.Wrap (42 -> 99) + updating IPA changes
//     BOTH p's SliceHash AND p.Run IR.
//  4. Cross-package q.Wrap using an unmapped composite type ([]uintptr) cleanly
//     skips optional inlining without failing opt.Run.
//  5. Cross-package q.Wrap marked PolicyUintptrEscapes is NEVER inlined.
func TestCrossPackageInlineViaDefaultOptEntryAndIPASliceHash(t *testing.T) {
	buildQ := func(retVal int64, forwardToStep bool, policy goir.FuncPolicy) *goir.Package {
		q := goir.NewPackage("example.com/q", 8, 8)
		i64 := q.AddBasicType(goir.TypeInt64)
		sig := q.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := q.NewFuncBuilder("example.com/q.Wrap", sig)
		fb.SetPolicy(policy)
		b0 := fb.AddBlock()
		if forwardToStep {
			symStep := q.AddSymbol("example.com/r.Step")
			mem0 := fb.InitMem()
			arg0 := fb.Param(0)
			res, _ := fb.AddCall(b0, mem0, symStep, []goir.TypeID{i64}, arg0)
			fb.SetBlock(b0, goir.Ret(res[0]))
		} else {
			c := fb.AddConstInt(b0, i64, retVal)
			fb.SetBlock(b0, goir.Ret(c))
		}
		_ = q.AddFunc(fb)
		q.Freeze()
		return q
	}

	srcP := goir.NewPackage("example.com/p", 8, 8)
	i64 := srcP.AddBasicType(goir.TypeInt64)
	sig := srcP.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	symWrap := srcP.AddSymbol("example.com/q.Wrap")
	fb := srcP.NewFuncBuilder("example.com/p.Run", sig)
	b0 := fb.AddBlock()
	mem0 := fb.InitMem()
	x := fb.Param(0)
	res, _ := fb.AddCall(b0, mem0, symWrap, []goir.TypeID{i64}, x)
	fb.SetBlock(b0, goir.Ret(res[0]))
	_ = srcP.AddFunc(fb)
	srcP.Freeze()

	var salt [32]byte
	pSummary := &goir.RawSummary{
		PkgPath: "example.com/p",
		Funcs:   []goir.FuncSummary{{Sym: "example.com/p.Run", DirectCalls: []string{"example.com/q.Wrap"}}},
	}

	// 1. When IPA does NOT record q.Wrap as InlineCandidate, editing q.Wrap (42 -> 99)
	//    must leave BOTH SliceHash AND p.Run IR identical (sound L3 cache reuse).
	q42 := buildQ(42, false, 0)
	q99 := buildQ(99, false, 0)
	factsNoCand := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		pSummary,
		{PkgPath: "example.com/q", Funcs: []goir.FuncSummary{{Sym: "example.com/q.Wrap", InlineCandidate: false}}},
	}, salt)
	outNoCand42, err := opt.Run(srcP, factsNoCand, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := q42.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("default opt.Run (unrecorded q42) failed: %v", err)
	}
	outNoCand99, err := opt.Run(srcP, factsNoCand, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := q99.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("default opt.Run (unrecorded q99) failed: %v", err)
	}
	if outNoCand42.Func("example.com/p.Run").String() != outNoCand99.Func("example.com/p.Run").String() ||
		!strings.Contains(outNoCand42.Func("example.com/p.Run").String(), "example.com/q.Wrap") {
		t.Fatalf("unrecorded cross-pkg q.Wrap must stay uninlined:\n%s", outNoCand42.Func("example.com/p.Run").String())
	}

	// 2. Recorded q.Wrap -> r.Step expands via DEFAULT opt.Run (no Passes override!).
	qStep := buildQ(0, true, 0)
	factsStep := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		pSummary,
		{PkgPath: "example.com/q", Funcs: []goir.FuncSummary{{
			Sym:             "example.com/q.Wrap",
			DirectCalls:     []string{"example.com/r.Step"},
			InlineCandidate: true,
			InlineBodyHash:  goir.FuncBodyHash(qStep.Func("example.com/q.Wrap")),
		}}},
	}, salt)
	outStep, err := opt.Run(srcP, factsStep, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := qStep.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("default opt.Run inline forward failed: %v", err)
	}
	stepDump := outStep.Func("example.com/p.Run").String()
	if strings.Contains(stepDump, "example.com/q.Wrap") || !strings.Contains(stepDump, "Call <(int64,mem)> [example.com/r.Step]") {
		t.Fatalf("expected q.Wrap expanded into direct r.Step call:\n%s", stepDump)
	}

	// 3. Recorded q42 -> q99: stale body mismatch refused; updated IPA invalidates SliceHash AND updates IR!
	facts42 := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		pSummary,
		{PkgPath: "example.com/q", Funcs: []goir.FuncSummary{{
			Sym:             "example.com/q.Wrap",
			InlineCandidate: true,
			InlineBodyHash:  goir.FuncBodyHash(q42.Func("example.com/q.Wrap")),
		}}},
	}, salt)
	facts99 := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		pSummary,
		{PkgPath: "example.com/q", Funcs: []goir.FuncSummary{{
			Sym:             "example.com/q.Wrap",
			InlineCandidate: true,
			InlineBodyHash:  goir.FuncBodyHash(q99.Func("example.com/q.Wrap")),
		}}},
	}, salt)
	if facts42.SliceHash("example.com/p") == facts99.SliceHash("example.com/p") {
		t.Fatal("editing recorded inline candidate q.Wrap (42 -> 99) must change p's SliceHash")
	}

	// Stale BodyReader (q99 body paired with facts42 hash) must refuse inlining.
	outStale, err := opt.Run(srcP, facts42, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := q99.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("opt.Run with stale body failed: %v", err)
	}
	if !strings.Contains(outStale.Func("example.com/p.Run").String(), "example.com/q.Wrap") {
		t.Fatal("inline must refuse cross-package body whose hash mismatches IPA InlineBodyHash")
	}

	out42, err := opt.Run(srcP, facts42, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := q42.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("opt.Run q42 failed: %v", err)
	}
	out99, err := opt.Run(srcP, facts99, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := q99.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("opt.Run q99 failed: %v", err)
	}
	if !strings.Contains(out42.Func("example.com/p.Run").String(), "ConstInt <int64> [42]") ||
		!strings.Contains(out99.Func("example.com/p.Run").String(), "ConstInt <int64> [99]") {
		t.Fatalf("expected updated caller IR (42 vs 99):\n42:\n%s\n99:\n%s",
			out42.Func("example.com/p.Run").String(), out99.Func("example.com/p.Run").String())
	}

	// 4. Bidirectional PolicyUintptrEscapes cache soundness: identical signature & body
	//    with only PolicyUintptrEscapes toggled MUST produce distinct FuncBodyHash and
	//    distinct caller SliceHash; default opt.Run expands plain and preserves escaped.
	qPlain := buildQ(7, false, 0)
	qEsc := buildQ(7, false, goir.PolicyUintptrEscapes)
	hPlain := goir.FuncBodyHash(qPlain.Func("example.com/q.Wrap"))
	hEsc := goir.FuncBodyHash(qEsc.Func("example.com/q.Wrap"))
	if hPlain == hEsc {
		t.Fatal("toggling PolicyUintptrEscapes on identical signature/body must change FuncBodyHash")
	}
	factsPlain := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		pSummary,
		{PkgPath: "example.com/q", Funcs: []goir.FuncSummary{{
			Sym:             "example.com/q.Wrap",
			InlineCandidate: true,
			InlineBodyHash:  hPlain,
		}}},
	}, salt)
	factsEsc := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		pSummary,
		{PkgPath: "example.com/q", Funcs: []goir.FuncSummary{{
			Sym:             "example.com/q.Wrap",
			InlineCandidate: true,
			InlineBodyHash:  hEsc,
		}}},
	}, salt)
	if factsPlain.SliceHash("example.com/p") == factsEsc.SliceHash("example.com/p") {
		t.Fatal("toggling PolicyUintptrEscapes on inline candidate must invalidate caller SliceHash")
	}
	outPlain, err := opt.Run(srcP, factsPlain, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := qPlain.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("opt.Run with plain callee failed: %v", err)
	}
	if strings.Contains(outPlain.Func("example.com/p.Run").String(), "example.com/q.Wrap") ||
		!strings.Contains(outPlain.Func("example.com/p.Run").String(), "ConstInt <int64> [7]") {
		t.Fatalf("expected plain q.Wrap to inline:\n%s", outPlain.Func("example.com/p.Run").String())
	}
	outEsc, err := opt.Run(srcP, factsEsc, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := qEsc.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("opt.Run with PolicyUintptrEscapes callee failed: %v", err)
	}
	if !strings.Contains(outEsc.Func("example.com/p.Run").String(), "example.com/q.Wrap") {
		t.Fatal("cross-package PolicyUintptrEscapes callee must NOT be inlined")
	}
	// Cross-pairing plain IPA hash with escaped body must also refuse expansion.
	outCrossMismatch, err := opt.Run(srcP, factsPlain, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := qEsc.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("opt.Run with cross-mismatched policy body failed: %v", err)
	}
	if !strings.Contains(outCrossMismatch.Func("example.com/p.Run").String(), "example.com/q.Wrap") {
		t.Fatal("mismatched policy hash/body must refuse inlining")
	}

	// 5. Optional inlining must skip (not fail!) when q.Wrap uses an unmapped named
	//    composite type (e.g. a callee-private named struct) not present in caller package p,
	//    while unnamed pointer/slice/array wrappers over basic scalars (like []uintptr) map cleanly.
	qSlice := goir.NewPackage("example.com/qs", 8, 8)
	qUptr := qSlice.AddBasicType(goir.TypeUintptr)
	qPrivStruct := qSlice.AddStructType("example.com/qs.privBox", []goir.FieldDesc{{Name: "X", TypeID: qUptr}})
	qPrivPtr := qSlice.AddPointerType(qPrivStruct)
	qWrapSig := qSlice.AddFuncType([]goir.TypeID{qUptr}, nil, directive.CallConvGo, false)
	symConsume := qSlice.AddSymbol("example.com/r.Consume")
	qfb := qSlice.NewFuncBuilder("example.com/qs.Wrap", qWrapSig)
	qb0 := qfb.AddBlock()
	qmem := qfb.InitMem()
	nilPriv := qfb.AddConstNil(qb0, qPrivPtr)
	_, _ = qfb.AddCall(qb0, qmem, symConsume, nil, nilPriv)
	qfb.SetBlock(qb0, goir.Ret())
	qWrapFn := qSlice.AddFunc(qfb)
	qSlice.Freeze()

	pNoSlice := goir.NewPackage("example.com/ps", 8, 8)
	pUptr := pNoSlice.AddBasicType(goir.TypeUintptr)
	pCallSig := pNoSlice.AddFuncType([]goir.TypeID{pUptr}, nil, directive.CallConvGo, false)
	symQWrap := pNoSlice.AddSymbol("example.com/qs.Wrap")
	pfb := pNoSlice.NewFuncBuilder("example.com/ps.Run", pCallSig)
	pb0 := pfb.AddBlock()
	pmem := pfb.InitMem()
	pp0 := pfb.Param(0)
	_, _ = pfb.AddCall(pb0, pmem, symQWrap, nil, pp0)
	pfb.SetBlock(pb0, goir.Ret())
	_ = pNoSlice.AddFunc(pfb)
	pNoSlice.Freeze()

	factsSlice := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{PkgPath: "example.com/ps", Funcs: []goir.FuncSummary{{Sym: "example.com/ps.Run", DirectCalls: []string{"example.com/qs.Wrap"}}}},
		{PkgPath: "example.com/qs", Funcs: []goir.FuncSummary{{
			Sym:             "example.com/qs.Wrap",
			InlineCandidate: true,
			InlineBodyHash:  goir.FuncBodyHash(qWrapFn),
		}}},
	}, salt)
	outSkipped, err := opt.Run(pNoSlice, factsSlice, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) { f := qSlice.Func(sym); return f, f.Valid() },
		CheckIR:  true,
	})
	if err != nil {
		t.Fatalf("optional inline with unmapped named struct must skip call instead of failing opt.Run: %v", err)
	}
	if !strings.Contains(outSkipped.Func("example.com/ps.Run").String(), "example.com/qs.Wrap") {
		t.Fatal("expected qs.Wrap call to be preserved when *qs.privBox cannot be mapped into ps")
	}

	// 6. Warm-cache stability: editing an unrelated private function's string OR
	//    duplicating equivalent TypeIDs in q must preserve BOTH q.Wrap's FuncBodyHash
	//    AND caller p's SliceHash, while changing q.Wrap's actual call target invalidates both.
	buildQWarm := func(privStr string, dupInt64 bool, target string) *goir.Package {
		q := goir.NewPackage("example.com/q", 8, 8)
		strT := q.AddBasicType(goir.TypeString)
		i64Sig := q.AddBasicType(goir.TypeInt64)
		i64Body := i64Sig
		if dupInt64 {
			i64Body = q.AddBasicType(goir.TypeInt64)
		}
		privSig := q.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
		pfb := q.NewFuncBuilder("example.com/q.priv", privSig)
		pb0 := pfb.AddBlock()
		ps := pfb.AddConstString(pb0, strT, privStr) // occupies SymID(0)
		pfb.SetBlock(pb0, goir.Ret(ps))
		_ = q.AddFunc(pfb)

		wrapSig := q.AddFuncType([]goir.TypeID{i64Sig}, []goir.TypeID{i64Sig}, directive.CallConvGo, false)
		wfb := q.NewFuncBuilder("example.com/q.Wrap", wrapSig)
		wb0 := wfb.AddBlock()
		if target != "" {
			sym := q.AddSymbol(target)
			res, _ := wfb.AddCall(wb0, wfb.InitMem(), sym, []goir.TypeID{i64Body}, wfb.Param(0))
			wfb.SetBlock(wb0, goir.Ret(res[0]))
		} else {
			c7 := wfb.AddConstInt(wb0, i64Body, 7)
			wfb.SetBlock(wb0, goir.Ret(c7))
		}
		_ = q.AddFunc(wfb)
		q.Freeze()
		return q
	}

	qW1 := buildQWarm("v1", false, "")
	qW2 := buildQWarm("v2", false, "")
	qW3 := buildQWarm("v1", true, "")
	qWCallA := buildQWarm("v1", false, "example.com/r.StepA")
	qWCallB := buildQWarm("v1", false, "example.com/r.StepB")

	sliceForQ := func(q *goir.Package, directCalls []string) ([32]byte, [32]byte) {
		bh := goir.FuncBodyHash(q.Func("example.com/q.Wrap"))
		facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
			pSummary,
			{PkgPath: "example.com/q", Funcs: []goir.FuncSummary{{
				Sym:             "example.com/q.Wrap",
				DirectCalls:     directCalls,
				InlineCandidate: true,
				InlineBodyHash:  bh,
			}}},
		}, salt)
		return bh, facts.SliceHash("example.com/p")
	}

	bh1, sh1 := sliceForQ(qW1, nil)
	bh2, sh2 := sliceForQ(qW2, nil)
	bh3, sh3 := sliceForQ(qW3, nil)
	if bh1 != bh2 || sh1 != sh2 {
		t.Fatal("unrelated private string edit changed q.Wrap FuncBodyHash or caller p SliceHash")
	}
	if bh1 != bh3 || sh1 != sh3 {
		t.Fatal("duplicating equivalent TypeID in q changed q.Wrap FuncBodyHash or caller p SliceHash")
	}
	bhA, shA := sliceForQ(qWCallA, []string{"example.com/r.StepA"})
	bhB, shB := sliceForQ(qWCallB, []string{"example.com/r.StepB"})
	if bhA == bhB || shA == shB {
		t.Fatal("changing actual call target in q.Wrap must change both FuncBodyHash and caller SliceHash")
	}

	// Recursive struct `type Node struct { Next *Node }` with `func Wrap(*Node)`:
	// sharing vs duplicating `*Node` TypeID must keep BOTH FuncBodyHash and caller SliceHash identical.
	buildQNode := func(duplicatePtr bool) *goir.Package {
		q := goir.NewPackage("example.com/q", 8, 8)
		nodeID := q.DeclareNamedType("example.com/q.Node")
		nextPtr := q.AddPointerType(nodeID)
		q.CompleteStructType(nodeID, []goir.FieldDesc{{Name: "Next", TypeID: nextPtr}})
		paramPtr := nextPtr
		if duplicatePtr {
			paramPtr = q.AddPointerType(nodeID)
		}
		sig := q.AddFuncType([]goir.TypeID{paramPtr}, nil, directive.CallConvGo, false)
		fb := q.NewFuncBuilder("example.com/q.Wrap", sig)
		b0 := fb.AddBlock()
		fb.SetBlock(b0, goir.Ret())
		_ = q.AddFunc(fb)
		q.Freeze()
		return q
	}
	bhNode1, shNode1 := sliceForQ(buildQNode(false), nil)
	bhNode2, shNode2 := sliceForQ(buildQNode(true), nil)
	if bhNode1 != bhNode2 || shNode1 != shNode2 {
		t.Fatal("duplicating *Node TypeID for recursive struct changed q.Wrap FuncBodyHash or caller p SliceHash")
	}
}
