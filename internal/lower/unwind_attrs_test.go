package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestRecoverDeferFramePreservationAttrs(t *testing.T) {
	const src = `package recattrs

type Box struct{ N int }

func (b *Box) Cleanup() {
	_ = recover()
}

type Outer struct{ *Box }

func directDeferTarget() {
	_ = recover()
}

func WithDirectDefer() {
	defer directDeferTarget()
	panic("boom")
}

func WithIndirectDefer(fn func()) {
	defer fn()
	panic("boom")
}

func MethodExprCaller(o Outer) {
	fn := Outer.Cleanup
	defer fn(o)
	panic("boom")
}
`
	_, cgu := buildLowerFromGoSrc(t, "example.com/recattrs", src, gc.ProfilePrecise)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	findFunc := func(sym string) *lir.Func {
		t.Helper()
		for _, f := range cgu.Funcs {
			if f.Spec.Sym == sym {
				return f
			}
		}
		t.Fatalf("missing LIR function %q", sym)
		return nil
	}

	for _, sym := range []string{
		"example.com/recattrs.directDeferTarget",
		"example.com/recattrs.WithDirectDefer",
		"example.com/recattrs.WithIndirectDefer",
		"example.com/recattrs.MethodExprCaller",
	} {
		fn := findFunc(sym)
		if !fn.Spec.HasAttr(lir.AttrNoInline) {
			t.Errorf("%s missing AttrNoInline", sym)
		}
		if !fn.Spec.HasAttr(lir.AttrNoTailCalls) {
			t.Errorf("%s missing AttrNoTailCalls", sym)
		}
	}

	directCaller := findFunc("example.com/recattrs.WithDirectDefer")
	foundDirectNoInline := false
	for bi := range directCaller.NumBlocks() {
		b := directCaller.Block(ssa.BlockID(bi))
		if b.Kind() != lir.BlockInvoke || b.NumControls() == 0 {
			continue
		}
		cv := directCaller.Value(b.Control(0))
		if cv.Op == lir.OpCall && cv.AuxSym == "example.com/recattrs.directDeferTarget" {
			if !cv.HasFlag(lir.FlagNoInline) {
				t.Fatalf("deferred invoke to %s missing FlagNoInline", cv.AuxSym)
			}
			foundDirectNoInline = true
		}
	}
	if !foundDirectNoInline {
		t.Fatal("did not find deferred invoke to example.com/recattrs.directDeferTarget")
	}

	indirectCaller := findFunc("example.com/recattrs.WithIndirectDefer")
	foundIndirectNoInline := false
	for bi := range indirectCaller.NumBlocks() {
		b := indirectCaller.Block(ssa.BlockID(bi))
		if b.Kind() != lir.BlockInvoke || b.NumControls() == 0 {
			continue
		}
		cv := indirectCaller.Value(b.Control(0))
		if cv.Op == lir.OpCallIndirect {
			if !cv.HasFlag(lir.FlagNoInline) {
				t.Fatal("deferred OpCallIndirect missing FlagNoInline")
			}
			foundIndirectNoInline = true
		}
	}
	if !foundIndirectNoInline {
		t.Fatal("did not find deferred OpCallIndirect in WithIndirectDefer")
	}

	foundExprWrapper := false
	for _, fn := range cgu.Funcs {
		if !strings.HasSuffix(fn.Spec.Sym, "$expr") {
			continue
		}
		foundExprWrapper = true
		foundTargetCall := false
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpCall && strings.HasSuffix(v.AuxSym, ".Cleanup") {
					if !v.HasFlag(lir.FlagNoInline) {
						t.Fatalf("$expr wrapper %s call to %s missing FlagNoInline", fn.Spec.Sym, v.AuxSym)
					}
					foundTargetCall = true
				}
			}
		}
		if !foundTargetCall {
			t.Fatalf("$expr wrapper %s did not call Cleanup target", fn.Spec.Sym)
		}
	}
	if !foundExprWrapper {
		t.Fatal("expected synthesized $expr wrapper for Outer.Cleanup")
	}
}

func TestDeferLiveSlotsVolatileAtO2(t *testing.T) {
	const src = `package recvol

func FaultCopy(dst, src []byte) (n int, err error) {
	defer func() {
		if r, ok := recover().(error); ok {
			err = r
		}
	}()
	for i := 0; i < len(dst) && i < len(src); i++ {
		dst[i] = src[i]
		n++
	}
	return
}

func PlainCopy(dst, src []byte) (n int) {
	for i := 0; i < len(dst) && i < len(src); i++ {
		dst[i] = src[i]
		n++
	}
	return
}
`
	_, cgu := buildLowerFromGoSrc(t, "example.com/recvol", src, gc.ProfilePrecise)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	var faultFn, plainFn *lir.Func
	for _, f := range cgu.Funcs {
		switch f.Spec.Sym {
		case "example.com/recvol.FaultCopy":
			faultFn = f
		case "example.com/recvol.PlainCopy":
			plainFn = f
		}
	}
	if faultFn == nil || plainFn == nil {
		t.Fatalf("missing expected lowered functions: fault=%v plain=%v", faultFn != nil, plainFn != nil)
	}

	var deferMaskSlot ssa.ValueID = ssa.NoValue
	volMaskOps, volNamedOps := 0, 0
	for bi := range faultFn.NumBlocks() {
		b := faultFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := faultFn.Value(b.ValueID(vi))
			if v.Op == lir.OpStackAlloc && v.AuxSym == "defer_mask" {
				deferMaskSlot = v.ID
			}
		}
	}
	if deferMaskSlot == ssa.NoValue {
		t.Fatal("FaultCopy missing defer_mask stack slot")
	}
	for bi := range faultFn.NumBlocks() {
		b := faultFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := faultFn.Value(b.ValueID(vi))
			if (v.Op != lir.OpLoad && v.Op != lir.OpStore) || v.NumArgs() == 0 {
				continue
			}
			target := v.Arg(0).ID
			if target == deferMaskSlot {
				if !v.HasFlag(lir.FlagVolatile) {
					t.Fatalf("defer_mask op %v missing FlagVolatile", v)
				}
				volMaskOps++
			} else if faultFn.Value(target).Op == lir.OpStackAlloc && v.HasFlag(lir.FlagVolatile) {
				volNamedOps++
			}
		}
	}
	if volMaskOps < 4 {
		t.Fatalf("expected >=4 volatile ops on defer_mask, got %d", volMaskOps)
	}
	if volNamedOps < 2 {
		t.Fatalf("expected >=2 volatile ops on named-return/defer slots, got %d", volNamedOps)
	}

	for bi := range plainFn.NumBlocks() {
		b := plainFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := plainFn.Value(b.ValueID(vi))
			if v.HasFlag(lir.FlagVolatile) {
				t.Fatalf("defer-free PlainCopy unexpectedly emitted FlagVolatile on %v", v)
			}
		}
	}
}
