package inline_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/inline"
	"github.com/xgo-dev/llgo/internal/ipa"
)

// TestInlineRunGuardsCrossPkgWithIPAAndPreservesUintptrEscapes verifies:
//  1. inline.Run rejects frozen packages (opt.Run owns Derive/Freeze).
//  2. Cross-package callees NOT recorded in IPA facts.InlineCandidate are NEVER
//     inlined (preserving SliceHash soundness).
//  3. Cross-package callees recorded with matching InlineBodyHash ARE expanded.
//  4. Callees carrying PolicyUintptrEscapes (//go:uintptrescapes) are NEVER
//     inlined, preserving the call site for Stage 4 escape / Stage 6 KeepAlive.
func TestInlineRunGuardsCrossPkgWithIPAAndPreservesUintptrEscapes(t *testing.T) {
	q := goir.NewPackage("example.com/q", 8, 8)
	qI64 := q.AddBasicType(goir.TypeInt64)
	qSig := q.AddFuncType(nil, []goir.TypeID{qI64}, directive.CallConvGo, false)
	qFB := q.NewFuncBuilder("example.com/q.Const", qSig)
	qb := qFB.AddBlock()
	qc := qFB.AddConstInt(qb, qI64, 7)
	qFB.SetBlock(qb, goir.Ret(qc))
	qConst := q.AddFunc(qFB)
	q.Freeze()

	p := goir.NewPackage("example.com/p", 8, 8)
	pI64 := p.AddBasicType(goir.TypeInt64)
	pUptr := p.AddBasicType(goir.TypeUintptr)
	pSig := p.AddFuncType(nil, []goir.TypeID{pI64}, directive.CallConvGo, false)
	escSig := p.AddFuncType([]goir.TypeID{pUptr}, []goir.TypeID{pUptr}, directive.CallConvGo, false)

	// Same-package //go:uintptrescapes helper MUST NOT be inlined.
	escFB := p.NewFuncBuilder("example.com/p.Syscall", escSig)
	escFB.AddPolicy(goir.PolicyUintptrEscapes)
	eb := escFB.AddBlock()
	ep0 := escFB.Param(0)
	escFB.SetBlock(eb, goir.Ret(ep0))
	_ = p.AddFunc(escFB)

	symEsc := p.AddSymbol("example.com/p.Syscall")
	escCallerFB := p.NewFuncBuilder("example.com/p.CallSyscall", escSig)
	ecb := escCallerFB.AddBlock()
	ecmem := escCallerFB.InitMem()
	ecp0 := escCallerFB.Param(0)
	ecRes, _ := escCallerFB.AddCall(ecb, ecmem, symEsc, []goir.TypeID{pUptr}, ecp0)
	escCallerFB.SetBlock(ecb, goir.Ret(ecRes[0]))
	_ = p.AddFunc(escCallerFB)

	symQ := p.AddSymbol("example.com/q.Const")
	pFB := p.NewFuncBuilder("example.com/p.Caller", pSig)
	pb := pFB.AddBlock()
	pmem := pFB.InitMem()
	res, _ := pFB.AddCall(pb, pmem, symQ, []goir.TypeID{pI64})
	pFB.SetBlock(pb, goir.Ret(res[0]))
	_ = p.AddFunc(pFB)
	p.Freeze()

	if err := inline.Run(p, nil, inline.Options{}); err == nil {
		t.Fatal("inline.Run must reject a frozen package (opt.Run owns Derive/Freeze)")
	}

	readQ := func(sym string) (goir.Func, bool) {
		f := q.Func(sym)
		return f, f.Valid()
	}

	// Without IPA candidate registration, cross-package q.Const MUST NOT be inlined.
	workNoFacts := p.Derive()
	if err := inline.Run(workNoFacts, nil, inline.Options{ReadBody: readQ}); err != nil {
		t.Fatalf("inline.Run without facts failed: %v", err)
	}
	workNoFacts.Freeze()
	if !strings.Contains(workNoFacts.Func("example.com/p.Caller").String(), "example.com/q.Const") {
		t.Fatal("cross-package q.Const must NOT be inlined when absent from IPA InlineCandidate")
	}

	// With IPA candidate registration + matching body hash, q.Const IS inlined,
	// while PolicyUintptrEscapes callee p.Syscall is strictly preserved.
	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/p",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/p.Caller", DirectCalls: []string{"example.com/q.Const"}}},
		},
		{
			PkgPath: "example.com/q",
			Funcs: []goir.FuncSummary{{
				Sym:             "example.com/q.Const",
				InlineCandidate: true,
				InlineBodyHash:  goir.FuncBodyHash(qConst),
			}},
		},
	}, salt)

	work := p.Derive()
	if err := inline.Run(work, facts, inline.Options{ReadBody: readQ}); err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if work.IsFrozen() {
		t.Fatal("inline.Run must leave working package mutable for subsequent Stage 4 passes")
	}
	work.Freeze()

	dump := work.Func("example.com/p.Caller").String()
	if strings.Contains(dump, "example.com/q.Const") || !strings.Contains(dump, "ConstInt <int64> [7]") {
		t.Fatalf("expected q.Const inlined into p.Caller:\n%s", dump)
	}
	escDump := work.Func("example.com/p.CallSyscall").String()
	if !strings.Contains(escDump, "Call <(uintptr,mem)> [example.com/p.Syscall]") {
		t.Fatalf("PolicyUintptrEscapes call must NOT be inlined:\n%s", escDump)
	}
}
