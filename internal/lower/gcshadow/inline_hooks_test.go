package gcshadow_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestCoroSuspendInlineHookUsesCanonicalABIOffsets(t *testing.T) {
	cases := []struct {
		name     string
		wordSize int64
		addrSize int64
	}{
		{"LP64", 8, 8},
		{"Wasm32", 8, 4},
		{"ILP32", 4, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cgu := lir.NewCGU("example.com/corohook", tc.addrSize)
			voidT := cgu.AddType(lir.PhysVoid, 0, 1)
			i32T := cgu.AddType(lir.PhysI32, 4, 4)
			ptrT := cgu.AddType(lir.PhysPtr, tc.addrSize, tc.addrSize)

			caller := cgu.AddFunc(lir.FuncSpec{
				Sym:     "example.com/corohook.Caller",
				Linkage: lir.LinkExternal,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: ptrT}},
				},
			})
			b0 := caller.AddBlock()
			frm := caller.AddValue(b0, lir.OpParam, ptrT, 0, "frm")
			st := caller.AddValue(b0, lir.OpConstInt, i32T, 1, "")
			_ = caller.AddValue(b0, lir.OpCall, voidT, 0, "runtime.coroSuspend", st, frm)
			caller.SetBlock(b0, lir.BlockRet, nil, nil)

			if err := gcshadow.AttachRuntimeInlineHooksWithOptions(cgu, tc.wordSize, gcshadow.InlineHookOptions{
				UseNativeTLS: tc.wordSize == tc.addrSize,
			}); err != nil {
				t.Fatalf("AttachRuntimeInlineHooksWithOptions: %v", err)
			}

			hook := cgu.Func("runtime.coroSuspend")
			if hook == nil || hook.NumBlocks() == 0 {
				t.Fatal("missing inline runtime.coroSuspend hook")
			}

			wantCoro := gc.CoroFrameABIForTarget(tc.wordSize, tc.addrSize)
			wantTLS := gc.TLSLayoutForTarget(tc.wordSize, tc.addrSize)

			var gotStateOff, gotSuspOff int64 = -1, -1
			for bi := range hook.NumBlocks() {
				b := hook.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := hook.Value(b.ValueID(vi))
					if v.Op != lir.OpFieldPtr || v.NumArgs() == 0 {
						continue
					}
					base := hook.Value(v.Arg(0).ID)
					switch base.Op {
					case lir.OpParam:
						gotStateOff = v.AuxInt
					case lir.OpSymAddr:
						if base.AuxSym == "runtime.gTLS" {
							gotSuspOff = v.AuxInt
						}
					}
				}
			}
			if gotStateOff != wantCoro.StateOffset {
				t.Errorf("%s: coroSuspend frame.State offset = %d, want CoroFrameABI.StateOffset = %d",
					tc.name, gotStateOff, wantCoro.StateOffset)
			}
			if gotSuspOff != wantTLS.SuspFrameOffset {
				t.Errorf("%s: coroSuspend tls.suspFrame offset = %d, want TLSLayout.SuspFrameOffset = %d",
					tc.name, gotSuspOff, wantTLS.SuspFrameOffset)
			}
		})
	}
}

func TestRuntimeLocalShadowHooksRewriteToInternalInline(t *testing.T) {
	cgu := lir.NewCGU("runtime", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)

	// Define runtime.gcPush1 and runtime.gcPop inside the same CGU (package runtime).
	pushDef := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gcPush1",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	pb := pushDef.AddBlock()
	pushDef.SetBlock(pb, lir.BlockRet, nil, nil)

	popDef := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gcPop",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	popB := popDef.AddBlock()
	popDef.SetBlock(popB, lir.BlockRet, nil, nil)

	suspDef := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.coroSuspend",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i32T}, {TypeID: ptrT}}},
	})
	suspB := suspDef.AddBlock()
	suspDef.SetBlock(suspB, lir.BlockRet, nil, nil)

	caller := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.hotHelper",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	b0 := caller.AddBlock()
	frame := caller.AddValue(b0, lir.OpParam, ptrT, 0, "frame")
	tls := caller.AddValue(b0, lir.OpParam, ptrT, 1, "tls")
	st := caller.AddValue(b0, lir.OpConstInt, i32T, 1, "")
	cPush := caller.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPush1", tls, frame)
	cPop := caller.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPop", tls, frame)
	cSusp := caller.AddValue(b0, lir.OpCall, voidT, 0, "runtime.coroSuspend", st, frame)
	caller.SetBlock(b0, lir.BlockRet, nil, nil)

	if err := gcshadow.AttachRuntimeInlineHooksWithOptions(cgu, 8, gcshadow.InlineHookOptions{
		UseNativeTLS: true,
	}); err != nil {
		t.Fatalf("AttachRuntimeInlineHooksWithOptions: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	if got := caller.Value(cPush).AuxSym; got != "__llgo.inline.gcPush1" {
		t.Fatalf("gcPush1 call target = %q, want __llgo.inline.gcPush1", got)
	}
	if got := caller.Value(cPop).AuxSym; got != "__llgo.inline.gcPop" {
		t.Fatalf("gcPop call target = %q, want __llgo.inline.gcPop", got)
	}
	if got := caller.Value(cSusp).AuxSym; got != "__llgo.inline.coroSuspend" {
		t.Fatalf("coroSuspend call target = %q, want __llgo.inline.coroSuspend", got)
	}
	for _, sym := range []string{"__llgo.inline.gcPush1", "__llgo.inline.gcPop", "__llgo.inline.coroSuspend"} {
		fn := cgu.Func(sym)
		if fn == nil || fn.NumBlocks() == 0 {
			t.Fatalf("missing internal inline hook %s", sym)
		}
		if fn.Spec.Linkage != lir.LinkInternal || !fn.Spec.HasAttr(lir.AttrAlwaysInline) {
			t.Fatalf("%s spec linkage=%v attr=%#x, want LinkInternal + AttrAlwaysInline", sym, fn.Spec.Linkage, fn.Spec.Attr)
		}
	}
}

func TestHighWBNonLoopFuncOutlinesOnlyUnderOptimizeSize(t *testing.T) {
	for _, optSize := range []bool{false, true} {
		cgu := lir.NewCGU("example.com/highwb", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/highwb.ManyStores",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
		})
		b0 := fn.AddBlock()
		dst := fn.AddValue(b0, lir.OpParam, ptrT, 0, "dst")
		val := fn.AddValue(b0, lir.OpParam, ptrT, 1, "val")
		var wbIDs []ssa.ValueID
		for range 8 {
			wbIDs = append(wbIDs, fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", dst, val))
		}
		fn.SetBlock(b0, lir.BlockRet, nil, nil)

		if err := gcshadow.AttachRuntimeInlineHooksWithOptions(cgu, 8, gcshadow.InlineHookOptions{
			OptimizeSize: optSize,
		}); err != nil {
			t.Fatalf("AttachRuntimeInlineHooksWithOptions(optSize=%v): %v", optSize, err)
		}
		want := "__llgo.inline.gcWriteBarrierCond"
		if optSize {
			want = "runtime.gcWriteBarrier"
		}
		for _, id := range wbIDs {
			if got := fn.Value(id).AuxSym; got != want {
				t.Fatalf("optSize=%v: WB target = %q, want %q", optSize, got, want)
			}
		}
	}
}
