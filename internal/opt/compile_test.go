package opt_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/inline"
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

// TestCrossPackageInlineViaOptAndBodyReader verifies the Stage 4 BodyReader
// contract end-to-end through opt.Run + inline.Run:
//  1. p.Run(x) -> q.Wrap(x) [calls r.Step(x)] expands q.Wrap so p.Run calls r.Step directly.
//  2. p.Run(x) -> q.Wrap(x) [returns 42] expands q.Wrap to ConstInt 42; editing ONLY
//     q.Wrap's body in the L2 cache to return 99 produces updated caller IR (ConstInt 99).
func TestCrossPackageInlineViaOptAndBodyReader(t *testing.T) {
	buildQ := func(retVal int64, forwardToStep bool) *goir.Package {
		q := goir.NewPackage("example.com/q", 8, 8)
		i64 := q.AddBasicType(goir.TypeInt64)
		sig := q.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := q.NewFuncBuilder("example.com/q.Wrap", sig)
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

	inlinePass := []opt.Pass{
		{
			Name: "inline",
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts opt.Options) error {
				return inline.Run(work, facts, inline.Options{
					MaxCost:  inline.DefaultMaxCost,
					ReadBody: opts.ReadBody,
				})
			},
		},
	}

	// 1. q.Wrap forwards to r.Step -> p.Run expands q.Wrap and invokes r.Step directly.
	qStep := buildQ(0, true)
	outStep, err := opt.Run(srcP, nil, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) {
			f := qStep.Func(sym)
			return f, f.Valid()
		},
		CheckIR: true,
		Passes:  inlinePass,
	})
	if err != nil {
		t.Fatalf("inline forward pass failed: %v", err)
	}
	stepDump := outStep.Func("example.com/p.Run").String()
	if strings.Contains(stepDump, "example.com/q.Wrap") || !strings.Contains(stepDump, "Call <(int64,mem)> [example.com/r.Step]") {
		t.Fatalf("expected q.Wrap expanded into direct r.Step call:\n%s", stepDump)
	}

	// 2. q.Wrap returns 42 -> then edit ONLY q.Wrap's L2 body to return 99 -> caller IR updates!
	q42 := buildQ(42, false)
	out42, err := opt.Run(srcP, nil, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) {
			f := q42.Func(sym)
			return f, f.Valid()
		},
		CheckIR: true,
		Passes:  inlinePass,
	})
	if err != nil {
		t.Fatalf("inline q42 failed: %v", err)
	}
	dump42 := out42.Func("example.com/p.Run").String()
	if strings.Contains(dump42, "example.com/q.Wrap") || !strings.Contains(dump42, "ConstInt <int64> [42]") {
		t.Fatalf("expected q.Wrap expanded to ConstInt 42:\n%s", dump42)
	}

	q99 := buildQ(99, false)
	out99, err := opt.Run(srcP, nil, opt.Options{
		ReadBody: func(sym string) (goir.Func, bool) {
			f := q99.Func(sym)
			return f, f.Valid()
		},
		CheckIR: true,
		Passes:  inlinePass,
	})
	if err != nil {
		t.Fatalf("inline q99 failed: %v", err)
	}
	dump99 := out99.Func("example.com/p.Run").String()
	if strings.Contains(dump99, "example.com/q.Wrap") || !strings.Contains(dump99, "ConstInt <int64> [99]") || dump99 == dump42 {
		t.Fatalf("editing q.Wrap body (42 -> 99) did not produce updated caller IR:\n%s", dump99)
	}
}
