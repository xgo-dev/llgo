package inline_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/inline"
)

// TestInlineRunRejectsFrozenPackageAndExpandsViaBodyReader verifies the
// standalone inline.Run contract: requires a mutable working package from
// opt.Run and expands imported callees resolved through BodyReader.
func TestInlineRunRejectsFrozenPackageAndExpandsViaBodyReader(t *testing.T) {
	q := goir.NewPackage("example.com/q", 8, 8)
	qI64 := q.AddBasicType(goir.TypeInt64)
	qSig := q.AddFuncType(nil, []goir.TypeID{qI64}, directive.CallConvGo, false)
	qFB := q.NewFuncBuilder("example.com/q.Const", qSig)
	qb := qFB.AddBlock()
	qc := qFB.AddConstInt(qb, qI64, 7)
	qFB.SetBlock(qb, goir.Ret(qc))
	_ = q.AddFunc(qFB)
	q.Freeze()

	p := goir.NewPackage("example.com/p", 8, 8)
	pI64 := p.AddBasicType(goir.TypeInt64)
	pSig := p.AddFuncType(nil, []goir.TypeID{pI64}, directive.CallConvGo, false)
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

	work := p.Derive()
	err := inline.Run(work, nil, inline.Options{
		ReadBody: func(sym string) (goir.Func, bool) {
			f := q.Func(sym)
			return f, f.Valid()
		},
	})
	if err != nil {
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
}
