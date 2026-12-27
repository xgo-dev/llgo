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
